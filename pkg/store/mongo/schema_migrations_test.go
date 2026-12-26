package mongo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/iterion-cloud/iterion/pkg/internal/mongotest"
	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/migrate/epoch"
	"github.com/iterion-cloud/iterion/pkg/migrate/migratetest"
)

// migrationBackend provisions one throwaway database per test for the
// migrate contract suites. It connects through OpenMigrationDatabase, the
// connection `iterion migrate epoch` opens.
type migrationBackend struct{ uri string }

type migrationLocator struct {
	URI string `json:"uri"`
	DB  string `json:"db"`
}

func newMigrationBackend(t *testing.T) migrationBackend {
	t.Helper()
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("ITERION_TEST_MONGO_URI not set; skipping the Mongo migration ledger suites")
	}
	return migrationBackend{uri: uri}
}

func (b migrationBackend) New(t *testing.T) migratetest.Env {
	t.Helper()
	loc, err := json.Marshal(migrationLocator{URI: b.uri, DB: "iterion_migrate_" + bsonNonce(t)})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := mongotest.Ctx(t)
	defer cancel()
	env, release, err := b.Reopen(ctx, string(loc))
	if err != nil {
		t.Fatalf("open the migration database: %v", err)
	}
	t.Cleanup(func() {
		drop, cancel := mongotest.TeardownCtx()
		defer cancel()
		if err := env.Handles.Target().Mongo.Drop(drop); err != nil {
			t.Errorf("drop the migration database: %v", err)
		}
		release()
	})
	return env
}

func (b migrationBackend) Reopen(ctx context.Context, locator string) (migratetest.Env, func(), error) {
	var loc migrationLocator
	if err := json.Unmarshal([]byte(locator), &loc); err != nil {
		return migratetest.Env{}, nil, fmt.Errorf("decode locator: %w", err)
	}
	mdb, err := OpenMigrationDatabase(ctx, loc.URI, loc.DB)
	if err != nil {
		return migratetest.Env{}, nil, err
	}
	h, err := migrate.ForMongo(mdb.DB())
	if err != nil {
		return migratetest.Env{}, nil, err
	}
	release := func() {
		closeCtx, cancel := mongotest.TeardownCtx()
		defer cancel()
		_ = mdb.Close(closeCtx)
	}
	return migratetest.Env{Ledger: NewSchemaMigrations(mdb.DB()), Handles: h, Records: mongoRecords{}, Locator: locator}, release, nil
}

// migrationFixtureCollection holds the fixture records of the migrate
// contract suites, in each test's throwaway database.
const migrationFixtureCollection = "migratetest_records"

// mongoRecords are the fixture records of a Mongo store: one document per
// id, {_id, v}.
type mongoRecords struct{}

type mongoFixtureRecord struct {
	ID string `bson:"_id"`
	V  int    `bson:"v"`
}

func (mongoRecords) V1(ctx context.Context, src migrate.Source) ([]string, error) {
	cur, err := src.Mongo.Collection(migrationFixtureCollection).Find(ctx, bson.D{{Key: "v", Value: 1}},
		options.Find().SetSort(bson.D{{Key: "_id", Value: 1}}))
	if err != nil {
		return nil, err
	}
	var docs []mongoFixtureRecord
	if err := cur.All(ctx, &docs); err != nil {
		return nil, err
	}
	ids := make([]string, len(docs))
	for i, d := range docs {
		ids[i] = d.ID
	}
	return ids, nil
}

// WriteThroughSource writes with the census handle the one way a read can
// write: an aggregation that merges back into the collection.
func (mongoRecords) WriteThroughSource(ctx context.Context, src migrate.Source) error {
	cur, err := src.Mongo.Collection(migrationFixtureCollection).Aggregate(ctx, mongo.Pipeline{
		{{Key: "$set", Value: bson.D{{Key: "v", Value: migratetest.WrittenInCensus}}}},
		{{Key: "$merge", Value: bson.D{{Key: "into", Value: migrationFixtureCollection}}}},
	})
	if err != nil {
		return err
	}
	return cur.Close(ctx)
}

func (mongoRecords) Versions(ctx context.Context, dst migrate.Target) (map[string]int, error) {
	cur, err := dst.Mongo.Collection(migrationFixtureCollection).Find(ctx, bson.D{})
	if err != nil {
		return nil, err
	}
	var docs []mongoFixtureRecord
	if err := cur.All(ctx, &docs); err != nil {
		return nil, err
	}
	out := make(map[string]int, len(docs))
	for _, d := range docs {
		out[d.ID] = d.V
	}
	return out, nil
}

func (mongoRecords) Move(ctx context.Context, dst migrate.Target, id string, from, to int) error {
	_, err := dst.Mongo.Collection(migrationFixtureCollection).UpdateOne(ctx,
		bson.D{{Key: "_id", Value: id}, {Key: "v", Value: from}},
		bson.D{{Key: "$set", Value: bson.D{{Key: "v", Value: to}}}})
	return err
}

