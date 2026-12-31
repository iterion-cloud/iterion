package worktreepool

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

// The sweep's run-record readers — lockRun, reloadRunStatus and
// deleteRunRecord — read the run through the door (store.ObserveRun), and
// deleteRunRecord deletes it under the binding that read observed.

// doorStore shows the reads the sweep's readers make (the header
// observations, the loads under the binding of an observed header or bare)
// and can change the run under its ID right after its record was loaded:
// bear it again (rebirth), or delete it (vanish). It holds the store as a
// store.RunStore, so the door observes the run's header through the witness's
// own ObserveRunDataHeader. That lockRun and reloadRunStatus observe a real
// store without its write lock is held by TestSweepReadersPlantNoLockFile.
type doorStore struct {
	store.RunStore
	t  *testing.T
	fs *store.FilesystemRunStore
	// rebirth is the run borne again under its ID after its record loaded.
	rebirth string
	// vanish is the run deleted after its record loaded.
	vanish  string
	changed bool

	observations int
	loads        []loadSeen
}

// loadSeen is one run record load the store answered.
type loadSeen struct {
	runID string
	bound bool
	err   error
}

func (s *doorStore) ObserveRunDataHeader(ctx context.Context, id string) (store.RunDataHeader, error) {
	s.observations++
	return s.fs.ObserveRunDataHeader(ctx, id)
}

func (s *doorStore) LoadRun(ctx context.Context, id string) (*store.Run, error) {
	_, bound := store.RunDataBindingFrom(ctx)
	r, err := s.fs.LoadRun(ctx, id)
	s.loads = append(s.loads, loadSeen{runID: id, bound: bound, err: err})
	if err == nil && bound && !s.changed && (id == s.rebirth || id == s.vanish) {
		s.changed = true
		if id == s.rebirth {
			s.bearAgain(id)
		} else if err := s.fs.DeleteRun(context.Background(), id); err != nil {
			s.t.Fatalf("delete %s after its load: %v", id, err)
		}
	}
	return r, err
}

// bearAgain removes run id and creates it again under the same ID: the
// successor whose record a delete meant for the run would otherwise remove.
func (s *doorStore) bearAgain(id string) {
	s.t.Helper()
	ctx := context.Background()
	if err := s.fs.DeleteRun(ctx, id); err != nil {
		s.t.Fatalf("delete %s: %v", id, err)
	}
	if _, err := s.fs.PruneDeletionMarkers(ctx, time.Now().Add(time.Hour)); err != nil {
		s.t.Fatalf("prune the deletion marker of %s: %v", id, err)
	}
	if _, err := s.fs.CreateRun(ctx, id, "wf-successor", nil); err != nil {
		s.t.Fatalf("recreate %s: %v", id, err)
	}
}

// watchReaderStore makes the sweep's readers read doorStore, a store
// holding the finished run "run-done", until t ends.
func watchReaderStore(t *testing.T) *doorStore {
	t.Helper()
	base, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := base.CreateRun(ctx, "run-done", "wf", nil); err != nil {
		t.Fatal(err)
	}
	if err := base.UpdateRunStatus(ctx, "run-done", store.RunStatusFinished, ""); err != nil {
		t.Fatal(err)
	}
	w := &doorStore{RunStore: base, t: t, fs: base}
	saved := openReaderStore
	openReaderStore = func(string) (store.RunStore, error) { return w, nil }
	t.Cleanup(func() { openReaderStore = saved })
	return w
}

// requireDoorRead fails unless the store saw exactly one header observation
// and one load, under the binding of that header and answered with the run.
func (s *doorStore) requireDoorRead(t *testing.T, runID string) {
	t.Helper()
	if s.observations != 1 || len(s.loads) != 1 {
		t.Fatalf("the store observed %d header(s) and saw loads %+v, want one observation of %s and one load under it", s.observations, s.loads, runID)
	}
	if l := s.loads[0]; l.runID != runID || !l.bound || l.err != nil {
		t.Fatalf("the load = %+v, want a load of %s under the binding of the observed header, answered with the run", l, runID)
	}
}

