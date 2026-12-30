package auth

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/auth/orgsso"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// orgServiceFixture wires a Service with an in-memory OrgSSO store plus a team
// and an enabled per-org OIDC provider row. Returns the service, the org id,
// and the provider id.
func orgServiceFixture(t *testing.T, role identity.Role) (*Service, string) {
	t.Helper()
	// Invite-only on purpose: a per-org Keycloak must still onboard new users
	// into its org (the admin opted the IdP in as the org's trust root).
	svc := newTestService(t, SignupInviteOnly)
	store := orgsso.NewMemoryStore()
	svc.orgSSO = store
	ctx := context.Background()
	team, err := svc.store.CreateTeam(ctx, identity.Team{ID: "team-acme", Name: "Acme", Slug: "acme"})
	if err != nil {
		t.Fatalf("create team: %v", err)
	}
	if err := store.Create(ctx, orgsso.OrgSSOProvider{
		ID: "prov1", TenantID: team.ID, Kind: orgsso.KindOIDC, Enabled: true,
		IssuerURL: "https://sso.acme.example/realms/main", ClientID: "iterion",
		DefaultRole: role, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("create provider: %v", err)
	}
	return svc, team.ID
}

func TestLoginForOrg_NewUserOnboardedInviteOnly(t *testing.T) {
	svc, teamID := orgServiceFixture(t, identity.RoleMember)
	ext := oidc.ExternalUser{Provider: "oidc-org-prov1", Subject: "kc-1", Email: "bob@acme.example", Name: "Bob"}
	res, err := svc.LoginWithExternalForOrg(context.Background(), ext, teamID, "prov1", "ua", "ip")
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	if res.ActiveTeamID != teamID {
		t.Errorf("active team = %q, want %q", res.ActiveTeamID, teamID)
	}
	if res.ActiveRole != identity.RoleMember {
		t.Errorf("active role = %q, want member", res.ActiveRole)
	}
	// Idempotent: a second login is a returning user, still lands in the org.
	res2, err := svc.LoginWithExternalForOrg(context.Background(), ext, teamID, "prov1", "ua", "ip")
	if err != nil || res2.ActiveTeamID != teamID {
		t.Fatalf("returning login failed: %v (team %q)", err, res2.ActiveTeamID)
	}
}

func TestLoginForOrg_DefaultRoleAdmin(t *testing.T) {
	svc, teamID := orgServiceFixture(t, identity.RoleAdmin)
	ext := oidc.ExternalUser{Provider: "oidc-org-prov1", Subject: "kc-2", Email: "ann@acme.example"}
	res, err := svc.LoginWithExternalForOrg(context.Background(), ext, teamID, "prov1", "ua", "ip")
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	if res.ActiveRole != identity.RoleAdmin {
		t.Errorf("active role = %q, want admin", res.ActiveRole)
	}
}

func TestLoginForOrg_ExistingEmailRequiresConsent(t *testing.T) {
	svc, teamID := orgServiceFixture(t, identity.RoleMember)
	ctx := context.Background()
	// Pre-existing password account with the same email.
	if _, _, err := svc.CreateUserAndPersonalTeam(ctx, "carol@acme.example", "Carol", "correcthorse", false, identity.UserStatusActive); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	ext := oidc.ExternalUser{Provider: "oidc-org-prov1", Subject: "kc-new", Email: "carol@acme.example"}
	_, err := svc.LoginWithExternalForOrg(ctx, ext, teamID, "prov1", "ua", "ip")
	if !errors.Is(err, ErrLinkRequiresConsent) {
		t.Fatalf("expected ErrLinkRequiresConsent, got %v", err)
	}
}

func TestLoginForOrg_NoDowngrade(t *testing.T) {
	svc, teamID := orgServiceFixture(t, identity.RoleMember) // provider grants member
	ctx := context.Background()
	// First login creates the user as member.
	ext := oidc.ExternalUser{Provider: "oidc-org-prov1", Subject: "kc-owner", Email: "dan@acme.example"}
	res, err := svc.LoginWithExternalForOrg(ctx, ext, teamID, "prov1", "ua", "ip")
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	// Manually promote to owner.
	if err := svc.store.UpsertMembership(ctx, identity.Membership{UserID: res.User.ID, TeamID: teamID, Role: identity.RoleOwner, JoinedAt: time.Now()}); err != nil {
		t.Fatalf("promote: %v", err)
	}
	// Re-login: the member grant must NOT downgrade the owner.
	res2, err := svc.LoginWithExternalForOrg(ctx, ext, teamID, "prov1", "ua", "ip")
	if err != nil {
		t.Fatalf("relogin: %v", err)
	}
	if res2.ActiveRole != identity.RoleOwner {
		t.Errorf("role downgraded to %q, want owner preserved", res2.ActiveRole)
	}
}

func TestLoginForOrg_WrongTenantRejected(t *testing.T) {
	svc, _ := orgServiceFixture(t, identity.RoleMember)
	ext := oidc.ExternalUser{Provider: "oidc-org-prov1", Subject: "kc-x", Email: "eve@acme.example"}
	// providerID prov1 belongs to team-acme; claiming a different tenant must fail.
	_, err := svc.LoginWithExternalForOrg(context.Background(), ext, "team-other", "prov1", "ua", "ip")
	if !errors.Is(err, oidc.ErrUnknownProvider) {
		t.Fatalf("expected ErrUnknownProvider for tenant mismatch, got %v", err)
	}
}

// enableAutoLink flips AutoLinkOnEmail on the fixture provider and wires a
// domain store, returning it so the caller can verify domains.
func enableAutoLink(t *testing.T, svc *Service) *orgsso.MemoryDomainStore {
	t.Helper()
	ctx := context.Background()
	row, err := svc.orgSSO.Get(ctx, "prov1")
	if err != nil {
		t.Fatal(err)
	}
	row.AutoLinkOnEmail = true
	if err := svc.orgSSO.Update(ctx, row); err != nil {
		t.Fatal(err)
	}
	domains := orgsso.NewMemoryDomainStore()
	svc.domains = domains
	return domains
}

func TestLoginForOrg_AutoLinkVerifiedDomain(t *testing.T) {
	svc, teamID := orgServiceFixture(t, identity.RoleMember)
	ctx := context.Background()
	domains := enableAutoLink(t, svc)
	now := time.Now()
	if err := domains.Create(ctx, orgsso.VerifiedDomain{ID: "d1", TenantID: teamID, Domain: "acme.example", VerifiedAt: &now, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := svc.CreateUserAndPersonalTeam(ctx, "bob@acme.example", "Bob", "correcthorse", false, identity.UserStatusActive); err != nil {
		t.Fatal(err)
	}
	ext := oidc.ExternalUser{Provider: "oidc-org-prov1", Subject: "kc-bob", Email: "bob@acme.example"}
	res, err := svc.LoginWithExternalForOrg(ctx, ext, teamID, "prov1", "ua", "ip")
	if err != nil {
		t.Fatalf("auto-link login: %v", err)
	}
	if res.ActiveTeamID != teamID {
		t.Errorf("active team = %q, want %q", res.ActiveTeamID, teamID)
	}
	if _, err := svc.store.GetOIDCLink(ctx, "oidc-org-prov1", "kc-bob"); err != nil {
		t.Errorf("auto-link did not create the OIDC link: %v", err)
	}
}

func TestLoginForOrg_NoAutoLinkUnverifiedDomain(t *testing.T) {
	svc, teamID := orgServiceFixture(t, identity.RoleMember)
	ctx := context.Background()
	enableAutoLink(t, svc) // domain store wired but NOTHING verified
	if _, _, err := svc.CreateUserAndPersonalTeam(ctx, "carol@acme.example", "Carol", "correcthorse", false, identity.UserStatusActive); err != nil {
		t.Fatal(err)
	}
	ext := oidc.ExternalUser{Provider: "oidc-org-prov1", Subject: "kc-carol", Email: "carol@acme.example"}
	if _, err := svc.LoginWithExternalForOrg(ctx, ext, teamID, "prov1", "ua", "ip"); !errors.Is(err, ErrLinkRequiresConsent) {
		t.Fatalf("unverified domain must require consent, got %v", err)
	}
}

func TestLoginForOrg_NoAutoLinkSuperAdmin(t *testing.T) {
	svc, teamID := orgServiceFixture(t, identity.RoleMember)
	ctx := context.Background()
	domains := enableAutoLink(t, svc)
	now := time.Now()
	_ = domains.Create(ctx, orgsso.VerifiedDomain{ID: "d1", TenantID: teamID, Domain: "acme.example", VerifiedAt: &now, CreatedAt: now})
	// Verified domain + opt-in, but the target is a super-admin → never auto-link.
	if _, _, err := svc.CreateUserAndPersonalTeam(ctx, "root@acme.example", "Root", "correcthorse", true, identity.UserStatusActive); err != nil {
		t.Fatal(err)
	}
	ext := oidc.ExternalUser{Provider: "oidc-org-prov1", Subject: "kc-root", Email: "root@acme.example"}
	if _, err := svc.LoginWithExternalForOrg(ctx, ext, teamID, "prov1", "ua", "ip"); !errors.Is(err, ErrLinkRequiresConsent) {
		t.Fatalf("super-admin auto-link must be refused, got %v", err)
	}
}

// An organization's IdP signs nobody in as the administrator of another one, nor
// of a personal space that is not theirs alone. The members of others, and the
// administrators of its own organization, are linked.
func TestLoginForOrg_NoAutoLinkAdminOfAnotherOrg(t *testing.T) {
	type w struct {
		*Service
		user, org, team string // the target, and their own space
	}
	org := func(s *w, user, org string, role identity.OrgRole) error {
		return s.store.UpsertOrgMembership(context.Background(), identity.OrgMembership{UserID: user, OrgID: org, Role: role, JoinedAt: time.Now()})
	}
	team := func(s *w, user, team string, role identity.Role) error {
		return s.store.UpsertMembership(context.Background(), identity.Membership{UserID: user, TeamID: team, Role: role, JoinedAt: time.Now()})
	}
	legacy := func(s *w) error { // from before there were orgs
		_, err := s.store.CreateTeam(context.Background(), identity.Team{ID: "t-legacy", Slug: "t-legacy", Personal: true, CreatedBy: s.user})
		return errors.Join(err, team(s, s.user, "t-legacy", identity.RoleOwner))
	}
	for name, c := range map[string]struct {
		given   func(*w) error
		refused bool
	}{
		"alone in their own space": {func(*w) error { return nil }, false},
		"owner of another":         {func(s *w) error { return org(s, s.user, "o-other", identity.OrgRoleOwner) }, true},
		"admin of another":         {func(s *w) error { return org(s, s.user, "o-other", identity.OrgRoleAdmin) }, true},
		"member of another":        {func(s *w) error { return org(s, s.user, "o-other", identity.OrgRoleMember) }, false},
		"admin of its own":         {func(s *w) error { return org(s, s.user, "o-acme", identity.OrgRoleAdmin) }, false},
		"admin of one that is gone": {func(s *w) error {
			return org(s, s.user, "o-gone", identity.OrgRoleAdmin)
		}, false},
		"a guest in their space": {func(s *w) error { return org(s, "guest", s.org, identity.OrgRoleMember) }, true},
		"a config curator in their space": {func(s *w) error {
			if _, err := s.store.CreateTeam(context.Background(), identity.Team{ID: "t-more", Slug: "t-more", OrgID: s.org}); err != nil {
				return err
			}
			return team(s, "guest", "t-more", identity.RoleConfigCurator)
		}, true},
		"another admin over their team": {func(s *w) error {
			return errors.Join(org(s, s.user, s.org, identity.OrgRoleMember), org(s, "guest", s.org, identity.OrgRoleAdmin))
		}, true},
		"the gateway of another": {func(s *w) error {
			return errors.Join(org(s, s.user, "o-other", identity.OrgRoleMember), s.store.SetOrgGatewayAdmin(context.Background(), s.user, "o-other", true))
		}, true},
		"the gateway of its own": {func(s *w) error {
			return errors.Join(org(s, s.user, "o-acme", identity.OrgRoleMember), s.store.SetOrgGatewayAdmin(context.Background(), s.user, "o-acme", true))
		}, false},
		"the platform's gateway": {func(s *w) error {
			on := true
			_, err := s.store.PatchUser(context.Background(), s.user, identity.UserPatch{GatewayAdmin: &on})
			return err
		}, true},
		"alone in the space of somebody else":          {func(s *w) error { return org(s, s.user, "o-somebody", identity.OrgRoleAdmin) }, true},
		"admin of the team of somebody else":           {func(s *w) error { return team(s, s.user, "t-somebody", identity.RoleAdmin) }, true},
		"alone in a team of their own that has no org": {func(s *w) error { return legacy(s) }, false},
		"a guest in a team of their own that has no org": {func(s *w) error {
			return errors.Join(legacy(s), team(s, "guest", "t-legacy", identity.RoleViewer))
		}, true},
		"admin of a team they founded": {func(s *w) error {
			if _, err := s.store.CreateTeam(context.Background(), identity.Team{ID: "t-founded", Slug: "t-founded", CreatedBy: s.user}); err != nil {
				return err
			}
			return team(s, s.user, "t-founded", identity.RoleAdmin)
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			svc, teamID := orgServiceFixture(t, identity.RoleMember)
			ctx, now := t.Context(), time.Now()
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			domains := enableAutoLink(t, svc)
			must(domains.Create(ctx, orgsso.VerifiedDomain{ID: "d1", TenantID: teamID, Domain: "acme.example", VerifiedAt: &now, CreatedAt: now}))
			for _, o := range []identity.Org{{ID: "o-acme", Slug: "o-acme"}, {ID: "o-other", Slug: "o-other"}, {ID: "o-somebody", Slug: "o-somebody", Personal: true, CreatedBy: "somebody"}} {
				_, err := svc.store.CreateOrg(ctx, o)
				must(err)
			}
			_, err := svc.store.CreateTeam(ctx, identity.Team{ID: "t-somebody", Slug: "t-somebody", Personal: true, CreatedBy: "somebody"})
			must(err)
			acme := "o-acme"
			_, err = svc.store.PatchTeam(ctx, teamID, identity.TeamPatch{OrgID: &acme})
			must(err)
			u, own, err := svc.CreateUserAndPersonalTeam(ctx, "erin@acme.example", "Erin", "correcthorse", false, identity.UserStatusActive)
			must(err)
			must(c.given(&w{svc, u.ID, own.OrgID, own.ID}))
			ext := oidc.ExternalUser{Provider: "oidc-org-prov1", Subject: "kc-erin", Email: "erin@acme.example"}
			_, err = svc.LoginWithExternalForOrg(ctx, ext, teamID, "prov1", "ua", "ip")
			if c.refused && !errors.Is(err, ErrLinkRequiresConsent) || !c.refused && err != nil {
				t.Fatalf("refused %v: %v", c.refused, err)
			}
			if _, err := svc.store.GetOIDCLink(ctx, "oidc-org-prov1", "kc-erin"); (err == nil) == c.refused {
				t.Fatalf("refused %v, and reading the link says %v", c.refused, err)
			}
		})
	}
}

func TestLoginForOrg_NilStoreDisabled(t *testing.T) {
	svc := newTestService(t, SignupOpen) // no orgSSO wired
	ext := oidc.ExternalUser{Provider: "oidc-org-x", Subject: "s", Email: "a@b.c"}
	_, err := svc.LoginWithExternalForOrg(context.Background(), ext, "t", "x", "ua", "ip")
	if !errors.Is(err, oidc.ErrUnknownProvider) {
		t.Fatalf("expected ErrUnknownProvider when orgSSO nil, got %v", err)
	}
}
