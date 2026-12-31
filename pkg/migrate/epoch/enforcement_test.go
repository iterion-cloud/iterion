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
)

type enforcementFleet struct {
	members    []queue.FleetMember
	offline    bool
	watches    int
	afterWatch func()
}

func (f *enforcementFleet) FleetMembers(context.Context) ([]queue.FleetMember, error) {
	if f.offline {
		return nil, errors.New("offline")
	}
	return f.members, nil
}

func (f *enforcementFleet) WatchFleet(ctx context.Context, d time.Duration, visit func([]queue.FleetMember) error) error {
	f.watches++
	if d != 2*migrate.ClockSkew {
		return errors.New("wrong skew interval")
	}
	members, err := f.FleetMembers(ctx)
	if err != nil {
		return err
	}
	if err = visit(members); err != nil {
		return err
	}
	if f.afterWatch != nil {
		f.afterWatch()
	}
	return nil
}

// Interrupt a real runner immediately before or after its acknowledgement.
// Missing committed reads leave the local ledger intact.
type enforcementLedger struct {
	*migrate.FSLedger
	hideRecords bool
	readErr     error
	stopAt      migrate.State
}

func (l *enforcementLedger) CommittedEntry(ctx context.Context, id string) (migrate.Entry, bool, error) {
	if id == epoch.RecordsStepID && l.readErr != nil {
		if _, ok := ctx.Deadline(); !ok {
			return migrate.Entry{}, false, errors.New("unbounded read")
		}
		return migrate.Entry{}, false, l.readErr
	}
	if id == epoch.RecordsStepID && l.hideRecords {
		return migrate.Entry{}, false, nil
	}
	return l.FSLedger.CommittedEntry(ctx, id)
}

func (l *enforcementLedger) Swap(ctx context.Context, prev, next migrate.Entry) (migrate.Entry, error) {
	if next.StepID == epoch.EnforcementStepID && prev.State == migrate.StateApplying && l.stopAt == next.State {
		return migrate.Entry{}, migrate.ErrLedgerUnacknowledged
	}
	return l.FSLedger.Swap(ctx, prev, next)
}

