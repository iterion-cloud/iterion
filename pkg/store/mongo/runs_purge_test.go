package mongo

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/iterion-cloud/iterion/pkg/internal/mongotest"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/blob"
)

// The org purge's listing feeds a delete loop: without a tenant in the
// context it is refused before any query, rather than answering every run of
// every tenant.
func TestListRunIDsForPurge_RefusesAnUnscopedContext(t *testing.T) {
	s := &Store{}
	ids, err := s.ListRunIDsForPurge(context.Background())
	if err == nil || !strings.Contains(err.Error(), "no tenant") {
		t.Fatalf("ListRunIDsForPurge without a tenant = (%v, %v), want a refusal", ids, err)
	}
}

// TestListRunIDsForPurge_Mongo: the listing answers the tenant's live runs
// only — another tenant's run and a deleted (tombstoned) run are absent — and
// DeleteRun takes a run's bundle snapshots out of the bucket with its
// canonical IR. Gated on ITERION_TEST_MONGO_URI like the conformance suite.
func TestListRunIDsForPurge_Mongo(t *testing.T) {
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("ITERION_TEST_MONGO_URI not set; skipping Mongo purge listing")
	}
	ctx, cancel := mongotest.Ctx(t)
	defer cancel()
	b := newInMemoryBlob()
	s, err := New(ctx, Config{URI: uri, Database: "iterion_purge_list_" + bsonNonce(t), Blob: b})
	if err != nil {
		t.Fatalf("mongo New: %v", err)
	}
	t.Cleanup(func() {
		drop, dropCancel := mongotest.TeardownCtx()
		defer dropCancel()
		_ = s.db.Drop(drop)
		_ = s.Close(drop)
	})
	ta := store.WithTenant(ctx, "tenant-a")
	tb := store.WithTenant(ctx, "tenant-b")
	for _, id := range []string{"run-a1", "run-a2", "run-a3"} {
		if _, err := s.CreateRun(ta, id, "wf", nil); err != nil {
			t.Fatalf("CreateRun %s: %v", id, err)
		}
	}
	if _, err := s.CreateRun(tb, "run-b1", "wf", nil); err != nil {
		t.Fatalf("CreateRun run-b1: %v", err)
	}
	if _, err := s.PutIRBlob(ctx, "run-a3", []byte(`{"ir":1}`)); err != nil {
		t.Fatalf("PutIRBlob: %v", err)
	}
	if _, err := s.PutIRBlob(ctx, "run-a3-bundle-d1", []byte(`{"snapshot":1}`)); err != nil {
		t.Fatalf("PutIRBlob snapshot: %v", err)
	}
	program := []byte(`{"ir":"content-addressed"}`)
	contentID, err := store.IRContentLogicalID("run-a3", queue.IRDigest(program), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.PutIRBlob(ctx, contentID, program); err != nil {
		t.Fatalf("PutIRBlob content id: %v", err)
	}
	if err := s.DeleteRun(ta, "run-a3"); err != nil {
		t.Fatalf("DeleteRun: %v", err)
	}
	for _, name := range []string{"run-a3", "run-a3-bundle-d1", contentID} {
		key, err := blob.IRBlobKey(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := b.GetIRBlob(ctx, key); !errors.Is(err, blob.ErrArtifactNotFound) {
			t.Errorf("%s still in the bucket after DeleteRun: %v", key, err)
		}
	}

	ids, err := s.ListRunIDsForPurge(ta)
	if err != nil {
		t.Fatalf("ListRunIDsForPurge: %v", err)
	}
	slices.Sort(ids)
	if strings.Join(ids, ",") != "run-a1,run-a2" {
		t.Errorf("ListRunIDsForPurge(tenant-a) = %v, want run-a1,run-a2 — not run-a3 (deleted) nor run-b1 (another tenant)", ids)
	}
}

// TestListRunIDsForPurge_MongoListsADeletionUntilItsCleanupCompletes: a delete
// that stopped after its tombstone transaction leaves the run's objects under
// a pending tombstone, which only the runs row attributes to its tenant. The
// purge listing names it beside the live runs until a decided delete
// completes its cleanup; a complete tombstone is not listed, a protocol-0 one
// recording no cleanup state (the historical protocol completed it) neither.
// A tombstone whose cleanup state the store cannot read is listed, so the
// delete that follows refuses it named; another tenant's is not.
func TestListRunIDsForPurge_MongoListsADeletionUntilItsCleanupCompletes(t *testing.T) {
	s, ctx := valueFormatMongo(t, false)
	other := store.WithIdentity(t.Context(), "other-tenant", "tester")
	finishedMongoRun(t, s, ctx, "live")
	for _, id := range []string{"stopped", "unreadable"} {
		finishedMongoRun(t, s, ctx, id)
		stageStoppedMongoDeletion(ctx, t, s, id)
	}
	if _, err := s.runs.UpdateOne(ctx, bson.M{"_id": "unreadable"}, bson.M{"$set": bson.M{valueCleanupPendingField: "yes"}}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"complete", "historical"} {
		finishedMongoRun(t, s, ctx, id)
		if err := s.DeleteRun(ctx, id); err != nil {
			t.Fatalf("fixture: delete %s: %v", id, err)
		}
	}
	if _, err := s.runs.UpdateOne(ctx, bson.M{"_id": "historical"}, bson.M{"$unset": bson.M{valueCleanupPendingField: ""}}); err != nil {
		t.Fatal(err)
	}
	finishedMongoRun(t, s, other, "foreign")
	stageStoppedMongoDeletion(other, t, s, "foreign")
	list := func(what string, want ...string) {
		t.Helper()
		ids, err := s.ListRunIDsForPurge(ctx)
		slices.Sort(ids)
		if err != nil || !slices.Equal(ids, want) {
			t.Fatalf("ListRunIDsForPurge %s = %v (%v), want %v", what, ids, err, want)
		}
	}

	list("beside a stopped deletion", "live", "stopped", "unreadable")
	if _, err := s.DeleteDecidedRun(ctx, "unreadable"); err == nil || !strings.Contains(err.Error(), "invalid cleanup state") {
		t.Fatalf("the decided delete of the listed tombstone whose cleanup state is unreadable = %v, want its refusal named", err)
	}
	if finished, err := s.DeleteDecidedRun(ctx, "stopped"); err != nil || !finished {
		t.Fatalf("fixture: the decided delete of the stopped deletion = (%v, %v), want it finished", finished, err)
	}
	requireCleanupState(t, s, ctx, "stopped", false)
	list("once the stopped deletion completed", "live", "unreadable")
}
