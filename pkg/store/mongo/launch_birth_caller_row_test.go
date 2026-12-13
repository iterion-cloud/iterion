package mongo

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/store"
	"go.mongodb.org/mongo-driver/v2/bson"
	drivermongo "go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"
)

// ownTransactionLaunchers are the two inserts that commit in a transaction of
// the store's own on a context that may carry a caller's: a launch birth with
// no guard and a creator.
func ownTransactionLaunchers() map[string]func(ctx context.Context, s *Store, id string) (*store.Run, error) {
	return map[string]func(ctx context.Context, s *Store, id string) (*store.Run, error){
		"birth": func(ctx context.Context, s *Store, id string) (*store.Run, error) {
			p, err := store.FreezeRunLaunch(ctx, &store.Run{ID: id, WorkflowName: "wf"})
			if err != nil {
				return nil, fmt.Errorf("freeze: %w", err)
			}
			return store.PersistLaunchBirth(ctx, s, p)
		},
		"creator": func(ctx context.Context, s *Store, id string) (*store.Run, error) {
			return s.CreateRun(ctx, id, "wf", nil)
		},
	}
}

// callerTransaction starts a transaction on a session of client and returns
// the context that carries it.
func callerTransaction(t *testing.T, ctx context.Context, client *drivermongo.Client, opts ...options.Lister[options.TransactionOptions]) (context.Context, *drivermongo.Session) {
	t.Helper()
	session, err := client.StartSession()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { session.EndSession(context.WithoutCancel(ctx)) })
	if err := session.StartTransaction(opts...); err != nil {
		t.Fatal(err)
	}
	return drivermongo.NewSessionContext(ctx, session), session
}

// otherClient is a second client of the test deployment, as another store's.
func otherClient(t *testing.T, ctx context.Context) *drivermongo.Client {
	t.Helper()
	other, err := drivermongo.Connect(options.Client().ApplyURI(os.Getenv("ITERION_TEST_MONGO_URI")))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = other.Disconnect(context.WithoutCancel(ctx)) })
	return other
}

// TestOwnTransactionRefusesARunIDTheCallersTransactionHolds: with no guard,
// the context carries the caller's running transaction, which holds an
// uncommitted runs row under the launch's own ID and one write of its own
// elsewhere. The store's own transaction meets a write conflict on that row
// and would retry it until the server killed the caller's transaction
// (transactionLifetimeLimitSeconds), then commit and hand out a receipt while
// the caller's commit failed. On the conflict the insert reads the ID through
// the caller's transaction and refuses at once, in the incumbent refusal's
// words, "already exists" wrapping fs.ErrExist: no receipt, and the caller's
// transaction commits whole. The birth and the creator alike; the call's
// deadline, far below the server's limit, is what "at once" means here. A
// caller's transaction that holds no such row is not refused
// (TestOwnTransactionReadsNoCallerTransactionWithoutAConflict).
func TestOwnTransactionRefusesARunIDTheCallersTransactionHolds(t *testing.T) {
	t.Parallel()
	for name, launch := range ownTransactionLaunchers() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, ctx := valueFormatMongo(t, false)
			id := "held-" + name
			sc, session := callerTransaction(t, ctx, s.client)
			if _, err := s.runs.InsertOne(sc, bson.M{"_id": id, "tenant_id": "format-tenant", "status": "queued"}); err != nil {
				t.Fatal(err)
			}
			callers := s.DB().Collection("caller_rows")
			if _, err := callers.InsertOne(sc, bson.M{"_id": "kept"}); err != nil {
				t.Fatal(err)
			}
			call, cancel := context.WithTimeout(sc, 20*time.Second)
			r, err := launch(call, s, id)
			cancel()
			if err == nil || r != nil {
				t.Fatalf("a launch whose ID the caller's transaction holds: run %v, err %v, want no run and a refusal at once", r != nil, err)
			}
			if !errors.Is(err, fs.ErrExist) {
				t.Fatalf("the refusal of an ID the caller's transaction holds is %q, want it to wrap fs.ErrExist as the incumbent refusal does", err)
			}
			if want := "store/mongo: run " + id + " already exists: " + fs.ErrExist.Error(); err.Error() != want {
				t.Fatalf("the refusal of an ID the caller's transaction holds is %q, want %q", err, want)
			}
			if err := session.CommitTransaction(ctx); err != nil {
				t.Fatalf("the caller's commit after the refusal: %v", err)
			}
			if n, err := callers.CountDocuments(ctx, bson.M{"_id": "kept"}); err != nil || n != 1 {
				t.Fatalf("the caller's own row after its commit: %d, %v", n, err)
			}
			var row bson.M
			if err := s.runs.FindOne(ctx, bson.M{"_id": id}).Decode(&row); err != nil {
				t.Fatal(err)
			}
			if _, born := row["birth_id"]; born || row["status"] != "queued" {
				t.Fatalf("the row under %s is %v, want the caller's", id, row)
			}
		})
	}
}

