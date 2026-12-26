package migrate_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/migrate/epoch"
	"github.com/iterion-cloud/iterion/pkg/queue"
)

// Use the compiled records contract on the filesystem interruption
// fixture. The real backfill is Mongo-only. Later enforcement and step-up
// dependencies, and trust in provider assertions, belong to slices 3–6.
type recordsRollout struct {
	*guardedStep
	contract migrate.Step
}

func (s recordsRollout) ID() string                         { return s.contract.ID() }
func (s recordsRollout) Requirements() migrate.Requirements { return s.contract.Requirements() }

// An override admits the old process only at boot. Its presence still
// prevents a resume, even after the first claim has reached a majority.
func TestPartialW103W169InterruptedRecordsFloor(t *testing.T) {
	ctx := t.Context()
	current, err := epoch.Registry()
	if err != nil {
		t.Fatal(err)
	}
	step, ok := current.Lookup(epoch.RecordsStepID)
	if !ok {
		t.Fatal("missing records contract")
	}
	r, stub, fleet := fleetRun(t)
	r.Registry = floorReg(t, recordsRollout{stub, step})
	old := floorReg(t)
	ids := []string{step.ID()}
	if _, err := r.Census(ctx, ids); err != nil {
		t.Fatal(err)
	}
	if err := migrate.EnforceFloor(ctx, r.Ledger, old, nil, false, nil); err != nil {
		t.Fatal("a census alone refused the older process")
	}
	stub.fail = true
	if _, err := r.Apply(ctx, ids, migrate.ApplyOptions{}); err == nil {
		t.Fatal("expected interruption")
	}
	before, ok, err := r.Ledger.Entry(ctx, step.ID())
	if err != nil || !ok || before.Apply == nil || before.Apply.ClaimAcknowledgedAt.IsZero() || before.State != migrate.StateApplying {
		t.Fatal("missing interrupted claim")
	}
	if err := migrate.EnforceFloor(ctx, r.Ledger, old, nil, false, nil); !errors.Is(err, migrate.ErrFloor) {
		t.Fatal("old process passed interrupted floor")
	}
	var log []string
	warn := func(msg string, args ...any) { log = append(log, fmt.Sprintf(msg, args...)) }
	if err := migrate.EnforceFloor(ctx, r.Ledger, old, nil, true, warn); err != nil || len(log) != 1 || !strings.Contains(log[0], step.ID()) || !strings.Contains(log[0], migrate.FloorHatchFlag) {
		t.Fatal("override did not identify the interrupted step")
	}
	stub.fail = false
	resume := migrate.ApplyOptions{Resume: true}
	for _, role := range []string{queue.FleetRoleServer, queue.FleetRoleRunner} {
		fleet.members = append(compatibleFleet(), queue.FleetMember{Role: role, Instance: "override"})
		if _, err := r.Apply(ctx, ids, resume); !errors.Is(err, migrate.ErrPreApplyRefused) {
			t.Fatalf("resume accepted old %s: %v", role, err)
		}
		now, _, err := r.Ledger.Entry(ctx, step.ID())
		if err != nil || now.Revision != before.Revision {
			t.Fatal("refused resume wrote the claim")
		}
	}
	fleet.members = append(compatibleFleet(), queue.FleetMember{Role: queue.FleetRoleRunner, Instance: "current", Capabilities: []string{epoch.RecordsCapability}})
	if _, err := r.Apply(ctx, ids, resume); err != nil {
		t.Fatal(err)
	}
	after, _, err := r.Ledger.Entry(ctx, step.ID())
	if err != nil || after.State != migrate.StateApplied || after.ClaimSnapshot != before.ClaimSnapshot || !after.FirstApplyAt().Equal(before.FirstApplyAt()) {
		t.Fatal("resume replaced the original claim")
	}
}

// W274. The ten-minute watch is checked by fleetProbe. Use that
// runner's store timestamp for the two fast-writer examples. The
// runner clock is deliberately unrelated to the store clock.
func TestPartialW274ClaimClockForWriterEvidence(t *testing.T) {
	r, step, fleet := fleetRun(t)
	ctx := t.Context()
	ids := []string{step.ID()}
	if _, err := r.Census(ctx, ids); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Apply(ctx, ids, migrate.ApplyOptions{}); err != nil {
		t.Fatal(err)
	}
	claim := step.seen.FirstApplyAt()
	if fleet.watches != 1 || claim.IsZero() || claim.Equal(r.Now()) {
		t.Fatal("missing skew watch or store clock")
	}
	claims := map[string]time.Time{epoch.RecordsStepID: claim}
	for _, tc := range []struct {
		age   time.Duration
		known bool
	}{
		{11*time.Minute - migrate.ClockSkew, true},
		{9*time.Minute - migrate.ClockSkew, false},
		{3 * time.Minute, false},
	} {
		at := claim.Add(-tc.age)
		if mfa.WriterKnown(at, nil, claims, migrate.ClockSkew) != tc.known || !mfa.WriterKnown(at, []string{epoch.RecordsStepID}, claims, migrate.ClockSkew) {
			t.Fatalf("wrong writer decision %s before the store claim", tc.age)
		}
	}
}