// TestSweepReadersReadTheRunThroughTheDoor: locking a run, reloading its
// status and deleting its record each observe the run's header and load its
// record under that binding.
func TestSweepReadersReadTheRunThroughTheDoor(t *testing.T) {
	t.Run("lockRun", func(t *testing.T) {
		w := watchReaderStore(t)
		lock, err := lockRun("any-store-dir", "run-done")
		if err != nil {
			t.Fatalf("lockRun: %v", err)
		}
		if lock == nil {
			t.Fatal("lockRun of a run that holds its worktree returned no lock")
		}
		releaseLock(lock)
		w.requireDoorRead(t, "run-done")
	})
	t.Run("reloadRunStatus", func(t *testing.T) {
		w := watchReaderStore(t)
		status, ok := reloadRunStatus("any-store-dir", "run-done")
		if !ok || status != store.RunStatusFinished {
			t.Fatalf("reloadRunStatus = (%s, %v), want (finished, true)", status, ok)
		}
		w.requireDoorRead(t, "run-done")
	})
	t.Run("deleteRunRecord", func(t *testing.T) {
		w := watchReaderStore(t)
		existed, err := deleteRunRecord("any-store-dir", "run-done")
		if err != nil || !existed {
			t.Fatalf("deleteRunRecord = (%v, %v), want (true, nil)", existed, err)
		}
		w.requireDoorRead(t, "run-done")
	})
}

// TestDeleteRunRecordRemovesTheRunItRead: a run's record is deleted, and
// the sweep is told there was one.
func TestDeleteRunRecordRemovesTheRunItRead(t *testing.T) {
	w := watchReaderStore(t)
	existed, err := deleteRunRecord("any-store-dir", "run-done")
	if err != nil || !existed {
		t.Fatalf("deleteRunRecord = (%v, %v), want (true, nil)", existed, err)
	}
	if _, err := w.fs.LoadRun(context.Background(), "run-done"); !errors.Is(err, store.ErrRunDeleted) {
		t.Fatalf("the run's record after deleteRunRecord = %v, want a deleted run", err)
	}
}

// TestDeleteRunRecordDeletesNoSuccessor: the run is born again under its ID
// between the sweep's read of its record and its delete. The delete under
// the binding of the run that was read refuses the successor, which keeps
// its record; the sweep is told nothing was deleted, and why.
func TestDeleteRunRecordDeletesNoSuccessor(t *testing.T) {
	w := watchReaderStore(t)
	w.rebirth = "run-done"
	existed, err := deleteRunRecord("any-store-dir", "run-done")
	if !errors.Is(err, store.ErrRunDataIdentityChanged) {
		t.Fatalf("deleteRunRecord over a run born again between its read and its delete = (%v, %v), want ErrRunDataIdentityChanged", existed, err)
	}
	if existed {
		t.Fatal("the sweep was told a record was deleted though the delete was refused")
	}
	if !w.changed {
		t.Fatal("fixture: the run was never born again")
	}
	r, err := w.fs.LoadRun(context.Background(), "run-done")
	if err != nil || r == nil || r.WorkflowName != "wf-successor" {
		t.Fatalf("the successor's record after the refused delete = %+v, %v; want it kept", r, err)
	}
}

// TestDeleteRunRecordOfARunGoneBeforeItsDelete: the run is deleted between
// the sweep's read of its record and its delete. The bound delete reports
// the run gone: nothing was deleted, and nothing failed.
func TestDeleteRunRecordOfARunGoneBeforeItsDelete(t *testing.T) {
	w := watchReaderStore(t)
	w.vanish = "run-done"
	existed, err := deleteRunRecord("any-store-dir", "run-done")
	if err != nil || existed {
		t.Fatalf("deleteRunRecord of a run gone between its read and its delete = (%v, %v), want (false, nil)", existed, err)
	}
	if !w.changed {
		t.Fatal("fixture: the run was never deleted")
	}
}

