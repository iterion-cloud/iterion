package orgsweep

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/iterion-cloud/iterion/pkg/store"
	mongostore "github.com/iterion-cloud/iterion/pkg/store/mongo"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

// The purge's run step on a run the read door reports deleted (ErrRunDeleted):
// it finishes the deletion through the store's decided delete, never through
// DeleteRun under the step's context, which decides again, unbound (#4479).

// decidedPurgeStore is the real filesystem store under the purge's RunStore,
// with the decided delete's window hooked (storetest.HookedDeleteStore).
type decidedPurgeStore struct {
	*storetest.HookedDeleteStore
}

func (s *decidedPurgeStore) ListRunIDsForPurge(ctx context.Context) ([]string, error) {
	return s.ListRuns(ctx)
}

// markerBesideRecord leaves, under id, the state a deletion that wrote its
// marker and lost its process before emptying the directory leaves: the
// marker beside the record.
func markerBesideRecord(t *testing.T, fs *store.FilesystemRunStore, id string) string {
	t.Helper()
	marker := filepath.Join(fs.Root(), "runs", id, ".deleted")
	if err := os.WriteFile(marker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return marker
}

// TestPurgeStepFinishesAStoppedDeletion: a run whose deletion began and
// stopped (its marker beside its record) is refused by the door. The step
// finishes the deletion through the store's decided delete and reports the
// run deleted; the step after it finds the tombstone complete and reports
// nothing.
func TestPurgeStepFinishesAStoppedDeletion(t *testing.T) {
	ctx := context.Background()
	base, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	storetest.FinishedRun(t, base, ctx, "r", "wf")
	marker := markerBesideRecord(t, base, "r")
	runs := &decidedPurgeStore{HookedDeleteStore: &storetest.HookedDeleteStore{FilesystemRunStore: base}}
	p := &Purger{Runs: runs}

	gone, err := p.deleteRun(ctx, "r")
	if runs.Deletes != 0 {
		t.Fatalf("the step made %d DeleteRun call(s) on a run the door refused", runs.Deletes)
	}
	if err != nil || !gone {
		t.Fatalf("the step on a stopped deletion = (%v, %v), want the run reported deleted", gone, err)
	}
	if _, err := os.Stat(filepath.Join(base.Root(), "runs", "r", "run.json")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the stopped deletion was not finished: stat run.json = %v", err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("the deletion's own tombstone is gone: %v", err)
	}

	gone, err = p.deleteRun(ctx, "r")
	if err != nil || gone {
		t.Fatalf("the step on the complete tombstone = (%v, %v), want (false, nil)", gone, err)
	}
}

// TestPurgeStepRemovesNoSuccessorBornAfterTheDoorsRefusal: the door reports
// the run deleted, and before the step's decided delete the prune reaps the
// tombstone and a running run is born under the ID. The step makes no
// DeleteRun call, the decided delete refuses, and the successor keeps its
// record: the step reports nothing deleted and nothing failed.
func TestPurgeStepRemovesNoSuccessorBornAfterTheDoorsRefusal(t *testing.T) {
	ctx := context.Background()
	base, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	storetest.FinishedRun(t, base, ctx, "r", "wf")
	if err := base.DeleteRun(ctx, "r"); err != nil {
		t.Fatal(err)
	}
	runs := &decidedPurgeStore{HookedDeleteStore: &storetest.HookedDeleteStore{FilesystemRunStore: base}}
	runs.BeforeDelete = func() { storetest.ReapAndBear(t, base, ctx, "r") }
	p := &Purger{Runs: runs}

	gone, err := p.deleteRun(ctx, "r")
	storetest.RequireSuccessorIntact(t, base, ctx, "r")
	if err != nil || gone {
		t.Fatalf("the step over a successor born after the door's refusal = (%v, %v), want (false, nil)", gone, err)
	}
	if runs.Deletes != 0 {
		t.Fatalf("the step made %d DeleteRun call(s) after the door's refusal", runs.Deletes)
	}
	if runs.Decided != 1 {
		t.Fatalf("the step made %d decided delete(s), want 1", runs.Decided)
	}
}

// decidedHookMongoStore is the real Mongo run store with a hook inside the
// window between the door's refusal and the step's next delete — the decided
// delete, or a DeleteRun it must not make — counting each.
type decidedHookMongoStore struct {
	*mongostore.Store
	window  storetest.DeleteWindow
	Decided int
	Deletes int
}

func (s *decidedHookMongoStore) DeleteDecidedRun(ctx context.Context, id string) (bool, error) {
	s.Decided++
	s.window.Enter()
	return s.Store.DeleteDecidedRun(ctx, id)
}

func (s *decidedHookMongoStore) DeleteRun(ctx context.Context, id string) error {
	s.Deletes++
	s.window.Enter()
	return s.Store.DeleteRun(ctx, id)
}

// cleanupPending reads the tombstone's cleanup state as the store records it.
func cleanupPending(t *testing.T, o *oddRecordOrg, id string) bool {
	t.Helper()
	raw, err := o.runs.DB().Collection("runs").FindOne(o.ctx, bson.M{"_id": id}).Raw()
	if err != nil {
		t.Fatal(err)
	}
	pending, ok := raw.Lookup("value_cleanup_pending").BooleanOK()
	if !ok {
		t.Fatalf("fixture: %s records no cleanup state (%v)", id, raw)
	}
	return pending
}

// eventCount is the number of the run's event documents.
func eventCount(t *testing.T, o *oddRecordOrg, id string) int64 {
	t.Helper()
	n, err := o.runs.DB().Collection("events").CountDocuments(o.ctx, bson.M{"run_id": id})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// TestPurgeStep_Mongo_FinishesAStoppedDeletion: on the real Mongo run store,
// a run whose delete stopped after its tombstone transaction (the blob
// backend refused the attachment sweep) is refused by the door on the next
// step. The step finishes the deletion through the store's decided delete and
// reports the run deleted; the step after it reports nothing.
func TestPurgeStep_Mongo_FinishesAStoppedDeletion(t *testing.T) {
	o := newOddRecordOrg(t)
	tctx := store.WithTenant(o.ctx, o.team)
	const id = "r-stopped"
	storetest.FinishedRun(t, o.runs, tctx, id, "wf")
	o.blobs.refusing.Store(true)
	gone, err := o.purger.deleteRun(tctx, id)
	if err == nil || gone {
		t.Fatalf("fixture: the step meant to stop part-way = (%v, %v), want the blob's refusal", gone, err)
	}
	if !cleanupPending(t, o, id) {
		t.Fatal("fixture: the stopped deletion's cleanup is not pending")
	}

	gone, err = o.purger.deleteRun(tctx, id)
	if err != nil || !gone {
		t.Fatalf("the step on the stopped deletion = (%v, %v), want the run reported deleted", gone, err)
	}
	if cleanupPending(t, o, id) {
		t.Fatal("the step left the stopped deletion's cleanup pending")
	}
	if n := eventCount(t, o, id); n != 0 {
		t.Fatalf("the finished deletion left %d event(s) of the run, want none", n)
	}
	gone, err = o.purger.deleteRun(tctx, id)
	if err != nil || gone {
		t.Fatalf("the step on the complete tombstone = (%v, %v), want (false, nil)", gone, err)
	}
}

// TestPurgeStep_Mongo_RemovesNoSuccessorBornAfterTheDoorsRefusal: on the
// real Mongo run store, the door reports the tombstone and, before the step's
// decided delete, the prune reaps it and a running run is born under the ID.
// The step makes no DeleteRun call, the decided delete refuses, and the
// successor keeps its record.
func TestPurgeStep_Mongo_RemovesNoSuccessorBornAfterTheDoorsRefusal(t *testing.T) {
	o := newOddRecordOrg(t)
	tctx := store.WithTenant(o.ctx, o.team)
	const id = "r-successor"
	storetest.FinishedRun(t, o.runs, tctx, id, "wf")
	if err := o.runs.DeleteRun(tctx, id); err != nil {
		t.Fatal(err)
	}
	runs := &decidedHookMongoStore{Store: o.runs}
	runs.window.Arm(func() {
		if reaped, err := o.runs.PruneDeletionMarkers(tctx, time.Now().Add(time.Hour)); err != nil || reaped != 1 {
			t.Fatalf("fixture: PruneDeletionMarkers = (%d, %v), want the one tombstone reaped", reaped, err)
		}
		if _, err := o.runs.CreateRun(tctx, id, storetest.SuccessorWorkflow, nil); err != nil {
			t.Fatalf("fixture: the birth under the reaped ID = %v", err)
		}
		if err := o.runs.UpdateRunStatus(tctx, id, store.RunStatusRunning, ""); err != nil {
			t.Fatal(err)
		}
		if _, err := o.runs.AppendEvent(tctx, id, store.Event{Type: store.EventNodeStarted, Timestamp: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
	})
	p := &Purger{Runs: runs}

	gone, derr := p.deleteRun(tctx, id)
	r, err := o.runs.LoadRun(tctx, id)
	if err != nil {
		t.Fatalf("the successor does not load after the refused step: %v", err)
	}
	if r.WorkflowName != storetest.SuccessorWorkflow {
		t.Fatalf("run %s is %q, want the successor", id, r.WorkflowName)
	}
	if r.Status != store.RunStatusRunning {
		t.Fatalf("the successor's status after the refused step = %s, want running", r.Status)
	}
	if n := eventCount(t, o, id); n != 1 {
		t.Fatalf("the successor's events after the refused step = %d, want 1", n)
	}
	if derr != nil || gone {
		t.Fatalf("the step over a successor born after the door's refusal = (%v, %v), want (false, nil)", gone, derr)
	}
	if runs.Deletes != 0 {
		t.Fatalf("the step made %d DeleteRun call(s) after the door's refusal", runs.Deletes)
	}
	if runs.Decided != 1 {
		t.Fatalf("the step made %d decided delete(s), want 1", runs.Decided)
	}
}

// TestPurgeOrg_Mongo_AHeldCleanupWithholdsThePass: the door serves the run
// live, and before the step's bound DeleteRun another delete plants the
// tombstone and stops part-way, and a decided retry claims its cleanup and is
// still sweeping it. The step sweeps nothing and fails with
// store.ErrRunDeletionHeld: the pass is withheld — no deletion counted, no
// Mongo row swept, no cascade — instead of reporting a run deleted whose
// objects still stand. Once the holder finished the cleanup, the next pass
// purges the org: a held cleanup keeps it pending for one pass, not for good.
func TestPurgeOrg_Mongo_AHeldCleanupWithholdsThePass(t *testing.T) {
	o := newOddRecordOrg(t)
	tctx := store.WithTenant(o.ctx, o.team)
	const id = "r-held"
	storetest.FinishedRun(t, o.runs, tctx, id, "wf")
	before := eventCount(t, o, id)
	if before == 0 {
		t.Fatalf("fixture: run %s has no event", id)
	}
	runs := &decidedHookMongoStore{Store: o.runs}
	heldAt := time.Now().UTC().Truncate(time.Millisecond)
	var fixtureErr error
	runs.window.Arm(func() {
		o.blobs.refusing.Store(true)
		if err := o.runs.DeleteRun(tctx, id); err == nil {
			fixtureErr = errors.New("the delete meant to stop part-way completed")
			return
		}
		_, fixtureErr = o.runs.DB().Collection("runs").UpdateOne(tctx, bson.M{"_id": id}, bson.M{"$set": bson.M{"value_cleanup_claimed_at": heldAt, "value_cleanup_renewed_at": heldAt}})
	})
	o.purger.Runs = runs

	deleted, err := o.purger.PurgeOrg(o.ctx, "org-odd")
	if fixtureErr != nil {
		t.Fatalf("fixture: %v", fixtureErr)
	}
	if runs.Deletes != 1 || runs.Decided != 0 {
		t.Fatalf("fixture: the pass made %d DeleteRun and %d decided delete call(s), want the bound DeleteRun alone", runs.Deletes, runs.Decided)
	}
	if !errors.Is(err, store.ErrRunDeletionHeld) || deleted != 0 {
		t.Fatalf("the pass whose run delete met a held cleanup = (%d, %v), want (0, %v): the pass is withheld", deleted, err, store.ErrRunDeletionHeld)
	}
	if o.cascaded {
		t.Fatal("the withheld pass ran the identity cascade")
	}
	if !cleanupPending(t, o, id) {
		t.Fatal("the withheld pass left no pending cleanup: the holder's sweep was taken from it")
	}
	if n := eventCount(t, o, id); n != before {
		t.Fatalf("the withheld pass left %d of the run's %d event(s), want all: its Mongo sweep is withheld", n, before)
	}

	// The holder finishes: its claim is given back and a decided delete
	// completes the cleanup.
	if _, err := o.runs.DB().Collection("runs").UpdateOne(tctx, bson.M{"_id": id}, bson.M{"$unset": bson.M{"value_cleanup_claimed_at": "", "value_cleanup_renewed_at": ""}}); err != nil {
		t.Fatal(err)
	}
	if finished, err := o.runs.DeleteDecidedRun(tctx, id); err != nil || !finished {
		t.Fatalf("fixture: the holder's decided delete = (%v, %v), want the cleanup finished", finished, err)
	}
	if _, err := o.purger.PurgeOrg(o.ctx, "org-odd"); err != nil {
		t.Fatalf("the pass after the holder finished = %v, want the org purged", err)
	}
	if !o.cascaded {
		t.Fatal("the pass after the holder finished did not run the identity cascade")
	}
}
