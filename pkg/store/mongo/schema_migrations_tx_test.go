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

	"github.com/iterion-cloud/iterion/pkg/internal/mongotest"
	"github.com/iterion-cloud/iterion/pkg/migrate"
)

// ledgerTestDB connects to the test replica set as its own application
// (appName), so a failCommand failpoint naming it reaches no other client,
// and answers a throwaway database on that client, mon watching its
// commands (nil: none), and the client's admin database.
func ledgerTestDB(t *testing.T, mon *event.CommandMonitor) (db, admin *mongo.Database, app string) {
	t.Helper()
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("ITERION_TEST_MONGO_URI not set; skipping the Mongo ledger transaction cases")
	}
	app = "ledger-tx-" + bsonNonce(t)
	opts := options.Client().ApplyURI(withQuery(uri, "appName="+app))
	if mon != nil {
		opts.SetMonitor(mon)
	}
	cli, err := mongo.Connect(opts)
	if err != nil {
		t.Fatal(err)
	}
	db = cli.Database("iterion_migrate_tx_" + bsonNonce(t))
	admin = cli.Database("admin")
	t.Cleanup(func() {
		drop, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		_ = admin.RunCommand(drop, bson.D{{Key: "configureFailPoint", Value: "failCommand"}, {Key: "mode", Value: "off"}}).Err()
		_ = db.Drop(drop)
		_ = cli.Disconnect(drop)
	})
	return db, admin, app
}

// A ledger transaction's commit waits for a majority within
// LedgerWriteTimeout: a commit the server does not answer in time (here
// held by the failCommand failpoint, as a set missing its majority holds a
// w:majority commit) is ErrLedgerUnacknowledged naming the bound's override,
// both for the insert of a census and for the removal of an abort.
func TestSchemaMigrations_ALedgerTransactionsCommitIsBoundedByTheWriteTimeout(t *testing.T) {
	census := migrate.Entry{StepID: "s1", State: migrate.StateCensused, Census: &migrate.CensusRecord{Fingerprint: "fp-1", Count: 1}}
	for _, tc := range []struct {
		name string
		op   func(ctx context.Context, l *SchemaMigrations, seeded migrate.Entry) error
	}{
		{"the insert of a census", func(ctx context.Context, l *SchemaMigrations, _ migrate.Entry) error {
			_, err := l.Swap(ctx, migrate.Entry{}, census)
			return err
		}},
		{"the removal of an abort", func(ctx context.Context, l *SchemaMigrations, seeded migrate.Entry) error {
			_, err := l.Remove(ctx, seeded, migrate.AbortRecord{ID: "abort-1", StepID: "s1", At: time.Unix(1, 0).UTC(), Actor: "test"})
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, admin, app := ledgerTestDB(t, nil)
			ctx, cancel := mongotest.Ctx(t)
			defer cancel()
			l := NewSchemaMigrations(db)
			var seeded migrate.Entry
			if strings.Contains(tc.name, "removal") {
				var err error
				if seeded, err = l.Swap(ctx, migrate.Entry{}, census); err != nil {
					t.Fatal(err)
				}
			}
			const held = 6 * time.Second
			if err := admin.RunCommand(ctx, bson.D{
				{Key: "configureFailPoint", Value: "failCommand"},
				{Key: "mode", Value: bson.D{{Key: "times", Value: 1}}},
				{Key: "data", Value: bson.D{
					{Key: "appName", Value: app},
					{Key: "failCommands", Value: bson.A{"commitTransaction"}},
					{Key: "blockConnection", Value: true},
					{Key: "blockTimeMS", Value: held.Milliseconds()},
				}},
			}).Err(); err != nil {
				t.Fatalf("configure the failCommand failpoint: %v", err)
			}
			saved := LedgerWriteTimeout
			LedgerWriteTimeout = 2 * time.Second
			t.Cleanup(func() { LedgerWriteTimeout = saved })
			start := time.Now()
			err := tc.op(ctx, l, seeded)
			elapsed := time.Since(start)
			if elapsed >= held {
				t.Fatalf("%s took %s with the commit held %s and LedgerWriteTimeout %s: the commit waited past the bound (err %v)", tc.name, elapsed.Round(100*time.Millisecond), held, LedgerWriteTimeout, err)
			}
			if !errors.Is(err, migrate.ErrLedgerUnacknowledged) || !strings.Contains(err.Error(), "ITERION_MIGRATE_LEDGER_WRITE_TIMEOUT") {
				t.Fatalf("%s with its commit held: err = %v after %s, want ErrLedgerUnacknowledged naming ITERION_MIGRATE_LEDGER_WRITE_TIMEOUT", tc.name, err, elapsed.Round(100*time.Millisecond))
			}
			// The held commit ends before the cleanup drops the database.
			time.Sleep(held - elapsed + time.Second)
		})
	}
}

