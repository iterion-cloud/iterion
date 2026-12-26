package migratetest

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/migrate"
)

// LedgerOnlyStep is the fixture of an abortable step (migrate.Abortable):
// its census fingerprints the v1 fixture records and counts Pending, and
// its apply changes no record — the ledger is all it writes.
type LedgerOnlyStep struct {
	StepID  string
	Records Records
	// Pending is the count every census returns.
	Pending int64
	// Fail makes Apply return an error: the entry stays applying.
	Fail bool
	// Paused, when set, is called by Apply, which then blocks until its
	// context ends.
	Paused func()
	// Midway, when set, runs inside Apply before it returns: what an
	// operation started meanwhile does to a running apply.
	Midway func()
	// NotOn makes the step not apply to that backend (migrate.Scoped).
	NotOn migrate.Backend
}

var _ migrate.Abortable = (*LedgerOnlyStep)(nil)

func (s *LedgerOnlyStep) ID() string                         { return s.StepID }
func (s *LedgerOnlyStep) Summary() string                    { return "a step whose apply writes only the ledger" }
func (s *LedgerOnlyStep) Requirements() migrate.Requirements { return migrate.Requirements{} }

// ApplyWritesOnlyTheLedger implements migrate.Abortable.
func (s *LedgerOnlyStep) ApplyWritesOnlyTheLedger() {}

// AppliesTo implements migrate.Scoped: every backend but NotOn.
func (s *LedgerOnlyStep) AppliesTo(b migrate.Backend) (bool, string) {
	if s.NotOn != "" && b == s.NotOn {
		return false, NotOnReason
	}
	return true, ""
}

// Census implements migrate.Step on the read-only source.
func (s *LedgerOnlyStep) Census(ctx context.Context, src migrate.Source) (migrate.Census, error) {
	ids, err := s.Records.V1(ctx, src)
	if err != nil {
		return migrate.Census{}, err
	}
	fp := migrate.NewFingerprint(s.StepID)
	for _, id := range ids {
		fp.Add(id)
	}
	return migrate.Census{Fingerprint: fp.Sum(), Count: s.Pending}, nil
}

// Apply implements migrate.Step: it writes nothing.
func (s *LedgerOnlyStep) Apply(ctx context.Context, _ migrate.Target, _ int64) (int64, error) {
	if s.Midway != nil {
		s.Midway()
	}
	if s.Paused != nil {
		s.Paused()
		<-ctx.Done()
		return 0, ctx.Err()
	}
	if s.Fail {
		return 0, errors.New("fixture: the ledger-only apply fails")
	}
	return 0, nil
}

// Verify implements migrate.Step: nothing is ever left to change.
func (s *LedgerOnlyStep) Verify(context.Context, migrate.Source) (int64, error) { return 0, nil }

const ledgerOnlyID = "fixture-ledger-only"

