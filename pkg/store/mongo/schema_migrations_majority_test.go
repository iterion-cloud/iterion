package mongo

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/event"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"

	"github.com/iterion-cloud/iterion/pkg/internal/mongotest"
	"github.com/iterion-cloud/iterion/pkg/migrate"
)

// ledgerCommands records the commands a client sends to the ledger
// collection, with their bodies.
type ledgerCommands struct {
	mu   sync.Mutex
	cmds []*event.CommandStartedEvent
}

func (l *ledgerCommands) monitor() *event.CommandMonitor {
	return &event.CommandMonitor{Started: func(_ context.Context, e *event.CommandStartedEvent) {
		l.mu.Lock()
		l.cmds = append(l.cmds, e)
		l.mu.Unlock()
	}}
}

func (l *ledgerCommands) named(name string) []*event.CommandStartedEvent {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []*event.CommandStartedEvent
	for _, c := range l.cmds {
		if c.CommandName != name {
			continue
		}
		if coll, ok := c.Command.Lookup(name).StringValueOK(); ok && coll == colSchemaMigrations {
			out = append(out, c)
		}
	}
	return out
}

// all answers every command of that name, whatever its target: a
// commitTransaction names no collection.
func (l *ledgerCommands) all(name string) []*event.CommandStartedEvent {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []*event.CommandStartedEvent
	for _, c := range l.cmds {
		if c.CommandName == name {
			out = append(out, c)
		}
	}
	return out
}

func (l *ledgerCommands) reset() {
	l.mu.Lock()
	l.cmds = nil
	l.mu.Unlock()
}

// withQuery appends query options to a connection string.
func withQuery(uri, query string) string {
	if strings.Contains(uri, "?") {
		return uri + "&" + query
	}
	if strings.HasSuffix(uri, "/") {
		return uri + "?" + query
	}
	return uri + "/?" + query
}

func ledgerTestEntries() (census, applying migrate.Entry) {
	c := &migrate.CensusRecord{Fingerprint: "fp"}
	census = migrate.Entry{StepID: "ledger-majority-step", State: migrate.StateCensused, Census: c}
	applying = migrate.Entry{StepID: "ledger-majority-step", State: migrate.StateApplying, Census: c,
		Apply: &migrate.ApplyRecord{Fingerprint: "fp"}}
	return census, applying
}

// Every swap — a claim, an apply, a census — is written with majority
// write concern (a census's insert by the commit of its transaction),
// CommittedEntry reads at majority, and every read goes to the primary,
// whatever the connection string asks (here w=1, a local read concern and
// secondaryPreferred); Entry, the boot floor's read, stays local.
func TestSchemaMigrations_EverySwapWaitsForAMajority(t *testing.T) {
	b := newMigrationBackend(t)
	ctx, cancel := mongotest.Ctx(t)
	defer cancel()
	var log ledgerCommands
	cli, err := mongo.Connect(options.Client().ApplyURI(withQuery(b.uri, "w=1&readConcernLevel=local&readPreference=secondaryPreferred")).SetMonitor(log.monitor()))
	if err != nil {
		t.Fatal(err)
	}
	db := cli.Database("iterion_migrate_" + bsonNonce(t))
	t.Cleanup(func() {
		drop, cancel := mongotest.TeardownCtx()
		defer cancel()
		_ = db.Drop(drop)
		_ = cli.Disconnect(drop)
	})
	l := NewSchemaMigrations(db)
	census, applying := ledgerTestEntries()
	stored, err := l.Swap(ctx, migrate.Entry{}, census)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.Swap(ctx, stored, applying); err != nil {
		t.Fatal(err)
	}
	majority := func(name string, cmd bson.Raw) {
		t.Helper()
		w, err := cmd.LookupErr("writeConcern", "w")
		if wv, ok := w.StringValueOK(); err != nil || !ok || wv != "majority" {
			t.Fatalf("the ledger %s was sent with writeConcern %v, want w: majority", name, cmd.Lookup("writeConcern"))
		}
	}
	inserts, updates := log.named("insert"), log.named("update")
	if len(inserts) != 1 || len(updates) != 1 {
		t.Fatalf("%d insert and %d update commands on the ledger, want 1 of each", len(inserts), len(updates))
	}
	majority("update", updates[0].Command)
	if auto, err := inserts[0].Command.LookupErr("autocommit"); err != nil || auto.Boolean() {
		t.Fatalf("the census's insert was sent outside a transaction (autocommit %v): its revision would not see an abort committed meanwhile", inserts[0].Command.Lookup("autocommit"))
	}
	commits := log.all("commitTransaction")
	if len(commits) != 1 {
		t.Fatalf("%d commitTransaction commands, want the census's 1", len(commits))
	}
	majority("census's commitTransaction", commits[0].Command)
	log.reset()
	if e, ok, err := l.CommittedEntry(ctx, applying.StepID); err != nil || !ok || e.State != migrate.StateApplying {
		t.Fatalf("CommittedEntry = %+v %v (%v), want the applying entry", e, ok, err)
	}
	finds := log.named("find")
	if len(finds) != 1 {
		t.Fatalf("%d finds for CommittedEntry, want 1", len(finds))
	}
	if lvl, err := finds[0].Command.LookupErr("readConcern", "level"); err != nil || lvl.StringValue() != "majority" {
		t.Fatalf("CommittedEntry read with readConcern %v, want level: majority", finds[0].Command.Lookup("readConcern"))
	}
	log.reset()
	if _, _, err := l.Entry(ctx, applying.StepID); err != nil {
		t.Fatal(err)
	}
	finds = log.named("find")
	if len(finds) != 1 {
		t.Fatalf("%d finds for Entry, want 1", len(finds))
	}
	if lvl, err := finds[0].Command.LookupErr("readConcern", "level"); err == nil && lvl.StringValue() == "majority" {
		t.Fatal("Entry, the boot floor's read, reads at majority: it would miss a claim the primary already holds")
	}
	log.reset()
	if _, err := l.Entries(ctx); err != nil {
		t.Fatal(err)
	}
	if _, _, err := l.CommittedEntry(ctx, applying.StepID); err != nil {
		t.Fatal(err)
	}
	for _, f := range log.named("find") {
		if mode, err := f.Command.LookupErr("$readPreference", "mode"); err == nil && mode.StringValue() != "primary" {
			t.Fatalf("a ledger read sent with $readPreference %s: the floor would read a lagging member", mode.StringValue())
		}
	}
}