// TestOwnTransactionReadsNoCallerTransactionWithoutAConflict: an insert that
// meets no write conflict reads nothing through the context's transaction.
// A read there would fix the snapshot of a caller's transaction that has run
// no operation yet, before the store's own commit: the caller's next read
// would miss the run it just created and its update match nothing, then
// commit. It would also refuse an ID deleted after the caller's snapshot,
// which that snapshot still sees, and a creation under a transaction it
// cannot read through (another client's, or one whose read preference is not
// primary). Each case births, for the birth and the creator alike.
func TestOwnTransactionReadsNoCallerTransactionWithoutAConflict(t *testing.T) {
	t.Parallel()
	for name, launch := range ownTransactionLaunchers() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			t.Run("caller with no operation yet", func(t *testing.T) {
				t.Parallel()
				s, ctx := valueFormatMongo(t, false)
				id := "fresh-" + name
				sc, session := callerTransaction(t, ctx, s.client)
				if _, err := launch(sc, s, id); err != nil {
					t.Fatalf("a launch under a caller's transaction with no operation yet: %v", err)
				}
				if err := s.runs.FindOne(sc, bson.M{"_id": id}).Err(); err != nil {
					t.Fatalf("the caller's read of the run it created, in its transaction: %v", err)
				}
				res, err := s.runs.UpdateOne(sc, bson.M{"_id": id}, bson.M{"$set": bson.M{"caller_mark": int64(1)}})
				if err != nil || res.MatchedCount != 1 {
					t.Fatalf("the caller's update of the run it created, in its transaction: %+v, %v, want one match", res, err)
				}
				if err := session.CommitTransaction(ctx); err != nil {
					t.Fatal(err)
				}
				var row bson.M
				if err := s.runs.FindOne(ctx, bson.M{"_id": id}).Decode(&row); err != nil || row["caller_mark"] != int64(1) {
					t.Fatalf("the run after the caller's commit: %v, %v, want its mark", row, err)
				}
			})
			t.Run("ID deleted after the caller's snapshot", func(t *testing.T) {
				t.Parallel()
				s, ctx := valueFormatMongo(t, false)
				id := "stale-" + name
				if _, err := s.runs.InsertOne(ctx, bson.M{"_id": id, "tenant_id": "format-tenant", "status": "failed"}); err != nil {
					t.Fatal(err)
				}
				sc, session := callerTransaction(t, ctx, s.client)
				if _, err := s.DB().Collection("caller_rows").InsertOne(sc, bson.M{"_id": "snapshot"}); err != nil {
					t.Fatal(err)
				}
				if _, err := s.runs.DeleteOne(ctx, bson.M{"_id": id}); err != nil {
					t.Fatal(err)
				}
				r, err := launch(sc, s, id)
				if err != nil || r == nil {
					t.Fatalf("a launch of an ID deleted after the caller's snapshot: run %v, %v, want a birth", r != nil, err)
				}
				if err := session.AbortTransaction(ctx); err != nil {
					t.Fatal(err)
				}
				if n, err := s.runs.CountDocuments(ctx, bson.M{"_id": id, "birth_id": r.BirthID}); err != nil || n != 1 {
					t.Fatalf("the born run after the caller's abort: %d, %v, want the one committed", n, err)
				}
			})
			for _, c := range []struct {
				name   string
				client func(*testing.T, *Store, context.Context) *drivermongo.Client
				opts   []options.Lister[options.TransactionOptions]
			}{
				{"another client's transaction", func(t *testing.T, _ *Store, ctx context.Context) *drivermongo.Client { return otherClient(t, ctx) }, nil},
				{"a transaction preferring a secondary", func(_ *testing.T, s *Store, _ context.Context) *drivermongo.Client { return s.client }, []options.Lister[options.TransactionOptions]{options.Transaction().SetReadPreference(readpref.SecondaryPreferred())}},
			} {
				t.Run(c.name, func(t *testing.T) {
					t.Parallel()
					s, ctx := valueFormatMongo(t, false)
					id := "unread-" + name
					sc, session := callerTransaction(t, ctx, c.client(t, s, ctx), c.opts...)
					r, err := launch(sc, s, id)
					if err != nil || r == nil {
						t.Fatalf("a launch under %s: run %v, %v, want a birth", c.name, r != nil, err)
					}
					if err := session.AbortTransaction(ctx); err != nil {
						t.Fatal(err)
					}
					if n, err := s.runs.CountDocuments(ctx, bson.M{"_id": id, "birth_id": r.BirthID}); err != nil || n != 1 {
						t.Fatalf("the born run after the caller's abort: %d, %v, want the one committed", n, err)
					}
				})
			}
		})
	}
}