// AbortContract runs Runner.Abort against one backend: a step that declares
// its apply writes only the ledger returns from censused or applying to
// absent, its abort recorded beside the ledger; every other request is
// refused and writes nothing.
func AbortContract(t *testing.T, b Backend) {
	ctx := context.Background()
	none := migrate.NewCapabilities()
	older := func(t *testing.T) *migrate.Registry {
		t.Helper()
		reg, err := migrate.NewRegistry()
		if err != nil {
			t.Fatal(err)
		}
		return reg
	}
	remover := func(t *testing.T, env Env) migrate.Remover {
		t.Helper()
		r, ok := env.Ledger.(migrate.Remover)
		if !ok {
			t.Fatalf("%T removes no entry (migrate.Remover)", env.Ledger)
		}
		return r
	}
	// refused checks a refusal that wrote nothing: the entry as before and no
	// abort record.
	refused := func(t *testing.T, env Env, rep migrate.Report, err error, id string, before migrate.Entry, present bool) {
		t.Helper()
		if !errors.Is(err, migrate.ErrAbortRefused) {
			t.Fatalf("abort: err = %v, want ErrAbortRefused", err)
		}
		if rep.Outcome != migrate.OutcomeFailed || rep.Error == "" {
			t.Fatalf("abort report = %+v, want failed with its error", rep)
		}
		after, ok := entry(t, env.Ledger, id)
		if ok != present || (present && canon(t, after) != canon(t, before)) {
			t.Fatalf("a refused abort changed the ledger: present %v %s, want present %v %s", ok, canon(t, after), present, canon(t, before))
		}
		if recs := abortRecords(t, remover(t, env)); len(recs) != 0 {
			t.Fatalf("a refused abort recorded %s", canonRecords(t, recs))
		}
	}
	// aborted checks the step absent and its one abort record holding the
	// entry as it stood, with the history it had.
	aborted := func(t *testing.T, env Env, rep migrate.Report, err error, before migrate.Entry) {
		t.Helper()
		if err != nil {
			t.Fatalf("abort: %v", err)
		}
		if rep.Outcome != migrate.OutcomeAborted || rep.State != "" || rep.StepID != before.StepID {
			t.Fatalf("abort report = %+v, want %s aborted with no state", rep, before.StepID)
		}
		if _, ok := entry(t, env.Ledger, before.StepID); ok {
			t.Fatal("the aborted step still has a ledger entry")
		}
		recs := abortRecords(t, remover(t, env))
		if len(recs) != 1 || recs[0].StepID != before.StepID || recs[0].Actor != "migratetest" || recs[0].At.IsZero() || recs[0].ID == "" ||
			canon(t, recs[0].Removed) != canon(t, before) || !strings.Contains(strings.Join(rep.Notes, "\n"), recs[0].ID) {
			t.Fatalf("abort records = %s, want one by migratetest holding the entry removed %s, its id in the report %v", canonRecords(t, recs), canon(t, before), rep.Notes)
		}
		if vs, err := migrate.CheckFloor(ctx, env.Ledger, older(t), none); err != nil || len(vs) != 0 {
			t.Fatalf("the floor of a binary that does not know the step, after the abort: %v, %v; want it to pass", vs, err)
		}
	}

	t.Run("AnAbortReturnsACensusedStepToAbsent", func(t *testing.T) {
		env := b.New(t)
		Seed(t, env, "a", "b")
		step := &LedgerOnlyStep{StepID: ledgerOnlyID, Records: env.Records}
		if _, err := mustRunner(t, env, none, step).Census(ctx, nil); err != nil {
			t.Fatal(err)
		}
		before := mustEntry(t, env.Ledger, ledgerOnlyID)
		rep, err := mustRunner(t, env, none, step).Abort(ctx, ledgerOnlyID)
		aborted(t, env, rep, err, before)
		if fmt.Sprint(kinds(before)) != "[census]" {
			t.Fatalf("history before the abort = %v, want [census]", kinds(before))
		}
		allAt := Versions(t, env)
		if allAt["a"] != 1 || allAt["b"] != 1 {
			t.Fatalf("the abort changed the records: %v", allAt)
		}
		if reps, err := mustRunner(t, env, none, step).Census(ctx, nil); err != nil || reps[0].State != migrate.StateCensused {
			t.Fatalf("census after the abort: %+v %v, want the step censused anew", reps, err)
		}
		if e := mustEntry(t, env.Ledger, ledgerOnlyID); e.Revision != before.Revision+1 || fmt.Sprint(kinds(e)) != "[census]" {
			t.Fatalf("entry after the new census = %s, want revision %d, one past the entry removed, with history [census]", canon(t, e), before.Revision+1)
		}
	})

	t.Run("AnAbortReturnsAnApplyingStepToAbsentAndTheOlderFloorPasses", func(t *testing.T) {
		env := b.New(t)
		Seed(t, env, "a")
		step := &LedgerOnlyStep{StepID: ledgerOnlyID, Records: env.Records, Fail: true}
		r := mustRunner(t, env, none, step)
		if _, err := r.Census(ctx, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Apply(ctx, nil, migrate.ApplyOptions{}); err == nil {
			t.Fatal("the failing apply succeeded")
		}
		before := mustEntry(t, env.Ledger, ledgerOnlyID)
		if before.State != migrate.StateApplying || fmt.Sprint(kinds(before)) != "[census apply-start apply-failed]" {
			t.Fatalf("entry before the abort = %s, want applying", canon(t, before))
		}
		if vs, err := migrate.CheckFloor(ctx, env.Ledger, older(t), none); err != nil || len(vs) != 1 {
			t.Fatalf("the older floor on the applying step: %v, %v; want it refused before the abort", vs, err)
		}
		rep, err := r.Abort(ctx, ledgerOnlyID)
		aborted(t, env, rep, err, before)
	})

	// An MFA-like step, whose apply writes records, is never aborted: its
	// rollback is the dump.
	t.Run("AnAbortRefusesAStepThatIsNotAbortable", func(t *testing.T) {
		env := b.New(t)
		Seed(t, env, "a")
		step := &RecordsStep{StepID: stepID, Records: env.Records}
		if _, err := mustRunner(t, env, none, step).Census(ctx, nil); err != nil {
			t.Fatal(err)
		}
		before := mustEntry(t, env.Ledger, stepID)
		rep, err := mustRunner(t, env, none, step).Abort(ctx, stepID)
		refused(t, env, rep, err, stepID, before, true)
		if !strings.Contains(err.Error(), "migrate.Abortable") {
			t.Fatalf("refusal %q does not name what the step lacks", err)
		}
	})

	t.Run("AnAbortRefusesAnAppliedStep", func(t *testing.T) {
		env := b.New(t)
		Seed(t, env, "a")
		step := &LedgerOnlyStep{StepID: ledgerOnlyID, Records: env.Records}
		r := mustRunner(t, env, none, step)
		if _, err := r.Census(ctx, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Apply(ctx, nil, migrate.ApplyOptions{}); err != nil {
			t.Fatal(err)
		}
		before := mustEntry(t, env.Ledger, ledgerOnlyID)
		rep, err := r.Abort(ctx, ledgerOnlyID)
		refused(t, env, rep, err, ledgerOnlyID, before, true)
		if rep.State != migrate.StateApplied {
			t.Fatalf("refusal report state = %q, want applied", rep.State)
		}
		// A census that finds records to change again keeps the finished
		// apply: the store was migrated, and the abort stays refused.
		step.Pending = 1
		if _, err := r.Census(ctx, nil); err != nil {
			t.Fatal(err)
		}
		before = mustEntry(t, env.Ledger, ledgerOnlyID)
		if before.Recorded() != "censused after an apply" {
			t.Fatalf("entry after the new census = %s, want censused after an apply", canon(t, before))
		}
		rep, err = r.Abort(ctx, ledgerOnlyID)
		refused(t, env, rep, err, ledgerOnlyID, before, true)
	})

	t.Run("AnAbortRefusesAStepTheLedgerHoldsNoEntryFor", func(t *testing.T) {
		env := b.New(t)
		step := &LedgerOnlyStep{StepID: ledgerOnlyID, Records: env.Records}
		rep, err := mustRunner(t, env, none, step).Abort(ctx, ledgerOnlyID)
		refused(t, env, rep, err, ledgerOnlyID, migrate.Entry{}, false)
	})

	t.Run("AnAbortRefusesAStepThatDoesNotApplyToTheStore", func(t *testing.T) {
		env := b.New(t)
		step := &LedgerOnlyStep{StepID: ledgerOnlyID, Records: env.Records, NotOn: env.Handles.Backend()}
		rep, err := mustRunner(t, env, none, step).Abort(ctx, ledgerOnlyID)
		refused(t, env, rep, err, ledgerOnlyID, migrate.Entry{}, false)
	})

	t.Run("AnAbortRefusesAStepThisBinaryDoesNotKnow", func(t *testing.T) {
		env := b.New(t)
		if _, err := mustRunner(t, env, none).Abort(ctx, "unknown-step"); err == nil || !strings.Contains(err.Error(), "not registered") {
			t.Fatalf("abort of an unregistered step: %v, want it refused as not registered", err)
		}
	})

	// The apply of an abortable step still running when its entry is
	// removed fails its next swap and never brings the entry back.
	t.Run("AnApplyWhoseEntryIsAbortedMidwayFailsItsNextSwap", func(t *testing.T) {
		env := b.New(t)
		Seed(t, env, "a")
		step := &LedgerOnlyStep{StepID: ledgerOnlyID, Records: env.Records}
		if _, err := mustRunner(t, env, none, step).Census(ctx, nil); err != nil {
			t.Fatal(err)
		}
		var abortErr error
		var claimed migrate.Entry
		step.Midway = func() {
			step.Midway = nil
			claimed = mustEntry(t, env.Ledger, ledgerOnlyID)
			_, abortErr = mustRunner(t, env, none, step).Abort(ctx, ledgerOnlyID)
		}
		_, err := mustRunner(t, env, none, step).Apply(ctx, nil, migrate.ApplyOptions{})
		if abortErr != nil {
			t.Fatalf("abort during the apply: %v", abortErr)
		}
		if !errors.Is(err, migrate.ErrLedgerConflict) {
			t.Fatalf("apply whose entry was aborted: err = %v, want its last swap refused (ErrLedgerConflict)", err)
		}
		if _, ok := entry(t, env.Ledger, ledgerOnlyID); ok {
			t.Fatal("the apply brought the aborted entry back")
		}
		if recs := abortRecords(t, remover(t, env)); len(recs) != 1 || canon(t, recs[0].Removed) != canon(t, claimed) {
			t.Fatalf("abort records = %s, want the claimed entry %s", canonRecords(t, recs), canon(t, claimed))
		}
	})

	// The apply of the removed run, still running when a census and a new
	// claim took the step again, fails its next swap and leaves the new
	// claim as it stood, whose apply then finishes: the new run's entry sits
	// at revisions the removed run never held.
	t.Run("AnApplyWhoseEntryIsAbortedThenClaimedAnewFailsItsNextSwap", func(t *testing.T) {
		env := b.New(t)
		Seed(t, env, "a")
		step := &LedgerOnlyStep{StepID: ledgerOnlyID, Records: env.Records}
		census := func() {
			t.Helper()
			if _, err := mustRunner(t, env, none, step).Census(ctx, nil); err != nil {
				t.Fatal(err)
			}
		}
		census()
		releaseRemoved, removedDone := pausedApply(t, env, none)
		if _, err := mustRunner(t, env, none, step).Abort(ctx, ledgerOnlyID); err != nil {
			t.Fatalf("abort during the apply: %v", err)
		}
		census()
		releaseNew, newDone := pausedApply(t, env, none)
		claim := mustEntry(t, env.Ledger, ledgerOnlyID)
		releaseRemoved()
		if err := <-removedDone; !errors.Is(err, migrate.ErrLedgerConflict) {
			t.Fatalf("the removed run's apply over the new claim: err = %v, want its swap refused (ErrLedgerConflict)", err)
		}
		if got := mustEntry(t, env.Ledger, ledgerOnlyID); canon(t, got) != canon(t, claim) {
			t.Fatalf("the removed run's apply changed the new claim:\n got %s\nwant %s", canon(t, got), canon(t, claim))
		}
		releaseNew()
		if err := <-newDone; err != nil {
			t.Fatalf("the new run's apply: %v", err)
		}
		if e := mustEntry(t, env.Ledger, ledgerOnlyID); e.State != migrate.StateApplied || e.Apply == nil || claim.Apply == nil || e.Apply.Token != claim.Apply.Token {
			t.Fatalf("entry after the new run's apply = %s, want applied under the new claim's token", canon(t, e))
		}
	})

	// A claim that read the censused entry before an abort and a new census
	// fails its swap: it never replaces the new census with the removed
	// run's census record and history.
	t.Run("AClaimThatReadTheEntryBeforeAnAbortAndANewCensusFailsItsSwap", func(t *testing.T) {
		env := b.New(t)
		Seed(t, env, "a")
		step := &LedgerOnlyStep{StepID: ledgerOnlyID, Records: env.Records}
		if _, err := mustRunner(t, env, none, step).Census(ctx, nil); err != nil {
			t.Fatal(err)
		}
		var recensus migrate.Entry
		var meanwhile error
		claimer := preApplyStep{LedgerOnlyStep: step, pre: func() {
			if _, meanwhile = mustRunner(t, env, none, step).Abort(ctx, ledgerOnlyID); meanwhile != nil {
				return
			}
			if _, meanwhile = mustRunner(t, env, none, step).Census(ctx, nil); meanwhile != nil {
				return
			}
			recensus = mustEntry(t, env.Ledger, ledgerOnlyID)
		}}
		_, err := mustRunner(t, env, none, claimer).Apply(ctx, nil, migrate.ApplyOptions{})
		if meanwhile != nil {
			t.Fatalf("the abort and census between the claim's read and its swap: %v", meanwhile)
		}
		if !errors.Is(err, migrate.ErrLedgerConflict) {
			t.Fatalf("a claim that read the removed run's entry, over the new census: err = %v, want ErrLedgerConflict", err)
		}
		if got := mustEntry(t, env.Ledger, ledgerOnlyID); canon(t, got) != canon(t, recensus) {
			t.Fatalf("the stale claim replaced the new census:\n got %s\nwant %s", canon(t, got), canon(t, recensus))
		}
	})
}

// pausedApply starts an apply of the abortable fixture that stops midway,
// its claim acknowledged, and answers once it is there: release lets it
// go on, and done carries its result. The test's cleanup releases it.
func pausedApply(t *testing.T, env Env, caps migrate.Capabilities) (release func(), done <-chan error) {
	t.Helper()
	midway, resume := make(chan struct{}), make(chan struct{})
	step := &LedgerOnlyStep{StepID: ledgerOnlyID, Records: env.Records, Midway: func() {
		close(midway)
		<-resume
	}}
	r := mustRunner(t, env, caps, step)
	out := make(chan error, 1)
	go func() {
		_, err := r.Apply(context.Background(), nil, migrate.ApplyOptions{})
		out <- err
	}()
	var once sync.Once
	release = func() { once.Do(func() { close(resume) }) }
	t.Cleanup(release)
	select {
	case <-midway:
	case err := <-out:
		t.Fatalf("the apply ended before its midway: %v", err)
	}
	return release, out
}

// preApplyStep is the abortable fixture with a PreApply that runs pre: what
// an operation run between a claim's read of the entry and its swap does.
type preApplyStep struct {
	*LedgerOnlyStep
	pre func()
}

var (
	_ migrate.PreApplier = preApplyStep{}
	_ migrate.Abortable  = preApplyStep{}
)

func (s preApplyStep) PreApply(context.Context, migrate.Target) (string, error) {
	s.pre()
	return "", nil
}

// abortKill is the abortable fixture under the kill witness: its apply
// pauses before anything, as the exact-births apply has nothing to write.
func abortKill() StepKill {
	return StepKill{
		Step: func(env Env, paused func()) migrate.Step {
			return &LedgerOnlyStep{StepID: ledgerOnlyID, Records: env.Records, Paused: paused}
		},
	}
}

// KillThenAbort is the abort's kill -9 witness: after a census, a helper
// process (this test binary re-run on helperTest, which calls
// AbortHelperProcess) claims the abortable fixture step and is killed with
// SIGKILL inside its apply. The ledger records the apply started and never
// finished, which the floor of a binary that does not know the step
// refuses; the abort returns the step to absent, recorded, and that floor
// passes again; a new census and apply then take the step from scratch.
func KillThenAbort(t *testing.T, b Backend, helperTest string) {
	ctx := context.Background()
	none := migrate.NewCapabilities()
	env := b.New(t)
	Seed(t, env, "a", "b")
	step := &LedgerOnlyStep{StepID: ledgerOnlyID, Records: env.Records}
	if _, err := mustRunner(t, env, none, step).Census(ctx, nil); err != nil {
		t.Fatalf("census: %v", err)
	}

	killAtPause(t, env, helperTest)

	e := mustEntry(t, env.Ledger, ledgerOnlyID)
	if e.State != migrate.StateApplying || e.Apply == nil || !e.Apply.FinishedAt.IsZero() || fmt.Sprint(kinds(e)) != "[census apply-start]" {
		t.Fatalf("ledger after the kill = %s, want applying, unfinished, history [census apply-start]", canon(t, e))
	}
	older, err := migrate.NewRegistry()
	if err != nil {
		t.Fatal(err)
	}
	if vs, err := migrate.CheckFloor(ctx, env.Ledger, older, none); err != nil || len(vs) != 1 || vs[0].StepID != ledgerOnlyID {
		t.Fatalf("the older floor after the kill: %v, %v; want the applying step refused", vs, err)
	}
	rep, err := mustRunner(t, env, none, step).Abort(ctx, ledgerOnlyID)
	if err != nil || rep.Outcome != migrate.OutcomeAborted {
		t.Fatalf("abort after the kill: %+v %v, want aborted", rep, err)
	}
	if _, ok := entry(t, env.Ledger, ledgerOnlyID); ok {
		t.Fatal("the entry survived the abort")
	}
	r, ok := env.Ledger.(migrate.Remover)
	if !ok {
		t.Fatalf("%T removes no entry (migrate.Remover)", env.Ledger)
	}
	if recs := abortRecords(t, r); len(recs) != 1 || canon(t, recs[0].Removed) != canon(t, e) {
		t.Fatalf("abort records = %s, want the killed apply's entry %s", canonRecords(t, recs), canon(t, e))
	}
	if vs, err := migrate.CheckFloor(ctx, env.Ledger, older, none); err != nil || len(vs) != 0 {
		t.Fatalf("the older floor after the abort: %v, %v; want it to pass", vs, err)
	}
	if vs := Versions(t, env); vs["a"] != 1 || vs["b"] != 1 {
		t.Fatalf("the killed apply or the abort changed the records: %v", vs)
	}
	again := mustRunner(t, env, none, step)
	if _, err := again.Census(ctx, nil); err != nil {
		t.Fatalf("census after the abort: %v", err)
	}
	if reps, err := again.Apply(ctx, nil, migrate.ApplyOptions{}); err != nil || reps[0].Outcome != migrate.OutcomeApplied {
		t.Fatalf("apply after the abort: %+v %v, want applied", reps, err)
	}
	if e := mustEntry(t, env.Ledger, ledgerOnlyID); fmt.Sprint(kinds(e)) != "[census apply-start apply-done]" {
		t.Fatalf("history after the new census and apply = %v, want the step's first claim again", kinds(e))
	}
}

// AbortHelperProcess is the body of the test KillThenAbort re-runs. Outside
// a KillThenAbort child it skips.
func AbortHelperProcess(t *testing.T, b Backend) {
	HelperProcessStep(t, b, abortKill())
}