// psaWithoutItsSecondary connects to a primary-secondary-arbiter set and
// stops its secondary's replication (the stopReplProducer failpoint on the
// secondary): from then on no write reaches a majority. Gated on
// ITERION_TEST_MONGO_PSA_URI (the set) and
// ITERION_TEST_MONGO_PSA_SECONDARY_URI (a direct connection to its
// secondary), the members started with enableTestCommands=1. restore
// turns replication back on.
func psaWithoutItsSecondary(t *testing.T) (db *mongo.Database, stall, restore func()) {
	t.Helper()
	uri, secondaryURI := os.Getenv("ITERION_TEST_MONGO_PSA_URI"), os.Getenv("ITERION_TEST_MONGO_PSA_SECONDARY_URI")
	if uri == "" || secondaryURI == "" {
		t.Skip("ITERION_TEST_MONGO_PSA_URI / ITERION_TEST_MONGO_PSA_SECONDARY_URI not set; skipping the PSA replica set case")
	}
	cli, err := mongo.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatal(err)
	}
	db = cli.Database("iterion_migrate_psa_" + bsonNonce(t))
	secondary, err := mongo.Connect(options.Client().ApplyURI(secondaryURI))
	if err != nil {
		t.Fatal(err)
	}
	failpoint := func(mode string) error {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return secondary.Database("admin").RunCommand(ctx, bson.D{{Key: "configureFailPoint", Value: "stopReplProducer"}, {Key: "mode", Value: mode}}).Err()
	}
	t.Cleanup(func() {
		_ = failpoint("off")
		drop, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		_ = db.Drop(drop)
		_ = cli.Disconnect(drop)
		_ = secondary.Disconnect(drop)
	})
	stall = func() {
		if err := failpoint("alwaysOn"); err != nil {
			t.Fatalf("stopReplProducer on the secondary: %v", err)
		}
	}
	restore = func() {
		if err := failpoint("off"); err != nil {
			t.Fatalf("stopReplProducer off on the secondary: %v", err)
		}
	}
	return db, stall, restore
}