func (mongoRecords) Write(ctx context.Context, dst migrate.Target, id string, v int) error {
	_, err := dst.Mongo.Collection(migrationFixtureCollection).UpdateOne(ctx, bson.D{{Key: "_id", Value: id}},
		bson.D{{Key: "$set", Value: bson.D{{Key: "v", Value: v}}}}, options.UpdateOne().SetUpsert(true))
	return err
}

func TestSchemaMigrations_LedgerContract(t *testing.T) {
	b := newMigrationBackend(t)
	migratetest.LedgerContract(t, func(t *testing.T) migrate.Ledger { return b.New(t).Ledger })
}

func TestSchemaMigrations_RunnerContract(t *testing.T) {
	migratetest.RunnerContract(t, newMigrationBackend(t))
}

func TestSchemaMigrations_KillMidApplyThenResume(t *testing.T) {
	migratetest.KillMidApply(t, newMigrationBackend(t), "TestSchemaMigrations_HelperProcess")
}

// TestSchemaMigrations_HelperProcess is the child the kill witness re-runs;
// it skips in a normal run.
func TestSchemaMigrations_HelperProcess(t *testing.T) {
	migratetest.HelperProcess(t, newMigrationBackend(t))
}

func TestSchemaMigrations_AbortContract(t *testing.T) {
	migratetest.AbortContract(t, newMigrationBackend(t))
}

func TestSchemaMigrations_FleetEmptyContract(t *testing.T) {
	migratetest.FleetEmptyContract(t, newMigrationBackend(t))
}

func TestSchemaMigrations_KillMidApplyThenAbort(t *testing.T) {
	migratetest.KillThenAbort(t, newMigrationBackend(t), "TestSchemaMigrations_AbortHelperProcess")
}

// TestSchemaMigrations_AbortHelperProcess is the child the abort's kill
// witness re-runs; it skips in a normal run.
func TestSchemaMigrations_AbortHelperProcess(t *testing.T) {
	migratetest.AbortHelperProcess(t, newMigrationBackend(t))
}

// An abort record lives in its own collection: the ledger's readers — the
// boot floor's Entries and the password hash sealing's step listing, which
// reads every _id of schema_migrations — never see one, and the removed
// entry's document is gone from the ledger in the same transaction.
func TestSchemaMigrations_AnAbortRecordIsNoLedgerEntry(t *testing.T) {
	env := newMigrationBackend(t).New(t)
	ctx, cancel := mongotest.Ctx(t)
	defer cancel()
	l := env.Ledger.(*SchemaMigrations)
	stored, err := l.Swap(ctx, migrate.Entry{}, migrate.Entry{StepID: "s1", State: migrate.StateCensused,
		Census: &migrate.CensusRecord{Fingerprint: "fp-1", Count: 1}})
	if err != nil {
		t.Fatal(err)
	}
	rec, err := l.Remove(ctx, stored, migrate.AbortRecord{ID: "abort-1", StepID: "s1", At: stored.UpdatedAt.Add(1), Actor: "test"})
	if err != nil {
		t.Fatal(err)
	}
	db := env.Handles.Target().Mongo
	ids, err := db.Collection(colSchemaMigrations).Distinct(ctx, "_id", bson.D{}).Raw()
	if err != nil {
		t.Fatal(err)
	}
	if vals, err := ids.Values(); err != nil || len(vals) != 0 {
		t.Fatalf("schema_migrations _ids after the abort = %v (%v), want none", vals, err)
	}
	n, err := db.Collection(colSchemaMigrationAborts).CountDocuments(ctx, bson.D{{Key: "_id", Value: rec.ID}, {Key: "removed._id", Value: "s1"}})
	if err != nil || n != 1 {
		t.Fatalf("abort records holding s1 = %d (%v), want 1 in %s", n, err, colSchemaMigrationAborts)
	}
	reg, err := epoch.Registry()
	if err != nil {
		t.Fatal(err)
	}
	if err := migrate.EnforceFloor(ctx, env.Ledger, reg, epoch.Capabilities(), false, nil); err != nil {
		t.Fatalf("the floor over an abort record: %v", err)
	}
}

