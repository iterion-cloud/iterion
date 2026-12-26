package migrate_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/migrate/migratetest"
)

// errReturnRefused is the ledger's refusal of a census-bound step's return
// to censused.
var errReturnRefused = errors.New("the ledger refuses the return to censused")

// refusesReturn is a ledger that refuses every swap from applying back to
// censused, and takes every other one.
type refusesReturn struct{ migrate.Ledger }

func (l refusesReturn) Swap(ctx context.Context, prev, next migrate.Entry) (migrate.Entry, error) {
	if prev.State == migrate.StateApplying && next.State == migrate.StateCensused {
		return migrate.Entry{}, errReturnRefused
	}
	return l.Ledger.Swap(ctx, prev, next)
}

// A census-bound --apply refused as a moved snapshot whose return to
// censused the ledger refuses stays applying: the command answers both the
// moved snapshot and the ledger's refusal, and points at --resume, which
// takes the step over from its claim and finishes it.
func TestAReturnToCensusTheLedgerRefusesLeavesTheStepApplying(t *testing.T) {
	ctx := context.Background()
	env := migratetest.FSBackend{}.New(t)
	migratetest.Seed(t, env, "a", "b")
	runner := func(l migrate.Ledger, s migrate.Step) *migrate.Runner {
		t.Helper()
		reg, err := migrate.NewRegistry(s)
		if err != nil {
			t.Fatal(err)
		}
		return &migrate.Runner{Registry: reg, Ledger: l, Handles: env.Handles, Capabilities: migrate.NewCapabilities(), Actor: "return-test"}
	}
	const id = "bound-records"
	if _, err := runner(env.Ledger, &migratetest.BoundRecordsStep{RecordsStep: migratetest.RecordsStep{StepID: id, Records: env.Records}}).Census(ctx, nil); err != nil {
		t.Fatal(err)
	}
	moving := &migratetest.BoundRecordsStep{RecordsStep: migratetest.RecordsStep{StepID: id, Records: env.Records}, BeforeApply: func(ctx context.Context, dst migrate.Target) {
		if err := env.Records.Move(ctx, dst, "a", 1, 2); err != nil {
			t.Errorf("move a under the apply: %v", err)
		}
	}}
	reps, err := runner(refusesReturn{env.Ledger}, moving).Apply(ctx, nil, migrate.ApplyOptions{})
	if !errors.Is(err, migrate.ErrSnapshotMoved) || !errors.Is(err, errReturnRefused) || !strings.Contains(err.Error(), recensusAdvice) ||
		strings.Contains(err.Error(), "run --census, then --apply") {
		t.Fatalf("apply whose return to censused the ledger refused: err = %v, want the moved snapshot and the refusal, pointing at --resume", err)
	}
	if len(reps) != 1 || reps[0].State != migrate.StateApplying {
		t.Fatalf("reports = %+v, want the step reported applying", reps)
	}
	e, ok, err := env.Ledger.Entry(ctx, id)
	if err != nil || !ok || e.State != migrate.StateApplying || e.Apply == nil {
		t.Fatalf("after the refused return: %+v %v %v, want applying under its claim", e, ok, err)
	}
	reps, err = runner(env.Ledger, &migratetest.BoundRecordsStep{RecordsStep: migratetest.RecordsStep{StepID: id, Records: env.Records}}).Apply(ctx, nil, migrate.ApplyOptions{Resume: true})
	if err != nil || reps[0].Outcome != migrate.OutcomeApplied || reps[0].Count != 1 {
		t.Fatalf("resume: %+v %v, want b applied", reps, err)
	}
	if vs := migratetest.Versions(t, env); fmt.Sprint(vs) != "map[a:2 b:2]" {
		t.Fatalf("records after the resume: %v, want both at v2", vs)
	}
}

// snapshotBound is the census-bound fixture step with a PreApply that
// answers a new snapshot id on each call.
type snapshotBound struct {
	*migratetest.BoundRecordsStep
	calls int
}

