package storetest

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// testDecidedDelete is the conformance row of the decided-only delete
// (store.DecidedRunDeleter): it finishes the deletion whose marker the store
// wrote, and plants none. A live run and an ID no run ever held are refused
// with ErrRunNotFound before anything is read of them or removed, and no
// tombstone stands for the ID afterwards. A deletion that stopped part-way
// (stageStopped, where the backend stages one) is finished: the call reports
// it removed something, the tombstone then stands complete, a second call has
// nothing to do, and a birth under the ID stays refused. Once the prune reaped
// the tombstone the deletion is no longer decided: refused again, and the ID
// is free.
func testDecidedDelete(t *testing.T, s store.RunStore, opts Opts) {
	t.Helper()
	stageStopped := opts.StageStoppedDeletion
	ctx := testCtx()
	deleter := store.AsDecidedRunDeleter(s)
	if deleter == nil {
		t.Fatalf("the store of type %T finishes no decided deletion: store.DecidedRunDeleter is not implemented", s)
	}
	refused := func(t *testing.T, id string, finished bool, err error) {
		t.Helper()
		if finished || !errors.Is(err, store.ErrRunNotFound) {
			t.Fatalf("DeleteDecidedRun on %s = (%v, %v), want (false, a refusal wrapping %v)", id, finished, err, store.ErrRunNotFound)
		}
	}

	// A live run is no decided deletion.
	const live = "decided-delete-live"
	if _, err := s.CreateRun(ctx, live, "demo", nil); err != nil {
		t.Fatalf("CreateRun %s: %v", live, err)
	}
	if _, err := s.AppendEvent(ctx, live, store.Event{Type: store.EventNodeStarted, Timestamp: time.Now().UTC()}); err != nil {
		t.Fatalf("AppendEvent %s: %v", live, err)
	}
	finished, err := deleter.DeleteDecidedRun(ctx, live)
	refused(t, live, finished, err)
	if _, _, err := store.ObserveRun(ctx, s, live); err != nil {
		t.Fatalf("the live run does not load after the refused decided delete: %v", err)
	}
	if events, err := s.LoadEvents(ctx, live); err != nil || len(events) != 1 {
		t.Fatalf("the live run's events after the refused decided delete = %d, %v; want 1, nil", len(events), err)
	}

	// An ID no run ever held is refused too, and keeps no tombstone.
	const never = "decided-delete-never"
	finished, err = deleter.DeleteDecidedRun(ctx, never)
	refused(t, never, finished, err)
	if _, _, err := store.ObserveRun(ctx, s, never); !errors.Is(err, store.ErrRunNotFound) {
		t.Fatalf("the read door of an ID the decided delete was refused on = %v, want ErrRunNotFound: no tombstone was planted", err)
	}
	if _, err := s.CreateRun(ctx, never, "demo", nil); err != nil {
		t.Fatalf("CreateRun under an ID the decided delete was refused on: %v", err)
	}

	if stageStopped == nil {
		return
	}

	// A deletion that stopped part-way is finished.
	const stopped = "decided-delete-stopped"
	if _, err := s.CreateRun(ctx, stopped, "demo", nil); err != nil {
		t.Fatalf("CreateRun %s: %v", stopped, err)
	}
	if _, err := s.AppendEvent(ctx, stopped, store.Event{Type: store.EventNodeStarted, Timestamp: time.Now().UTC()}); err != nil {
		t.Fatalf("AppendEvent %s: %v", stopped, err)
	}
	if err := s.UpdateRunStatus(ctx, stopped, store.RunStatusFinished, ""); err != nil {
		t.Fatalf("UpdateRunStatus %s: %v", stopped, err)
	}
	stageStopped(ctx, t, s, stopped)
	if _, _, err := store.ObserveRun(ctx, s, stopped); !errors.Is(err, store.ErrRunDeleted) {
		t.Fatalf("fixture premise: the read door answers %v on the stopped deletion, want %v", err, store.ErrRunDeleted)
	}
	finished, err = deleter.DeleteDecidedRun(ctx, stopped)
	if err != nil || !finished {
		t.Fatalf("DeleteDecidedRun on the stopped deletion = (%v, %v), want it finished", finished, err)
	}
	if _, _, err := store.ObserveRun(ctx, s, stopped); !errors.Is(err, store.ErrRunDeleted) {
		t.Fatalf("the read door after the decided delete finished the deletion = %v, want the tombstone's ErrRunDeleted", err)
	}
	finished, err = deleter.DeleteDecidedRun(ctx, stopped)
	if err != nil || finished {
		t.Fatalf("DeleteDecidedRun on the complete tombstone = (%v, %v), want (false, nil): nothing to finish", finished, err)
	}
	if _, err := s.CreateRun(ctx, stopped, "zombie", nil); !errors.Is(err, store.ErrRunDeleted) {
		t.Fatalf("CreateRun under the finished deletion's ID = %v, want ErrRunDeleted", err)
	}
	testConcurrentDecidedDelete(t, s, deleter, stageStopped, opts.DecidedDeleteHeld)

	// Reaped, the tombstone decides nothing any more.
	reaped, err := s.PruneDeletionMarkers(ctx, time.Now().Add(time.Hour))
	if err != nil || reaped < 1 {
		t.Fatalf("PruneDeletionMarkers(future cutoff) = (%d, %v), want at least one tombstone reaped", reaped, err)
	}
	finished, err = deleter.DeleteDecidedRun(ctx, stopped)
	refused(t, stopped, finished, err)
	if _, _, err := store.ObserveRun(ctx, s, stopped); !errors.Is(err, store.ErrRunNotFound) {
		t.Fatalf("the read door after the prune and the refused decided delete = %v, want ErrRunNotFound: no tombstone was planted", err)
	}
	if _, err := s.CreateRun(ctx, stopped, "demo", nil); err != nil {
		t.Fatalf("CreateRun under the reaped ID after the refused decided delete: %v", err)
	}
}

