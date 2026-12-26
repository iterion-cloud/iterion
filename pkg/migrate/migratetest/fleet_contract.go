package migratetest

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/queue"
)

// EmptyFleetStep is the fixture of a step held to an empty fleet registry
// (Requirements.FleetEmpty): a fixed census, an apply that changes nothing,
// and hooks that run inside its census and its PreApply.
type EmptyFleetStep struct {
	StepID string
	// Fail makes Apply return an error: the entry stays applying.
	Fail bool
	// Censused, when set, runs inside every census, before it returns.
	Censused func()
	// BeforeClaim, when set, runs as the step's PreApply: after the live
	// census and the fleet guard, before the claim swap.
	BeforeClaim func()
}

func (s *EmptyFleetStep) ID() string      { return s.StepID }
func (s *EmptyFleetStep) Summary() string { return "a step held to an empty fleet registry" }
func (s *EmptyFleetStep) Requirements() migrate.Requirements {
	return migrate.Requirements{FleetEmpty: true}
}

// Census implements migrate.Step.
func (s *EmptyFleetStep) Census(context.Context, migrate.Source) (migrate.Census, error) {
	if s.Censused != nil {
		s.Censused()
	}
	return migrate.Census{Fingerprint: "sha256:empty-fleet", Count: 1}, nil
}

// PreApply implements migrate.PreApplier.
func (s *EmptyFleetStep) PreApply(context.Context, migrate.Target) (string, error) {
	if s.BeforeClaim != nil {
		s.BeforeClaim()
	}
	return "", nil
}

// Apply implements migrate.Step: it writes nothing.
func (s *EmptyFleetStep) Apply(context.Context, migrate.Target, int64) (int64, error) {
	if s.Fail {
		return 0, errors.New("fixture: the apply fails")
	}
	return 0, nil
}

// Verify implements migrate.Step.
func (s *EmptyFleetStep) Verify(context.Context, migrate.Source) (int64, error) { return 0, nil }

// FleetScript is a migrate.FleetWatcher whose registry reads Members (or
// Err) and whose watch shows its check Members, then each of During in
// turn, then leaves After in place when it is set. A watch over any window
// but 2*migrate.ClockSkew is refused. It counts its reads and watches.
type FleetScript struct {
	mu      sync.Mutex
	Members []queue.FleetMember
	Err     error
	During  [][]queue.FleetMember
	After   []queue.FleetMember
	reads   int
	watches int
}

// FleetMembers implements migrate.FleetReader.
func (f *FleetScript) FleetMembers(context.Context) ([]queue.FleetMember, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	return f.Members, f.Err
}

// WatchFleet implements migrate.FleetWatcher.
func (f *FleetScript) WatchFleet(_ context.Context, d time.Duration, check func([]queue.FleetMember) error) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.watches++
	if d != 2*migrate.ClockSkew {
		return fmt.Errorf("fixture: watch over %s, want 2*ClockSkew", d)
	}
	if f.Err != nil {
		return f.Err
	}
	for _, members := range append([][]queue.FleetMember{f.Members}, f.During...) {
		if err := check(members); err != nil {
			return err
		}
	}
	if f.After != nil {
		f.Members = f.After
	}
	return nil
}

// Counts returns how many times the registry was read and watched.
func (f *FleetScript) Counts() (reads, watches int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reads, f.watches
}

const emptyFleetID = "fixture-empty-fleet"