// The v7.x boot: a database that never ran a migration has no
// schema_migrations collection, and the epoch (no step boot-required) passes it without
// creating one; an existing empty collection passes too.
func TestSchemaMigrations_TheDormantFloorPassesAMissingAndAnEmptyCollection(t *testing.T) {
	env := newMigrationBackend(t).New(t)
	ctx, cancel := mongotest.Ctx(t)
	defer cancel()
	reg, err := epoch.Registry()
	if err != nil {
		t.Fatal(err)
	}
	db := env.Handles.Target().Mongo
	if err := migrate.EnforceFloor(ctx, env.Ledger, reg, epoch.Capabilities(), false, nil); err != nil {
		t.Fatalf("a missing collection refused the epoch: %v", err)
	}
	names, err := db.ListCollectionNames(ctx, map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(names, colSchemaMigrations) {
		t.Fatal("the boot floor created the ledger collection; a boot check writes nothing")
	}
	if err := db.CreateCollection(ctx, colSchemaMigrations); err != nil {
		t.Fatal(err)
	}
	if err := migrate.EnforceFloor(ctx, env.Ledger, reg, epoch.Capabilities(), false, nil); err != nil {
		t.Fatalf("an empty collection refused the epoch: %v", err)
	}
}

// A newer binary applied a step this one does not know: the floor
// refuses, and its hatch boots while naming what it overrode.
func TestSchemaMigrations_TheFloorRefusesAStepFromANewerBinary(t *testing.T) {
	env := newMigrationBackend(t).New(t)
	ctx, cancel := mongotest.Ctx(t)
	defer cancel()
	reg, err := epoch.Registry()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.Ledger.Swap(ctx, migrate.Entry{}, migrate.Entry{
		StepID: "v8-from-the-future", State: migrate.StateApplied,
		Census: &migrate.CensusRecord{Fingerprint: "fp"}, Apply: &migrate.ApplyRecord{Fingerprint: "fp"},
	}); err != nil {
		t.Fatal(err)
	}
	err = migrate.EnforceFloor(ctx, env.Ledger, reg, epoch.Capabilities(), false, nil)
	var fe *migrate.FloorError
	if !errors.As(err, &fe) || len(fe.Violations) != 1 || fe.Violations[0].StepID != "v8-from-the-future" {
		t.Fatalf("EnforceFloor = %v, want a FloorError on v8-from-the-future", err)
	}
	var warned []string
	if err := migrate.EnforceFloor(ctx, env.Ledger, reg, epoch.Capabilities(), true, func(f string, a ...any) {
		warned = append(warned, fmt.Sprintf(f, a...))
	}); err != nil {
		t.Fatalf("the hatch did not boot: %v", err)
	}
	if len(warned) != 1 || !strings.Contains(warned[0], "v8-from-the-future") {
		t.Fatalf("the hatch reported %q, want the overridden step", warned)
	}
}

// The ledger filter pins the census fingerprint: an entry edited by hand
// (its census replaced without a revision bump) refuses the swap a runner
// prepared against the old one.
func TestSchemaMigrations_AHandEditedCensusRefusesTheSwap(t *testing.T) {
	env := newMigrationBackend(t).New(t)
	ctx, cancel := mongotest.Ctx(t)
	defer cancel()
	r1, err := env.Ledger.Swap(ctx, migrate.Entry{}, migrate.Entry{StepID: "s1", State: migrate.StateCensused,
		Census: &migrate.CensusRecord{Fingerprint: "fp-1", Count: 1}})
	if err != nil {
		t.Fatal(err)
	}
	coll := env.Handles.Target().Mongo.Collection(colSchemaMigrations)
	if _, err := coll.UpdateOne(ctx, map[string]any{"_id": "s1"}, map[string]any{"$set": map[string]any{"census.fingerprint": "fp-edited"}}); err != nil {
		t.Fatal(err)
	}
	next := r1.Clone()
	next.State = migrate.StateApplying
	if _, err := env.Ledger.Swap(ctx, r1, next); !errors.Is(err, migrate.ErrLedgerConflict) {
		t.Fatalf("swap over a hand-edited census: err = %v, want ErrLedgerConflict", err)
	}
}

// OpenMigrationDatabase connects without the store's EnsureSchema: a
// census on a fresh database must not leave an index behind.
func TestSchemaMigrations_OpeningTheMigrationDatabaseWritesNothing(t *testing.T) {
	b := newMigrationBackend(t)
	ctx, cancel := mongotest.Ctx(t)
	defer cancel()
	name := "iterion_migrate_" + bsonNonce(t)
	mdb, err := OpenMigrationDatabase(ctx, b.uri, name)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		drop, cancel := mongotest.TeardownCtx()
		defer cancel()
		_ = mdb.DB().Drop(drop)
		_ = mdb.Close(drop)
	})
	cli, err := mongo.Connect(options.Client().ApplyURI(b.uri))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		closeCtx, cancel := mongotest.TeardownCtx()
		defer cancel()
		_ = cli.Disconnect(closeCtx)
	})
	dbs, err := cli.ListDatabaseNames(ctx, map[string]any{"name": name})
	if err != nil {
		t.Fatal(err)
	}
	if len(dbs) != 0 {
		t.Fatalf("opening the migration database created %v", dbs)
	}
	if _, err := OpenMigrationDatabase(ctx, b.uri, ""); err == nil {
		t.Fatal("an empty database name was accepted")
	}
}
