package auth

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/orgsso"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
)

func TestW3000GrantAdmissionIsScopedAndRechecked(t *testing.T) {
	s, _, actor := removalFixture(t)
	ctx := t.Context()
	u, err := s.store.GetUser(ctx, actor.UserID)
	if err != nil {
		t.Fatal(err)
	}
	org, team := u.DefaultOrgID, u.DefaultTeamID
	if org == "" || team == "" {
		t.Fatal("missing personal space")
	}
	ctx = WithAdmission(WithIdentity(ctx, actor), u)
	m, err := s.store.GetMembership(ctx, u.ID, team)
	if err != nil {
		t.Fatal(err)
	}
	if m.Provenance == nil || !m.Provenance.Stamp.Matches("grant", string(m.Role)) {
		t.Fatal("unbound initial owner")
	}
	if err = s.store.UpsertMembership(ctx, identity.Membership{UserID: u.ID, TeamID: "elsewhere", Role: identity.RoleViewer}); err != nil {
		t.Fatal(err)
	}
	change := GrantChange{Kind: "test_invitation", OrgID: org, TeamID: team}
	writes := 0
	run := func() error {
		_, err := s.GrantMutation(ctx, actor, change, func(context.Context) error { writes++; return nil })
		return err
	}
	if err := run(); err != nil || writes != 1 {
		t.Fatalf("unrelated grant refused: %v", err)
	}
	// Lose and regain the same role between admission and the transaction.
	// Comparing only its name would miss the intervening change.
	if err = s.store.DeleteMembership(ctx, u.ID, team); err != nil {
		t.Fatal(err)
	}
	if err = s.store.UpsertMembership(ctx, m); err != nil {
		t.Fatal(err)
	}
	if err := run(); !errors.Is(err, ErrNotDerivable) || writes != 1 {
		t.Fatalf("stale grant admitted: %v, %d writes", err, writes)
	}
}

func TestGrantMutationFencesMemberAndKeepsAnchors(t *testing.T) {
	s, _, id := removalFixture(t)
	ctx := t.Context()
	u, err := s.store.GetUser(ctx, id.UserID)
	if err != nil {
		t.Fatal(err)
	}
	member, err := s.store.CreateUser(ctx, identity.User{ID: "member", Email: "member@example.test", Status: identity.UserStatusActive})
	if err != nil {
		t.Fatal(err)
	}
	initial := identity.Membership{UserID: member.ID, TeamID: u.DefaultTeamID, Role: identity.RoleAdmin, JoinedAt: time.Now()}
	if err := s.store.UpsertMembership(withGrantProofs(ctx, mfa.Anchors{"origin"}), initial); err != nil {
		t.Fatal(err)
	}
	u, err = s.store.GetUser(ctx, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	stale := WithTarget(WithAdmission(ctx, u), member)
	change := GrantChange{Kind: "write_team_member", MemberID: member.ID, OrgID: u.DefaultOrgID, TeamID: u.DefaultTeamID, BindingFields: []string{"viewer"}, Demote: true}
	write := func(tx context.Context) error {
		m := initial
		m.Role = identity.RoleViewer
		return s.store.UpsertMembership(withGrantProofs(tx, mfa.Anchors{"granter"}), m)
	}
	if _, err := s.GrantMutation(stale, id, change, write); !errors.Is(err, ErrCredentialConflict) {
		t.Fatalf("target changed: %v", err)
	}
	member, err = s.store.GetUser(ctx, member.ID)
	if err != nil {
		t.Fatal(err)
	}
	ctx, err = WithActID(WithTarget(stale, member), "")
	if err != nil {
		t.Fatal(err)
	}
	for _, again := range []bool{false, true} {
		replayed, err := s.GrantMutation(ctx, id, change, write)
		if err != nil || replayed != again {
			t.Fatalf("replayed=%v err=%v", replayed, err)
		}
	}
	got, err := s.store.GetMembership(ctx, member.ID, initial.TeamID)
	if err != nil || got.Role != identity.RoleViewer || got.Provenance == nil || !got.Provenance.Stamp.Matches("grant", "viewer") || !(mfa.Anchors{"origin", "granter"}).SubsetOf(got.Provenance.Anchors) {
		t.Fatal("role change lost grant provenance")
	}
	after, err := s.store.GetUser(ctx, member.ID)
	if err != nil || after.Grants("", initial.TeamID).Team != member.Grants("", initial.TeamID).Team+1 || after.StandingStamp != member.StandingStamp {
		t.Fatal("retry moved the wrong clock")
	}
	change.BindingFields = []string{"admin"}
	if _, err := s.GrantMutation(ctx, id, change, write); !errors.Is(err, ErrIdempotencyKeyMismatch) {
		t.Fatal("retry widened the requested role")
	}
}

func TestGrantRollbackIncludesProviderAndDomain(t *testing.T) {
	s, _, actor := removalFixture(t)
	ctx := t.Context()
	u, err := s.store.GetUser(ctx, actor.UserID)
	if err != nil {
		t.Fatal(err)
	}
	providers, domains := orgsso.NewMemoryStore(), orgsso.NewMemoryDomainStore()
	refusal := errors.New("stop before publication")
	_, err = s.GrantMutation(WithAdmission(ctx, u), actor, GrantChange{Kind: "create_provider", OrgID: u.DefaultOrgID, OrgOnly: true}, func(tx context.Context) error {
		if err := providers.Create(tx, orgsso.OrgSSOProvider{ID: "test", Kind: orgsso.KindOIDC, TenantID: u.DefaultTeamID}); err != nil {
			return err
		}
		if err := domains.Create(tx, orgsso.VerifiedDomain{ID: "test", Domain: "example.test", TenantID: u.DefaultTeamID}); err != nil {
			return err
		}
		return refusal
	})
	if !errors.Is(err, refusal) {
		t.Fatalf("unexpected transaction result: %v", err)
	}
	if _, err := providers.Get(ctx, "test"); !errors.Is(err, orgsso.ErrNotFound) {
		t.Fatal("provider escaped failed act")
	}
	if _, err := domains.Get(ctx, "test"); err == nil {
		t.Fatal("domain escaped failed act")
	}
}

type readOnlyProvenance struct{ credentialtx.Runner }

func (r readOnlyProvenance) Run(ctx context.Context, fn func(context.Context) error) error {
	return r.Runner.Run(ctx, func(tx context.Context) error {
		if err := fn(tx); err != nil {
			return err
		}
		return ErrCredentialNotDurable
	})
}

func TestStandingUsesLocalReadOnlySnapshotAfterElection(t *testing.T) {
	s, _, actor := removalFixture(t)
	ctx := t.Context()
	if _, err := s.CheckStanding(ctx, actor); err != nil {
		t.Fatal(err)
	}
	s.records.backfill.Transactions = readOnlyProvenance{credentialtx.SharedMemory()}
	if _, err := s.CheckStanding(ctx, actor); err != nil {
		t.Fatalf("read-only standing attempted a majority commit: %v", err)
	}
	// Removing a binding obliges a write. Unlike a read, it must not
	// succeed when the runner cannot obtain a majority acknowledgement.
	u, err := s.store.GetUser(ctx, actor.UserID)
	if err != nil {
		t.Fatal(err)
	}
	p := u.Provenance.Clone()
	p.PasswordStamp = nil
	if _, err := s.store.PatchUser(ctx, u.ID, identity.UserPatch{Provenance: p}); err != nil {
		t.Fatal(err)
	}
	if _, err = s.CheckStanding(ctx, actor); !errors.Is(err, ErrCredentialNotDurable) {
		t.Fatalf("needed annotation accepted: %v", err)
	}
}