// concurrentDecidedDeletes is how many decided deletes the conformance row
// launches at one stopped deletion.
const concurrentDecidedDeletes = 8

// testConcurrentDecidedDelete is the conformance row of decided deletes
// meeting at one stopped deletion: the removal is reported once. Every other
// call answers that it had nothing to finish, (false, nil) — or, where the
// backend declares it (held), store.ErrRunDeletionHeld for the cleanup
// another call claimed. Any other answer fails the row: a refusal as
// undecided while the tombstone stands, or an error. Afterwards the deletion
// is complete: a further call has nothing to do.
func testConcurrentDecidedDelete(t *testing.T, s store.RunStore, deleter store.DecidedRunDeleter, stageStopped func(ctx context.Context, t *testing.T, s store.RunStore, id string), held bool) {
	t.Helper()
	ctx := testCtx()
	const racing = "decided-delete-racing"
	if _, err := s.CreateRun(ctx, racing, "demo", nil); err != nil {
		t.Fatalf("CreateRun %s: %v", racing, err)
	}
	if _, err := s.AppendEvent(ctx, racing, store.Event{Type: store.EventNodeStarted, Timestamp: time.Now().UTC()}); err != nil {
		t.Fatalf("AppendEvent %s: %v", racing, err)
	}
	if err := s.UpdateRunStatus(ctx, racing, store.RunStatusFinished, ""); err != nil {
		t.Fatalf("UpdateRunStatus %s: %v", racing, err)
	}
	stageStopped(ctx, t, s, racing)
	type answer struct {
		finished bool
		err      error
	}
	answers := make(chan answer, concurrentDecidedDeletes)
	for range concurrentDecidedDeletes {
		go func() {
			finished, err := deleter.DeleteDecidedRun(ctx, racing)
			answers <- answer{finished: finished, err: err}
		}()
	}
	got := make([]answer, 0, concurrentDecidedDeletes)
	for range concurrentDecidedDeletes {
		got = append(got, <-answers)
	}
	reported := 0
	var wrong []string
	for _, a := range got {
		switch {
		case a.finished && a.err == nil:
			reported++
		case !a.finished && a.err == nil:
		case !a.finished && held && errors.Is(a.err, store.ErrRunDeletionHeld):
		default:
			wrong = append(wrong, fmt.Sprintf("(%v, %v)", a.finished, a.err))
		}
	}
	if len(wrong) != 0 {
		t.Fatalf("%d concurrent decided deletes of the stopped deletion %s: %d answered neither the finish (true, nil) nor nothing to finish (false, nil) (held cleanup accepted: %v): %s", concurrentDecidedDeletes, racing, len(wrong), held, strings.Join(wrong, "; "))
	}
	if reported != 1 {
		t.Fatalf("%d concurrent decided deletes of the stopped deletion %s report %d finished, want 1", concurrentDecidedDeletes, racing, reported)
	}
	if _, _, err := store.ObserveRun(ctx, s, racing); !errors.Is(err, store.ErrRunDeleted) {
		t.Fatalf("the read door after the concurrent decided deletes answers %v on %s, want the tombstone's %v", err, racing, store.ErrRunDeleted)
	}
	finished, err := deleter.DeleteDecidedRun(ctx, racing)
	if err != nil || finished {
		t.Fatalf("DeleteDecidedRun on %s after the concurrent decided deletes = (%v, %v), want (false, nil): nothing left to finish", racing, finished, err)
	}
}

// SuccessorWorkflow is the workflow name of the run ReapAndBear births under
// a reaped ID.
const SuccessorWorkflow = "wf-successor"

// FinishedRun creates a finished run with one event: the run a delete
// authority is asked to delete.
func FinishedRun(t *testing.T, s store.RunStore, ctx context.Context, id, workflow string) {
	t.Helper()
	if _, err := s.CreateRun(ctx, id, workflow, nil); err != nil {
		t.Fatalf("CreateRun %s: %v", id, err)
	}
	if _, err := s.AppendEvent(ctx, id, store.Event{Type: store.EventNodeStarted, Timestamp: time.Now().UTC()}); err != nil {
		t.Fatalf("AppendEvent %s: %v", id, err)
	}
	if err := s.UpdateRunStatus(ctx, id, store.RunStatusFinished, ""); err != nil {
		t.Fatalf("UpdateRunStatus %s: %v", id, err)
	}
}

