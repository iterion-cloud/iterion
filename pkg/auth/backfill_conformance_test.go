package auth

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/mongotest"
)

type provenanceSessions interface {
	SessionStore
	ProofStore
}

func TestMemoryProvenanceConformance(t *testing.T) {
	store := identity.NewMemoryStore()
	sessions := NewMemorySessionStore()
	evidence := &MemoryEvidence{}
	hints := mfa.NewMemoryStore().LinkEvidence
	a := Backfill{Sessions: sessions, Evidence: evidence, Hints: hints}
	b := Backfill{Sessions: sessions, Evidence: evidence, Hints: hints}
	runProvenanceConformance(t, t.Context(), store, store, sessions, a, b)
}

func TestMongoProvenanceConformance(t *testing.T) {
	db := mongoDBForTest(t, "provenance")
	ctx, cancel := mongotest.Ctx(t)
	defer cancel()
	first := identity.NewMongoStore(db)
	sessions := NewMongoSessionStore(db)
	checkRecord(t, first.EnsureSchema(ctx))
	checkRecord(t, sessions.EnsureSchema(ctx))
	a := Backfill{DB: db}
	b := Backfill{DB: db}
	runProvenanceConformance(t, ctx, first, identity.NewMongoStore(db), sessions, a, b)
}

func runProvenanceConformance(t *testing.T, ctx context.Context, first, second identity.Store, sessions provenanceSessions, a, b Backfill) {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Millisecond)
	user, err := first.CreateUser(ctx, identity.User{ID: "owner", Email: "a@example.org", Status: identity.UserStatusActive, CreatedAt: now.Add(-time.Hour)})
	checkRecord(t, err)
	_, err = first.CreateTeam(ctx, identity.Team{ID: "team", Slug: "team", OrgID: "org", CreatedAt: now})
	checkRecord(t, err)
	member := identity.Membership{UserID: user.ID, Role: identity.RoleAdmin, TeamID: "team", JoinedAt: now}
	org := identity.OrgMembership{UserID: user.ID, Role: identity.OrgRoleAdmin, OrgID: "org", JoinedAt: now}
	link := identity.OIDCLink{UserID: user.ID, Provider: "github", ProviderUserID: "external", CreatedAt: now}
	inv := identity.Invitation{ID: "invite", InvitedBy: user.ID, Email: "b@example.org", Role: identity.RoleMember, TokenHash: "synthetic", TeamID: "team", CreatedAt: now, ExpiresAt: now.Add(time.Hour)}
	checkRecord(t, first.UpsertMembership(ctx, member))
	checkRecord(t, first.UpsertOrgMembership(ctx, org))
	checkRecord(t, first.UpsertOIDCLink(ctx, link))
	checkRecord(t, first.CreateInvitation(ctx, inv))
	checkRecord(t, sessions.CreateSession(ctx, Session{ID: "lineage", UserID: user.ID, IssuedAt: now, ExpiresAt: now.Add(time.Hour), TokenHash: "synthetic"}))
	before, err := sessions.ProofRecords(ctx, user.ID)
	checkRecord(t, err)
	if len(before) != 1 {
		t.Fatal("missing session")
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	type outcome struct {
		changed bool
		err     error
	}
	results := make(chan outcome, 2)
	for _, peer := range []struct {
		store    identity.Store
		backfill Backfill
	}{{first, a}, {second, b}} {
		wg.Go(func() {
			<-start
			_, _, changed, err := peer.backfill.apply(ctx, peer.store, user.ID, time.Time{}, false)
			results <- outcome{changed, err}
		})
	}
	close(start)
	wg.Wait()
	close(results)
	writes := 0
	for out := range results {
		checkRecord(t, out.err)
		if out.changed {
			writes++
		}
	}
	if writes != 1 {
		t.Fatalf("expected one winning migration, got %d", writes)
	}
	current, err := second.GetUser(ctx, user.ID)
	checkRecord(t, err)
	if current.Provenance == nil || !current.Provenance.PasswordStamp.Matches("password", "") || !current.Provenance.StandIn.Equal(mfa.Anchors{mfa.Mail}) {
		t.Fatal("account annotation not durable")
	}
	grant, err := first.GetMembership(ctx, user.ID, "team")
	checkRecord(t, err)
	if !grantBound(grant.Provenance, "admin") || len(grant.Provenance.Anchors) > 0 {
		t.Fatal("grant missing explicit empty set")
	}
	migrated, err := sessions.ProofRecords(ctx, user.ID)
	checkRecord(t, err)
	if len(migrated) != 1 || !migrated[0].valid("session") || !mfa.ProofAnchors(migrated[0].Assurance.Proofs).Contains(mfa.Mail) {
		t.Fatal("session missing stand-in")
	}
	stale := identity.NewGrantProvenance("admin", now)
	for i, err := range []error{
		second.AnnotateMembership(ctx, member, stale),
		second.AnnotateOrgMembership(ctx, org, stale),
		second.AnnotateOIDCLink(ctx, link, link.BindLink(mfa.Credential{}, now)),
		second.AnnotateInvitation(ctx, inv, stale),
		sessions.AnnotateProof(ctx, before[0], mfa.LegacyAssurance(nil), identity.StampProvenance(now, "session", user.ID, "lineage")),
	} {
		if !errors.Is(err, identity.ErrProvenanceChanged) {
			t.Fatalf("stale annotation accepted at %d: %v", i, err)
		}
	}
}
