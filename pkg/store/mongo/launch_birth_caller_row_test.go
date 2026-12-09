package mongo

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/store"
	"go.mongodb.org/mongo-driver/v2/bson"
	drivermongo "go.mongodb.org/mongo-driver/v2/mongo"
)

// TestOwnTransactionRefusesARunIDTheCallersTransactionHolds: with no guard,
// the context carries the caller's running transaction, which holds an
// uncommitted runs row under the launch's own ID and one write of its own
// elsewhere. The store's own transaction would wait on that row until the
// server killed the caller's transaction (transactionLifetimeLimitSeconds),
// then commit and hand out a receipt while the caller's commit failed. The
// insert reads the ID through the caller's transaction first and refuses at
// once, in its own words: no receipt, and the caller's transaction commits
// whole. The birth and the creator alike; the call's deadline, far below the
// server's limit, is what "at once" means here. A caller's transaction that
// holds no such row is not refused
// (TestPersistLaunchBirthWithoutAGuardCommitsInItsOwnTransaction,
// TestMongoCreatorCommitsInItsOwnTransaction).
func TestOwnTransactionRefusesARunIDTheCallersTransactionHolds(t *testing.T) {
	t.Parallel()
	for name, launch := range map[string]func(ctx context.Context, s *Store, id string) (*store.Run, error){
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
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, ctx := valueFormatMongo(t, false)
			id := "held-" + name
			session, err := s.client.StartSession()
			if err != nil {
				t.Fatal(err)
			}
			defer session.EndSession(context.WithoutCancel(ctx))
			if err := session.StartTransaction(); err != nil {
				t.Fatal(err)
			}
			sc := drivermongo.NewSessionContext(ctx, session)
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
			if want := "store/mongo: run " + id + " already exists"; err == nil || err.Error() != want || r != nil {
				t.Fatalf("a launch whose ID the caller's transaction holds: run %v, err %v, want no run and %q at once", r != nil, err, want)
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
