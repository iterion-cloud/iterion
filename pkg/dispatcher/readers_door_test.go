package dispatcher

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/subbottest"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/dispatcher/native"
	"github.com/iterion-cloud/iterion/pkg/dispatcher/tracker"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/supervise"
)

// The dispatcher's readers of Exact P5e (#3952), asked about a run whose
// deletion has begun: its marker stands beside its record, which a bare
// LoadRun still serves and the read door refuses (store.ErrRunDeleted). Each
// test names what its site decides for that run. The protocol-1 half is
// readers_door_exact_test.go.

// beginDeletion plants run id's deletion marker beside its record, and fails
// unless a bare LoadRun still serves a legacy record there.
func beginDeletion(t *testing.T, rs *store.FilesystemRunStore, id string) {
	t.Helper()
	plantDeletionMarker(t, rs, id)
	if r, err := rs.LoadRun(context.Background(), id); err != nil || r.ID != id {
		t.Fatalf("fixture: a bare read of %s beside its marker = %v, %v; the witness needs the record", id, r, err)
	}
}

func plantDeletionMarker(t *testing.T, rs *store.FilesystemRunStore, id string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(rs.Root(), store.FSRunsDir, id, store.FSRunDeletionMarker), []byte("2026-12-30T00:00:00Z\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// ownRun holds run id's lock until t ends, as the process executing it does.
func ownRun(t *testing.T, rs *store.FilesystemRunStore, id string) {
	t.Helper()
	lock, err := rs.LockRun(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Unlock() })
}

// shapeRun saves run id as shape leaves it.
func shapeRun(t *testing.T, rs *store.FilesystemRunStore, id string, shape func(*store.Run)) {
	t.Helper()
	bound, r, err := store.ObserveRun(context.Background(), rs, id)
	if err != nil {
		t.Fatal(err)
	}
	shape(r)
	if err := rs.SaveRun(bound, r); err != nil {
		t.Fatal(err)
	}
}

// orphaned shapes a running run past the grace window, with a checkpoint.
func orphaned(r *store.Run) {
	r.Status = store.RunStatusRunning
	r.CreatedAt = time.Now().Add(-2 * orphanRunGraceWindow)
	r.Checkpoint = &store.Checkpoint{NodeID: "n"}
}

func runDocument(t *testing.T, rs *store.FilesystemRunStore, id string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(rs.Root(), store.FSRunsDir, id, store.FSRunDocument))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// halfDelete makes the store's own DeleteRun of run id stop part-way, on an
// entry it cannot remove: the marker stands, the lock file is unlinked, held or
// not, and the record is left. The returned function makes
// the entry removable.
func halfDelete(t *testing.T, rs *store.FilesystemRunStore, id string) (unblock func()) {
	t.Helper()
	dir := filepath.Join(rs.Root(), store.FSRunsDir, id, "files", "sub")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "x"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	if err := rs.DeleteRun(context.Background(), id); err == nil {
		t.Skip("this user removes entries of a read-only directory: the delete cannot be stopped part-way")
	}
	if _, err := os.Stat(filepath.Join(rs.Root(), store.FSRunsDir, id, ".lock")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("fixture: the stopped delete left the lock file (%v)", err)
	}
	runDocument(t, rs, id)
	return func() {
		t.Helper()
		if err := os.Chmod(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

// actOnce is a context and a log sink that run act once: at the first run-lock
// probe made under the context, or on the first log line holding line.
type actOnce struct {
	context.Context
	line string
	act  func()
	done bool
}

func (a *actOnce) fire() {
	if !a.done {
		a.done = true
		a.act()
	}
}

// Value fires on the key LockRun looks up before it takes the lock.
func (a *actOnce) Value(key any) any {
	if fmt.Sprintf("%T", key) == "store.runLockProbeKey" {
		a.fire()
	}
	return a.Context.Value(key)
}

func (a *actOnce) Write(p []byte) (int, error) {
	if a.line != "" && strings.Contains(string(p), a.line) {
		a.fire()
	}
	return len(p), nil
}

// afterFirstRead runs act between the read of the run a decision of c makes
// first and what follows it: a readable run closes the unreadable-store episode
// opened here, which logs. The returned function fails if act never ran.
func afterFirstRead(t *testing.T, c *Dispatcher, act func()) (ran func()) {
	t.Helper()
	hook := &actOnce{line: "run-read degradation recovered", act: act}
	c.state.degradedWarned["run-read"] = true
	c.logger = iterlog.New(iterlog.LevelInfo, hook)
	return func() {
		t.Helper()
		if !hook.done {
			t.Fatal("fixture: nothing happened after the first read")
		}
	}
}

// duringReap runs act in a reap under the returned context, between the
// reaper's read of the run and the promotion's.
func duringReap(act func()) *actOnce {
	return &actOnce{Context: context.Background(), act: act}
}

// restamp rewrites run id's record on disk with old replaced by new, as another
// process does.
func restamp(t *testing.T, rs *store.FilesystemRunStore, id, old, new string) {
	t.Helper()
	raw := runDocument(t, rs, id)
	stamped := bytes.ReplaceAll(raw, []byte(old), []byte(new))
	if old == "" || bytes.Equal(raw, stamped) {
		t.Fatalf("fixture: the record does not hold %q: %s", old, raw)
	}
	if err := store.WriteFileAtomic(filepath.Join(rs.Root(), store.FSRunsDir, id, store.FSRunDocument), stamped, 0o600); err != nil {
		t.Fatal(err)
	}
}

func fixtureIssue(fx *lastRunFixture) tracker.Issue {
	return tracker.Issue{ID: fx.issue.ID, Identifier: fx.issue.ID, Title: fx.issue.Title, WorkflowState: fx.issue.State}
}

// TestDispatchReadsARunBeingDeletedAsAbsent: a card whose last run is being
// deleted is dispatched afresh, whatever ended or paused status the record still
// shows: the record is no hold on the ticket, nor a run to resume or to park on.
func TestDispatchReadsARunBeingDeletedAsAbsent(t *testing.T) {
	for _, status := range []store.RunStatus{store.RunStatusCancelled, store.RunStatusFailedResumable, store.RunStatusPausedWaitingHuman} {
		t.Run(string(status), func(t *testing.T) {
			fx := newLastRunFixture(t, status, native.StateReady)
			beginDeletion(t, fx.runStore, fx.runID)
			if fx.disp.lastRunHoldBeforeClaim(fixtureIssue(fx)) {
				t.Fatalf("the ticket is held on a run being deleted: %+v", fx.disp.state.dispatchSkips)
			}
			if fx.disp.reparkClaimedIfLastRunWaiting(fixtureIssue(fx)) {
				t.Fatal("the card is parked on a run nobody can answer")
			}
			if got := fx.disp.resumableRunID(fx.runID); got != "" {
				t.Fatalf("resumableRunID = %q: a run being deleted is resumed", got)
			}
			if got, known := fx.disp.runStatusOnDisk(fx.runID); got != "" || !known {
				t.Fatalf("runStatusOnDisk = %q, known %v; want an absent run", got, known)
			}
			fx.disp.dispatch(context.Background(), fixtureIssue(fx))
			fx.disp.workersWG.Wait()
			if fx.launched != 1 || fx.lastSpec.ResumeFromRunID != "" || fx.lastSpec.RunID == fx.runID {
				t.Fatalf("launched %d, last spec run %q resuming %q; want one fresh run", fx.launched, fx.lastSpec.RunID, fx.lastSpec.ResumeFromRunID)
			}
		})
	}
}

// TestDispatchHoldsARunBeingDeletedThatMayStillWork: an engine holding the run's
// lock, or a record that still reads as live once the delete has unlinked that
// lock, outranks the marker. The ticket is held, never handed to a sibling, and
// no status is reported as known.
func TestDispatchHoldsARunBeingDeletedThatMayStillWork(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status store.RunStatus
		setup  func(*testing.T, *lastRunFixture)
	}{
		{"lock held before the record is stamped", store.RunStatusFailedResumable, func(t *testing.T, fx *lastRunFixture) {
			ownRun(t, fx.runStore, fx.runID)
			beginDeletion(t, fx.runStore, fx.runID)
		}},
		{"running, held lock unlinked", store.RunStatusRunning, func(t *testing.T, fx *lastRunFixture) {
			ownRun(t, fx.runStore, fx.runID)
			halfDelete(t, fx.runStore, fx.runID)
		}},
		{"queued", store.RunStatusQueued, func(t *testing.T, fx *lastRunFixture) { beginDeletion(t, fx.runStore, fx.runID) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newLastRunFixture(t, tc.status, native.StateReady)
			tc.setup(t, fx)
			if status, known := fx.disp.runStatusOnDisk(fx.runID); known {
				t.Fatalf("runStatusOnDisk = %q, known: a run that may still work reads as absent", status)
			}
			fx.disp.dispatch(context.Background(), fixtureIssue(fx))
			fx.disp.workersWG.Wait()
			if fx.launched != 0 {
				t.Fatalf("launched %d sibling run(s) beside a possible engine", fx.launched)
			}
			if _, held := fx.disp.state.dispatchSkips[fx.issue.ID]; !held {
				t.Fatal("the hold is not on the dashboard")
			}
			if len(fx.disp.state.degradedWarned) != 0 {
				t.Fatalf("the hold opened an unreadable-store episode: %v", fx.disp.state.degradedWarned)
			}
		})
	}
}

// TestAHalfDeletedRunHoldsItsTicketUntilTheDeleteFinishes: nothing on disk tells
// a dead engine from a working one beside the marker, and the marker refuses the
// write that would promote the orphan. The ticket is held while the record
// stands, and dispatched afresh once a delete has finished.
func TestAHalfDeletedRunHoldsItsTicketUntilTheDeleteFinishes(t *testing.T) {
	fx := newLastRunFixture(t, store.RunStatusRunning, native.StateReady)
	shapeRun(t, fx.runStore, fx.runID, orphaned)
	unblock := halfDelete(t, fx.runStore, fx.runID)
	fx.disp.dispatch(context.Background(), fixtureIssue(fx))
	fx.disp.workersWG.Wait()
	if fx.launched != 0 {
		t.Fatalf("launched %d run(s) beside a record that reads running", fx.launched)
	}
	unblock()
	if err := fx.runStore.DeleteRun(context.Background(), fx.runID); err != nil {
		t.Fatal(err)
	}
	fx.disp.dispatch(context.Background(), fixtureIssue(fx))
	fx.disp.workersWG.Wait()
	if fx.launched != 1 || fx.lastSpec.ResumeFromRunID != "" || fx.lastSpec.RunID == fx.runID {
		t.Fatalf("launched %d, last spec run %q resuming %q; want one fresh run once the run is gone", fx.launched, fx.lastSpec.RunID, fx.lastSpec.ResumeFromRunID)
	}
}

// TestStrandedPauseSweepLeavesARunBeingDeleted: the sweep parks no card on a
// paused run whose deletion has begun; the card stays unclaimed for dispatch.
func TestStrandedPauseSweepLeavesARunBeingDeleted(t *testing.T) {
	fx := newLastRunFixture(t, store.RunStatusPausedWaitingHuman, native.StateInProgress)
	beginDeletion(t, fx.runStore, fx.runID)
	fx.disp.reconcileStrandedPaused(context.Background())
	got, err := fx.board.Get(fx.issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != native.StateInProgress || got.Claim != "" || got.AwaitingInput {
		t.Fatalf("card in %q, claim %q, awaiting %v: it waits on a run nobody will bring back", got.State, got.Claim, got.AwaitingInput)
	}
}

// parkCard parks the fixture's card in awaiting-input under the dispatcher's
// claim.
func parkCard(t *testing.T, fx *lastRunFixture) {
	t.Helper()
	if _, err := fx.board.SetState(fx.issue.ID, native.StateAwaitingInput); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.board.Claim(fx.issue.ID, "test-host-1"); err != nil {
		t.Fatal(err)
	}
	if err := fx.board.SetAwaitingInput(fx.issue.ID, true); err != nil {
		t.Fatal(err)
	}
}

// TestParkedSweepLeavesTheCardOfADeletedRun: a deleted run, its removal finished
// or not, says nothing of what its card waits for. The card keeps its column,
// its claim and its badge, one an operator placed there included.
func TestParkedSweepLeavesTheCardOfADeletedRun(t *testing.T) {
	deleted := func(t *testing.T, fx *lastRunFixture) {
		if err := fx.runStore.DeleteRun(context.Background(), fx.runID); err != nil {
			t.Fatal(err)
		}
	}
	begun := func(t *testing.T, fx *lastRunFixture) { beginDeletion(t, fx.runStore, fx.runID) }
	placed := func(t *testing.T, fx *lastRunFixture) {
		if _, err := fx.board.SetState(fx.issue.ID, native.StateAwaitingInput); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name   string
		status store.RunStatus
		park   func(*testing.T, *lastRunFixture)
		remove func(*testing.T, *lastRunFixture)
	}{
		{"paused, deletion begun", store.RunStatusPausedWaitingHuman, parkCard, begun},
		{"finished, deletion begun", store.RunStatusFinished, parkCard, begun},
		{"cancelled, deleted", store.RunStatusCancelled, parkCard, deleted},
		{"placed by an operator, deleted", store.RunStatusFinished, placed, deleted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newLastRunFixture(t, tc.status, native.StateInProgress)
			tc.park(t, fx)
			tc.remove(t, fx)
			before, err := fx.board.Get(fx.issue.ID)
			if err != nil {
				t.Fatal(err)
			}
			fx.disp.reconcileParked(context.Background())
			got, err := fx.board.Get(fx.issue.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.State != native.StateAwaitingInput || got.Claim != before.Claim || got.AwaitingInput != before.AwaitingInput || got.GaveUp != nil {
				t.Fatalf("card in %q, claim %q, awaiting %v, give-up %+v; want it as it was", got.State, got.Claim, got.AwaitingInput, got.GaveUp)
			}
		})
	}
}

// TestPromotionOfARunBeingDeleted: the promotion of a run whose deletion began
// since it was read writes nothing. A record that still reads running keeps its
// status, though the lock is free to take: the delete unlinked the one its
// engine holds. A record that ended meanwhile answers no status.
func TestPromotionOfARunBeingDeleted(t *testing.T) {
	for _, tc := range []struct {
		name  string
		since func(*testing.T, *store.FilesystemRunStore)
		want  store.RunStatus
	}{
		{"still running, held lock unlinked", func(t *testing.T, runs *store.FilesystemRunStore) {
			ownRun(t, runs, "run-1")
			halfDelete(t, runs, "run-1")
		}, store.RunStatusRunning},
		{"ended", func(t *testing.T, runs *store.FilesystemRunStore) {
			restamp(t, runs, "run-1", `"running"`, `"failed_resumable"`)
			beginDeletion(t, runs, "run-1")
		}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _, runs := newReaperHarness(t)
			mkRun(t, runs, "run-1", store.RunStatusRunning)
			shapeRun(t, runs, "run-1", orphaned)
			bound, r, err := store.ObserveRun(context.Background(), runs, "run-1")
			if err != nil {
				t.Fatal(err)
			}
			tc.since(t, runs)
			before := runDocument(t, runs, "run-1")
			if got := c.promoteIfOrphaned(bound, runs, r); got != tc.want {
				t.Fatalf("promoteIfOrphaned = %q, want %q", got, tc.want)
			}
			if !bytes.Equal(before, runDocument(t, runs, "run-1")) {
				t.Fatal("the promotion wrote the record of a run being deleted")
			}
		})
	}
}

// TestPromotionBesideAHeldWriteLock: the promotion's read does not wait on the
// run's write lock. A run that ended since it was read answers at once; an
// orphan whose status cannot be written stays running, and the log says so.
func TestPromotionBesideAHeldWriteLock(t *testing.T) {
	for _, ended := range []bool{true, false} {
		t.Run(fmt.Sprintf("ended=%v", ended), func(t *testing.T) {
			c, _, runs := newReaperHarness(t)
			out := &syncBuffer{}
			c.logger = iterlog.New(iterlog.LevelWarn, out)
			mkRun(t, runs, "run-1", store.RunStatusRunning)
			shapeRun(t, runs, "run-1", orphaned)
			bound, r, err := store.ObserveRun(context.Background(), runs, "run-1")
			if err != nil {
				t.Fatal(err)
			}
			if ended {
				restamp(t, runs, "run-1", `"running"`, `"finished"`)
			}
			writes, err := store.AcquireFileLock(filepath.Join(runs.Root(), ".run-write-locks", "run-1"), "test write lock")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = writes.Unlock() }()
			start := time.Now()
			got := c.promoteIfOrphaned(bound, runs, r)
			if ended {
				if waited := time.Since(start); got != store.RunStatusFinished || waited > 5*time.Second {
					t.Fatalf("promoteIfOrphaned = %q after %s, want finished without waiting on the write lock", got, waited)
				}
				return
			}
			if got != store.RunStatusRunning || !strings.Contains(out.String(), "orphan promotion of run run-1") {
				t.Fatalf("promoteIfOrphaned = %q, log %q; want running, and a warning", got, out)
			}
		})
	}
}

// TestDeletionBeginningDuringThePromotionReadsAbsent: the run ends and its
// deletion begins between a site's first read and the promotion's own. The hold
// lets the ticket go, and the reaper reads the run as gone, not as unreadable.
func TestDeletionBeginningDuringThePromotionReadsAbsent(t *testing.T) {
	endAndDelete := func(t *testing.T, rs *store.FilesystemRunStore, id string) func() {
		return func() {
			restamp(t, rs, id, `"running"`, `"failed_resumable"`)
			plantDeletionMarker(t, rs, id)
		}
	}
	t.Run("pre-claim hold", func(t *testing.T) {
		fx := newLastRunFixture(t, store.RunStatusRunning, native.StateReady)
		shapeRun(t, fx.runStore, fx.runID, orphaned)
		ran := afterFirstRead(t, fx.disp, endAndDelete(t, fx.runStore, fx.runID))
		held := fx.disp.lastRunHoldBeforeClaim(fixtureIssue(fx))
		ran()
		if held {
			t.Fatalf("the ticket is held on a run deleted during the probe: %+v", fx.disp.state.dispatchSkips)
		}
	})
	t.Run("pre-claim hold, retry on an unmanaged workspace", func(t *testing.T) {
		fx := newLastRunFixture(t, store.RunStatusRunning, native.StateReady)
		shapeRun(t, fx.runStore, fx.runID, orphaned)
		if err := os.MkdirAll(fx.disp.workspaces.PathForRun(fx.issue.ID, fx.runID), 0o755); err != nil {
			t.Fatal(err)
		}
		fx.disp.state.retries[fx.issue.ID] = &retryEntry{IssueID: fx.issue.ID, Attempt: 1, PrevRunID: fx.runID}
		ran := afterFirstRead(t, fx.disp, endAndDelete(t, fx.runStore, fx.runID))
		held := fx.disp.lastRunHoldBeforeClaim(fixtureIssue(fx))
		ran()
		if held {
			t.Fatalf("the ticket is held for the workspace of a deleted run: %+v", fx.disp.state.dispatchSkips)
		}
	})
	t.Run("reaper", func(t *testing.T) {
		c, _, runs := newReaperHarness(t)
		mkRun(t, runs, "run-1", store.RunStatusRunning)
		shapeRun(t, runs, "run-1", orphaned)
		ctx := duringReap(endAndDelete(t, runs, "run-1"))
		r, err := c.loadRunForReap(ctx, runs, "run-1")
		if !ctx.done || r != nil || err != nil {
			t.Fatalf("loadRunForReap = %+v, %v (deleted during the reap: %v); want the run gone", r, err, ctx.done)
		}
	})
}

// TestReaperRereadsTheRunItPromoted: a run born again under the ID between the
// promotion and the reaper's second read is refused, never judged in the place
// of the run the claim was held for: the card and its claim stay as they are.
func TestReaperRereadsTheRunItPromoted(t *testing.T) {
	c, board, runs := newReaperHarness(t)
	mkRun(t, runs, "run-1", store.RunStatusRunning)
	shapeRun(t, runs, "run-1", orphaned)
	_, r, err := store.ObserveRun(context.Background(), runs, "run-1")
	if err != nil {
		t.Fatal(err)
	}
	cand := seedClaimedCard(t, board, "run-1")
	// The promotion logs its last line after its writes.
	hook := &actOnce{line: "promoted to failed_resumable", act: func() {
		restamp(t, runs, "run-1", r.BirthID, strings.Repeat("0", len(r.BirthID)))
		restamp(t, runs, "run-1", `"failed_resumable"`, `"finished"`)
	}}
	c.logger = iterlog.New(iterlog.LevelInfo, hook)
	_, rerr := c.reapOne(context.Background(), c.tracker.(tracker.ClaimReaper), runs, cand, time.Now().Add(2*native.ClaimLeaseDuration))
	if !hook.done {
		t.Fatal("fixture: the promotion never logged")
	}
	got, err := board.Get(cand.IssueID)
	if err != nil {
		t.Fatal(err)
	}
	if !errors.Is(rerr, store.ErrRunDataIdentityChanged) || got.State != native.StateInProgress || got.Claim != "dead-host-42" {
		t.Fatalf("reapOne = %v, card in %q, claim %q: the card is judged on the run born in the place of its own", rerr, got.State, got.Claim)
	}
}

// TestAConservedDeletedRunIsNoUnreadableStore: a run being deleted under a
// possible engine keeps its own card, and the pass files the others without
// announcing a store it cannot read.
func TestAConservedDeletedRunIsNoUnreadableStore(t *testing.T) {
	c, board, runs := newReaperHarness(t)
	mkRun(t, runs, "run-1", store.RunStatusRunning)
	beginDeletion(t, runs, "run-1")
	mkRun(t, runs, "run-2", store.RunStatusFinished)
	conserved, filed := seedClaimedCard(t, board, "run-1"), seedClaimedCard(t, board, "run-2")
	c.reapExpiredClaims(context.Background(), c.tracker.(tracker.ClaimReaper), time.Now().Add(2*native.ClaimLeaseDuration))
	if got, err := board.Get(conserved.IssueID); err != nil || got.Claim != "dead-host-42" {
		t.Fatalf("the card of the run being deleted: %+v, %v; want its claim kept", got, err)
	}
	if got, err := board.Get(filed.IssueID); err != nil || got.State != native.StateDone {
		t.Fatalf("the card of the finished run: %+v, %v; want it filed", got, err)
	}
	if c.runReadFailure.Load() {
		t.Fatal("the watchdog announces a run store it cannot read")
	}
}

// TestReaperGivesUpOnARunBeingDeleted: an expired claim on a run whose
// deletion has begun is filed as one on a pruned run is, whatever ended or paused
// status the record still shows.
func TestReaperGivesUpOnARunBeingDeleted(t *testing.T) {
	for _, status := range []store.RunStatus{store.RunStatusFinished, store.RunStatusPausedWaitingHuman, store.RunStatusCancelled} {
		t.Run(string(status), func(t *testing.T) {
			c, board, runs := newReaperHarness(t)
			mkRun(t, runs, "run-1", status)
			beginDeletion(t, runs, "run-1")
			cand := seedClaimedCard(t, board, "run-1")
			c.reapOne(context.Background(), c.tracker.(tracker.ClaimReaper), runs, cand, time.Now().Add(2*native.ClaimLeaseDuration))
			got, err := board.Get(cand.IssueID)
			if err != nil {
				t.Fatal(err)
			}
			if got.State != native.StateBlocked || got.Claim != "" || got.GaveUp == nil || got.GaveUp.RunID != "run-1" {
				t.Fatalf("card in %q, claim %q, give-up %+v; want it given up on the deleted run", got.State, got.Claim, got.GaveUp)
			}
		})
	}
}

// TestReaperConservesWhatItCannotProveGone: a marker is no licence to take a
// claim. A run an engine may still work on, one whose lock cannot be probed and
// one whose record does not read all keep the card and its claim as they are.
func TestReaperConservesWhatItCannotProveGone(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*testing.T, *store.FilesystemRunStore)
	}{
		{"lock held before the record is stamped", func(t *testing.T, runs *store.FilesystemRunStore) {
			shapeRun(t, runs, "run-1", func(r *store.Run) { r.Status = store.RunStatusFailedResumable })
			ownRun(t, runs, "run-1")
			beginDeletion(t, runs, "run-1")
		}},
		{"running, held lock unlinked", func(t *testing.T, runs *store.FilesystemRunStore) {
			ownRun(t, runs, "run-1")
			halfDelete(t, runs, "run-1")
		}},
		{"lock that cannot be probed", func(t *testing.T, runs *store.FilesystemRunStore) {
			shapeRun(t, runs, "run-1", func(r *store.Run) { r.Status = store.RunStatusFailedResumable })
			if err := os.Mkdir(filepath.Join(runs.Root(), store.FSRunsDir, "run-1", ".lock"), 0o700); err != nil {
				t.Fatal(err)
			}
			beginDeletion(t, runs, "run-1")
		}},
		{"status this build does not know", func(t *testing.T, runs *store.FilesystemRunStore) {
			restamp(t, runs, "run-1", `"running"`, `"finalizing"`)
			beginDeletion(t, runs, "run-1")
		}},
		{"unreadable record beside the marker", func(t *testing.T, runs *store.FilesystemRunStore) {
			plantDeletionMarker(t, runs, "run-1")
			if err := os.WriteFile(filepath.Join(runs.Root(), store.FSRunsDir, "run-1", store.FSRunDocument), []byte(`{"id":"run-1",`), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, board, runs := newReaperHarness(t)
			mkRun(t, runs, "run-1", store.RunStatusRunning)
			tc.setup(t, runs)
			cand := seedClaimedCard(t, board, "run-1")
			observed, err := c.reapOne(context.Background(), c.tracker.(tracker.ClaimReaper), runs, cand, time.Now().Add(2*native.ClaimLeaseDuration))
			if !observed || err == nil || store.RunAbsent(err) {
				t.Fatalf("reapOne = observed %v, %v; want an error that is no proof of absence", observed, err)
			}
			got, gerr := board.Get(cand.IssueID)
			if gerr != nil {
				t.Fatal(gerr)
			}
			if got.State != native.StateInProgress || got.Claim != "dead-host-42" || got.GaveUp != nil {
				t.Fatalf("card in %q, claim %q, give-up %+v: the claim was taken on an ambiguous run", got.State, got.Claim, got.GaveUp)
			}
		})
	}
}

// TestOnlyAGoneEndedOrPausedRecordIsAbsent: the record is judged again after the
// read that met the marker. Absence is answered for a document that is gone, or
// one whose status says its engine was done, never for one that does not read
// by then or whose status is unknown.
func TestOnlyAGoneEndedOrPausedRecordIsAbsent(t *testing.T) {
	status := func(raw string) func(*testing.T, *store.FilesystemRunStore) {
		return func(t *testing.T, runs *store.FilesystemRunStore) { restamp(t, runs, "run-1", `"running"`, raw) }
	}
	replace := func(with func(doc string) error) func(*testing.T, *store.FilesystemRunStore) {
		return func(t *testing.T, runs *store.FilesystemRunStore) {
			doc := filepath.Join(runs.Root(), store.FSRunsDir, "run-1", store.FSRunDocument)
			if err := os.Remove(doc); err != nil {
				t.Fatal(err)
			}
			if err := with(doc); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, tc := range []struct {
		name   string
		record func(*testing.T, *store.FilesystemRunStore)
		absent bool
	}{
		{"gone", replace(func(string) error { return nil }), true},
		{"finished", status(`"finished"`), true},
		{"failed", status(`"failed"`), true},
		{"failed_resumable", status(`"failed_resumable"`), true},
		{"cancelled", status(`"cancelled"`), true},
		{"paused_waiting_human", status(`"paused_waiting_human"`), true},
		{"paused_operator", status(`"paused_operator"`), true},
		{"running", func(*testing.T, *store.FilesystemRunStore) {}, false},
		{"queued", status(`"queued"`), false},
		{"unknown status", status(`"finalizing"`), false},
		{"empty status", status(`""`), false},
		{"null status", status(`null`), false},
		{"status of another type", status(`5`), false},
		{"torn", replace(func(doc string) error { return os.WriteFile(doc, []byte(`{"id":"run-1",`), 0o600) }), false},
		{"unreadable", replace(func(doc string) error { return os.Mkdir(doc, 0o700) }), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _, runs := newReaperHarness(t)
			mkRun(t, runs, "run-1", store.RunStatusRunning)
			plantDeletionMarker(t, runs, "run-1")
			tc.record(t, runs)
			err := c.deletedRunVerdict(context.Background(), runs, "run-1", store.ErrRunDeleted)
			if store.RunAbsent(err) != tc.absent || errors.Is(err, errDeletedRunOwned) == tc.absent {
				t.Fatalf("deletedRunVerdict = %v, want absent %v", err, tc.absent)
			}
		})
	}
}

// TestTheHoldOnAHalfDeletedRunNamesItsWayOut: the hold says the deletion has
// not finished and that deleting the run again finishes it. It does, through
// the delete the studio and the MCP tool make, and the ticket is then
// dispatched afresh.
func TestTheHoldOnAHalfDeletedRunNamesItsWayOut(t *testing.T) {
	fx := newLastRunFixture(t, store.RunStatusRunning, native.StateReady)
	unblock := halfDelete(t, fx.runStore, fx.runID)
	if !fx.disp.lastRunHoldBeforeClaim(fixtureIssue(fx)) {
		t.Fatal("the ticket is not held")
	}
	reason := fx.disp.state.dispatchSkips[fx.issue.ID].Reason
	for _, want := range []string{fx.runID, "deletion", "has not finished", "deleting the run again finishes it"} {
		if !strings.Contains(reason, want) {
			t.Fatalf("hold reason = %q, want it to say %q", reason, want)
		}
	}
	unblock()
	svc, err := runview.NewService(fx.runStore.Root(), runview.WithLogger(iterlog.Nop()))
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.DeleteRunCtx(context.Background(), fx.runID); err != nil {
		t.Fatalf("deleting the run again: %v", err)
	}
	fx.disp.dispatch(context.Background(), fixtureIssue(fx))
	fx.disp.workersWG.Wait()
	if fx.launched != 1 || fx.lastSpec.RunID == fx.runID {
		t.Fatalf("launched %d, run %q; want one fresh run", fx.launched, fx.lastSpec.RunID)
	}
}

// TestAFinishedDeleteIsNotProbed: the verdict on a finished delete leaves no
// lock file beside the tombstone, which a later delete would count as content.
func TestAFinishedDeleteIsNotProbed(t *testing.T) {
	c, _, runs := newReaperHarness(t)
	mkRun(t, runs, "run-1", store.RunStatusFinished)
	if err := runs.DeleteRun(context.Background(), "run-1"); err != nil {
		t.Fatal(err)
	}
	if r, err := c.loadRunForReap(context.Background(), runs, "run-1"); r != nil || err != nil {
		t.Fatalf("loadRunForReap = %+v, %v; want the run gone", r, err)
	}
	entries, err := os.ReadDir(filepath.Join(runs.Root(), store.FSRunsDir, "run-1"))
	if err != nil || len(entries) != 1 || entries[0].Name() != store.FSRunDeletionMarker {
		t.Fatalf("the tombstone holds %v (%v), want its marker alone", entries, err)
	}
}

// TestDispatchResumesNoRunBeingDeleted: the resume of a run whose deletion has
// begun ends before it touches the run's directory, naming the deletion.
func TestDispatchResumesNoRunBeingDeleted(t *testing.T) {
	r := newDispatchBirthRunner(t)
	state := filepath.Join(t.TempDir(), "state")
	rs, err := store.New(state)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rs.CreateRun(t.Context(), "run", "dispatch_birth", nil); err != nil {
		t.Fatal(err)
	}
	if err := rs.FailRunResumable(t.Context(), "run", &store.Checkpoint{NodeID: "check"}, "parked", store.FailureExecutionFailed); err != nil {
		t.Fatal(err)
	}
	beginDeletion(t, rs, "run")
	names := func() string {
		entries, err := os.ReadDir(filepath.Join(state, store.FSRunsDir, "run"))
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, e := range entries {
			out = append(out, e.Name())
		}
		return strings.Join(out, " ")
	}
	before := names()
	spec := dispatchBirthSpec(state, t.TempDir())
	spec.ResumeFromRunID = spec.RunID
	if err := r.Dispatch(t.Context(), spec); !errors.Is(err, store.ErrRunDeleted) {
		t.Fatalf("Dispatch = %v, want ErrRunDeleted", err)
	}
	if after := names(); after != before {
		t.Fatalf("the refused resume left %q in the run's directory, was %q", after, before)
	}
}

// supervisedBot declares one supervisor whose model is the run's own var. Its
// provider exists nowhere: an evaluation fails before any request, naming the
// model it was pinned to.
const supervisedBot = `vars:
  watch_model: string = "nowhere/default-pin"

supervisor guard:
  watches: [check]
  model: "{{vars.watch_model}}"
  monitors: ["event_type=tool_error"]

schema checked:
  ok: bool

compute check:
  output: checked
  expr:
    ok: "true"

workflow supervised:
  worktree: none
  sandbox: none
  entry: check
  check -> done
`

// syncBuffer is a log sink the supervisors' goroutines write to.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// spawnSupervisedRun starts supervisedBot's supervisor on run id of rs under
// ctx, its launch vars pinning nowhere/launch-pin, and returns its hub, its
// log and the stop func.
func spawnSupervisedRun(t *testing.T, ctx context.Context, rs store.RunStore, id string) (*supervise.EventHub, *syncBuffer, func()) {
	t.Helper()
	bot := filepath.Join(t.TempDir(), "supervised.bot")
	if err := os.WriteFile(bot, []byte(supervisedBot), 0o600); err != nil {
		t.Fatal(err)
	}
	r, err := NewEngineRunner(bot, iterlog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	if len(r.workflow.Supervisors) != 1 {
		t.Fatalf("fixture: %d supervisor(s) declared", len(r.workflow.Supervisors))
	}
	hub, out := supervise.NewEventHub(), &syncBuffer{}
	logger := iterlog.New(iterlog.LevelInfo, out)
	s := newHeartbeatStore(rs, nil)
	stop := r.spawnSupervisors(ctx, hub, id, map[string]any{"watch_model": "nowhere/launch-pin"}, model.ModelOverrides{}, logger, runtime.New(r.workflow, s, nil), s)
	return hub, out, stop
}

// evaluateOnce wakes the supervisor on a tool error until it has evaluated,
// then stops it, and returns its log.
func evaluateOnce(t *testing.T, hub *supervise.EventHub, out *syncBuffer, stop func()) string {
	t.Helper()
	if stop == nil {
		t.Fatalf("no supervisor was started: %s", out)
	}
	for deadline := time.Now().Add(20 * time.Second); !strings.Contains(out.String(), "evaluation failed"); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			stop()
			t.Fatalf("the supervisor never evaluated: %s", out)
		}
		hub.Publish(store.Event{Type: store.EventNodeStarted, NodeID: "check", Timestamp: time.Now().UTC()})
		hub.Publish(store.Event{Type: store.EventToolError, NodeID: "check", Timestamp: time.Now().UTC(), Data: map[string]any{"error": "stuck"}})
	}
	stop()
	return out.String()
}

// TestSupervisorsOfARunBeingDeletedAreNotStarted: a run whose deletion has
// begun takes no message, so no supervisor watches it. A run no store holds
// yet still gets its supervisors, on the launch vars.
func TestSupervisorsOfARunBeingDeletedAreNotStarted(t *testing.T) {
	rs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rs.CreateRun(t.Context(), "run-1", "supervised", map[string]any{"watch_model": "nowhere/stored-pin"}); err != nil {
		t.Fatal(err)
	}
	hub, out, stop := spawnSupervisedRun(t, t.Context(), rs, "run-1")
	if log := evaluateOnce(t, hub, out, stop); !strings.Contains(log, "stored-pin") || strings.Contains(log, "launch-pin") {
		t.Fatalf("the pin is not the run's stored one: %s", log)
	}
	if _, _, stop := spawnSupervisedRun(t, t.Context(), rs, "run-unborn"); stop == nil {
		t.Fatal("a run no store holds yet lost its supervisors")
	} else {
		stop()
	}
	beginDeletion(t, rs, "run-1")
	if _, _, stop := spawnSupervisedRun(t, t.Context(), rs, "run-1"); stop != nil {
		stop()
		t.Fatal("a supervisor was started on a run being deleted")
	}
}

// TestSubbotOfAParentBeingDeletedIsNotBorn: the child of a parent whose
// deletion has begun is refused with an error naming it, before the parent is
// written or a child is born.
func TestSubbotOfAParentBeingDeletedIsNotBorn(t *testing.T) {
	st, run, dir := heartbeatSubbotLauncher.Adapter(t)
	if _, err := st.CreateRun(t.Context(), "parent", "parent", nil); err != nil {
		t.Fatal(err)
	}
	fs, err := store.New(st.Root())
	if err != nil {
		t.Fatal(err)
	}
	beginDeletion(t, fs, "parent")
	before := runDocument(t, fs, "parent")
	_, err = run(boundLegacySubbotFixture(t, t.Context(), "parent"), subbottest.BirthRequest(dir))
	if !errors.Is(err, store.ErrRunDeleted) || !strings.Contains(err.Error(), "no child is launched") {
		t.Fatalf("the child of a parent being deleted: %v", err)
	}
	if ids, err := st.ListRuns(t.Context()); err != nil || len(ids) > 1 {
		t.Fatalf("the store holds runs %v (%v), want no child", ids, err)
	}
	if !bytes.Equal(before, runDocument(t, fs, "parent")) {
		t.Fatal("the refused launch wrote its parent")
	}
}

// TestALegacyRunExecutesUnderItsFormatAlone: the context a legacy run resumes
// under reads another run, which a data binding refuses.
func TestALegacyRunExecutesUnderItsFormatAlone(t *testing.T) {
	_, _, runs := newReaperHarness(t)
	mkRun(t, runs, "run-1", store.RunStatusRunning)
	mkRun(t, runs, "run-2", store.RunStatusRunning)
	bound, r, err := store.ObserveRun(t.Context(), runs, "run-1")
	if err != nil {
		t.Fatal(err)
	}
	ctx, err := runExecutionContext(t.Context(), bound, r)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.RequireRunValueFormat(ctx, "run-1"); err != nil {
		t.Fatalf("the execution carries no format of its run: %v", err)
	}
	if _, err := runs.LoadRun(ctx, "run-2"); err != nil {
		t.Fatalf("a read of another run under the execution's context: %v", err)
	}
}