func (s *snapshotBound) PreApply(context.Context, migrate.Target) (string, error) {
	s.calls++
	return fmt.Sprintf("snapshot-%d", s.calls), nil
}

// A step's first claim undone by a moved snapshot takes its claim snapshot
// with it, as its apply-start: the entry reads as never claimed, and the
// claim that follows the new census is the step's first, recording the
// snapshot its own PreApply took.
func TestAFirstClaimReturnedToCensusTakesItsClaimSnapshotWithIt(t *testing.T) {
	ctx := context.Background()
	env := migratetest.FSBackend{}.New(t)
	migratetest.Seed(t, env, "a", "b")
	const id = "bound-snapshot"
	step := &snapshotBound{BoundRecordsStep: &migratetest.BoundRecordsStep{RecordsStep: migratetest.RecordsStep{StepID: id, Records: env.Records}}}
	reg, err := migrate.NewRegistry(step)
	if err != nil {
		t.Fatal(err)
	}
	runner := &migrate.Runner{Registry: reg, Ledger: env.Ledger, Handles: env.Handles, Capabilities: migrate.NewCapabilities(), Actor: "return-test"}
	if _, err := runner.Census(ctx, nil); err != nil {
		t.Fatal(err)
	}
	step.BeforeApply = func(ctx context.Context, dst migrate.Target) {
		if err := env.Records.Move(ctx, dst, "a", 1, 2); err != nil {
			t.Errorf("move a under the apply: %v", err)
		}
	}
	if _, err := runner.Apply(ctx, nil, migrate.ApplyOptions{}); !errors.Is(err, migrate.ErrSnapshotMoved) {
		t.Fatalf("apply whose step read a moved record: err = %v, want ErrSnapshotMoved", err)
	}
	e, ok, err := env.Ledger.Entry(ctx, id)
	if err != nil || !ok || e.State != migrate.StateCensused || e.Apply != nil || e.ClaimSnapshot != "" || !e.FirstApplyAt().IsZero() {
		t.Fatalf("after the refused apply: %+v %v %v, want censused with no apply record, no claim snapshot and no claim time", e, ok, err)
	}
	if _, err := runner.Census(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := runner.Apply(ctx, nil, migrate.ApplyOptions{}); err != nil {
		t.Fatal(err)
	}
	e, _, err = env.Ledger.Entry(ctx, id)
	if err != nil || e.State != migrate.StateApplied || e.ClaimSnapshot != "snapshot-2" {
		t.Fatalf("after the new census and apply: %+v %v, want applied under the claim snapshot snapshot-2", e, err)
	}
}

// movesUnderApply is a step whose first apply moves record a and refuses
// the store as moved, with nothing changed: the class of mfa-records,
// which holds its apply to the claim's census without being census-bound.
// stable makes it a StableCohort step.
type movesUnderApply struct {
	migratetest.RecordsStep
	stable bool
	moved  bool
	move   func(ctx context.Context, dst migrate.Target)
}

func (s *movesUnderApply) Requirements() migrate.Requirements {
	return migrate.Requirements{StableCohort: s.stable}
}

func (s *movesUnderApply) Apply(ctx context.Context, dst migrate.Target, expected int64) (int64, error) {
	if !s.moved {
		s.moved = true
		s.move(ctx, dst)
		return 0, fmt.Errorf("fixture: a record moved: %w", migrate.ErrSnapshotMoved)
	}
	return s.RecordsStep.Apply(ctx, dst, expected)
}

// restoreCensusAdvice and recensusAdvice are what an apply a moved
// snapshot leaves applying tells the operator: to a StableCohort step,
// whose resume holds the store to the claim's census, and to any other,
// whose resume censuses it again.
const (
	restoreCensusAdvice = "restore the census population, then run --resume"
	recensusAdvice      = "run --resume, which censuses it again"
)

// An apply a moved snapshot leaves applying names the resume that
// finishes it: --resume, which censuses the step again, or, for a
// StableCohort step, whose resume holds the store to the claim's census
// and refuses the moved cohort, restoring that census population first.
// Each advice is followed here and the step ends applied.
func TestAnApplyLeftApplyingByAMovedSnapshotNamesTheResumeThatFinishesIt(t *testing.T) {
	for _, stable := range []bool{false, true} {
		t.Run(fmt.Sprintf("stable=%v", stable), func(t *testing.T) {
			ctx := context.Background()
			env := migratetest.FSBackend{}.New(t)
			migratetest.Seed(t, env, "a", "b")
			step := &movesUnderApply{RecordsStep: migratetest.RecordsStep{StepID: "moves-under-apply", Records: env.Records}, stable: stable}
			step.move = func(ctx context.Context, dst migrate.Target) {
				if err := env.Records.Move(ctx, dst, "a", 1, 2); err != nil {
					t.Errorf("move a under the apply: %v", err)
				}
			}
			reg, err := migrate.NewRegistry(step)
			if err != nil {
				t.Fatal(err)
			}
			runner := &migrate.Runner{Registry: reg, Ledger: env.Ledger, Handles: env.Handles, Capabilities: migrate.NewCapabilities(), Actor: "return-test"}
			if _, err := runner.Census(ctx, nil); err != nil {
				t.Fatal(err)
			}
			want, other := recensusAdvice, restoreCensusAdvice
			if stable {
				want, other = other, want
			}
			_, err = runner.Apply(ctx, nil, migrate.ApplyOptions{})
			if !errors.Is(err, migrate.ErrSnapshotMoved) || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), other) {
				t.Fatalf("apply refused as moved: err = %v, want ErrSnapshotMoved saying %q", err, want)
			}
			if stable {
				if _, err := runner.Apply(ctx, nil, migrate.ApplyOptions{Resume: true}); !errors.Is(err, migrate.ErrSnapshotMoved) {
					t.Fatalf("resume of the moved stable cohort: err = %v, want it refused as moved", err)
				}
				if err := env.Records.Move(ctx, env.Handles.Target(), "a", 2, 1); err != nil {
					t.Fatalf("restore a: %v", err)
				}
			}
			if reps, err := runner.Apply(ctx, nil, migrate.ApplyOptions{Resume: true}); err != nil || reps[0].Outcome != migrate.OutcomeApplied {
				t.Fatalf("resume as the advice says: %+v %v, want applied", reps, err)
			}
			if vs := migratetest.Versions(t, env); fmt.Sprint(vs) != "map[a:2 b:2]" {
				t.Fatalf("records after the resume: %v, want both at v2", vs)
			}
		})
	}
}

