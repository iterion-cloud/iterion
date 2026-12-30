//go:build iterion_exact

package dispatcher

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/dispatcher/native"
	"github.com/iterion-cloud/iterion/pkg/dispatcher/tracker"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

// The dispatcher's readers of Exact P5e (#3952), each asked about a run born
// Exact × Incarnation, which a bare LoadRun refuses
// (store.ErrRunDataBindingRequired) and whose writes the store refuses
// unbound: put back on a bare read, or with the binding dropped before its
// write, the site fails here. What each decides for a run being deleted is in
// readers_door_test.go. The tests hold the process-wide exact-births grant
// (storetest.GrantExactBirths): none calls t.Parallel.

// birthExact makes rs birth Exact until t ends, births run id on it and saves
// the record as shape leaves it.
func birthExact(t *testing.T, rs *store.FilesystemRunStore, launch store.Run, shape func(*store.Run)) {
	t.Helper()
	storetest.RequireIncarnation(t)
	storetest.GrantExactBirths(t)
	storetest.SetExactBirthsLedger(t, rs, store.ExactBirthsApplied)
	preimage, err := store.FreezeRunLaunch(t.Context(), &launch)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.PrepareRunInvocation(t.Context(), rs, store.LaunchBirthInvocation{Preimage: preimage}); err != nil {
		t.Fatal(err)
	}
	shapeRun(t, rs, launch.ID, shape)
	if _, err := rs.LoadRun(t.Context(), launch.ID); !errors.Is(err, store.ErrRunDataBindingRequired) {
		t.Fatalf("fixture: a bare LoadRun of the Exact run %s = %v, want ErrRunDataBindingRequired", launch.ID, err)
	}
}

// exactLastRun is newLastRunFixture whose card's last run is Exact.
func exactLastRun(t *testing.T, cardState string, shape func(*store.Run)) *lastRunFixture {
	t.Helper()
	fx := newLastRunFixture(t, store.RunStatusFinished, cardState)
	fx.runID = "run-exact"
	birthExact(t, fx.runStore, store.Run{ID: fx.runID, WorkflowName: "wf"}, func(r *store.Run) {
		r.Source = &store.RunSource{Kind: store.RunSourceKindDispatcher, IssueID: "native:fixture"}
		shape(r)
	})
	if err := fx.board.SetLastRun(fx.issue.ID, fx.runID, ""); err != nil {
		t.Fatal(err)
	}
	return fx
}

func inStatus(status store.RunStatus) func(*store.Run) {
	return func(r *store.Run) { r.Status = status }
}

func observedStatus(t *testing.T, rs *store.FilesystemRunStore, id string) store.RunStatus {
	t.Helper()
	_, r, err := store.ObserveRun(t.Context(), rs, id)
	if err != nil {
		t.Fatal(err)
	}
	return r.Status
}

// TestDispatchHoldsATicketOnItsExactRun: the pre-claim hold and the mint
// guard read an Exact run's own status.
func TestDispatchHoldsATicketOnItsExactRun(t *testing.T) {
	fx := exactLastRun(t, native.StateReady, inStatus(store.RunStatusCancelled))
	if !fx.disp.lastRunHoldBeforeClaim(fixtureIssue(fx)) {
		t.Fatal("a cancelled Exact run does not hold its ticket")
	}
	if got := fx.disp.state.dispatchSkips[fx.issue.ID].Reason; !strings.Contains(got, "cancelled by the operator") {
		t.Fatalf("hold reason = %q, want the operator's cancel", got)
	}
	if got, known := fx.disp.runStatusOnDisk(fx.runID); got != store.RunStatusCancelled || !known {
		t.Fatalf("runStatusOnDisk = %q, known %v", got, known)
	}
}

// TestPreClaimHoldRereadsAnExactRunItsProbeMoved: the run paused between the
// hold's read and its probe. The hold judges the record as it is now, a pause
// of the dispatcher's own, and lets the card through to be parked on it.
func TestPreClaimHoldRereadsAnExactRunItsProbeMoved(t *testing.T) {
	fx := exactLastRun(t, native.StateReady, orphaned)
	ran := afterFirstRead(t, fx.disp, func() { restamp(t, fx.runStore, fx.runID, `"running"`, `"paused_operator"`) })
	held := fx.disp.lastRunHoldBeforeClaim(fixtureIssue(fx))
	ran()
	if held {
		t.Fatalf("the card is held, never parked, on the dispatcher's own paused run: %+v", fx.disp.state.dispatchSkips)
	}
}

