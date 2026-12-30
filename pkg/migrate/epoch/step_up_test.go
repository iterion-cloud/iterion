package epoch_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/migrate/epoch"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// Simulate an interrupted write and loss of the committed prerequisite,
// independently of what the primary still reports to the boot floor.
type stepUpLedger struct {
	*migrate.FSLedger
	hideEnforcement bool
	stopStep        string
	stopAt          migrate.State
}

func (l *stepUpLedger) CommittedEntry(ctx context.Context, id string) (migrate.Entry, bool, error) {
	if l.hideEnforcement && id == epoch.EnforcementStepID {
		return migrate.Entry{}, false, nil
	}
	return l.FSLedger.CommittedEntry(ctx, id)
}

func (l *stepUpLedger) Swap(ctx context.Context, prev, next migrate.Entry) (migrate.Entry, error) {
	if next.StepID == l.stopStep && prev.State == migrate.StateApplying && l.stopAt == next.State {
		return migrate.Entry{}, migrate.ErrLedgerUnacknowledged
	}
	return l.FSLedger.Swap(ctx, prev, next)
}

func TestStepUpOrder(t *testing.T) {
	ctx := t.Context()
	reg, err := epoch.Registry()
	if err != nil {
		t.Fatal(err)
	}
	const id = epoch.StepUpStepID
	step := []string{id}
	enforcement := []string{epoch.EnforcementStepID}
	server := queue.FleetMember{Instance: "current", Role: queue.FleetRoleServer, Capabilities: epoch.CapabilityNames()}
	runner := queue.FleetMember{Instance: "current-runner", Role: queue.FleetRoleRunner, Capabilities: epoch.CapabilityNames()}
	old := queue.FleetMember{Instance: "old", Role: queue.FleetRoleServer, Capabilities: []string{epoch.RecordsCapability, epoch.EnforcementCapability}}
	oldRunner := queue.FleetMember{Instance: "old-runner", Role: queue.FleetRoleRunner, Draining: true, Capabilities: old.Capabilities}

	setup := func(t *testing.T, enforced bool) (*migrate.Runner, *enforcementFleet, *stepUpLedger) {
		t.Helper()
		// Any attempt by either step to read or rewrite an account fails.
		h, err := migrate.ForMongo(&mongo.Database{})
		if err != nil {
			t.Fatal(err)
		}
		f := &enforcementFleet{members: []queue.FleetMember{server, runner}}
		l := &stepUpLedger{FSLedger: migrate.NewFSLedger(t.TempDir())}
		_, err = l.Swap(ctx, migrate.Entry{}, migrate.Entry{StepID: epoch.RecordsStepID, State: migrate.StateApplied, ClaimSnapshot: "original",
			Apply: &migrate.ApplyRecord{Capabilities: []string{epoch.RecordsCapability}, FinishedAt: time.Unix(2, 0)}, History: []migrate.Event{{Kind: migrate.EventApplyStart}}})
		if err != nil {
			t.Fatal(err)
		}
		r := &migrate.Runner{Registry: reg, Ledger: l, Handles: h.WithFleet(f), Capabilities: epoch.Capabilities(), Actor: "test", Now: func() time.Time { return time.Unix(1, 0) }}
		if enforced {
			if _, err := r.Census(ctx, enforcement); err != nil {
				t.Fatal(err)
			}
			if _, err := r.Apply(ctx, enforcement, migrate.ApplyOptions{}); err != nil {
				t.Fatal(err)
			}
			f.watches = 0
		}
		return r, f, l
	}
	entry := func(t *testing.T, l migrate.Ledger, name string, want migrate.State) migrate.Entry {
		t.Helper()
		e, ok, err := l.Entry(ctx, name)
		if err != nil || ok != (want != "") || e.State != want {
			t.Fatalf("%s state %q, want %q (exists %t)", name, e.State, want, ok)
		}
		return e
	}
	census := func(t *testing.T, r *migrate.Runner, ids []string) {
		t.Helper()
		got, err := r.Census(ctx, ids)
		if err != nil || len(got) != 1 || got[0].Outcome != migrate.OutcomeCensused || got[0].Count != 0 {
			t.Fatalf("data-free census: %v", err)
		}
	}
	apply := func(t *testing.T, r *migrate.Runner, ids []string, resume bool) migrate.Report {
		t.Helper()
		got, err := r.Apply(ctx, ids, migrate.ApplyOptions{Resume: resume})
		if err != nil || len(got) != 1 || got[0].Outcome != migrate.OutcomeApplied || got[0].Count != 0 {
			t.Fatalf("data-free apply: %v", err)
		}
		return got[0]
	}
	floor := func(t *testing.T, l migrate.Ledger, name string, caps []string) {
		t.Helper()
		earlier, err := migrate.NewRegistry(reg.Steps()[:slices.Index(epoch.StepIDs(), name)]...)
		if err != nil {
			t.Fatal(err)
		}
		for _, binary := range []*migrate.Registry{earlier, reg} {
			stale := migrate.NewCapabilities(caps...)
			if err := migrate.EnforceFloor(ctx, l, binary, stale, false, nil); !errors.Is(err, migrate.ErrFloor) {
				t.Fatal("stale binary passed the floor during apply")
			}
			var warning string
			if err := migrate.EnforceFloor(ctx, l, binary, stale, true, func(format string, args ...any) { warning = fmt.Sprintf(format, args...) }); err != nil || !strings.Contains(warning, name) {
				t.Fatal("hatch did not report the interrupted step")
			}
		}
	}
	t.Run("W103/OrderedActivation", func(t *testing.T) {
		r, f, l := setup(t, false)
		if _, err := r.Census(ctx, step); err == nil || !strings.Contains(err.Error(), epoch.EnforcementStepID) {
			t.Fatal("premature step-up census")
		}
		entry(t, l, id, "")
		if err := migrate.EnforceFloor(ctx, l, reg, migrate.NewCapabilities(epoch.RecordsCapability), false, nil); err != nil {
			t.Fatal("refusal moved the floor")
		}
		census(t, r, enforcement)
		l.stopStep, l.stopAt = epoch.EnforcementStepID, migrate.StateApplied
		if _, err := r.Apply(ctx, enforcement, migrate.ApplyOptions{}); !errors.Is(err, migrate.ErrLedgerUnacknowledged) {
			t.Fatal("missing enforcement interruption")
		}
		before := entry(t, l, epoch.EnforcementStepID, migrate.StateApplying)
		if before.Apply.ClaimAcknowledgedAt.IsZero() || before.Activation == nil || before.Activation.At.IsZero() {
			t.Fatal("enforcement unavailable while applying")
		}
		floor(t, l, epoch.EnforcementStepID, []string{epoch.RecordsCapability})
		l.stopStep = ""
		f.members = []queue.FleetMember{server, {Role: queue.FleetRoleServer, Capabilities: []string{epoch.RecordsCapability}}}
		if _, err := r.Apply(ctx, enforcement, migrate.ApplyOptions{Resume: true}); !errors.Is(err, migrate.ErrPreApplyRefused) {
			t.Fatal("hatch member did not prevent resume")
		}
		f.members = []queue.FleetMember{server}
		apply(t, r, enforcement, true)
		during := entry(t, l, epoch.EnforcementStepID, migrate.StateApplied)
		if !during.Activation.At.Equal(before.Activation.At) || !during.FirstApplyAt().Equal(before.FirstApplyAt()) {
			t.Fatal("enforcement dates moved on resume")
		}
		entry(t, l, id, "")
		census(t, r, step)
		apply(t, r, step, false)
		got := entry(t, l, id, migrate.StateApplied)
		if got.FirstApplyAt().IsZero() || got.FirstApplyAt().Equal(r.Now()) || got.Activation != nil || got.ClaimSnapshot != "" || !slices.Equal(got.Apply.Capabilities, []string{"mfa-step-up-v1"}) {
			t.Fatal("wrong step-up claim, activation or capability")
		}
		if entry(t, l, epoch.EnforcementStepID, migrate.StateApplied).Revision != during.Revision {
			t.Fatal("step-up changed policy enforcement")
		}
	})

	t.Run("ExplicitOnly", func(t *testing.T) {
		ids := epoch.StepIDs()
		// exact-births, the flip, follows every activation in the
		// qualification build (ADR-181 D6).
		if store.ExactQualificationBuild() && ids[len(ids)-1] == "exact-births" {
			ids = ids[:len(ids)-1]
		}
		if id != "mfa-step-up-armed" || epoch.StepUpCapability != "mfa-step-up-v1" || !slices.Equal(ids[3:], []string{epoch.RecordsStepID, epoch.EnforcementStepID, id, epoch.IdPTrustStepID}) {
			t.Fatal("wrong step identity or later activation registered")
		}
		s, ok := reg.Lookup(id)
		if !ok {
			t.Fatal("missing step-up")
		}
		if ok, _ := s.(migrate.Scoped).AppliesTo(migrate.BackendFS); ok {
			t.Fatal("filesystem step-up")
		}
		if _, err := s.Apply(ctx, migrate.Target{}, 1); !errors.Is(err, migrate.ErrCountMismatch) {
			t.Fatal("nonzero step-up count accepted")
		}
		var steps []migrate.Step
		for _, s := range reg.Steps() {
			if slices.Contains(ids[3:], s.ID()) {
				steps = append(steps, s)
			}
		}
		only, err := migrate.NewRegistry(steps...)
		if err != nil {
			t.Fatal(err)
		}
		r, _, l := setup(t, true)
		r.Registry = only
		before := entry(t, l, epoch.EnforcementStepID, migrate.StateApplied)
		if got, err := r.Census(ctx, nil); err != nil || len(got) != 0 {
			t.Fatal("unnamed census ran an arm step")
		}
		if got, err := r.Apply(ctx, nil, migrate.ApplyOptions{}); err != nil || len(got) != 0 {
			t.Fatal("unnamed apply ran an arm step")
		}
		if got, err := r.Verify(ctx, nil); err != nil || len(got) != 0 {
			t.Fatal("unnamed verify ran an arm step")
		}
		if entry(t, l, epoch.EnforcementStepID, migrate.StateApplied).Revision != before.Revision {
			t.Fatal("unnamed operation changed enforcement")
		}
		entry(t, l, id, "")
	})
	t.Run("Fleet", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			members []queue.FleetMember
			offline bool
		}{
			{"missing-server", []queue.FleetMember{runner}, false},
			{"incompatible-server", []queue.FleetMember{server, old}, false},
			{"incompatible-runner", []queue.FleetMember{server, oldRunner}, false},
			{"no-capabilities", []queue.FleetMember{server, {Role: queue.FleetRoleRunner}}, false},
			{"unreadable", []queue.FleetMember{server}, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				r, f, l := setup(t, true)
				f.members, f.offline = tc.members, tc.offline
				if _, err := r.Census(ctx, step); err == nil {
					t.Fatal("incompatible step-up census")
				}
				entry(t, l, id, "")
				f.members, f.offline = []queue.FleetMember{server, runner}, false
				census(t, r, step)
				if f.watches != 0 {
					t.Fatal("census watched fleet")
				}
				f.members, f.offline = tc.members, tc.offline
				if _, err := r.Apply(ctx, step, migrate.ApplyOptions{}); !errors.Is(err, migrate.ErrPreApplyRefused) || f.watches != 1 {
					t.Fatal("incompatible fleet passed the step-up watch")
				}
				if entry(t, l, id, migrate.StateCensused).Apply != nil {
					t.Fatal("premature claim")
				}
			})
		}
	})
	t.Run("Watch", func(t *testing.T) {
		r, f, l := setup(t, true)
		census(t, r, step)
		f.afterWatch = func() { l.hideEnforcement = true }
		if _, err := r.Apply(ctx, step, migrate.ApplyOptions{}); !errors.Is(err, migrate.ErrPreApplyRefused) || entry(t, l, id, migrate.StateCensused).Apply != nil {
			t.Fatal("lost predecessor during fleet watch")
		}
		l.hideEnforcement = false
		f.afterWatch = func() { f.members = append(f.members, old, oldRunner) }
		notes := strings.Join(apply(t, r, step, false).Notes, " ")
		if f.watches != 2 || !strings.Contains(notes, "\"old\"") || !strings.Contains(notes, "\"old-runner\"") {
			t.Fatal("step-up failed to watch the rollout or name late members")
		}
	})
	for _, stopAt := range []migrate.State{migrate.StateApplying, migrate.StateApplied} {
		t.Run("Resume/"+string(stopAt), func(t *testing.T) {
			r, f, l := setup(t, true)
			census(t, r, step)
			l.stopStep, l.stopAt = id, stopAt
			if _, err := r.Apply(ctx, step, migrate.ApplyOptions{}); !errors.Is(err, migrate.ErrLedgerUnacknowledged) {
				t.Fatal("step-up was not interrupted")
			}
			before := entry(t, l, id, migrate.StateApplying)
			floor(t, l, id, old.Capabilities)
			l.stopStep = ""
			f.members = []queue.FleetMember{server, oldRunner}
			if _, err := r.Apply(ctx, step, migrate.ApplyOptions{Resume: true}); !errors.Is(err, migrate.ErrPreApplyRefused) || entry(t, l, id, migrate.StateApplying).Revision != before.Revision {
				t.Fatal("incompatible resume moved the claim")
			}
			f.members = []queue.FleetMember{server}
			apply(t, r, step, true)
			want := 1
			if stopAt == migrate.StateApplying {
				want += 2
			}
			if f.watches != want {
				t.Fatal("resume did not respect acknowledgement")
			}
			census(t, r, step)
			if got, err := r.Apply(ctx, step, migrate.ApplyOptions{}); err != nil || len(got) != 1 || got[0].Outcome != migrate.OutcomeNoop {
				t.Fatal("step-up replay was not a no-op")
			}
			if _, err := r.Verify(ctx, step); err != nil {
				t.Fatal("step-up verify")
			}
			after := entry(t, l, id, migrate.StateApplied)
			if after.FirstApplyAt().IsZero() || !after.FirstApplyAt().Equal(before.FirstApplyAt()) || after.Activation != nil {
				t.Fatal("resume or replay changed the first step-up claim")
			}
		})
	}
}
