package mongo

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// finishedMongoRun seeds a finished run with one event.
func finishedMongoRun(t *testing.T, s *Store, ctx context.Context, id string) *store.Run {
	t.Helper()
	r, err := s.CreateRun(ctx, id, "wf", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendEvent(ctx, id, store.Event{Type: store.EventNodeStarted, Timestamp: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateRunStatus(ctx, id, store.RunStatusFinished, ""); err != nil {
		t.Fatal(err)
	}
	return r
}

// requireDoorRefusesDeleted states the premise of every row: the read door
// refuses the run as deleted, with no binding to carry.
func requireDoorRefusesDeleted(t *testing.T, ctx context.Context, s *Store, id string) {
	t.Helper()
	if _, _, err := store.ObserveRun(ctx, s, id); !errors.Is(err, store.ErrRunDeleted) {
		t.Fatalf("fixture premise: the read door answers %v on %s, want %v", err, id, store.ErrRunDeleted)
	}
}

// requireCleanupState reads the tombstone's cleanup state as the store
// records it: pending, or completed.
func requireCleanupState(t *testing.T, s *Store, ctx context.Context, id string, pending bool) {
	t.Helper()
	state, err := s.runs.FindOne(ctx, bson.M{"_id": id}).Raw()
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := state.Lookup(valueCleanupPendingField).BooleanOK(); !ok || v != pending {
		t.Fatalf("%s records %s = %v, want %v", id, valueCleanupPendingField, state.Lookup(valueCleanupPendingField), pending)
	}
}

// eventCount is the number of the run's event documents.
func eventCount(t *testing.T, s *Store, ctx context.Context, id string) int64 {
	t.Helper()
	n, err := s.db.Collection("events").CountDocuments(ctx, bson.M{"run_id": id})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// TestDecidedDeleteMongoFinishesAStoppedDeletion: a delete that stopped after
// its tombstone transaction (its attachment sweep refused) leaves the cleanup
// pending. The read door refuses the run; the decided delete finishes the
// deletion — the sweep of the run's side tables and the completion under the
// tombstone's own deleted_at — reports it finished, and finds nothing left
// on the next call. A complete tombstone is left byte for byte as it stands.
func TestDecidedDeleteMongoFinishesAStoppedDeletion(t *testing.T) {
	s, ctx := valueFormatMongo(t, true)
	const id = "decided-stopped"
	finishedMongoRun(t, s, ctx, id)
	stageStoppedMongoDeletion(ctx, t, s, id)
	requireDoorRefusesDeleted(t, ctx, s, id)
	requireCleanupState(t, s, ctx, id, true)
	if n := eventCount(t, s, ctx, id); n != 1 {
		t.Fatalf("fixture premise: the stopped deletion holds %d event(s), want the one it did not reach", n)
	}

	finished, err := s.DeleteDecidedRun(ctx, id)
	if err != nil || !finished {
		t.Fatalf("DeleteDecidedRun on the stopped deletion = (%v, %v), want it finished", finished, err)
	}
	requireCleanupState(t, s, ctx, id, false)
	if n := eventCount(t, s, ctx, id); n != 0 {
		t.Fatalf("the finished deletion left %d event(s) of the run, want none", n)
	}
	tombstone := rawRun(t, s, ctx, id)

	finished, err = s.DeleteDecidedRun(ctx, id)
	if err != nil || finished {
		t.Fatalf("DeleteDecidedRun on the complete tombstone = (%v, %v), want (false, nil): nothing to finish", finished, err)
	}
	if after := rawRun(t, s, ctx, id); !bytes.Equal(after, tombstone) {
		t.Fatalf("the complete tombstone was rewritten:\n%v\nwas\n%v", after, tombstone)
	}
	if _, err := s.LoadRun(ctx, id); !errors.Is(err, store.ErrRunDeleted) {
		t.Fatalf("LoadRun after the decided delete = %v, want the tombstone's ErrRunDeleted", err)
	}
}

// reapAndBear removes id's tombstone through the store's own prune and births
// a run under the ID again, with one event: what happens in the window
// between the door's refusal and a caller's next step. It returns the
// successor.
func reapAndBear(t *testing.T, s *Store, ctx context.Context, id string) *store.Run {
	t.Helper()
	reaped, err := s.PruneDeletionMarkers(ctx, time.Now().Add(time.Hour))
	if err != nil || reaped != 1 {
		t.Fatalf("fixture: PruneDeletionMarkers = (%d, %v), want the one tombstone reaped", reaped, err)
	}
	b, err := s.CreateRun(ctx, id, "wf-successor", nil)
	if err != nil {
		t.Fatalf("fixture: the birth under the reaped ID = %v", err)
	}
	if _, err := s.AppendEvent(ctx, id, store.Event{Type: store.EventNodeStarted, Timestamp: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	return b
}

// requireSuccessorIntact requires id to hold the successor born as birth with
// its document and its one event.
func requireSuccessorIntact(t *testing.T, s *Store, ctx context.Context, id, birth string, document bson.Raw) {
	t.Helper()
	if after := rawRun(t, s, ctx, id); !bytes.Equal(after, document) {
		t.Fatalf("the successor's document was rewritten:\n%v\nwas\n%v", after, document)
	}
	r, err := s.LoadRun(ctx, id)
	if err != nil {
		t.Fatalf("the successor does not load after the refused decided delete: %v", err)
	}
	if r.BirthID != birth || r.WorkflowName != "wf-successor" {
		t.Fatalf("%s holds %+v after the refused decided delete, want the successor", id, r)
	}
	if events, err := s.LoadEvents(ctx, id); err != nil || len(events) != 1 {
		t.Fatalf("the successor's events after the refused decided delete = %d, %v; want 1, nil", len(events), err)
	}
}

// requireRefusedDecidedDelete fails unless the decided delete of id answered
// finished=false and a refusal wrapping store.ErrRunNotFound.
func requireRefusedDecidedDelete(t *testing.T, s *Store, ctx context.Context, id string) {
	t.Helper()
	finished, err := s.DeleteDecidedRun(ctx, id)
	if finished || !errors.Is(err, store.ErrRunNotFound) {
		t.Fatalf("DeleteDecidedRun on %s = (%v, %v), want (false, a refusal wrapping %v)", id, finished, err, store.ErrRunNotFound)
	}
}

// TestDecidedDeleteMongoRemovesNoSuccessorBornAfterTheDoor: the door refuses
// a deleted run, then — before the caller's decided delete, or inside the
// delete's own window, between its first read and its transaction — the prune
// reaps the tombstone and a run is born under the ID. An unbound DeleteRun
// there decides again and removes the successor; the decided delete refuses
// with ErrRunNotFound and leaves the successor's document and events alone.
func TestDecidedDeleteMongoRemovesNoSuccessorBornAfterTheDoor(t *testing.T) {
	for _, where := range []string{"before the decided delete", "inside its transaction window"} {
		t.Run(where, func(t *testing.T) {
			s, ctx := valueFormatMongo(t, true)
			const id = "decided-successor"
			finishedMongoRun(t, s, ctx, id)
			if err := s.DeleteRun(ctx, id); err != nil {
				t.Fatal(err)
			}
			requireDoorRefusesDeleted(t, ctx, s, id)
			var successor *store.Run
			var document bson.Raw
			bear := func() {
				successor = reapAndBear(t, s, ctx, id)
				document = rawRun(t, s, ctx, id)
			}
			if where == "inside its transaction window" {
				fired := false
				t.Cleanup(func() { s.beforeValueDeletionTxn = nil })
				s.beforeValueDeletionTxn = func(runID string) {
					if runID != id || fired {
						return
					}
					fired = true
					bear()
				}
			} else {
				bear()
			}
			refused, refusedErr := s.DeleteDecidedRun(ctx, id)
			if successor == nil {
				t.Fatal("fixture: the prune and the birth never ran in the window")
			}
			requireSuccessorIntact(t, s, ctx, id, successor.BirthID, document)
			if refused || !errors.Is(refusedErr, store.ErrRunNotFound) {
				t.Fatalf("DeleteDecidedRun on %s = (%v, %v), want (false, a refusal wrapping %v)", id, refused, refusedErr, store.ErrRunNotFound)
			}
		})
	}
}

// TestDecidedDeleteMongoPlantsNoTombstoneOnAFreedID: the tombstone the door
// refused is reaped before the decided delete. An unbound DeleteRun plants a
// fresh tombstone on the freed ID and holds its next birth; the decided
// delete refuses with ErrRunNotFound, writes nothing, and the ID takes a
// birth. An ID no run ever held is refused the same way.
func TestDecidedDeleteMongoPlantsNoTombstoneOnAFreedID(t *testing.T) {
	s, ctx := valueFormatMongo(t, true)
	const id = "decided-reaped"
	finishedMongoRun(t, s, ctx, id)
	if err := s.DeleteRun(ctx, id); err != nil {
		t.Fatal(err)
	}
	requireDoorRefusesDeleted(t, ctx, s, id)
	if n, err := s.runs.CountDocuments(ctx, bson.M{"_id": id}); err != nil || n != 1 {
		t.Fatalf("fixture: %d document(s) under %s before the prune (%v)", n, id, err)
	}
	if reaped, err := s.PruneDeletionMarkers(ctx, time.Now().Add(time.Hour)); err != nil || reaped != 1 {
		t.Fatalf("fixture: PruneDeletionMarkers = (%d, %v), want the one tombstone reaped", reaped, err)
	}
	requireRefusedDecidedDelete(t, s, ctx, id)
	if n, err := s.runs.CountDocuments(ctx, bson.M{"_id": id}); err != nil || n != 0 {
		t.Fatalf("documents under the reaped ID after the refused decided delete = %d (%v), want none: no tombstone was planted", n, err)
	}
	if _, err := s.CreateRun(ctx, id, "wf", nil); err != nil {
		t.Fatalf("the birth under the reaped ID after the refused decided delete: %v", err)
	}

	const never = "decided-never"
	requireRefusedDecidedDelete(t, s, ctx, never)
	if n, err := s.runs.CountDocuments(ctx, bson.M{"_id": never}); err != nil || n != 0 {
		t.Fatalf("documents under an ID the decided delete was refused on = %d (%v), want none", n, err)
	}
	if _, err := s.CreateRun(ctx, never, "wf", nil); err != nil {
		t.Fatalf("the birth under an ID the decided delete was refused on: %v", err)
	}
}

// TestDecidedDeleteMongoRefusesALiveRun: a run that holds its ID with no
// tombstone is no decided deletion. The call is refused with ErrRunNotFound
// before any write: the document and the events stand as they were.
func TestDecidedDeleteMongoRefusesALiveRun(t *testing.T) {
	s, ctx := valueFormatMongo(t, true)
	const id = "decided-live"
	finishedMongoRun(t, s, ctx, id)
	before := rawRun(t, s, ctx, id)
	requireRefusedDecidedDelete(t, s, ctx, id)
	if after := rawRun(t, s, ctx, id); !bytes.Equal(after, before) {
		t.Fatalf("the live run's document was rewritten:\n%v\nwas\n%v", after, before)
	}
	if n := eventCount(t, s, ctx, id); n != 1 {
		t.Fatalf("the live run's events after the refused decided delete = %d, want 1", n)
	}
	if _, err := s.LoadRun(ctx, id); err != nil {
		t.Fatalf("the live run does not load after the refused decided delete: %v", err)
	}
}
