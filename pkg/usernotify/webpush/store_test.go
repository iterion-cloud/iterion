package webpush

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"sync"
	"testing"

	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/iterion-cloud/iterion/pkg/internal/mongotest"
)

// runDeleteByUserSuite pins the erasure's reach into the push store on
// both twins: every subscription of the account goes, in every tenant it
// enrolled from, a neighbour's stays, and a second sweep removes nothing.
func runDeleteByUserSuite(t *testing.T, s SubscriptionStore) {
	ctx := context.Background()
	for _, sub := range []*Subscription{
		{TenantID: "ta", UserID: "erased", Endpoint: "https://push.example/a", P256dh: "k", Auth: "a"},
		{TenantID: "tb", UserID: "erased", Endpoint: "https://push.example/b", P256dh: "k", Auth: "a"},
		{TenantID: "ta", UserID: "neighbour", Endpoint: "https://push.example/c", P256dh: "k", Auth: "a"},
	} {
		if _, err := s.Upsert(ctx, sub); err != nil {
			t.Fatalf("seed %s: %v", sub.Endpoint, err)
		}
	}
	n, err := s.DeleteByUser(ctx, "erased")
	if err != nil || n != 2 {
		t.Fatalf("DeleteByUser = %d (%v), want 2", n, err)
	}
	if left, err := s.ListForUsers(ctx, []string{"erased"}); err != nil || len(left) != 0 {
		t.Fatalf("subscriptions of the erased account left: %d (%v)", len(left), err)
	}
	if kept, err := s.ListForUsers(ctx, []string{"neighbour"}); err != nil || len(kept) != 1 {
		t.Fatalf("the neighbour's subscriptions: %d (%v), want 1", len(kept), err)
	}
	if n, err := s.DeleteByUser(ctx, "erased"); err != nil || n != 0 {
		t.Fatalf("a second sweep = %d (%v), want 0", n, err)
	}
	if _, err := s.DeleteByUser(ctx, ""); err == nil {
		t.Fatal("a sweep naming no account answered no error")
	}
}

// runUpsertOwnerSuite pins Upsert's answer on both twins: whether the
// endpoint was already this user's row, read from the write itself — false
// for a new endpoint, for one another user held, and for one written again
// after its deletion. The bound on a user's subscriptions re-counts on that
// answer (#3977). Red when a twin answers from anything but the row it
// replaced.
func runUpsertOwnerSuite(t *testing.T, s SubscriptionStore) {
	ctx := context.Background()
	const endpoint = "https://push.example/x"
	sub := func(user string) *Subscription {
		return &Subscription{TenantID: "ta", UserID: user, Endpoint: endpoint, P256dh: "k", Auth: "a"}
	}
	for _, step := range []struct {
		name, user string
		want       bool
	}{
		{"a new endpoint", "u1", false},
		{"its owner's refresh", "u1", true},
		{"another user taking it over", "u2", false},
		{"the new owner's refresh", "u2", true},
	} {
		got, err := s.Upsert(ctx, sub(step.user))
		if err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		if got != step.want {
			t.Fatalf("%s: wasMine = %v, want %v", step.name, got, step.want)
		}
	}
	if err := s.DeleteByEndpoint(ctx, "u2", endpoint); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Upsert(ctx, sub("u2")); err != nil || got {
		t.Fatalf("an endpoint written again after its deletion: wasMine = %v (%v), want false", got, err)
	}
}

// runConcurrentSameEndpointSuite pins that one endpoint registered several
// times at once (two tabs, a client retry) is written once and answers no
// error to any of its writers. Red on the Mongo twin when its upsert
// filters on anything but the key a concurrent insert collides on: the
// losers then fail on _id with a duplicate-key error, answered 500.
func runConcurrentSameEndpointSuite(t *testing.T, s SubscriptionStore) {
	ctx := context.Background()
	const endpoints, writers = 40, 8
	var wg sync.WaitGroup
	errs := make(chan error, endpoints*writers)
	for e := 0; e < endpoints; e++ {
		start := make(chan struct{})
		sub := &Subscription{TenantID: "ta", UserID: "u1", Endpoint: fmt.Sprintf("https://push.example/same-%d", e), P256dh: "k", Auth: "a"}
		for w := 0; w < writers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if _, err := s.Upsert(ctx, sub); err != nil {
					errs <- fmt.Errorf("%s: %w", sub.Endpoint, err)
				}
			}()
		}
		close(start)
	}
	wg.Wait()
	close(errs)
	failed := 0
	var first error
	for err := range errs {
		if first == nil {
			first = err
		}
		failed++
	}
	if failed > 0 {
		t.Fatalf("%d of %d concurrent upserts of the same endpoints failed, first: %v", failed, endpoints*writers, first)
	}
	rows, err := s.ListForUsers(ctx, []string{"u1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != endpoints {
		t.Fatalf("%d rows for %d endpoints, want one row each", len(rows), endpoints)
	}
}

func TestMemSubscriptionStore_ConcurrentSameEndpoint(t *testing.T) {
	runConcurrentSameEndpointSuite(t, NewMemSubscriptionStore())
}

// TestMongoSubscriptionStore_ConcurrentSameEndpoint runs the suite against
// a real Mongo, gated on ITERION_TEST_MONGO_URI.
func TestMongoSubscriptionStore_ConcurrentSameEndpoint(t *testing.T) {
	runConcurrentSameEndpointSuite(t, newTestMongoSubscriptionStore(t))
}

func TestMemSubscriptionStore_DeleteByUser(t *testing.T) {
	runDeleteByUserSuite(t, NewMemSubscriptionStore())
}

func TestMemSubscriptionStore_UpsertAnswersTheOwner(t *testing.T) {
	runUpsertOwnerSuite(t, NewMemSubscriptionStore())
}

// TestMongoSubscriptionStore_DeleteByUser runs the suite against a real
// Mongo, gated on ITERION_TEST_MONGO_URI like the sibling store suites.
func TestMongoSubscriptionStore_DeleteByUser(t *testing.T) {
	runDeleteByUserSuite(t, newTestMongoSubscriptionStore(t))
}

// TestMongoSubscriptionStore_UpsertAnswersTheOwner runs the owner suite
// against a real Mongo, gated on ITERION_TEST_MONGO_URI.
func TestMongoSubscriptionStore_UpsertAnswersTheOwner(t *testing.T) {
	runUpsertOwnerSuite(t, newTestMongoSubscriptionStore(t))
}

// newTestMongoSubscriptionStore is a schema'd store on a fresh database of
// the Mongo ITERION_TEST_MONGO_URI names, dropped at the end of the test.
func newTestMongoSubscriptionStore(t *testing.T) *MongoSubscriptionStore {
	t.Helper()
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("ITERION_TEST_MONGO_URI not set; skipping Mongo push subscription suite")
	}
	ctx, cancel := mongotest.Ctx(t)
	defer cancel()
	client, err := mongo.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatalf("mongo connect: %v", err)
	}
	nonce := make([]byte, 4)
	_, _ = rand.Read(nonce)
	db := client.Database("iterion_webpush_" + hex.EncodeToString(nonce))
	t.Cleanup(func() {
		drop, dropCancel := mongotest.TeardownCtx()
		defer dropCancel()
		_ = db.Drop(drop)
		_ = client.Disconnect(drop)
	})
	st := NewMongoSubscriptionStore(db)
	if err := st.EnsureSchema(ctx); err != nil {
		t.Fatalf("EnsureSchema: %v", err)
	}
	return st
}