// TestOwnTransactionRefusesAConflictItCannotReadThrough: the context's
// transaction holds an uncommitted runs row under the launch's ID, and the
// store cannot read through it: another client's transaction, or one whose
// read preference is not primary. The insert's read on the conflict fails,
// and that failure refuses the launch at once with its cause, rather than
// retrying the conflict until the server kills the caller's transaction.
func TestOwnTransactionRefusesAConflictItCannotReadThrough(t *testing.T) {
	t.Parallel()
	for name, launch := range ownTransactionLaunchers() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for _, c := range []struct {
				name, cause string
				client      func(*testing.T, *Store, context.Context) *drivermongo.Client
				opts        []options.Lister[options.TransactionOptions]
			}{
				{"another client's transaction", drivermongo.ErrWrongClient.Error(), func(t *testing.T, _ *Store, ctx context.Context) *drivermongo.Client { return otherClient(t, ctx) }, nil},
				{"a transaction preferring a secondary", "read preference in a transaction must be primary", func(_ *testing.T, s *Store, _ context.Context) *drivermongo.Client { return s.client }, []options.Lister[options.TransactionOptions]{options.Transaction().SetReadPreference(readpref.SecondaryPreferred())}},
			} {
				t.Run(c.name, func(t *testing.T) {
					t.Parallel()
					s, ctx := valueFormatMongo(t, false)
					id := "unreadable-" + name
					client := c.client(t, s, ctx)
					sc, session := callerTransaction(t, ctx, client, c.opts...)
					runs := client.Database(s.db.Name()).Collection(s.runs.Name())
					if _, err := runs.InsertOne(sc, bson.M{"_id": id, "tenant_id": "format-tenant", "status": "queued"}); err != nil {
						t.Fatal(err)
					}
					call, cancel := context.WithTimeout(sc, 20*time.Second)
					r, err := launch(call, s, id)
					cancel()
					if want := "store/mongo: insert run: read run " + id + " through the context's transaction: " + c.cause; err == nil || err.Error() != want || r != nil {
						t.Fatalf("a launch whose ID %s holds: run %v, err %v, want no run and %q at once", c.name, r != nil, err, want)
					}
					if err := session.AbortTransaction(ctx); err != nil {
						t.Fatal(err)
					}
					if n, err := s.runs.CountDocuments(ctx, bson.M{"_id": id}); err != nil || n != 0 {
						t.Fatalf("rows under %s after the caller's abort: %d, %v, want none", id, n, err)
					}
				})
			}
		})
	}
}