// FleetEmptyContract runs the empty-registry rule (Requirements.FleetEmpty)
// against one backend. On Mongo the census reads the registry once and
// requires it empty; a claim, and the resume of a claim never acknowledged,
// watch it over 2*ClockSkew; the resume of an acknowledged claim reads it
// once; every member seen is a refusal that names it; no registry bound is
// refused. On a filesystem store the rule does not apply, the report says
// so, and the census and the claim hold the ledger's cross-process lock.
func FleetEmptyContract(t *testing.T, b Backend) {
	if b.New(t).Handles.Backend() == migrate.BackendFS {
		fsFleetEmptyContract(t, b)
		return
	}
	ctx := context.Background()
	none := migrate.NewCapabilities()
	server := queue.FleetMember{Role: queue.FleetRoleServer, Instance: "server-live"}
	draining := queue.FleetMember{Role: queue.FleetRoleRunner, Instance: "runner-draining", Draining: true}
	setup := func(t *testing.T, f *FleetScript, step *EmptyFleetStep) (Env, *migrate.Runner) {
		t.Helper()
		env := b.New(t)
		env.Handles.WithFleet(f)
		return env, mustRunner(t, env, none, step)
	}
	names := func(t *testing.T, err error, members ...queue.FleetMember) {
		t.Helper()
		if err == nil {
			t.Fatal("a fleet with live members passed the empty-registry rule")
		}
		for _, m := range members {
			if !strings.Contains(err.Error(), strconv.Quote(m.Instance)) {
				t.Fatalf("refusal %q does not name %s", err, m.Instance)
			}
		}
	}

	t.Run("AnEmptyRegistryPassesTheCensusAndTheClaim", func(t *testing.T) {
		f := &FleetScript{Members: []queue.FleetMember{}}
		env, r := setup(t, f, &EmptyFleetStep{StepID: emptyFleetID})
		if _, err := r.Census(ctx, nil); err != nil {
			t.Fatalf("census over an empty registry: %v", err)
		}
		if reads, watches := f.Counts(); reads != 1 || watches != 0 {
			t.Fatalf("the census read the registry %d times and watched it %d times, want one read", reads, watches)
		}
		reps, err := r.Apply(ctx, nil, migrate.ApplyOptions{})
		if err != nil || reps[0].Outcome != migrate.OutcomeApplied {
			t.Fatalf("claim over an empty registry: %+v %v, want applied", reps, err)
		}
		if _, watches := f.Counts(); watches != 1 {
			t.Fatalf("the claim watched the registry %d times, want once", watches)
		}
		if e := mustEntry(t, env.Ledger, emptyFleetID); e.State != migrate.StateApplied {
			t.Fatalf("entry after the claim = %s, want applied", canon(t, e))
		}
	})

	t.Run("EveryMemberAtTheCensusIsARefusalThatNamesIt", func(t *testing.T) {
		for name, members := range map[string][]queue.FleetMember{
			"a draining runner":           {draining},
			"a server and a draining one": {server, draining},
			"a member of no known role":   {{Role: "probe", Instance: "odd-one"}},
		} {
			t.Run(name, func(t *testing.T) {
				f := &FleetScript{Members: members}
				env, r := setup(t, f, &EmptyFleetStep{StepID: emptyFleetID})
				_, err := r.Census(ctx, nil)
				names(t, err, members...)
				if _, ok := entry(t, env.Ledger, emptyFleetID); ok {
					t.Fatal("a refused census was recorded")
				}
			})
		}
	})

	t.Run("AMemberThatRegistersAndLeavesDuringTheWatchRefusesTheClaim", func(t *testing.T) {
		blip := queue.FleetMember{Role: queue.FleetRoleRunner, Instance: "runner-blip"}
		f := &FleetScript{Members: []queue.FleetMember{}}
		env, r := setup(t, f, &EmptyFleetStep{StepID: emptyFleetID})
		if _, err := r.Census(ctx, nil); err != nil {
			t.Fatal(err)
		}
		before := mustEntry(t, env.Ledger, emptyFleetID)
		f.During, f.After = [][]queue.FleetMember{{blip}}, []queue.FleetMember{}
		_, err := r.Apply(ctx, nil, migrate.ApplyOptions{})
		if !errors.Is(err, migrate.ErrPreApplyRefused) {
			t.Fatalf("claim over a registration seen during the watch: err = %v, want ErrPreApplyRefused", err)
		}
		names(t, err, blip)
		if after := mustEntry(t, env.Ledger, emptyFleetID); canon(t, after) != canon(t, before) {
			t.Fatalf("a refused claim moved the ledger:\n got %s\nwant %s", canon(t, after), canon(t, before))
		}
	})

	t.Run("NoRegistryBoundOrAnUnreadableOneIsRefused", func(t *testing.T) {
		f := &FleetScript{Members: []queue.FleetMember{}}
		env, r := setup(t, f, &EmptyFleetStep{StepID: emptyFleetID})
		env.Handles.WithFleet(nil)
		if _, err := r.Census(ctx, nil); err == nil || !strings.Contains(err.Error(), "no fleet registry reader") {
			t.Fatalf("census with no registry bound: %v, want it refused", err)
		}
		cause := errors.New("registry unreachable")
		env.Handles.WithFleet(&FleetScript{Err: cause})
		if _, err := r.Census(ctx, nil); !errors.Is(err, cause) {
			t.Fatalf("census over an unreadable registry: %v, want a refusal wrapping %q", err, cause)
		}
		env.Handles.WithFleet(f)
		if _, err := r.Census(ctx, nil); err != nil {
			t.Fatal(err)
		}
		before := mustEntry(t, env.Ledger, emptyFleetID)
		env.Handles.WithFleet(nil)
		if _, err := r.Apply(ctx, nil, migrate.ApplyOptions{}); !errors.Is(err, migrate.ErrPreApplyRefused) {
			t.Fatalf("claim with no registry bound: %v, want ErrPreApplyRefused", err)
		}
		if after := mustEntry(t, env.Ledger, emptyFleetID); canon(t, after) != canon(t, before) {
			t.Fatal("a refused claim moved the ledger")
		}
	})

	t.Run("TheResumeOfAnAcknowledgedClaimReadsTheRegistryOnce", func(t *testing.T) {
		f := &FleetScript{Members: []queue.FleetMember{}}
		step := &EmptyFleetStep{StepID: emptyFleetID, Fail: true}
		env, r := setup(t, f, step)
		if _, err := r.Census(ctx, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Apply(ctx, nil, migrate.ApplyOptions{}); err == nil {
			t.Fatal("the failing apply succeeded")
		}
		claimed := mustEntry(t, env.Ledger, emptyFleetID)
		if claimed.Apply == nil || claimed.Apply.ClaimAcknowledgedAt.IsZero() {
			t.Fatalf("entry after the failed apply = %s, want an acknowledged claim", canon(t, claimed))
		}
		f.Members = []queue.FleetMember{server}
		reads, watches := f.Counts()
		_, err := r.Apply(ctx, nil, migrate.ApplyOptions{Resume: true})
		if !errors.Is(err, migrate.ErrPreApplyRefused) {
			t.Fatalf("resume over a live server: %v, want ErrPreApplyRefused", err)
		}
		names(t, err, server)
		if r2, w2 := f.Counts(); w2 != watches || r2 != reads+1 {
			t.Fatalf("the acknowledged resume read the registry %d times and watched it %d times, want one read", r2-reads, w2-watches)
		}
		f.Members = []queue.FleetMember{}
		step.Fail = false
		if reps, err := r.Apply(ctx, nil, migrate.ApplyOptions{Resume: true}); err != nil || reps[0].Outcome != migrate.OutcomeApplied {
			t.Fatalf("resume over an empty registry: %+v %v, want applied", reps, err)
		}
	})

	t.Run("TheResumeOfAClaimNeverAcknowledgedWatchesTheRegistry", func(t *testing.T) {
		f := &FleetScript{Members: []queue.FleetMember{}}
		env := b.New(t)
		env.Handles.WithFleet(f)
		cut := &unacknowledgedAt{Ledger: env.Ledger}
		step := &EmptyFleetStep{StepID: emptyFleetID}
		r := mustRunner(t, Env{Ledger: cut, Handles: env.Handles, Records: env.Records}, none, step)
		if _, err := r.Census(ctx, nil); err != nil {
			t.Fatal(err)
		}
		cut.failAt.Store(cut.n.Load() + 2)
		if _, err := r.Apply(ctx, nil, migrate.ApplyOptions{}); !errors.Is(err, migrate.ErrLedgerUnacknowledged) {
			t.Fatalf("claim whose acknowledgement is refused: %v, want ErrLedgerUnacknowledged", err)
		}
		e := mustEntry(t, env.Ledger, emptyFleetID)
		if e.State != migrate.StateApplying || e.Apply == nil || !e.Apply.ClaimAcknowledgedAt.IsZero() {
			t.Fatalf("entry after the unacknowledged claim = %s, want applying, never acknowledged", canon(t, e))
		}
		blip := queue.FleetMember{Role: queue.FleetRoleServer, Instance: "server-blip"}
		f.During, f.After = [][]queue.FleetMember{{blip}}, []queue.FleetMember{}
		_, watches := f.Counts()
		_, err := r.Apply(ctx, nil, migrate.ApplyOptions{Resume: true})
		if !errors.Is(err, migrate.ErrPreApplyRefused) {
			t.Fatalf("resume of an unacknowledged claim over a registration seen during the watch: %v, want ErrPreApplyRefused", err)
		}
		names(t, err, blip)
		if _, w := f.Counts(); w != watches+1 {
			t.Fatalf("the unacknowledged resume watched the registry %d times, want once", w-watches)
		}
	})
}

// unacknowledgedAt refuses its swap number failAt (1-based) as a ledger
// whose majority stops answering does.
type unacknowledgedAt struct {
	migrate.Ledger
	n, failAt atomic.Int64
}

func (l *unacknowledgedAt) Swap(ctx context.Context, prev, next migrate.Entry) (migrate.Entry, error) {
	if l.n.Add(1) == l.failAt.Load() {
		return migrate.Entry{}, migrate.ErrLedgerUnacknowledged
	}
	return l.Ledger.Swap(ctx, prev, next)
}

// fsFleetEmptyContract is FleetEmptyContract on a filesystem store.
func fsFleetEmptyContract(t *testing.T, b Backend) {
	ctx := context.Background()
	none := migrate.NewCapabilities()
	fsNote := func(t *testing.T, op string, rep migrate.Report) {
		t.Helper()
		if notes := strings.Join(rep.Notes, "\n"); !strings.Contains(notes, "not applicable to a filesystem store") {
			t.Fatalf("%s report notes %q, want the fleet rule reported not applicable", op, notes)
		}
	}

	t.Run("TheRuleDoesNotApplyAndTheReportSaysWhy", func(t *testing.T) {
		env := b.New(t)
		r := mustRunner(t, env, none, &EmptyFleetStep{StepID: emptyFleetID})
		reps, err := r.Census(ctx, nil)
		if err != nil {
			t.Fatalf("census on a filesystem store with no registry: %v", err)
		}
		fsNote(t, "census", reps[0])
		reps, err = r.Apply(ctx, nil, migrate.ApplyOptions{})
		if err != nil || reps[0].Outcome != migrate.OutcomeApplied {
			t.Fatalf("claim on a filesystem store with no registry: %+v %v, want applied", reps, err)
		}
		fsNote(t, "apply", reps[0])
		// A registry bound anyway is never read: no process registers there.
		f := &FleetScript{Members: []queue.FleetMember{{Role: queue.FleetRoleServer, Instance: "server-elsewhere"}}}
		env.Handles.WithFleet(f)
		if _, err := r.Census(ctx, nil); err != nil {
			t.Fatalf("census on a filesystem store with a registry bound: %v", err)
		}
		if reads, watches := f.Counts(); reads != 0 || watches != 0 {
			t.Fatalf("the filesystem census read a registry %d times and watched it %d times, want never", reads, watches)
		}
	})

	// Another process's ledger (here, another FSLedger value on the same
	// root) cannot swap while the census counts, nor between the live census
	// and the claim swap: a swap it attempts there waits on the lock and
	// gives up; once the claim is recorded, it goes through.
	t.Run("TheCensusAndTheClaimHoldTheLedgerLock", func(t *testing.T) {
		env := b.New(t)
		var mu sync.Mutex
		var held []string
		race := func(when string) {
			other := migrate.NewFSLedger(env.Locator)
			rctx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
			defer cancel()
			_, err := other.Swap(rctx, migrate.Entry{}, migrate.Entry{StepID: "racer-" + when, State: migrate.StateCensused})
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				held = append(held, when+": another ledger swapped")
				return
			}
			if !errors.Is(err, context.DeadlineExceeded) {
				held = append(held, fmt.Sprintf("%s: another ledger failed otherwise: %v", when, err))
			}
		}
		step := &EmptyFleetStep{StepID: emptyFleetID}
		censuses := 0
		step.Censused = func() {
			censuses++
			race(fmt.Sprintf("census-%d", censuses))
		}
		step.BeforeClaim = func() { race("before-claim") }
		r := mustRunner(t, env, none, step)
		if _, err := r.Census(ctx, nil); err != nil {
			t.Fatal(err)
		}
		reps, err := r.Apply(ctx, nil, migrate.ApplyOptions{})
		if err != nil || reps[0].Outcome != migrate.OutcomeApplied {
			t.Fatalf("claim under the lock: %+v %v, want applied: a swap inside the section must not take the lock again", reps, err)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(held) != 0 || censuses != 2 {
			t.Fatalf("after %d censuses, the section did not hold the lock: %v", censuses, held)
		}
		es, err := env.Ledger.Entries(ctx)
		if err != nil || len(es) != 1 || es[0].State != migrate.StateApplied {
			t.Fatalf("ledger after the claim = %v (%v), want the step applied and no racer's entry", es, err)
		}
		if _, err := migrate.NewFSLedger(env.Locator).Swap(ctx, migrate.Entry{}, migrate.Entry{StepID: "racer-after", State: migrate.StateCensused}); err != nil {
			t.Fatalf("a swap after the section: %v, want the lock released", err)
		}
	})
}