// TestSweepsParkACardOnItsPausedExactRun: the re-park before a dispatch and
// the stranded-pause sweep both see an Exact run's pause.
func TestSweepsParkACardOnItsPausedExactRun(t *testing.T) {
	for name, act := range map[string]func(*lastRunFixture){
		"re-park": func(fx *lastRunFixture) {
			if !fx.disp.reparkClaimedIfLastRunWaiting(fixtureIssue(fx)) {
				t.Error("the dispatch was not stopped on a paused run")
			}
		},
		"stranded sweep": func(fx *lastRunFixture) { fx.disp.reconcileStrandedPaused(context.Background()) },
	} {
		t.Run(name, func(t *testing.T) {
			fx := exactLastRun(t, native.StateInProgress, inStatus(store.RunStatusPausedWaitingHuman))
			act(fx)
			got, err := fx.board.Get(fx.issue.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.State != native.StateAwaitingInput || !got.AwaitingInput {
				t.Fatalf("card in %q, awaiting %v; want it parked on its paused run", got.State, got.AwaitingInput)
			}
		})
	}
}

// TestParkedSweepFilesAFinishedExactRun: the parked sweep sees an Exact run
// finish.
func TestParkedSweepFilesAFinishedExactRun(t *testing.T) {
	fx := exactLastRun(t, native.StateInProgress, inStatus(store.RunStatusFinished))
	parkCard(t, fx)
	fx.disp.reconcileParked(context.Background())
	got, err := fx.board.Get(fx.issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != "review" || got.Claim != "" {
		t.Fatalf("card in %q, claim %q; want it completed and released", got.State, got.Claim)
	}
}

// TestRetryPromotesAnOrphanedExactRun: the retry's probe promotes a dead
// owner's Exact run, document and timeline, and resumes it.
func TestRetryPromotesAnOrphanedExactRun(t *testing.T) {
	fx := exactLastRun(t, native.StateReady, orphaned)
	if got := fx.disp.resumableRunID(fx.runID); got != fx.runID {
		t.Fatalf("resumableRunID = %q, want the promoted run", got)
	}
	requirePromoted(t, fx.runStore, fx.runID)
}

// TestPromotionWritesUnderTheBindingItReadThrough: handed an unbound context,
// the promotion still writes the status and the event of an Exact run.
func TestPromotionWritesUnderTheBindingItReadThrough(t *testing.T) {
	fx := exactLastRun(t, native.StateReady, orphaned)
	_, r, err := store.ObserveRun(t.Context(), fx.runStore, fx.runID)
	if err != nil {
		t.Fatal(err)
	}
	if got := fx.disp.promoteIfOrphaned(context.Background(), fx.runStore, r); got != store.RunStatusFailedResumable {
		t.Fatalf("promoteIfOrphaned = %q", got)
	}
	requirePromoted(t, fx.runStore, fx.runID)
}

func requirePromoted(t *testing.T, rs *store.FilesystemRunStore, id string) {
	t.Helper()
	bound, r, err := store.ObserveRun(t.Context(), rs, id)
	if err != nil {
		t.Fatal(err)
	}
	if r.Status != store.RunStatusFailedResumable || r.FailureCode != store.FailureProcessOrphaned {
		t.Fatalf("run is %s (%s), want failed_resumable as an orphan", r.Status, r.FailureCode)
	}
	events, err := rs.LoadEvents(bound, id)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(events, func(e *store.Event) bool { return e.Type == store.EventRunFailed }) {
		t.Fatal("the promotion left no run_failed event")
	}
}

// TestNoSitePromotesASuccessorOfTheRunItRead: a run born again under the ID
// between a site's read and the promotion's own is refused, never promoted in
// the place of the run the site judged.
func TestNoSitePromotesASuccessorOfTheRunItRead(t *testing.T) {
	for name, act := range map[string]func(*testing.T, *lastRunFixture, func()){
		"pre-claim hold": func(t *testing.T, fx *lastRunFixture, born func()) {
			ran := afterFirstRead(t, fx.disp, born)
			held := fx.disp.lastRunHoldBeforeClaim(fixtureIssue(fx))
			ran()
			if !held {
				t.Error("the ticket is not held")
			}
		},
		"retry": func(t *testing.T, fx *lastRunFixture, born func()) {
			ran := afterFirstRead(t, fx.disp, born)
			got := fx.disp.resumableRunID(fx.runID)
			ran()
			if got != "" {
				t.Errorf("resumableRunID = %q", got)
			}
		},
		"reaper": func(t *testing.T, fx *lastRunFixture, born func()) {
			ctx := duringReap(born)
			r, err := fx.disp.loadRunForReap(ctx, fx.runStore, fx.runID)
			if !ctx.done {
				t.Fatal("fixture: no successor was born during the reap")
			}
			if err == nil && (r == nil || r.Status != store.RunStatusRunning) {
				t.Errorf("loadRunForReap = %+v, nil; want what keeps the card", r)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			fx := exactLastRun(t, native.StateReady, orphaned)
			_, r, err := store.ObserveRun(t.Context(), fx.runStore, fx.runID)
			if err != nil {
				t.Fatal(err)
			}
			var successor []byte
			act(t, fx, func() {
				restamp(t, fx.runStore, fx.runID, r.BirthID, strings.Repeat("0", len(r.BirthID)))
				successor = runDocument(t, fx.runStore, fx.runID)
			})
			if !bytes.Equal(successor, runDocument(t, fx.runStore, fx.runID)) {
				t.Fatal("the successor was written in the place of the run that was read")
			}
		})
	}
}

// TestReaperJudgesAnExactRun: the watchdog files a card on its finished Exact
// run, and re-parks one whose Exact run its probe promoted.
func TestReaperJudgesAnExactRun(t *testing.T) {
	for _, tc := range []struct {
		name  string
		shape func(*store.Run)
		state string
	}{
		{"finished", inStatus(store.RunStatusFinished), native.StateDone},
		{"orphaned", orphaned, native.StateInProgress},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, board, runs := newReaperHarness(t)
			birthExact(t, runs, store.Run{ID: "run-1", WorkflowName: "wf"}, tc.shape)
			cand := seedClaimedCard(t, board, "run-1")
			if _, err := c.reapOne(context.Background(), c.tracker.(tracker.ClaimReaper), runs, cand, time.Now().Add(2*native.ClaimLeaseDuration)); err != nil {
				t.Fatalf("reapOne: %v", err)
			}
			got, err := board.Get(cand.IssueID)
			if err != nil {
				t.Fatal(err)
			}
			if got.State != tc.state || got.Claim != "" || got.GaveUp != nil {
				t.Fatalf("card in %q, claim %q, give-up %+v; want %q, released", got.State, got.Claim, got.GaveUp, tc.state)
			}
		})
	}
}