// A commit the server refuses without running it does not fail the ledger
// write while LedgerWriteTimeout lasts: a refusal the driver labels
// UnknownTransactionCommitResult (MaxTimeMSExpired) sends the commit again,
// and a TransientTransactionError (NoSuchTransaction) runs the transaction
// again. Over a commit the failCommand failpoint refuses once, the census
// lands at revision 1, the abort records one removal, and the census after
// it lands at revision 2.
func TestSchemaMigrations_ALedgerCommitRefusedOnceStillLands(t *testing.T) {
	for _, tc := range []struct {
		name    string
		refusal bson.D
	}{
		{"an unknown commit result sends the commit again", bson.D{{Key: "errorCode", Value: 50}}},
		{"a transient commit error runs the transaction again", bson.D{{Key: "errorCode", Value: 251}, {Key: "errorLabels", Value: bson.A{"TransientTransactionError"}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var (
				mu      sync.Mutex
				refused int
			)
			mon := &event.CommandMonitor{
				Failed: func(_ context.Context, e *event.CommandFailedEvent) {
					if e.CommandName == "commitTransaction" {
						mu.Lock()
						refused++
						mu.Unlock()
					}
				},
			}
			db, admin, app := ledgerTestDB(t, mon)
			ctx, cancel := mongotest.Ctx(t)
			defer cancel()
			l := NewSchemaMigrations(db)
			refuseNextCommit := func() {
				t.Helper()
				mu.Lock()
				refused = 0
				mu.Unlock()
				data := append(bson.D{{Key: "appName", Value: app}, {Key: "failCommands", Value: bson.A{"commitTransaction"}}}, tc.refusal...)
				if err := admin.RunCommand(ctx, bson.D{
					{Key: "configureFailPoint", Value: "failCommand"},
					{Key: "mode", Value: bson.D{{Key: "times", Value: 1}}},
					{Key: "data", Value: data},
				}).Err(); err != nil {
					t.Fatalf("configure the failCommand failpoint: %v", err)
				}
			}
			refusedOnce := func(op string) {
				t.Helper()
				mu.Lock()
				n := refused
				mu.Unlock()
				if n != 1 {
					t.Fatalf("%s: the server refused %d commits, want the failpoint's one", op, n)
				}
			}
			census := migrate.Entry{StepID: "s1", State: migrate.StateCensused, Census: &migrate.CensusRecord{Fingerprint: "fp-1", Count: 1}}

			refuseNextCommit()
			first, err := l.Swap(ctx, migrate.Entry{}, census)
			if err != nil || first.Revision != 1 {
				t.Fatalf("the census over a commit refused once: revision %d, err %v; want revision 1", first.Revision, err)
			}
			refusedOnce("the census")

			refuseNextCommit()
			if _, err := l.Remove(ctx, first, migrate.AbortRecord{ID: "abort-1", StepID: "s1", At: time.Unix(1, 0).UTC(), Actor: "test"}); err != nil {
				t.Fatalf("the abort over a commit refused once: %v", err)
			}
			refusedOnce("the abort")
			recs, err := l.AbortRecords(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if len(recs) != 1 || recs[0].ID != "abort-1" || recs[0].Removed.Revision != 1 {
				t.Fatalf("abort records after an abort over a commit refused once: %+v, want abort-1 alone, removing revision 1", recs)
			}
			if _, ok, err := l.Entry(ctx, "s1"); err != nil || ok {
				t.Fatalf("the entry after its abort: present %v, err %v; want it removed", ok, err)
			}

			refuseNextCommit()
			again, err := l.Swap(ctx, migrate.Entry{}, census)
			if err != nil || again.Revision != 2 {
				t.Fatalf("the census after the abort, over a commit refused once: revision %d, err %v; want revision 2", again.Revision, err)
			}
			refusedOnce("the census after the abort")
		})
	}
}

// An abort committed between the census insert's read of the abort records
// and its insert writes the entry's _id after the insert's transaction
// began: the insert's write conflicts with it, the transaction runs again,
// reads that abort and stores one revision past it, so the removed run's
// claim matches nothing. Here the census of a second client and its abort
// run from the command monitor, just before the first insert is sent.
func TestSchemaMigrations_AnAbortCommittedInsideAnInsertsReadMovesTheInsertPastIt(t *testing.T) {
	var (
		mu       sync.Mutex
		armed    func()
		inserts  int
		failures []string
	)
	isLedgerInsert := func(name string, cmd bson.Raw) bool {
		coll, ok := cmd.Lookup(name).StringValueOK()
		return name == "insert" && ok && coll == colSchemaMigrations
	}
	insertIDs := map[int64]bool{}
	mon := &event.CommandMonitor{
		Started: func(_ context.Context, e *event.CommandStartedEvent) {
			if !isLedgerInsert(e.CommandName, e.Command) {
				return
			}
			mu.Lock()
			inserts++
			insertIDs[e.RequestID] = true
			hook := armed
			armed = nil
			mu.Unlock()
			if hook != nil {
				hook()
			}
		},
		Failed: func(_ context.Context, e *event.CommandFailedEvent) {
			mu.Lock()
			defer mu.Unlock()
			if insertIDs[e.RequestID] {
				failures = append(failures, e.Failure.Error())
			}
		},
	}
	db, _, _ := ledgerTestDB(t, mon)
	ctx, cancel := mongotest.Ctx(t)
	defer cancel()
	other, err := mongo.Connect(options.Client().ApplyURI(os.Getenv("ITERION_TEST_MONGO_URI")))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		c, cancel := mongotest.TeardownCtx()
		defer cancel()
		_ = other.Disconnect(c)
	})
	racer := NewSchemaMigrations(other.Database(db.Name()))
	census := func(id string) migrate.Entry {
		return migrate.Entry{StepID: id, State: migrate.StateCensused, Census: &migrate.CensusRecord{Fingerprint: "fp-1", Count: 1}}
	}
	record := func(id, step string) migrate.AbortRecord {
		return migrate.AbortRecord{ID: id, StepID: step, At: time.Unix(1, 0).UTC(), Actor: "racer"}
	}
	// Both collections exist before the race, so the conflict met is the
	// entry's _id, not a collection created meanwhile.
	seed, err := racer.Swap(ctx, migrate.Entry{}, census("other"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := racer.Remove(ctx, seed, record("seed", "other")); err != nil {
		t.Fatal(err)
	}
	var removed migrate.Entry
	var raceErr error
	mu.Lock()
	armed = func() {
		if removed, raceErr = racer.Swap(ctx, migrate.Entry{}, census("s1")); raceErr != nil {
			return
		}
		_, raceErr = racer.Remove(ctx, removed, record("raced", "s1"))
	}
	mu.Unlock()
	l := NewSchemaMigrations(db)
	got, err := l.Swap(ctx, migrate.Entry{}, census("s1"))
	if raceErr != nil {
		t.Fatalf("the racing census and abort: %v", raceErr)
	}
	if err != nil {
		t.Fatalf("the census insert across the racing abort: %v", err)
	}
	mu.Lock()
	sent, failed := inserts, failures
	mu.Unlock()
	t.Logf("ledger inserts sent: %d; failed: %q", sent, failed)
	stale := removed.Clone()
	stale.State = migrate.StateApplying
	stale.Apply = &migrate.ApplyRecord{Fingerprint: "fp-1"}
	if _, err := l.Swap(ctx, removed, stale); !errors.Is(err, migrate.ErrLedgerConflict) {
		t.Fatalf("a claim from the entry the racing abort removed (revision %d), over the census inserted after it (revision %d): err = %v, want ErrLedgerConflict", removed.Revision, got.Revision, err)
	}
	if got.Revision != removed.Revision+1 {
		t.Fatalf("the census inserted across the racing abort stored revision %d, want %d, one past the entry the abort removed", got.Revision, removed.Revision+1)
	}
	if sent < 2 || len(failed) == 0 {
		t.Fatalf("the insert was sent %d times, failed %q: want its first attempt refused and the transaction run again", sent, failed)
	}
}