// The same holds for a census-bound StableCohort step whose return to
// censused the ledger refuses: the step stays applying, its error says to
// restore the census population, then run --resume, and that resume
// finishes it.
func TestAStableCohortReturnTheLedgerRefusesNamesTheRestoreBeforeTheResume(t *testing.T) {
	ctx := context.Background()
	env := migratetest.FSBackend{}.New(t)
	migratetest.Seed(t, env, "a", "b")
	const id = "stable-bound"
	step := &stableBound{BoundRecordsStep: &migratetest.BoundRecordsStep{RecordsStep: migratetest.RecordsStep{StepID: id, Records: env.Records}}}
	reg, err := migrate.NewRegistry(step)
	if err != nil {
		t.Fatal(err)
	}
	runner := func(l migrate.Ledger) *migrate.Runner {
		return &migrate.Runner{Registry: reg, Ledger: l, Handles: env.Handles, Capabilities: migrate.NewCapabilities(), Actor: "return-test"}
	}
	if _, err := runner(env.Ledger).Census(ctx, nil); err != nil {
		t.Fatal(err)
	}
	step.BeforeApply = func(ctx context.Context, dst migrate.Target) {
		if err := env.Records.Move(ctx, dst, "a", 1, 2); err != nil {
			t.Errorf("move a under the apply: %v", err)
		}
	}
	_, err = runner(refusesReturn{env.Ledger}).Apply(ctx, nil, migrate.ApplyOptions{})
	if !errors.Is(err, migrate.ErrSnapshotMoved) || !errors.Is(err, errReturnRefused) || !strings.Contains(err.Error(), restoreCensusAdvice) || strings.Contains(err.Error(), recensusAdvice) {
		t.Fatalf("apply whose return to censused the ledger refused: err = %v, want the moved snapshot and the refusal, saying %q", err, restoreCensusAdvice)
	}
	if e, ok, err := env.Ledger.Entry(ctx, id); err != nil || !ok || e.State != migrate.StateApplying {
		t.Fatalf("after the refused return: %+v %v %v, want applying", e, ok, err)
	}
	if _, err := runner(env.Ledger).Apply(ctx, nil, migrate.ApplyOptions{Resume: true}); !errors.Is(err, migrate.ErrSnapshotMoved) {
		t.Fatalf("resume of the moved stable cohort: err = %v, want it refused as moved", err)
	}
	if err := env.Records.Move(ctx, env.Handles.Target(), "a", 2, 1); err != nil {
		t.Fatalf("restore a: %v", err)
	}
	if reps, err := runner(env.Ledger).Apply(ctx, nil, migrate.ApplyOptions{Resume: true}); err != nil || reps[0].Outcome != migrate.OutcomeApplied {
		t.Fatalf("resume after the restore: %+v %v, want applied", reps, err)
	}
	if vs := migratetest.Versions(t, env); fmt.Sprint(vs) != "map[a:2 b:2]" {
		t.Fatalf("records after the resume: %v, want both at v2", vs)
	}
}