// TestDispatchResumesAnExactRun: the resume of an Exact run reads it through
// the door and writes it to its end under its binding.
func TestDispatchResumesAnExactRun(t *testing.T) {
	r := newDispatchBirthRunner(t)
	state := filepath.Join(t.TempDir(), "state")
	rs, err := store.New(state)
	if err != nil {
		t.Fatal(err)
	}
	birthExact(t, rs, store.Run{ID: "run", WorkflowName: "dispatch_birth"}, func(r *store.Run) {
		r.Status = store.RunStatusFailedResumable
		r.FailureCode = store.FailureExecutionFailed
		r.Checkpoint = &store.Checkpoint{NodeID: "check"}
	})
	spec := dispatchBirthSpec(state, t.TempDir())
	spec.ResumeFromRunID = spec.RunID
	if err := r.Dispatch(t.Context(), spec); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if got := observedStatus(t, rs, "run"); got != store.RunStatusFinished {
		t.Fatalf("the resumed run is %s, want finished", got)
	}
}

// TestSupervisorsWatchAnExactRunUnderItsBinding: from a context that carries
// no binding, the supervisor of an Exact run is pinned to the run's stored var
// and saves its cursor on the run.
func TestSupervisorsWatchAnExactRunUnderItsBinding(t *testing.T) {
	rs, err := store.New(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	birthExact(t, rs, store.Run{ID: "run-1", WorkflowName: "supervised", Inputs: map[string]any{"watch_model": "nowhere/stored-pin"}}, inStatus(store.RunStatusRunning))
	hub, out, stop := spawnSupervisedRun(t, t.Context(), rs, "run-1")
	if log := evaluateOnce(t, hub, out, stop); !strings.Contains(log, "stored-pin") || strings.Contains(log, "launch-pin") {
		t.Fatalf("the pin is not the run's stored one: %s", log)
	}
	_, r, err := store.ObserveRun(t.Context(), rs, "run-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(r.WatcherCursors) != 1 {
		t.Fatalf("the run holds %d watcher cursor(s), want the supervisor's: %s", len(r.WatcherCursors), out)
	}
}
