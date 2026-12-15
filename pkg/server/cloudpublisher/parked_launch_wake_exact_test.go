//go:build iterion_exact

package cloudpublisher

import (
	"errors"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

// The tests of this file hold the process-wide exact-births grant: none calls
// t.Parallel (storetest.GrantExactBirths).

// TestAnExactParkedLaunchWakesOnceItsSlotFrees is
// TestALegacyParkedLaunchWakesOnceItsSlotFrees on a filesystem store whose
// birth policy is exact: the parked launch is born Exact × Incarnation, which
// a bare read refuses, and its automatic resume reads it through the door,
// then claims, stamps and publishes it under its binding, as the legacy run
// is resumed. The incarnation stays the one the launch was born as.
func TestAnExactParkedLaunchWakesOnceItsSlotFrees(t *testing.T) {
	f, s := exactCappedFixture(t, 1)
	w := parkedLaunchWake{ctx: f.ctx, runs: s, published: f.published, keyID: f.keyID}
	p := exactPublisher(f, s)
	w.parkBehindAHolder(t, p)
	_, parked := w.observe(t, "parked")
	requireBornExact(t, parked)
	if _, err := s.LoadRun(f.ctx, "parked"); !errors.Is(err, store.ErrRunDataBindingRequired) {
		t.Fatalf("a bare read of the parked launch: %v, want ErrRunDataBindingRequired", err)
	}
	woken := w.requireWoken(t, w.wake(p), "parked")
	if woken.BirthID != parked.BirthID || woken.DataProtocol != parked.DataProtocol {
		t.Fatalf("the woken run is birth %q protocol %d, want the parked launch's birth %q protocol %d", woken.BirthID, woken.DataProtocol, parked.BirthID, parked.DataProtocol)
	}
	if n := s.savesSeen(); n != 0 {
		t.Fatalf("the exact launches and the resume made %d whole-document saves, want none", n)
	}
}

// TestAnExactParkedLaunchIsCancelledUnderItsBinding is
// TestALegacyParkedLaunchIsCancelled on a filesystem store whose birth policy
// is exact: the unchecked cancel reads the parked launch through the door and
// flips the incarnation it read.
func TestAnExactParkedLaunchIsCancelledUnderItsBinding(t *testing.T) {
	f, s := exactCappedFixture(t, 1)
	w := parkedLaunchWake{ctx: f.ctx, runs: s, published: f.published, keyID: f.keyID}
	p := exactPublisher(f, s)
	w.parkBehindAHolder(t, p)
	_, parked := w.observe(t, "parked")
	if cancelled := w.cancelParked(t, p); cancelled.BirthID != parked.BirthID {
		t.Fatalf("the cancelled run is birth %q, want the parked launch's %q", cancelled.BirthID, parked.BirthID)
	}
}

// TestAnExactKeyedSubmissionIsJudgedOnItsIncarnation: the next submission of
// a key whose launch was born Exact × Incarnation reads that run through the
// door and judges it. Claimed by a runner, the run is acknowledged: nothing
// written, nothing published. Still queued by its own launch, its completion
// is refused before any effect: the completion is a whole-document save of a
// launch document, never an update of the incarnation it read, and the row
// stays as its launch left it.
//
// This is the publisher's own judgement (SubmitLaunch). Its one production
// caller, runview.Service.Launch, answers a keyed submission first
// (answerSubmission), and that read is bare: it refuses a run born Exact ×
// Incarnation (store.ErrRunDataBindingRequired) before the publisher is asked.
func TestAnExactKeyedSubmissionIsJudgedOnItsIncarnation(t *testing.T) {
	f, s := exactCappedFixture(t, 2)
	p := exactPublisher(f, s)
	id := runview.SubmissionRunID(cappedTeam, "exact-key")
	spec := goldenLaunchSpec()
	spec.SubmissionKey = "exact-key"
	spec.KeyOverrides = map[string]string{"anthropic": f.keyID}
	submit := func() (runview.LaunchSubmission, error) {
		return p.SubmitLaunch(f.ctx, id, spec, cappedWorkflow(), &runview.CompiledSource{Hash: "hash"})
	}
	if sub, err := submit(); err != nil || sub.Status != store.RunStatusQueued {
		t.Fatalf("the keyed launch: %+v, %v: want queued", sub, err)
	}
	born := loadExact(t, f, id)
	requireBornExact(t, born)

	if _, err := submit(); err == nil {
		t.Fatal("the completion of a keyed run born Exact × Incarnation was served: want it refused before any effect")
	}
	if r := loadExact(t, f, id); r.Status != store.RunStatusQueued || r.CASVersion != born.CASVersion || !r.QueuedAt.Equal(*born.QueuedAt) || r.BirthID != born.BirthID {
		t.Fatalf("after the refused completion the run reads %s at version %d, queued_at %v, birth %q: want it as its launch left it (%s, %d, %v, %q)", r.Status, r.CASVersion, r.QueuedAt, r.BirthID, born.Status, born.CASVersion, born.QueuedAt, born.BirthID)
	}
	if n := s.savesSeen(); n != 0 {
		t.Fatalf("the refused completion made %d whole-document saves, want none", n)
	}

	bound, _, err := store.ObserveRun(f.ctx, s, id)
	if err != nil {
		t.Fatalf("ObserveRun %s: %v", id, err)
	}
	if ok, err := s.UpdateRunStatusIf(bound, id, store.RunStatusRunning, "", []store.RunStatus{store.RunStatusQueued}); err != nil || !ok {
		t.Fatalf("a runner's claim of %s: ok=%v err=%v", id, ok, err)
	}
	claimed := loadExact(t, f, id)
	sub, err := submit()
	if err != nil || !sub.AlreadySubmitted || sub.Status != store.RunStatusRunning {
		t.Fatalf("the submission of a key whose run a runner claimed: %+v, %v: want it acknowledged, running", sub, err)
	}
	if r := loadExact(t, f, id); r.CASVersion != claimed.CASVersion || r.Status != store.RunStatusRunning {
		t.Fatalf("the acknowledged submission moved the run to %s at version %d, want it untouched at version %d", r.Status, r.CASVersion, claimed.CASVersion)
	}
	if got := f.published.ids(); len(got) != 1 || got[0] != id {
		t.Fatalf("published %v, want the keyed launch's one message", got)
	}
}

// exactBehindALegacyHolder is a scenario on a filesystem store whose birth
// policy turns exact once the holder is launched (launchHolder): the holder is
// born legacy, as a run born before the switch, and every later launch is
// born Exact × Incarnation.
func exactBehindALegacyHolder(t *testing.T) (parkedLaunchWake, *Publisher) {
	t.Helper()
	f, s := exactCappedFixture(t, 1)
	w := parkedLaunchWake{ctx: f.ctx, runs: s, published: f.published, keyID: f.keyID}
	p := exactPublisher(f, s)
	storetest.SetExactBirthsLedger(t, f.spy.RunStore, store.ExactBirthsAbsent)
	w.launchHolder(t, p)
	storetest.SetExactBirthsLedger(t, f.spy.RunStore, store.ExactBirthsApplied)
	_, holder := w.observe(t, "holder")
	requireBornLegacy(t, holder)
	return w, p
}

// TestAnExactParkedLaunchWakesOnceALegacyHolderEnds is
// TestALegacyParkedLaunchWakesOnceItsHolderEnds with the parked launch born
// Exact × Incarnation behind a legacy holder: its resume, bound to the parked
// run, asks for the slot without that binding, so its admission's reconcile
// reads the ended holder and evicts it, and the run is published.
func TestAnExactParkedLaunchWakesOnceALegacyHolderEnds(t *testing.T) {
	w, p := exactBehindALegacyHolder(t)
	w.parkThenEndHolder(t, p)
	_, parked := w.observe(t, "parked")
	requireBornExact(t, parked)
	woken := w.requireWoken(t, w.wake(p), "holder", "parked")
	if woken.BirthID != parked.BirthID {
		t.Fatalf("the woken run is birth %q, want the parked launch's %q", woken.BirthID, parked.BirthID)
	}
}

// TestAnExactLaunchTakesALostSlotBackFromALegacyHolder is
// TestALegacyLaunchTakesALostSlotBackFromAnEndedHolder with the launch born
// Exact × Incarnation behind a legacy holder: its re-assertion before
// publishing runs bound to its birth, and asks for the lost slot without that
// binding, so the reconcile evicts the ended holder.
func TestAnExactLaunchTakesALostSlotBackFromALegacyHolder(t *testing.T) {
	w, p := exactBehindALegacyHolder(t)
	w.endHolder(t)
	sub, err := w.launchPastALostSlot(t, p)
	requireBornExact(t, w.requireLaunchedPastALostSlot(t, sub, err))
}
