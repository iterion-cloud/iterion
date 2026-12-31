package identity

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/iterion-cloud/iterion/pkg/internal/mongotest"
)

func identified(t *testing.T, s Store, user, org string) string {
	t.Helper()
	m, err := s.IdentifyOrgMembership(context.Background(), user, org)
	if err != nil {
		t.Fatalf("identify %s in %s: %v", user, org, err)
	}
	if m.ID == "" || m.UserID != user || m.OrgID != org {
		t.Fatalf("identify %s in %s answered %+v", user, org, m)
	}
	return m.ID
}

// runOrgMembershipIDSuite: an identifier lasts as long as its membership,
// through every write to it, and no other membership ever has it.
func runOrgMembershipIDSuite(t *testing.T, s Store) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Millisecond)
	put := func(user, org string, role OrgRole, id string) {
		t.Helper()
		if err := s.UpsertOrgMembership(ctx, OrgMembership{ID: id, UserID: user, OrgID: org, Role: role, JoinedAt: now}); err != nil {
			t.Fatalf("upsert %s in %s: %v", user, org, err)
		}
	}
	put("mid-u1", "mid-o1", OrgRoleMember, "")
	put("mid-u1", "mid-o2", OrgRoleMember, "")
	put("mid-u2", "mid-o1", OrgRoleMember, "")
	if m, err := s.GetOrgMembership(ctx, "mid-u1", "mid-o1"); err != nil || m.ID == "" {
		t.Fatalf("a new membership reads %+v, %v: it has no identifier", m, err)
	}
	first := identified(t, s, "mid-u1", "mid-o1")
	if other := identified(t, s, "mid-u1", "mid-o2"); other == first {
		t.Fatal("one account has the same identifier in two organisations")
	}
	if other := identified(t, s, "mid-u2", "mid-o1"); other == first {
		t.Fatal("two accounts have the same identifier")
	}

	put("mid-u1", "mid-o1", OrgRoleAdmin, "")
	if again := identified(t, s, "mid-u1", "mid-o1"); again != first {
		t.Fatalf("a change of role made the identifier %q, was %q", again, first)
	}
	put("mid-u1", "mid-o1", OrgRoleMember, "chosen-by-the-writer")
	if again := identified(t, s, "mid-u1", "mid-o1"); again != first {
		t.Fatalf("a writer made the identifier %q, was %q", again, first)
	}
	got, err := s.GetOrgMembership(ctx, "mid-u1", "mid-o1")
	if err != nil || got.ID != first {
		t.Fatalf("the row reads %+v, %v; want the identifier %q", got, err, first)
	}

	if err := s.DeleteOrgMembership(ctx, "mid-u1", "mid-o1"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := s.IdentifyOrgMembership(ctx, "mid-u1", "mid-o1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("identify a membership that ended: %v, want ErrNotFound", err)
	}
	put("mid-u1", "mid-o1", OrgRoleMember, first)
	if again := identified(t, s, "mid-u1", "mid-o1"); again == first {
		t.Fatal("an account that comes back has its former identifier")
	}
}

func TestMemoryStore_OrgMembershipID(t *testing.T) {
	runOrgMembershipIDSuite(t, NewMemoryStore())
}

// TestMongoStore_OrgMembershipID runs the suite against a real Mongo, gated
// on ITERION_TEST_MONGO_URI like the sibling suites.
func TestMongoStore_OrgMembershipID(t *testing.T) {
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("ITERION_TEST_MONGO_URI not set; skipping Mongo org membership identifier suite")
	}
	ctx, cancel := mongotest.Ctx(t)
	defer cancel()
	client, err := mongo.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatalf("mongo connect: %v", err)
	}
	nonce := make([]byte, 4)
	_, _ = rand.Read(nonce)
	db := client.Database("iterion_identity_membership_id_" + hex.EncodeToString(nonce))
	t.Cleanup(func() {
		drop, dropCancel := mongotest.TeardownCtx()
		defer dropCancel()
		_ = db.Drop(drop)
		_ = client.Disconnect(drop)
	})
	st := NewMongoStore(db)
	if err := st.EnsureSchema(ctx); err != nil {
		t.Fatalf("EnsureSchema: %v", err)
	}
	runOrgMembershipIDSuite(t, st)

	// A row written before memberships had an identifier gets one, the same
	// for everyone who asks at once, and a server of that time keeps it.
	row := bson.M{"user_id": "mid-old", "org_id": "mid-o1", "role": string(OrgRoleMember), "joined_at": time.Now()}
	if _, err := db.Collection(colOrgMemberships).InsertOne(ctx, row); err != nil {
		t.Fatalf("insert a row without an identifier: %v", err)
	}
	ids := make([]string, 8)
	var wg sync.WaitGroup
	for i := range ids {
		wg.Go(func() {
			if m, err := st.IdentifyOrgMembership(ctx, "mid-old", "mid-o1"); err == nil {
				ids[i] = m.ID
			}
		})
	}
	wg.Wait()
	for _, id := range ids {
		if id == "" || id != ids[0] {
			t.Fatalf("readers at once got %q", ids)
		}
	}
	if _, err := db.Collection(colOrgMemberships).UpdateOne(ctx, bson.M{"user_id": "mid-old", "org_id": "mid-o1"},
		bson.M{"$set": bson.M{"role": string(OrgRoleAdmin), "joined_at": time.Now()}}); err != nil {
		t.Fatalf("write like an older server: %v", err)
	}
	if id := identified(t, st, "mid-old", "mid-o1"); id != ids[0] {
		t.Fatalf("an older server's write made the identifier %q, was %q", id, ids[0])
	}
}
