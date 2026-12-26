package mongo

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/iterion-cloud/iterion/pkg/internal/mongotest"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

// The Mongo ledger's reconcile reads each holder's run through
// observeCredSlotHolder, team-blind: a platform key's holders live in every
// tenant (cred_slots_holder_read_exact_test.go for a protocol-1 holder). A
// read refused for any reason but the run's absence or deletion says nothing
// of whether the run still spends the key: the holder keeps its slot,
// whatever its age.

// credSlotHolderMongo is a Mongo store for the holder-read scenarios, and the
// tenant context they launch under. Skipped without ITERION_TEST_MONGO_URI
// outside the iterion_exact lane.
func credSlotHolderMongo(t *testing.T) (*Store, context.Context) {
	t.Helper()
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		storetest.MissingInfrastructure(t, "ITERION_TEST_MONGO_URI")
	}
	ctx, cancel := mongotest.Ctx(t)
	t.Cleanup(cancel)
	s, err := New(ctx, Config{URI: uri, Database: "iterion_credslot_reads_" + bsonNonce(t), Blob: newInMemoryBlob()})
	if err != nil {
		t.Fatalf("mongo New: %v", err)
	}
	t.Cleanup(func() {
		drop, dropCancel := mongotest.TeardownCtx()
		defer dropCancel()
		_ = s.db.Drop(drop)
		_ = s.Close(drop)
	})
	return s, store.WithIdentity(ctx, "_test", "_test")
}

// ageMongoCredSlotHolder moves the instant of id's entry under fp past
// store.CredSlotGrace, so only the judgment of its run keeps it: an absent or
// deleted run past the grace is evicted.
func ageMongoCredSlotHolder(t *testing.T, s *Store, fp, id string) {
	t.Helper()
	res, err := s.credSlots.UpdateOne(context.Background(), bson.M{"_id": fp, "holders.run_id": id},
		bson.M{"$set": bson.M{"holders.$.at": time.Now().UTC().Add(-store.CredSlotGrace - time.Minute)}})
	if err != nil || res.ModifiedCount != 1 {
		t.Fatalf("age the entry of %s under %s: %+v, %v", id, fp, res, err)
	}
}

// TestCredSlots_AHolderWhoseReadIsRefusedKeepsItsSlot: a holder whose run
// document carries a schema version this binary does not know, in another
// tenant than the asker's, its entry past the grace, keeps its slot: its
// team-blind read is refused as undecodable, which is no answer to whether
// the run spends the key. Red when a refused read evicts like a missing run,
// and on a read scoped to the asker's tenant (the holder not found past the
// grace, evicted).
func TestCredSlots_AHolderWhoseReadIsRefusedKeepsItsSlot(t *testing.T) {
	s, ctx := credSlotHolderMongo(t)
	const fp = "fp-capped"
	if _, err := s.runs.InsertOne(ctx, bson.M{
		"_id": "unreadable", "v": SchemaVersion + 1, "tenant_id": "holder-team",
		"status": string(store.RunStatusRunning), "cred_fingerprints": bson.A{fp},
		"created_at": time.Now().UTC(), "updated_at": time.Now().UTC(),
	}); err != nil {
		t.Fatalf("seed the holder's run: %v", err)
	}
	if adm, err := s.ReserveCredSlot(ctx, fp, "unreadable", 1); err != nil || !adm.Granted {
		t.Fatalf("admit the holder: %+v, %v", adm, err)
	}
	if _, err := observeCredSlotHolder(store.TeamBlind(ctx), s.primaryRuns(), "unreadable"); !errors.Is(err, store.ErrRunMetadataUndecodable) {
		t.Fatalf("fixture: the reconcile's read of the holder = %v, want ErrRunMetadataUndecodable", err)
	}
	if _, err := observeCredSlotHolder(ctx, s.primaryRuns(), "unreadable"); !errors.Is(err, store.ErrRunNotFound) {
		t.Fatalf("fixture: the holder read under the asker's tenant = %v, want ErrRunNotFound", err)
	}
	ageMongoCredSlotHolder(t, s, fp, "unreadable")
	adm, err := s.ReserveCredSlot(ctx, fp, "late", 1)
	if err != nil {
		t.Fatalf("ReserveCredSlot(late): %v", err)
	}
	if adm.Granted || adm.Held != 1 {
		t.Fatalf("a holder whose run cannot be read lost its slot: %+v, want refused with the holder kept", adm)
	}
}
