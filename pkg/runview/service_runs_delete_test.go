package runview

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/blob"
	mongostore "github.com/iterion-cloud/iterion/pkg/store/mongo"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

// A delete tombstone is read everywhere as PROOF the run is gone (the
// board launch authorities admit a fresh run on it) — so deleting a run
// that is still ALIVE must be refused at the one choke both the HTTP
// handler and the MCP/CLI escape hatch cross. The studio only disabled
// the button; the API accepted it.
func TestDeleteRunCtx_RefusesALiveRun(t *testing.T) {
	dir := t.TempDir()
	rs, err := store.New(dir, store.WithLogger(iterlog.Nop()))
	if err != nil {
		t.Fatal(err)
	}
	svc := &Service{store: rs}
	ctx := context.Background()
	mk := func(id string, status store.RunStatus) {
		t.Helper()
		if _, err := rs.CreateRun(ctx, id, "wf", nil); err != nil {
			t.Fatal(err)
		}
		r, _ := rs.LoadRun(ctx, id)
		r.Status = status
		if err := rs.SaveRun(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	for _, alive := range []store.RunStatus{
		store.RunStatusRunning, store.RunStatusQueued,
		store.RunStatusPausedWaitingHuman, store.RunStatusPausedOperator,
	} {
		id := "run-" + string(alive)
		mk(id, alive)
		err := svc.DeleteRunCtx(ctx, id)
		if err == nil {
			t.Fatalf("deleted a %s run — its tombstone lets a second run launch while the engine keeps burning", alive)
		}
		if !strings.Contains(err.Error(), "cancel it first") {
			t.Fatalf("refused for the wrong reason: %v", err)
		}
	}
	// Terminal runs stay deletable — the guard must not close the
	// documented cleanup path.
	mk("run-done", store.RunStatusFinished)
	if err := svc.DeleteRunCtx(ctx, "run-done"); err != nil {
		t.Fatalf("a finished run must stay deletable: %v", err)
	}
}

// requireStands fails unless stat finds path.
func requireStands(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("%s is gone: %v", path, err)
	}
}

// requireGone fails unless path does not exist.
func requireGone(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("%s stands (stat err=%v), want it gone", path, err)
	}
}

// TestDeleteRunCtx_FinishesAStoppedDeletion: a delete that stopped part-way —
// a read-only entry refuses the store's removal, and the marker stands beside
// run.json — is answered ErrRunDeleted by the read door. The retry finishes
// the removal through the store's decided-only delete and answers as the
// finished delete answers (nil, which the HTTP layer maps to 204 and its
// audit row), while the entry still refuses it answers the removal's own
// error, and a repeat of the finished deletion answers ErrRunDeleted.
func TestDeleteRunCtx_FinishesAStoppedDeletion(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permissions do not bind root")
	}
	rs, err := store.New(t.TempDir(), store.WithLogger(iterlog.Nop()))
	if err != nil {
		t.Fatal(err)
	}
	svc := &Service{store: rs}
	ctx := context.Background()
	storetest.FinishedRun(t, rs, ctx, "r", "wf")
	dir := filepath.Join(rs.Root(), "runs", "r")
	record, events, marker := filepath.Join(dir, "run.json"), filepath.Join(dir, "events.jsonl"), filepath.Join(dir, ".deleted")
	// artifacts/ sorts before events.jsonl and run.json: its removal is
	// refused first, and the record stays beside the marker.
	stuck := filepath.Join(dir, "artifacts", "stuck")
	if err := os.MkdirAll(stuck, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// The finished deletion removes the entry; a run that stopped
		// earlier leaves it, writable again for the scratch directory's own
		// removal.
		if err := os.Chmod(stuck, 0o755); err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("restore the permissions of %s: %v", stuck, err)
		}
	})
	if err := os.WriteFile(filepath.Join(stuck, "node.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(stuck, 0o555); err != nil {
		t.Fatal(err)
	}

	err = svc.DeleteRunCtx(ctx, "r")
	if !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("the first delete, stopped by a read-only entry = %v, want the entry's refusal", err)
	}
	requireStands(t, marker)
	requireStands(t, record)
	requireStands(t, events)

	err = svc.DeleteRunCtx(ctx, "r")
	if !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("the retried delete while the entry still refuses = %v, want the entry's refusal, as the first delete answered", err)
	}
	requireStands(t, record)

	if err := os.Chmod(stuck, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := svc.DeleteRunCtx(ctx, "r"); err != nil {
		t.Fatalf("the retried delete once the entry can be removed = %v, want it to finish the deletion", err)
	}
	requireGone(t, record)
	requireGone(t, events)
	requireGone(t, filepath.Join(dir, "artifacts"))
	requireStands(t, marker)

	err = svc.DeleteRunCtx(ctx, "r")
	if !errors.Is(err, store.ErrRunDeleted) {
		t.Fatalf("a repeat delete of the finished deletion = %v, want ErrRunDeleted", err)
	}
}