// TestDeleteRunRecordFinishesADeletionThatBegan: a deletion that wrote its
// marker and lost its process before emptying the directory leaves the record
// beside the marker. The door reports that run as deleted, and the sweep
// finishes the deletion, planting no tombstone of its own and reporting no
// record deleted.
func TestDeleteRunRecordFinishesADeletionThatBegan(t *testing.T) {
	dir := t.TempDir()
	s, err := store.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := s.CreateRun(ctx, "run-done", "wf", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateRunStatus(ctx, "run-done", store.RunStatusFinished, ""); err != nil {
		t.Fatal(err)
	}
	record := filepath.Join(s.Root(), "runs", "run-done", "run.json")
	marker := filepath.Join(s.Root(), "runs", "run-done", ".deleted")
	if _, err := os.Stat(record); err != nil {
		t.Fatalf("fixture: the run's record is not where the store keeps it: %v", err)
	}
	if err := os.WriteFile(marker, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	existed, err := deleteRunRecord(dir, "run-done")
	if err != nil || existed {
		t.Fatalf("deleteRunRecord of a deletion that began = (%v, %v), want (false, nil)", existed, err)
	}
	if _, err := os.Stat(record); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the begun deletion was not finished: stat run.json = %v", err)
	}
	if info, err := os.Stat(marker); err != nil {
		t.Fatalf("the deletion's own tombstone is gone: %v", err)
	} else if info.Size() != 0 {
		t.Fatalf("the tombstone the begun deletion wrote (%d bytes) was rewritten", info.Size())
	}
}

// TestDeleteRunRecordOfARunThatNeverExistedPlantsNoTombstone: an orphan
// directory's worktree has no run. Nothing is reported and no tombstone is
// planted under its ID.
func TestDeleteRunRecordOfARunThatNeverExistedPlantsNoTombstone(t *testing.T) {
	dir := t.TempDir()
	existed, err := deleteRunRecord(dir, "run-never")
	if err != nil || existed {
		t.Fatalf("deleteRunRecord of an absent run = (%v, %v), want (false, nil)", existed, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "runs", "run-never", ".deleted")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a tombstone stands for a run that never existed: %v", err)
	}
}

// TestSweepReadersRefuseARunWhoseDeletionBegan: a run whose deletion began
// (its marker beside its record) is one no run record owns any more, as the
// scan already reads it: nothing is locked for it, and its status is not
// reloaded.
func TestSweepReadersRefuseARunWhoseDeletionBegan(t *testing.T) {
	w := watchReaderStore(t)
	if err := os.WriteFile(filepath.Join(w.fs.Root(), "runs", "run-done", ".deleted"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if r, err := w.fs.LoadRun(context.Background(), "run-done"); err != nil || r == nil {
		t.Fatalf("fixture: a bare read of the run beside its marker = %v", err)
	}
	w.observations, w.loads = 0, nil
	lock, err := lockRun("any-store-dir", "run-done")
	if err != nil || lock != nil {
		t.Fatalf("lockRun of a run whose deletion began = (%v, %v), want no lock and no error", lock, err)
	}
	if status, ok := reloadRunStatus("any-store-dir", "run-done"); ok {
		t.Fatalf("reloadRunStatus of a run whose deletion began = (%s, %v), want no status", status, ok)
	}
	for _, l := range w.loads {
		if l.runID == "run-done" && l.err == nil {
			t.Fatalf("a reader was served the record of a run whose deletion began: %+v", w.loads)
		}
	}
}

// TestSweepReadersPlantNoLockFile: lockRun and reloadRunStatus read the run
// with store.LockFreeObservation. A worktree whose run is gone (pruned, never
// recorded) gets no run write lock file in the store from them, where the
// door's default observation leaves one under its ID.
func TestSweepReadersPlantNoLockFile(t *testing.T) {
	dir := t.TempDir()
	st, err := store.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	saved := openReaderStore
	openReaderStore = func(string) (store.RunStore, error) { return st, nil }
	t.Cleanup(func() { openReaderStore = saved })

	if lock, err := lockRun(dir, "run-pruned"); err != nil || lock != nil {
		t.Fatalf("lockRun of a run the store never held = (%v, %v), want no lock and no error", lock, err)
	}
	if status, ok := reloadRunStatus(dir, "run-pruned"); ok {
		t.Fatalf("reloadRunStatus of a run the store never held = (%s, %v), want no status", status, ok)
	}
	storetest.RequireNoRunWriteLocks(t, dir)
}

// decidedStore makes the sweep's readers read a hooked store: the real
// filesystem store holding the run id, whose deletion is complete (its
// tombstone stands alone), until t ends. It returns the hooked store and the
// store under it.
func decidedStore(t *testing.T, id string) (*storetest.HookedDeleteStore, *store.FilesystemRunStore) {
	t.Helper()
	base, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	storetest.FinishedRun(t, base, ctx, id, "wf")
	if err := base.DeleteRun(ctx, id); err != nil {
		t.Fatal(err)
	}
	hooked := &storetest.HookedDeleteStore{FilesystemRunStore: base}
	saved := openReaderStore
	openReaderStore = func(string) (store.RunStore, error) { return hooked, nil }
	t.Cleanup(func() { openReaderStore = saved })
	return hooked, base
}

// TestDeleteRunRecordRemovesNoSuccessorBornAfterTheDoorsRefusal: the door
// reports the run deleted, and before the sweep's record delete the prune
// reaps the tombstone and a running run is born under the ID. The record
// delete makes no DeleteRun call — unbound, it would remove the successor —
// and the store's decided delete refuses it: the successor keeps its record,
// and the sweep is told nothing was deleted and nothing failed.
func TestDeleteRunRecordRemovesNoSuccessorBornAfterTheDoorsRefusal(t *testing.T) {
	ctx := context.Background()
	hooked, base := decidedStore(t, "run-done")
	hooked.BeforeDelete = func() { storetest.ReapAndBear(t, base, ctx, "run-done") }

	existed, err := deleteRunRecord("any-store-dir", "run-done")
	storetest.RequireSuccessorIntact(t, base, ctx, "run-done")
	if err != nil || existed {
		t.Fatalf("deleteRunRecord over a successor born after the door's refusal = (%v, %v), want (false, nil)", existed, err)
	}
	if hooked.Deletes != 0 {
		t.Fatalf("the record delete made %d DeleteRun call(s) after the door's refusal", hooked.Deletes)
	}
	if hooked.Decided != 1 {
		t.Fatalf("the record delete made %d decided delete(s), want 1", hooked.Decided)
	}
}

// TestDeleteRunRecordPlantsNoTombstoneOnAFreedID: the same window on an ID
// the prune just freed. Nothing is reported, no tombstone stands under the
// ID, and a birth under it succeeds.
func TestDeleteRunRecordPlantsNoTombstoneOnAFreedID(t *testing.T) {
	ctx := context.Background()
	hooked, base := decidedStore(t, "run-done")
	reaped := false
	hooked.BeforeDelete = func() {
		n, err := base.PruneDeletionMarkers(ctx, time.Now().Add(time.Hour))
		if err != nil || n != 1 {
			t.Fatalf("fixture: PruneDeletionMarkers = (%d, %v), want the one tombstone reaped", n, err)
		}
		reaped = true
	}

	existed, err := deleteRunRecord("any-store-dir", "run-done")
	if !reaped {
		t.Fatal("fixture: the prune never ran inside the window")
	}
	if _, err := os.Stat(filepath.Join(base.Root(), "runs", "run-done", ".deleted")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a tombstone stands for a run whose own was reaped: %v", err)
	}
	if _, err := base.CreateRun(ctx, "run-done", "wf", nil); err != nil {
		t.Fatalf("the birth under the freed ID after the refused record delete: %v", err)
	}
	if err != nil || existed {
		t.Fatalf("deleteRunRecord on an ID the prune just freed = (%v, %v), want (false, nil)", existed, err)
	}
	if hooked.Deletes != 0 {
		t.Fatalf("the record delete made %d DeleteRun call(s) after the door's refusal", hooked.Deletes)
	}
	if hooked.Decided != 1 {
		t.Fatalf("the record delete made %d decided delete(s), want 1", hooked.Decided)
	}
}
