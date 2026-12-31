package catalog

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/writeconcern"

	"github.com/iterion-cloud/iterion/pkg/internal/mongotest"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/ledger"
)

func mongoDatabase(t *testing.T) *mongo.Database {
	t.Helper()
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("ITERION_TEST_MONGO_URI not set; skipping the Mongo catalog suite")
	}
	client, err := mongo.Connect(options.Client().ApplyURI(uri))
	must(t, err)
	var nonce [4]byte
	_, _ = rand.Read(nonce[:])
	db := client.Database("iterion_llmgateway_" + hex.EncodeToString(nonce[:]))
	t.Cleanup(func() {
		ctx, cancel := mongotest.TeardownCtx()
		defer cancel()
		_ = db.Drop(ctx)
		_ = client.Disconnect(ctx)
	})
	return db
}

// openMongo is not in a hurry: a disk that stalls under a busy machine must not
// fail a test that is not about time.
func openMongo(t *testing.T, privateHTTP bool) *Mongo {
	t.Helper()
	m, err := NewMongo(t.Context(), mongoDatabase(t), MongoOptions{AckWithin: 30 * time.Second, AllowPrivateHTTP: privateHTTP})
	must(t, err)
	must(t, m.Prepare(t.Context()))
	return m
}

func TestMongo(t *testing.T) {
	runSuite(t, func(t *testing.T, privateHTTP bool) Store { return openMongo(t, privateHTTP) })
}

func TestMongoRefusesANegativeDuration(t *testing.T) {
	if _, err := NewMongo(t.Context(), nil, MongoOptions{AckWithin: -1}); err == nil {
		t.Fatal("accepted")
	}
}

// Four acknowledgements out of one member: the write lands on the primary and
// its majority never comes, as when the secondaries are lost.
func outOfReach(c *mongo.Collection) *mongo.Collection {
	return c.Clone(options.Collection().SetWriteConcern(&writeconcern.WriteConcern{W: 4}))
}

func TestMongoWithoutAMajority(t *testing.T) {
	m := openMongo(t, false)
	ctx := t.Context()
	m.suspensions, m.keys = outOfReach(m.suspensions), outOfReach(m.keys)
	first := Suspension{ID: digest("t"), Model: "m", Attempt: "a1", At: now}
	// Again and again, until a majority has it.
	for _, attempt := range []string{"a1", "a2"} {
		if err := m.Suspend(ctx, Suspension{ID: first.ID, Model: "m", Attempt: attempt, At: now}); !errors.Is(err, ErrAlone) {
			t.Fatalf("%s: %v, want ErrAlone", attempt, err)
		}
	}
	if on, err := m.Suspended(ctx, first.ID); err != nil || !on {
		t.Fatalf("suspended: %v %v", on, err)
	}
	all, err := m.Suspensions(ctx)
	first.Writes = 4 // each asked for a majority, then for the primary alone
	wantRead(t, all, err, []Suspension{first})
	if err := m.PutKey(ctx, aKey("k1", "a")); err == nil || errors.Is(err, ErrSecretTaken) {
		t.Fatalf("a key was issued without a majority: %v", err)
	}
	if err := m.Unsuspend(ctx, first); err == nil || errors.Is(err, ErrConflict) {
		t.Fatal("a target went back in service without a majority")
	}
}

// A database that does not answer is not an empty catalog.
func TestMongoFailureIsNotAbsence(t *testing.T) {
	m := openMongo(t, false)
	ctx := t.Context()
	must(t, m.keys.Database().Client().Disconnect(ctx))
	_, key := m.KeyByDigest(ctx, digest("a"))
	_, model := m.Model(ctx, "m")
	_, models := m.Models(ctx)
	_, provider := m.Provider(ctx, "p")
	_, id := m.Key(ctx, "k1")
	_, keys := m.Keys(ctx, Owner{}, "", 0)
	on, suspended := m.Suspended(ctx, digest("t"))
	for i, err := range []error{key, id, keys, m.StopKey(ctx, "k1", ledger.Mark{At: now}, true), model, models, provider, suspended, m.Suspend(ctx, Suspension{ID: digest("t")})} {
		if err == nil || errors.Is(err, ErrNotFound) {
			t.Errorf("operation %d: %v", i, err)
		}
	}
	if on {
		t.Error("suspended without an answer")
	}
}

// An operation ends by itself, and not with its caller.
func TestMongoOperationsOutliveTheirCaller(t *testing.T) {
	m := openMongo(t, false)
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	must(t, m.PutKey(gone, aKey("k1", "a")))
	must(t, m.PutModel(gone, aModel()))
	must(t, m.Suspend(gone, Suspension{ID: digest("t"), At: now}))
	_, err := m.KeyByDigest(gone, digest("a"))
	must(t, err)
	models, err := m.Models(gone)
	if err != nil || len(models) != 1 {
		t.Fatalf("%v %v", models, err)
	}
	ctx, cancel := m.bound(gone)
	defer cancel()
	if _, bounded := ctx.Deadline(); !bounded {
		t.Fatal("an operation has no end")
	}
}

// Every replica opens the catalog, and finds the index already there.
// The gateway opens the catalog with a user that may not write its keys: the
// index on them is the administration's to create.
func TestMongoOpensWithoutWritingTheKeys(t *testing.T) {
	db := mongoDatabase(t)
	if _, err := NewMongo(t.Context(), db, MongoOptions{}); err != nil {
		t.Fatal(err)
	}
	names, err := db.ListCollectionNames(t.Context(), bson.M{})
	if err != nil {
		t.Fatal(err)
	}
	if len(names) != 0 {
		t.Errorf("opening it wrote %v", names)
	}
}

func TestMongoOpensTwice(t *testing.T) {
	db := mongoDatabase(t)
	for range 2 {
		m, err := NewMongo(t.Context(), db, MongoOptions{})
		must(t, err)
		must(t, m.Prepare(t.Context()))
	}
	cur, err := db.Collection(colKeys).Indexes().List(t.Context())
	must(t, err)
	var indexes []bson.M
	must(t, cur.All(t.Context(), &indexes))
	if len(indexes) != 5 || indexes[1]["unique"] != true {
		t.Fatalf("%v", indexes)
	}
}