// TestDeleteRunCtx_RemovesNoSuccessorBornAfterTheDoorsRefusal: the door
// refuses a deleted run, and before the service's next step the prune reaps
// the tombstone and a running run is born under the ID. The retry makes no
// DeleteRun call — the store delete under the caller's context would remove
// the successor — and the decided delete refuses with ErrRunNotFound: the
// successor keeps its record, its status, its event and its artifact.
func TestDeleteRunCtx_RemovesNoSuccessorBornAfterTheDoorsRefusal(t *testing.T) {
	ctx := context.Background()
	rs, err := store.New(t.TempDir(), store.WithLogger(iterlog.Nop()))
	if err != nil {
		t.Fatal(err)
	}
	hooked := &storetest.HookedDeleteStore{FilesystemRunStore: rs}
	svc := &Service{store: hooked}
	storetest.FinishedRun(t, rs, ctx, "r", "wf")
	if err := rs.DeleteRun(ctx, "r"); err != nil {
		t.Fatal(err)
	}
	hooked.BeforeDelete = func() { storetest.ReapAndBear(t, rs, ctx, "r") }

	err = svc.DeleteRunCtx(ctx, "r")
	storetest.RequireSuccessorIntact(t, rs, ctx, "r")
	requireGone(t, filepath.Join(rs.Root(), "runs", "r", ".deleted"))
	if !errors.Is(err, store.ErrRunNotFound) {
		t.Fatalf("the retried delete over a successor born after the door's refusal = %v, want a refusal wrapping ErrRunNotFound", err)
	}
	if hooked.Deletes != 0 {
		t.Fatalf("the service made %d DeleteRun call(s) after the door's refusal", hooked.Deletes)
	}
	if hooked.Decided != 1 {
		t.Fatalf("the service made %d decided delete(s), want 1", hooked.Decided)
	}
	// The successor is a live run to the service: its delete is refused by
	// the lifecycle guard, as any running run's is.
	if err := svc.DeleteRunCtx(ctx, "r"); !errors.Is(err, store.ErrRunNotDeletable) {
		t.Fatalf("the delete of the running successor = %v, want ErrRunNotDeletable", err)
	}
}

// TestDeleteRunCtx_PlantsNoTombstoneOnAFreedID: the same window on an ID the
// prune just freed. The retry is refused with ErrRunNotFound and writes
// nothing: no fresh marker stands under the ID, and a birth under it
// succeeds afterwards.
func TestDeleteRunCtx_PlantsNoTombstoneOnAFreedID(t *testing.T) {
	ctx := context.Background()
	rs, err := store.New(t.TempDir(), store.WithLogger(iterlog.Nop()))
	if err != nil {
		t.Fatal(err)
	}
	hooked := &storetest.HookedDeleteStore{FilesystemRunStore: rs}
	svc := &Service{store: hooked}
	storetest.FinishedRun(t, rs, ctx, "r", "wf")
	if err := rs.DeleteRun(ctx, "r"); err != nil {
		t.Fatal(err)
	}
	reaped := false
	hooked.BeforeDelete = func() {
		n, err := rs.PruneDeletionMarkers(ctx, time.Now().Add(time.Hour))
		if err != nil || n != 1 {
			t.Fatalf("fixture: PruneDeletionMarkers = (%d, %v), want the one tombstone reaped", n, err)
		}
		reaped = true
	}

	err = svc.DeleteRunCtx(ctx, "r")
	if !reaped {
		t.Fatal("fixture: the prune never ran inside the window")
	}
	requireGone(t, filepath.Join(rs.Root(), "runs", "r", ".deleted"))
	if _, createErr := rs.CreateRun(ctx, "r", "wf", nil); createErr != nil {
		t.Fatalf("the birth under the freed ID after the refused retry: %v", createErr)
	}
	if !errors.Is(err, store.ErrRunNotFound) {
		t.Fatalf("the retried delete on an ID the prune just freed = %v, want a refusal wrapping ErrRunNotFound", err)
	}
	if hooked.Deletes != 0 {
		t.Fatalf("the service made %d DeleteRun call(s) after the door's refusal", hooked.Deletes)
	}
	if hooked.Decided != 1 {
		t.Fatalf("the service made %d decided delete(s), want 1", hooked.Decided)
	}
}