// On a PSA set whose secondary no longer replicates, a swap is refused
// within LedgerWriteTimeout, naming the missing majority; the primary
// holds the entry (Entry, the boot floor's read, sees it) and a majority
// does not (CommittedEntry, the arming read, does not). Once the secondary
// replicates again the entry becomes committed and the next swap applies.
func TestSchemaMigrations_ASwapNoMajorityAcknowledgesIsRefusedInTime(t *testing.T) {
	db, stall, restore := psaWithoutItsSecondary(t)
	ctx := context.Background()
	l := NewSchemaMigrations(db)
	census, applying := ledgerTestEntries()
	stored, err := l.Swap(ctx, migrate.Entry{}, census)
	if err != nil {
		t.Fatalf("the census on the healthy set: %v", err)
	}
	stall()
	saved := LedgerWriteTimeout
	LedgerWriteTimeout = 3 * time.Second
	t.Cleanup(func() { LedgerWriteTimeout = saved })
	start := time.Now()
	done := make(chan error, 1)
	go func() {
		_, err := l.Swap(ctx, stored, applying)
		done <- err
	}()
	select {
	case err = <-done:
	case <-time.After(3*time.Second + 10*time.Second):
		t.Fatalf("the claim without the secondary: no answer after %s, want a refusal within 3s", time.Since(start))
	}
	if err == nil {
		t.Fatalf("the claim without the secondary was accepted after %s, want a refusal naming the missing majority", time.Since(start))
	}
	if !strings.Contains(err.Error(), "a majority of the replica set must acknowledge") || !strings.Contains(err.Error(), "ITERION_MIGRATE_LEDGER_WRITE_TIMEOUT") || errors.Is(err, migrate.ErrLedgerConflict) {
		t.Fatalf("the claim without the secondary: %v, want the refusal naming the missing majority", err)
	}
	if e, ok, err := l.Entry(ctx, applying.StepID); err != nil || !ok || e.State != migrate.StateApplying {
		t.Fatalf("Entry on the primary = %+v %v (%v), want the applying claim the primary holds", e, ok, err)
	}
	if e, ok, err := l.CommittedEntry(ctx, applying.StepID); err != nil || !ok || e.State != migrate.StateCensused || e.Apply != nil {
		t.Fatalf("CommittedEntry without the secondary = %+v %v (%v), want the census a majority holds", e, ok, err)
	}
	restore()
	deadline := time.Now().Add(60 * time.Second)
	for {
		e, ok, err := l.CommittedEntry(ctx, applying.StepID)
		if err == nil && ok && e.State == migrate.StateApplying {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("CommittedEntry once the secondary is back = %+v %v (%v), want the claim committed", e, ok, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	claim, _, err := l.Entry(ctx, applying.StepID)
	if err != nil {
		t.Fatal(err)
	}
	applied := claim.Clone()
	applied.State = migrate.StateApplied
	if _, err := l.Swap(ctx, claim, applied); err != nil {
		t.Fatalf("the apply on the healthy set again: %v", err)
	}
}

// The migration database reads from the primary whatever the connection
// string asks: a census, an apply's count, a verify and the reseal never
// read a lagging secondary.
func TestTheMigrationDatabaseReadsFromThePrimary(t *testing.T) {
	opts := migrationClientOptions("mongodb://127.0.0.1:27017/?replicaSet=rs0&readPreference=secondaryPreferred")
	if opts.ReadPreference == nil || opts.ReadPreference.Mode() != readpref.PrimaryMode {
		t.Fatalf("the migration database's read preference = %v, want primary", opts.ReadPreference)
	}
}

// A swap a majority did not acknowledge in time names its bound's override:
// the operator of a set that answers slower raises it.
func TestAnUnacknowledgedSwapNamesItsOverride(t *testing.T) {
	err := swapFailed("claim", migrate.Entry{StepID: "s", State: migrate.StateApplying}, 30*time.Second, context.DeadlineExceeded)
	if !errors.Is(err, migrate.ErrLedgerUnacknowledged) || !strings.Contains(err.Error(), "ITERION_MIGRATE_LEDGER_WRITE_TIMEOUT") {
		t.Fatalf("an unacknowledged swap: %v, want ErrLedgerUnacknowledged naming ITERION_MIGRATE_LEDGER_WRITE_TIMEOUT", err)
	}
}

// The migration database's client reads the primary at a local read
// concern whatever the connection string asks: a census, a count and the
// password-hashes report never wait for a majority a degraded set lacks.
func TestTheMigrationClientReadsThePrimaryLocallyWhateverTheURIAsks(t *testing.T) {
	opts := migrationClientOptions("mongodb://example.invalid:27017/?replicaSet=rs0&readConcernLevel=majority&readPreference=secondary")
	if opts.ReadConcern == nil || opts.ReadConcern.Level != "local" {
		t.Fatalf("read concern %+v, want local", opts.ReadConcern)
	}
	if opts.ReadPreference == nil || opts.ReadPreference.Mode().String() != "primary" {
		t.Fatalf("read preference %v, want primary", opts.ReadPreference)
	}
}
