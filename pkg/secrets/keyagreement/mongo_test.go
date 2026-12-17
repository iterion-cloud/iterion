package keyagreement

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// The Mongo twin stamps seen_at with the database's clock, whatever the
// record carries, reads the live records against the same clock — a stale
// record and one dated in the future are out — and removes a record.
func TestMongoStore(t *testing.T) {
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("ITERION_TEST_MONGO_URI not set; skipping the Mongo key-check store")
	}
	ctx := context.Background()
	client, err := mongo.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatal(err)
	}
	nonce := make([]byte, 4)
	_, _ = rand.Read(nonce)
	db := client.Database("iterion_keychecks_" + hex.EncodeToString(nonce))
	t.Cleanup(func() {
		_ = db.Drop(context.Background())
		_ = client.Disconnect(context.Background())
	})
	st := NewMongoStore(db)
	r := ring(t, map[string][]byte{"k1": material(t)}, "k1")
	before := time.Now().Add(-time.Minute)
	// The record claims a time far in the past: the database's clock wins.
	if err := st.Put(ctx, Record{ID: "pod-a/1", Host: "pod-a", Current: "k1", Checks: r.KeyChecks(), SeenAt: time.Unix(0, 0), Capabilities: []string{"cap-a", "cap-b"}}); err != nil {
		t.Fatal(err)
	}
	coll := db.Collection(collection)
	for id, at := range map[string]time.Time{"stale/1": time.Now().Add(-LiveWindow - time.Minute), "future/1": time.Now().Add(time.Hour)} {
		if _, err := coll.InsertOne(ctx, bson.D{{Key: "_id", Value: id}, {Key: "host", Value: id}, {Key: "current", Value: "k1"}, {Key: "checks", Value: r.KeyChecks()}, {Key: "seen_at", Value: at}}); err != nil {
			t.Fatal(err)
		}
	}
	live, err := st.Live(ctx, LiveWindow)
	if err != nil {
		t.Fatal(err)
	}
	if len(live) != 1 || live[0].ID != "pod-a/1" || live[0].SeenAt.Before(before) || live[0].Checks["k1"] != r.KeyChecks()["k1"] {
		t.Fatalf("live records = %+v, want pod-a/1 alone, stamped now", live)
	}
	if fmt.Sprint(live[0].Capabilities) != "[cap-a cap-b]" {
		t.Fatalf("the record's capabilities read back %v, want [cap-a cap-b]: a tool reads them to refuse a store moved past it", live[0].Capabilities)
	}
	if err := Agree(ctx, st, r, LiveWindow); err != nil {
		t.Fatalf("Agree over the Mongo store: %v", err)
	}
	if err := st.Delete(ctx, "pod-a/1"); err != nil {
		t.Fatal(err)
	}
	if live, err := st.Live(ctx, LiveWindow); err != nil || len(live) != 0 {
		t.Fatalf("live records after the removal = %+v (%v)", live, err)
	}
}