// TestDeleteRunCtx_RepeatDeleteOfADeletedRunAnswersDeleted: a repeat delete
// of a fully deleted run asks the decided delete, which has nothing to
// finish, and answers the door's ErrRunDeleted: the tombstone stands as it
// was, and the service reports no deletion.
func TestDeleteRunCtx_RepeatDeleteOfADeletedRunAnswersDeleted(t *testing.T) {
	ctx := context.Background()
	rs, err := store.New(t.TempDir(), store.WithLogger(iterlog.Nop()))
	if err != nil {
		t.Fatal(err)
	}
	hooked := &storetest.HookedDeleteStore{FilesystemRunStore: rs}
	svc := &Service{store: hooked}
	storetest.FinishedRun(t, rs, ctx, "r", "wf")
	if err := svc.DeleteRunCtx(ctx, "r"); err != nil {
		t.Fatalf("the first delete = %v, want nil", err)
	}
	marker := filepath.Join(rs.Root(), "runs", "r", ".deleted")
	written, err := os.ReadFile(marker)
	if err != nil {
		t.Fatal(err)
	}

	err = svc.DeleteRunCtx(ctx, "r")
	if hooked.Deletes != 1 {
		t.Fatalf("the service made %d DeleteRun call(s) in all, want the first delete's alone", hooked.Deletes)
	}
	if hooked.Decided != 1 {
		t.Fatalf("the service made %d decided delete(s), want 1", hooked.Decided)
	}
	if !errors.Is(err, store.ErrRunDeleted) {
		t.Fatalf("a repeat delete of a fully deleted run = %v, want ErrRunDeleted", err)
	}
	if after, err := os.ReadFile(marker); err != nil || string(after) != string(written) {
		t.Fatalf("the repeat delete rewrote the tombstone (%q -> %q, %v)", written, after, err)
	}
	entries, err := os.ReadDir(filepath.Join(rs.Root(), "runs", "r"))
	if err != nil || len(entries) != 1 || entries[0].Name() != ".deleted" {
		t.Fatalf("the tombstone's entries after the repeat delete = %v (%v), want the marker alone", entries, err)
	}
}

// bareDeleteStore is a store that finishes no decided deletion: it serves the
// read door and DeleteRun, and implements neither store.DecidedRunDeleter
// nor Unwrap. It counts the DeleteRun calls.
type bareDeleteStore struct {
	store.RunStore
	fs   *store.FilesystemRunStore
	bare int
}

func (s *bareDeleteStore) ObserveRunDataHeader(ctx context.Context, id string) (store.RunDataHeader, error) {
	return s.fs.ObserveRunDataHeader(ctx, id)
}

func (s *bareDeleteStore) DeleteRun(ctx context.Context, id string) error {
	s.bare++
	return s.fs.DeleteRun(ctx, id)
}