// ReapAndBear removes id's tombstone through the filesystem store's own
// prune and births a running run under the ID again, with an event and an
// artifact: what a prune and a launch do inside the window between the read
// door's refusal of a deleted run and a delete authority's next step.
func ReapAndBear(t *testing.T, rs *store.FilesystemRunStore, ctx context.Context, id string) {
	t.Helper()
	if reaped, err := rs.PruneDeletionMarkers(ctx, time.Now().Add(time.Hour)); err != nil || reaped != 1 {
		t.Fatalf("fixture: PruneDeletionMarkers = (%d, %v), want the one tombstone reaped", reaped, err)
	}
	if _, err := rs.CreateRun(ctx, id, SuccessorWorkflow, nil); err != nil {
		t.Fatalf("fixture: the birth under the reaped ID = %v", err)
	}
	if _, err := rs.AppendEvent(ctx, id, store.Event{Type: store.EventNodeStarted, Timestamp: time.Now().UTC()}); err != nil {
		t.Fatalf("fixture: the successor's event: %v", err)
	}
	if err := rs.WriteArtifact(ctx, &store.Artifact{RunID: id, NodeID: "node", Version: 1, Data: map[string]any{"v": "successor"}}); err != nil {
		t.Fatalf("fixture: the successor's artifact: %v", err)
	}
}

// RequireSuccessorIntact requires id to hold the run ReapAndBear bore: its
// record, its running status, its event and its artifact.
func RequireSuccessorIntact(t *testing.T, rs *store.FilesystemRunStore, ctx context.Context, id string) {
	t.Helper()
	_, r, err := store.ObserveRun(ctx, rs, id)
	if err != nil {
		t.Fatalf("the successor does not load under %s: %v", id, err)
	}
	if r.WorkflowName != SuccessorWorkflow {
		t.Fatalf("run %s is %q, want the successor", id, r.WorkflowName)
	}
	if r.Status != store.RunStatusRunning {
		t.Fatalf("the successor's status under %s = %s, want running", id, r.Status)
	}
	if events, err := rs.LoadEvents(ctx, id); err != nil || len(events) != 1 {
		t.Fatalf("the successor's events under %s = %d, %v; want 1, nil", id, len(events), err)
	}
	if _, err := rs.LoadArtifact(ctx, id, "node", 1); err != nil {
		t.Fatalf("the successor's artifact under %s: %v", id, err)
	}
}

// HookedDeleteStore is the filesystem store as a delete authority holds it,
// for the test of what the authority does once the read door refused a run
// with store.ErrRunDeleted. BeforeDelete runs once, before the first delete
// the authority asks after that refusal — the decided delete it should make,
// or the DeleteRun it must not: inside the window between the door's
// observation and the authority's next step. A test has the prune reap the
// tombstone there, and a run born under the ID again. Decided counts the
// decided deletes and Deletes the DeleteRun calls: an authority that calls
// DeleteRun after the door's refusal decides again, unbound, on whatever run
// holds the ID.
type HookedDeleteStore struct {
	*store.FilesystemRunStore
	BeforeDelete func()
	Decided      int
	Deletes      int
}

// hook runs BeforeDelete, once.
func (s *HookedDeleteStore) hook() {
	if s.BeforeDelete != nil {
		hook := s.BeforeDelete
		s.BeforeDelete = nil
		hook()
	}
}

// DeleteDecidedRun runs BeforeDelete, then the store's decided delete.
func (s *HookedDeleteStore) DeleteDecidedRun(ctx context.Context, id string) (bool, error) {
	s.Decided++
	s.hook()
	return s.FilesystemRunStore.DeleteDecidedRun(ctx, id)
}

// DeleteRun runs BeforeDelete, counts the call, then answers the store's.
func (s *HookedDeleteStore) DeleteRun(ctx context.Context, id string) error {
	s.Deletes++
	s.hook()
	return s.FilesystemRunStore.DeleteRun(ctx, id)
}

// DeleteWindow is the window between the read door's refusal and the next
// delete a delete authority asks, for a store wrapper over another store
// than the filesystem one (HookedDeleteStore holds that one): the wrapper
// calls Enter before each delete it forwards, and the hook Arm set runs
// once, before the first. A test has the prune reap the tombstone there,
// and a run born under the ID again.
type DeleteWindow struct {
	hook func()
}

// Arm sets the hook the next Enter runs.
func (w *DeleteWindow) Arm(hook func()) {
	w.hook = hook
}

// Enter runs the armed hook, once.
func (w *DeleteWindow) Enter() {
	if hook := w.hook; hook != nil {
		w.hook = nil
		hook()
	}
}
