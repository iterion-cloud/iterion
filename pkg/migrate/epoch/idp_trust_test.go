package epoch_test

import (
	"slices"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/migrate/epoch"
	"github.com/iterion-cloud/iterion/pkg/queue"
)

// TestIdPTrustStep: mfa-idp-trust-armed runs only when it is named, on the
// cloud store, once action step-ups are applied, over a fleet that knows it;
// its claim refuses every binary that does not (ADR-191 W208).
func TestIdPTrustStep(t *testing.T) {
	ctx := t.Context()
	const id, capability = "mfa-idp-trust-armed", "mfa-idp-trust-v1"
	reg, err := epoch.Registry()
	if err != nil {
		t.Fatal(err)
	}
	s, ok := reg.Lookup(id)
	if !ok || epoch.IdPTrustStepID != id || epoch.IdPTrustCapability != capability || !slices.Contains(epoch.CapabilityNames(), capability) {
		t.Fatal("the epoch does not carry the step and its capability")
	}
	req := s.Requirements()
	if !req.ExplicitOnly || !req.FleetGuard || req.Boot || !slices.Equal(req.Capabilities, []string{capability}) || !slices.Equal(req.RequiresApplied, []string{epoch.StepUpStepID}) {
		t.Fatalf("the step requires %+v", req)
	}
	if ok, _ := s.(migrate.Scoped).AppliesTo(migrate.BackendFS); ok {
		t.Fatal("a filesystem store runs the step")
	}
	ids := epoch.StepIDs()
	if i := slices.Index(ids, id); i < 1 || ids[i-1] != epoch.StepUpStepID {
		t.Fatalf("the epoch orders %v", ids)
	}

	// The database refuses every read: a refusal that reached it would fail
	// with another error, or panic.
	h, err := migrate.ForMongo(&mongo.Database{})
	if err != nil {
		t.Fatal(err)
	}
	server := queue.FleetMember{Instance: "current", Role: queue.FleetRoleServer, Capabilities: epoch.CapabilityNames()}
	older := queue.FleetMember{Instance: "older", Role: queue.FleetRoleRunner, Capabilities: []string{epoch.RecordsCapability, epoch.EnforcementCapability, epoch.StepUpCapability}}
	run := func(t *testing.T, stepUp bool, members ...queue.FleetMember) (*migrate.FSLedger, error) {
		t.Helper()
		l := migrate.NewFSLedger(t.TempDir())
		if stepUp {
			if _, err := l.Swap(ctx, migrate.Entry{}, migrate.Entry{StepID: epoch.StepUpStepID, State: migrate.StateApplied,
				Apply: &migrate.ApplyRecord{Capabilities: []string{epoch.StepUpCapability}, FinishedAt: time.Unix(2, 0)}, History: []migrate.Event{{Kind: migrate.EventApplyStart, At: time.Unix(1, 0)}}}); err != nil {
				t.Fatal(err)
			}
		}
		r := &migrate.Runner{Registry: reg, Ledger: l, Handles: h.WithFleet(&enforcementFleet{members: members}), Capabilities: epoch.Capabilities(), Actor: "test", Now: func() time.Time { return time.Unix(3, 0) }}
		_, err := r.Census(ctx, []string{id})
		if _, found, readErr := l.Entry(ctx, id); readErr != nil || found {
			t.Fatalf("a refused step left an entry (%v)", readErr)
		}
		return l, err
	}
	t.Run("W208/BeforeStepUp", func(t *testing.T) {
		if _, err := run(t, false, server); err == nil {
			t.Fatal("the step ran before action step-ups")
		}
	})
	t.Run("W208/OlderFleet", func(t *testing.T) {
		if _, err := run(t, true, server, older); err == nil {
			t.Fatal("the step ran beside a binary that does not know it")
		}
	})
	t.Run("W208/Floor", func(t *testing.T) {
		l := migrate.NewFSLedger(t.TempDir())
		if _, err := l.Swap(ctx, migrate.Entry{}, migrate.Entry{StepID: id, State: migrate.StateApplying, Apply: &migrate.ApplyRecord{Capabilities: []string{capability}}, History: []migrate.Event{{Kind: migrate.EventApplyStart, At: time.Unix(1, 0)}}}); err != nil {
			t.Fatal(err)
		}
		if err := migrate.EnforceFloor(ctx, l, reg, migrate.NewCapabilities(older.Capabilities...), false, nil); err == nil {
			t.Fatal("a binary of slice 5 boots past the claim")
		}
		if err := migrate.EnforceFloor(ctx, l, reg, epoch.Capabilities(), false, nil); err != nil {
			t.Fatalf("this binary refuses its own step: %v", err)
		}
	})
}