// stableBound is the census-bound fixture step declared StableCohort.
type stableBound struct {
	*migratetest.BoundRecordsStep
}

func (*stableBound) Requirements() migrate.Requirements {
	return migrate.Requirements{StableCohort: true}
}

// countsUnderApply is a step whose first apply runs first before it does
// anything else: a first that returns an error ends that apply with it,
// nothing changed; one that returns nil lets the fixture apply go on, so
// a record first moved meets its count guard. stable makes it a
// StableCohort step.
type countsUnderApply struct {
	migratetest.RecordsStep
	stable bool
	ran    bool
	first  func(ctx context.Context, dst migrate.Target) error
}

func (s *countsUnderApply) Requirements() migrate.Requirements {
	return migrate.Requirements{StableCohort: s.stable}
}

func (s *countsUnderApply) Apply(ctx context.Context, dst migrate.Target, expected int64) (int64, error) {
	if !s.ran {
		s.ran = true
		if err := s.first(ctx, dst); err != nil {
			return 0, err
		}
	}
	return s.RecordsStep.Apply(ctx, dst, expected)
}

// An apply whose step refuses a count the census did not authorise, and
// which the ledger leaves applying, names the resume that finishes it, the
// one a moved snapshot names: --resume, which censuses the step again, or,
// for a StableCohort step, whose resume holds the store to the claim's
// census and refuses the moved cohort, restoring that census population
// first. Each advice is followed here and the step ends applied.
func TestAnApplyCountRefusalLeftApplyingNamesTheResumeThatFinishesIt(t *testing.T) {
	for _, stable := range []bool{false, true} {
		t.Run(fmt.Sprintf("stable=%v", stable), func(t *testing.T) {
			ctx := context.Background()
			env := migratetest.FSBackend{}.New(t)
			migratetest.Seed(t, env, "a", "b")
			step := &countsUnderApply{RecordsStep: migratetest.RecordsStep{StepID: "counts-under-apply", Records: env.Records}, stable: stable}
			step.first = func(ctx context.Context, dst migrate.Target) error {
				return env.Records.Move(ctx, dst, "b", 1, 2)
			}
			reg, err := migrate.NewRegistry(step)
			if err != nil {
				t.Fatal(err)
			}
			runner := &migrate.Runner{Registry: reg, Ledger: env.Ledger, Handles: env.Handles, Capabilities: migrate.NewCapabilities(), Actor: "count-advice-test"}
			if _, err := runner.Census(ctx, nil); err != nil {
				t.Fatal(err)
			}
			want, other := recensusAdvice, restoreCensusAdvice
			if stable {
				want, other = other, want
			}
			_, err = runner.Apply(ctx, nil, migrate.ApplyOptions{})
			if !errors.Is(err, migrate.ErrCountMismatch) || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), other) {
				t.Fatalf("apply refused on its count: err = %v, want ErrCountMismatch saying %q", err, want)
			}
			if e, ok, err := env.Ledger.Entry(ctx, step.StepID); err != nil || !ok || e.State != migrate.StateApplying {
				t.Fatalf("after the count refusal: %+v %v %v, want applying", e, ok, err)
			}
			if stable {
				if _, err := runner.Apply(ctx, nil, migrate.ApplyOptions{Resume: true}); !errors.Is(err, migrate.ErrSnapshotMoved) {
					t.Fatalf("resume of the moved stable cohort: err = %v, want it refused as moved", err)
				}
				if err := env.Records.Move(ctx, env.Handles.Target(), "b", 2, 1); err != nil {
					t.Fatalf("restore b: %v", err)
				}
			}
			if reps, err := runner.Apply(ctx, nil, migrate.ApplyOptions{Resume: true}); err != nil || reps[0].Outcome != migrate.OutcomeApplied {
				t.Fatalf("resume as the advice says: %+v %v, want applied", reps, err)
			}
			if vs := migratetest.Versions(t, env); fmt.Sprint(vs) != "map[a:2 b:2]" {
				t.Fatalf("records after the resume: %v, want both at v2", vs)
			}
		})
	}
}