// TestDeleteRunCtx_RefusesAStoreThatFinishesNoDecidedDeletion: on a store
// without the decided-only delete the retry is refused, typed
// (ErrRunDataCapability), and never falls back to DeleteRun under the
// caller's context: the stopped deletion stands as it was.
func TestDeleteRunCtx_RefusesAStoreThatFinishesNoDecidedDeletion(t *testing.T) {
	ctx := context.Background()
	rs, err := store.New(t.TempDir(), store.WithLogger(iterlog.Nop()))
	if err != nil {
		t.Fatal(err)
	}
	bare := &bareDeleteStore{RunStore: rs, fs: rs}
	svc := &Service{store: bare}
	storetest.FinishedRun(t, rs, ctx, "r", "wf")
	dir := filepath.Join(rs.Root(), "runs", "r")
	if err := os.WriteFile(filepath.Join(dir, ".deleted"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	err = svc.DeleteRunCtx(ctx, "r")
	if !errors.Is(err, store.ErrRunDataCapability) {
		t.Fatalf("the retried delete on a store that finishes no decided deletion = %v, want ErrRunDataCapability", err)
	}
	if bare.bare != 0 {
		t.Fatalf("the service made %d DeleteRun call(s) on a store that finishes no decided deletion", bare.bare)
	}
	requireStands(t, filepath.Join(dir, "run.json"))
}

// stoppedAttachmentsBlob is the Mongo store's blob client with its
// attachment sweep refused while armed: a delete that meets the refusal
// stops after its tombstone transaction.
type stoppedAttachmentsBlob struct {
	snapshotExactBlob
	refusing atomic.Bool
}

func (b *stoppedAttachmentsBlob) RunObjectsForFormat(int) (blob.RunObjects, error) { return b, nil }

func (b *stoppedAttachmentsBlob) RunObjectsForScope(store.IncarnationDataScope) (blob.RunObjects, error) {
	return b, nil
}

func (b *stoppedAttachmentsBlob) ArtifactsForScope(store.IncarnationDataScope) (blob.ArtifactObjects, error) {
	return b, nil
}

func (b *stoppedAttachmentsBlob) DeleteRunAttachments(ctx context.Context, runID string) error {
	if b.refusing.CompareAndSwap(true, false) {
		return errors.New("stoppedAttachmentsBlob: the attachment sweep was refused")
	}
	return b.snapshotExactBlob.DeleteRunAttachments(ctx, runID)
}

// mongoCleanupPending reads the tombstone's cleanup state as the store
// records it.
func mongoCleanupPending(t *testing.T, s *mongostore.Store, ctx context.Context, id string) bool {
	t.Helper()
	raw, err := s.DB().Collection("runs").FindOne(ctx, bson.M{"_id": id}).Raw()
	if err != nil {
		t.Fatal(err)
	}
	pending, ok := raw.Lookup("value_cleanup_pending").BooleanOK()
	if !ok {
		t.Fatalf("fixture: %s records no cleanup state (%v)", id, raw)
	}
	return pending
}

// TestDeleteRunCtx_MongoFinishesAStoppedDeletion is the Mongo twin of
// TestDeleteRunCtx_FinishesAStoppedDeletion: a delete that stopped after its
// tombstone transaction (the blob backend refused the attachment sweep)
// leaves the cleanup pending, and the door answers ErrRunDeleted. The retry
// finishes the deletion through the store's decided-only delete: the cleanup
// completes, the answer is the finished delete's, and the next repeat
// answers ErrRunDeleted. It needs ITERION_TEST_MONGO_URI, and no CI job
// selects it or the row below: the mongo-conformance job's runview step
// names three other rows. The rows that job runs on this path are the
// handler-level Mongo twins in pkg/server (TestHandleDeleteRun_Mongo…).
func TestDeleteRunCtx_MongoFinishesAStoppedDeletion(t *testing.T) {
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("ITERION_TEST_MONGO_URI not set")
	}
	ctx := store.WithIdentity(t.Context(), "decided-tenant", "owner")
	blobs := &stoppedAttachmentsBlob{}
	s, err := mongostore.New(ctx, mongostore.Config{URI: uri, Database: "runview_decided_" + bson.NewObjectID().Hex(), Blob: blobs, RunFilesScratchDir: filepath.Join(t.TempDir(), "scratch")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		c, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = s.DB().Drop(c)
		_ = s.Close(c)
	})
	svc := &Service{store: s}
	storetest.FinishedRun(t, s, ctx, "r", "wf")

	blobs.refusing.Store(true)
	err = svc.DeleteRunCtx(ctx, "r")
	if err == nil {
		t.Fatal("fixture: the delete meant to stop part-way completed")
	}
	if !mongoCleanupPending(t, s, ctx, "r") {
		t.Fatal("fixture: the stopped delete's cleanup is not pending")
	}
	if _, _, err := store.ObserveRun(ctx, s, "r"); !errors.Is(err, store.ErrRunDeleted) {
		t.Fatalf("fixture premise: the read door answers %v on the stopped deletion, want ErrRunDeleted", err)
	}

	if err := svc.DeleteRunCtx(ctx, "r"); err != nil {
		t.Fatalf("the retried delete on the stopped deletion = %v, want it finished (nil)", err)
	}
	if mongoCleanupPending(t, s, ctx, "r") {
		t.Fatal("the retried delete left the cleanup pending")
	}
	if n, err := s.DB().Collection("events").CountDocuments(ctx, bson.M{"run_id": "r"}); err != nil || n != 0 {
		t.Fatalf("the finished deletion left %d event(s) of the run (%v), want none", n, err)
	}
	err = svc.DeleteRunCtx(ctx, "r")
	if !errors.Is(err, store.ErrRunDeleted) {
		t.Fatalf("a repeat delete of the finished deletion = %v, want ErrRunDeleted", err)
	}
}

// mongoDecidedHookStore is the Mongo store with a hook inside the window
// between the read door's refusal and the service's next delete — the decided
// delete, or a DeleteRun it must not make — counting each.
type mongoDecidedHookStore struct {
	*mongostore.Store
	hook    func()
	Decided int
	Deletes int
}

func (s *mongoDecidedHookStore) DeleteDecidedRun(ctx context.Context, id string) (bool, error) {
	s.Decided++
	s.beforeDelete()
	return s.Store.DeleteDecidedRun(ctx, id)
}

func (s *mongoDecidedHookStore) DeleteRun(ctx context.Context, id string) error {
	s.Deletes++
	s.beforeDelete()
	return s.Store.DeleteRun(ctx, id)
}

// beforeDelete runs the hook, once: before the first delete the service
// asks after the door's refusal.
func (s *mongoDecidedHookStore) beforeDelete() {
	if s.hook != nil {
		hook := s.hook
		s.hook = nil
		hook()
	}
}

// TestDeleteRunCtx_MongoRemovesNoSuccessorBornAfterTheDoorsRefusal is the
// Mongo twin of TestDeleteRunCtx_RemovesNoSuccessorBornAfterTheDoorsRefusal:
// the door refuses the tombstone, the prune reaps it and a running run is
// born under the ID before the service's next step. The retry makes no
// DeleteRun call and is refused with ErrRunNotFound; the successor keeps its
// record, its status and its event.
func TestDeleteRunCtx_MongoRemovesNoSuccessorBornAfterTheDoorsRefusal(t *testing.T) {
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("ITERION_TEST_MONGO_URI not set")
	}
	ctx := store.WithIdentity(t.Context(), "decided-tenant", "owner")
	s, err := mongostore.New(ctx, mongostore.Config{URI: uri, Database: "runview_decided_" + bson.NewObjectID().Hex(), Blob: snapshotExactBlob{}, RunFilesScratchDir: filepath.Join(t.TempDir(), "scratch")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		c, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = s.DB().Drop(c)
		_ = s.Close(c)
	})
	hooked := &mongoDecidedHookStore{Store: s}
	svc := &Service{store: hooked}
	storetest.FinishedRun(t, s, ctx, "r", "wf")
	if err := s.DeleteRun(ctx, "r"); err != nil {
		t.Fatal(err)
	}
	hooked.hook = func() {
		if reaped, err := s.PruneDeletionMarkers(ctx, time.Now().Add(time.Hour)); err != nil || reaped != 1 {
			t.Fatalf("fixture: PruneDeletionMarkers = (%d, %v), want the one tombstone reaped", reaped, err)
		}
		if _, err := s.CreateRun(ctx, "r", "wf-successor", nil); err != nil {
			t.Fatalf("fixture: the birth under the reaped ID = %v", err)
		}
		if err := s.UpdateRunStatus(ctx, "r", store.RunStatusRunning, ""); err != nil {
			t.Fatal(err)
		}
		if _, err := s.AppendEvent(ctx, "r", store.Event{Type: store.EventNodeStarted, Timestamp: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
	}

	derr := svc.DeleteRunCtx(ctx, "r")
	r, err := s.LoadRun(ctx, "r")
	if err != nil {
		t.Fatalf("the successor does not load after the refused retry: %v", err)
	}
	if r.WorkflowName != "wf-successor" {
		t.Fatalf("run r is %q, want the successor", r.WorkflowName)
	}
	if r.Status != store.RunStatusRunning {
		t.Fatalf("the successor's status after the refused retry = %s, want running", r.Status)
	}
	if events, err := s.LoadEvents(ctx, "r"); err != nil || len(events) != 1 {
		t.Fatalf("the successor's events after the refused retry = %d, %v; want 1, nil", len(events), err)
	}
	if !errors.Is(derr, store.ErrRunNotFound) {
		t.Fatalf("the retried delete over a successor born after the door's refusal = %v, want a refusal wrapping ErrRunNotFound", derr)
	}
	if hooked.Deletes != 0 {
		t.Fatalf("the service made %d DeleteRun call(s) after the door's refusal", hooked.Deletes)
	}
	if hooked.Decided != 1 {
		t.Fatalf("the service made %d decided delete(s), want 1", hooked.Decided)
	}
	if err := svc.DeleteRunCtx(ctx, "r"); !errors.Is(err, store.ErrRunNotDeletable) {
		t.Fatalf("the delete of the running successor = %v, want ErrRunNotDeletable", err)
	}
}