func TestEnforcementStep(t *testing.T) {
	ctx := t.Context()
	reg, err := epoch.Registry()
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{epoch.EnforcementStepID}
	server := queue.FleetMember{Instance: "new", Role: queue.FleetRoleServer, Capabilities: epoch.CapabilityNames()}
	runner := queue.FleetMember{Instance: "runner", Role: queue.FleetRoleRunner, Capabilities: epoch.CapabilityNames()}
	old := queue.FleetMember{Instance: "old", Role: queue.FleetRoleServer, Capabilities: []string{epoch.RecordsCapability}}
	oldRunner := queue.FleetMember{Instance: "old-runner", Role: queue.FleetRoleRunner, Capabilities: old.Capabilities}
	setup := func(t *testing.T, records bool) (*migrate.Runner, *enforcementFleet, *enforcementLedger) {
		t.Helper()
		// Data-free. Even a single account read would fail on this handle.
		h, err := migrate.ForMongo(&mongo.Database{})
		if err != nil {
			t.Fatal(err)
		}
		f := &enforcementFleet{members: []queue.FleetMember{server, runner}}
		l := &enforcementLedger{FSLedger: migrate.NewFSLedger(t.TempDir())}
		if records {
			_, err := l.Swap(ctx, migrate.Entry{}, migrate.Entry{StepID: epoch.RecordsStepID, State: migrate.StateApplied, ClaimSnapshot: "original",
				Apply: &migrate.ApplyRecord{Capabilities: old.Capabilities, FinishedAt: time.Unix(2, 0)}, History: []migrate.Event{{Kind: migrate.EventApplyStart}}})
			if err != nil {
				t.Fatal(err)
			}
		}
		return &migrate.Runner{Registry: reg, Ledger: l, Actor: "test", Handles: h.WithFleet(f), Capabilities: epoch.Capabilities(), Now: func() time.Time { return time.Unix(1, 0) }}, f, l
	}
	entry := func(t *testing.T, l migrate.Ledger, state migrate.State) migrate.Entry {
		t.Helper()
		e, ok, err := l.Entry(ctx, epoch.EnforcementStepID)
		if err != nil || ok != (state != "") || e.State != state {
			t.Fatalf("entry state %q, want %q (exists %t, error %v)", e.State, state, ok, err)
		}
		if e.Apply == nil && e.Activation != nil {
			t.Fatal("activation before claim")
		}
		return e
	}
	census := func(t *testing.T, r *migrate.Runner) {
		t.Helper()
		reps, err := r.Census(ctx, ids)
		if err != nil || len(reps) != 1 || reps[0].Outcome != migrate.OutcomeCensused || reps[0].Count != 0 {
			t.Fatalf("census: %v", err)
		}
	}
	apply := func(t *testing.T, r *migrate.Runner, resume bool, want migrate.Outcome) migrate.Report {
		t.Helper()
		reps, err := r.Apply(ctx, ids, migrate.ApplyOptions{Resume: resume})
		if err != nil || len(reps) != 1 || reps[0].Outcome != want || reps[0].Count != 0 {
			t.Fatalf("expected %s: %v", want, err)
		}
		return reps[0]
	}
	t.Run("W169/RegistryBeforeClaim", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			members []queue.FleetMember
			offline bool
		}{
			{"missing-server-capability", []queue.FleetMember{old, runner}, false},
			{"unreadable", []queue.FleetMember{server}, true},
			{"missing-field", []queue.FleetMember{{Role: queue.FleetRoleServer}}, false},
			{"runners-only", []queue.FleetMember{runner}, false},
			{"one-old-runner", []queue.FleetMember{server, runner, oldRunner}, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				r, f, l := setup(t, true)
				f.members, f.offline = tc.members, tc.offline
				if _, err := r.Census(ctx, ids); err == nil {
					t.Fatal("incompatible census")
				}
				entry(t, l, "")
				f.members, f.offline = []queue.FleetMember{server, runner}, false
				census(t, r)
				f.members, f.offline = tc.members, tc.offline
				if _, err := r.Apply(ctx, ids, migrate.ApplyOptions{}); !errors.Is(err, migrate.ErrPreApplyRefused) {
					t.Fatalf("apply: %v", err)
				}
				if entry(t, l, migrate.StateCensused).Apply != nil {
					t.Fatal("claimed despite incompatible fleet")
				}
				f.members, f.offline = []queue.FleetMember{server, runner}, false
				apply(t, r, false, migrate.OutcomeApplied)
				e := entry(t, l, migrate.StateApplied)
				if e.Activation == nil || e.Activation.At.IsZero() || e.FirstApplyAt().Equal(r.Now()) || !slices.Equal(e.Apply.Capabilities, []string{"mfa-v1"}) {
					t.Fatal("missing store timestamp or enforcement capability")
				}
			})
		}
	})
	t.Run("W187/RecordsFirst", func(t *testing.T) {
		steps, err := reg.Select(nil)
		if err != nil || slices.ContainsFunc(steps, func(s migrate.Step) bool { return s.ID() == epoch.EnforcementStepID || s.ID() == epoch.RecordsStepID }) {
			t.Fatal("unnamed selection includes MFA")
		}
		selected, err := reg.Select([]string{epoch.EnforcementStepID, epoch.RecordsStepID})
		if err != nil || len(selected) != 2 || selected[0].ID() != epoch.RecordsStepID || selected[1].ID() != "mfa-enforcement-armed" {
			t.Fatal("MFA step order")
		}
		if _, err := migrate.NewRegistry(selected[1], selected[0]); err == nil {
			t.Fatal("reversed prerequisites accepted")
		}
		if ok, _ := selected[1].(migrate.Scoped).AppliesTo(migrate.BackendFS); ok {
			t.Fatal("enforcement on FS")
		}
		if _, err := selected[1].Apply(ctx, migrate.Target{}, 1); err == nil {
			t.Fatal("accepted nonzero data migration")
		}
		if epoch.StepIDs()[3] != epoch.RecordsStepID || epoch.StepIDs()[4] != epoch.EnforcementStepID {
			t.Fatal("records and enforcement out of order")
		}
		r, _, l := setup(t, false)
		for _, state := range []migrate.State{"", migrate.StateCensused} {
			if state != "" {
				if _, err := l.Swap(ctx, migrate.Entry{}, migrate.Entry{StepID: epoch.RecordsStepID, State: state}); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := r.Census(ctx, ids); err == nil || !strings.Contains(err.Error(), epoch.RecordsStepID) {
				t.Fatalf("missing records claim: %v", err)
			}
			entry(t, l, "")
		}
		prev, _, err := l.Entry(ctx, epoch.RecordsStepID)
		if err != nil {
			t.Fatal(err)
		}
		next := prev.Clone()
		next.State, next.Apply = migrate.StateApplying, &migrate.ApplyRecord{Capabilities: old.Capabilities}
		next.History = []migrate.Event{{Kind: migrate.EventApplyStart}}
		next.ClaimSnapshot = "held"
		if _, err := l.Swap(ctx, prev, next); err != nil {
			t.Fatal(err)
		}
		l.hideRecords = true
		if _, err := r.Census(ctx, ids); err == nil {
			t.Fatal("primary-only records claim counted")
		}
		l.hideRecords = false
		l.readErr = errors.New("unreadable")
		if _, err := r.Census(ctx, ids); !errors.Is(err, l.readErr) {
			t.Fatal("unreadable prerequisite passed or unbounded read")
		}
		l.readErr = nil
		census(t, r)
		apply(t, r, false, migrate.OutcomeApplied)
	})
	t.Run("W172/KeepRecordsSeparate", func(t *testing.T) {
		r, _, l := setup(t, true)
		entry(t, l, "")
		census(t, r)
		before, _, err := l.Entry(ctx, epoch.RecordsStepID)
		if err != nil || before.Activation != nil {
			t.Fatal("records inherited an activation marker")
		}
		apply(t, r, false, migrate.OutcomeApplied)
		after, _, err := l.Entry(ctx, epoch.RecordsStepID)
		if err != nil || after.Revision != before.Revision || after.ClaimSnapshot != "original" || !after.FirstApplyAt().Equal(before.FirstApplyAt()) {
			t.Fatal("enforcement changed records")
		}
	})
	t.Run("W706/CensusVersusClaim", func(t *testing.T) {
		r, f, l := setup(t, true)
		census(t, r)
		if f.watches != 0 {
			t.Fatal("census watched the fleet")
		}
		f.members = []queue.FleetMember{old}
		if _, err := r.Apply(ctx, ids, migrate.ApplyOptions{}); !errors.Is(err, migrate.ErrPreApplyRefused) || f.watches != 1 {
			t.Fatalf("watch: %v", err)
		}
		f.members = []queue.FleetMember{server}
		f.afterWatch = func() { l.hideRecords = true }
		if _, err := r.Apply(ctx, ids, migrate.ApplyOptions{}); !errors.Is(err, migrate.ErrPreApplyRefused) || f.watches != 2 {
			t.Fatalf("lost records prerequisite during watch: %v", err)
		}
		if entry(t, l, migrate.StateCensused).Apply != nil {
			t.Fatal("premature claim")
		}
	})
	t.Run("W196/LateArrival", func(t *testing.T) {
		r, f, _ := setup(t, true)
		census(t, r)
		f.afterWatch = func() { f.members = append(f.members, old, oldRunner) }
		notes := strings.Join(apply(t, r, false, migrate.OutcomeApplied).Notes, " ")
		if !strings.Contains(notes, `"old"`) || !strings.Contains(notes, `"old-runner"`) {
			t.Fatal("late arrivals missing from report")
		}
	})
	interrupt := func(t *testing.T, stopAt migrate.State) (*migrate.Runner, *enforcementFleet, *enforcementLedger, migrate.Entry) {
		t.Helper()
		r, f, l := setup(t, true)
		census(t, r)
		steps := reg.Steps()
		prior, err := migrate.NewRegistry(steps[:slices.Index(epoch.StepIDs(), epoch.EnforcementStepID)]...)
		if err != nil {
			t.Fatal(err)
		}
		caps := migrate.NewCapabilities(epoch.RecordsCapability)
		if err := migrate.EnforceFloor(ctx, l, prior, caps, false, nil); err != nil {
			t.Fatal(err)
		}
		l.stopAt = stopAt
		if _, err := r.Apply(ctx, ids, migrate.ApplyOptions{}); !errors.Is(err, migrate.ErrLedgerUnacknowledged) {
			t.Fatalf("interruption: %v", err)
		}
		l.stopAt = ""
		e := entry(t, l, migrate.StateApplying)
		if e.Activation == nil || e.Activation.At.IsZero() != (stopAt == migrate.StateApplying) || e.Apply.ClaimAcknowledgedAt.IsZero() != e.Activation.At.IsZero() {
			t.Fatal("wrong interrupted activation")
		}
		for _, binary := range []*migrate.Registry{prior, reg} {
			if err := migrate.EnforceFloor(ctx, l, binary, caps, false, nil); !errors.Is(err, migrate.ErrFloor) {
				t.Fatal("stale binary passed floor")
			}
			var warning string
			if err := migrate.EnforceFloor(ctx, l, binary, caps, true, func(format string, args ...any) { warning = fmt.Sprintf(format, args...) }); err != nil || !strings.Contains(warning, epoch.EnforcementStepID) {
				t.Fatal("hatch failed to report the claim")
			}
		}
		return r, f, l, e
	}
	t.Run("W103/InterruptedClaim", func(t *testing.T) {
		r, f, l, e := interrupt(t, migrate.StateApplied)
		f.members = []queue.FleetMember{old}
		if _, err := r.Apply(ctx, ids, migrate.ApplyOptions{Resume: true}); !errors.Is(err, migrate.ErrPreApplyRefused) {
			t.Fatalf("resume: %v", err)
		}
		if entry(t, l, migrate.StateApplying).Revision != e.Revision {
			t.Fatal("failed resume moved claim")
		}
		f.members = []queue.FleetMember{server}
		l.hideRecords = true
		if _, err := r.Apply(ctx, ids, migrate.ApplyOptions{Resume: true}); err == nil || entry(t, l, migrate.StateApplying).Revision != e.Revision {
			t.Fatal("resume ignored records prerequisite")
		}
		l.hideRecords = false
		apply(t, r, true, migrate.OutcomeApplied)
	})
	t.Run("W401/AcknowledgedResume", func(t *testing.T) {
		for _, stopAt := range []migrate.State{migrate.StateApplying, migrate.StateApplied} {
			t.Run(string(stopAt), func(t *testing.T) {
				r, f, l, before := interrupt(t, stopAt)
				wantWatch := 1
				if stopAt == migrate.StateApplying {
					wantWatch++
				}
				apply(t, r, true, migrate.OutcomeApplied)
				if f.watches != wantWatch {
					t.Fatalf("watches %d want %d", f.watches, wantWatch)
				}
				e := entry(t, l, migrate.StateApplied)
				if e.Activation.At.IsZero() || !before.FirstApplyAt().Equal(e.FirstApplyAt()) || (!before.Activation.At.IsZero() && !before.Activation.At.Equal(e.Activation.At)) {
					t.Fatal("resume lost claim or activation")
				}
				census(t, r)
				apply(t, r, false, migrate.OutcomeNoop)
				if _, err := r.Verify(ctx, ids); err != nil {
					t.Fatal(err)
				}
				after := entry(t, l, migrate.StateApplied)
				if !e.FirstApplyAt().Equal(after.FirstApplyAt()) || !e.Activation.At.Equal(after.Activation.At) {
					t.Fatal("replay changed dates")
				}
			})
		}
	})
}