// A StableCohort resume whose census keeps the claim's fingerprint but not
// its count is refused on the count, and names the same way out: restore
// the census population, then run --resume, which then finishes the step.
func TestAStableCohortResumeCountRefusalNamesTheRestoreBeforeTheResume(t *testing.T) {
	ctx := context.Background()
	env := migratetest.FSBackend{}.New(t)
	migratetest.Seed(t, env, "a", "b")
	step := &countsUnderApply{RecordsStep: migratetest.RecordsStep{StepID: "stable-count", Records: env.Records, FixedFingerprint: true}, stable: true}
	step.first = func(context.Context, migrate.Target) error {
		return errors.New("fixture: interrupted before any record")
	}
	reg, err := migrate.NewRegistry(step)
	if err != nil {
		t.Fatal(err)
	}
	runner := &migrate.Runner{Registry: reg, Ledger: env.Ledger, Handles: env.Handles, Capabilities: migrate.NewCapabilities(), Actor: "count-advice-test"}
	if _, err := runner.Census(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := runner.Apply(ctx, nil, migrate.ApplyOptions{}); err == nil {
		t.Fatal("the interrupted apply succeeded")
	}
	if err := env.Records.Move(ctx, env.Handles.Target(), "b", 1, 2); err != nil {
		t.Fatalf("move b: %v", err)
	}
	_, err = runner.Apply(ctx, nil, migrate.ApplyOptions{Resume: true})
	if !errors.Is(err, migrate.ErrCountMismatch) || !strings.Contains(err.Error(), restoreCensusAdvice) || strings.Contains(err.Error(), recensusAdvice) {
		t.Fatalf("resume of a stable cohort whose count moved: err = %v, want ErrCountMismatch saying %q", err, restoreCensusAdvice)
	}
	if err := env.Records.Move(ctx, env.Handles.Target(), "b", 2, 1); err != nil {
		t.Fatalf("restore b: %v", err)
	}
	if reps, err := runner.Apply(ctx, nil, migrate.ApplyOptions{Resume: true}); err != nil || reps[0].Outcome != migrate.OutcomeApplied {
		t.Fatalf("resume after the restore: %+v %v, want applied", reps, err)
	}
	if vs := migratetest.Versions(t, env); fmt.Sprint(vs) != "map[a:2 b:2]" {
		t.Fatalf("records after the resume: %v, want both at v2", vs)
	}
}
