package identity

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/iterion-cloud/iterion/pkg/internal/mongotest"
)

// runGatewayAdminSuite: the role over one organization lives and ends with the
// membership, and only its own write gives or takes it. The one over the platform
// is part of the account's authority.
func runGatewayAdminSuite(t *testing.T, s Store) {
	ctx := context.Background()
	const user, org = "gwa-u", "gwa-o"
	if _, err := s.CreateUser(ctx, User{ID: user, Email: user + "@example.org", Status: UserStatusActive, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	put := func(role OrgRole, claims bool) {
		t.Helper()
		if err := s.UpsertOrgMembership(ctx, OrgMembership{UserID: user, OrgID: org, Role: role, JoinedAt: time.Now(), GatewayAdmin: claims}); err != nil {
			t.Fatal(err)
		}
	}
	has := func(when string, want bool) {
		t.Helper()
		m, err := s.GetOrgMembership(ctx, user, org)
		if err != nil || m.GatewayAdmin != want {
			t.Fatalf("%s: %+v, %v; want the role %v", when, m, err, want)
		}
	}
	version := func() int64 {
		t.Helper()
		u, err := s.GetUser(ctx, user)
		if err != nil {
			t.Fatal(err)
		}
		return u.Grants(org, "").Org
	}
	if err := s.SetOrgGatewayAdmin(ctx, user, org, true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the role of somebody who is not a member: %v", err)
	}
	put(OrgRoleMember, true)
	has("a membership that claims it", false)
	for _, on := range []bool{true, false, true} {
		before := version()
		if err := s.SetOrgGatewayAdmin(ctx, user, org, on); err != nil {
			t.Fatal(err)
		}
		has("the role was set", on)
		if after := version(); after <= before {
			t.Fatalf("the grant's version went from %d to %d", before, after)
		}
	}
	put(OrgRoleAdmin, false)
	has("a change of role", true)
	if err := s.DeleteOrgMembership(ctx, user, org); err != nil {
		t.Fatal(err)
	}
	put(OrgRoleMember, false)
	has("a member who came back", false)

	before, err := s.GetUser(ctx, user)
	if err != nil {
		t.Fatal(err)
	}
	on := true
	after, err := s.PatchUser(ctx, user, UserPatch{GatewayAdmin: &on})
	if err != nil || !after.GatewayAdmin || after.IsSuperAdmin || after.AuthorityVersion <= before.AuthorityVersion || after.StandingStamp <= before.StandingStamp {
		t.Fatalf("the platform's role: %+v after %+v, %v", after, before, err)
	}
	taken := after
	taken.GatewayAdmin = false
	if err := s.UpdateUser(ctx, taken); err != nil {
		t.Fatal(err)
	}
	if u, err := s.GetUser(ctx, user); err != nil || u.GatewayAdmin || u.AuthorityVersion <= after.AuthorityVersion || u.StandingStamp <= after.StandingStamp {
		t.Fatalf("a whole-row write took the role: %+v after %+v, %v", u, after, err)
	}
}

func TestMemoryStore_GatewayAdmin(t *testing.T) { runGatewayAdminSuite(t, NewMemoryStore()) }

// TestMongoStore_GatewayAdmin runs the suite against a real Mongo, gated on
// ITERION_TEST_MONGO_URI like the sibling suites.
func TestMongoStore_GatewayAdmin(t *testing.T) {
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("ITERION_TEST_MONGO_URI not set; skipping the gateway administrator suite")
	}
	ctx, cancel := mongotest.Ctx(t)
	defer cancel()
	client, err := mongo.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatalf("mongo connect: %v", err)
	}
	db := client.Database("iterion_identity_gateway_admin_" + strings.ToLower(rand.Text()))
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
	runGatewayAdminSuite(t, st)
}
