package auth

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/auth/orgsso"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// The provider rows, accounts and grants are shared by both services. Only
// completed provider identities are supplied at the connector boundary.
type standingRoster struct {
	*testing.T
	a, b         *Service
	owner, admin Identity
	team, org    string
	providers    orgsso.Store
}

func newStandingRoster(t *testing.T, pods atomicPods) *standingRoster {
	a, b, admin, u := pods(t)
	r := &standingRoster{T: t, a: a, b: b, admin: admin, team: u.DefaultTeamID, org: u.DefaultOrgID}
	ctx := t.Context()
	catalog := &MemoryEvidence{}
	r.providers = orgsso.NewMemoryStore()
	if db := a.records.backfill.DB; db != nil {
		providerStore := orgsso.NewMongoStore(db)
		checkRecord(t, providerStore.EnsureSchema(ctx))
		r.providers = providerStore
	}
	for _, p := range []orgsso.OrgSSOProvider{
		{ID: "p", Kind: orgsso.KindOIDC, Enabled: true, DefaultRole: identity.RoleMember},
		{ID: "q", Kind: orgsso.KindOIDC, Enabled: true, DefaultRole: identity.RoleAdmin},
		{ID: "gate", Kind: orgsso.KindGitHub, Enabled: true, AutoProvision: true, Grants: []orgsso.GitHubTeamGrant{{GitHubOrg: "example", TeamSlug: "core", Role: identity.RoleOwner, Verified: true}}},
	} {
		p.TenantID = r.team
		p.DisplayName = p.ID
		checkRecord(t, r.providers.Create(ctx, p))
		catalog.Catalog = append(catalog.Catalog, ProviderFact{ID: p.ID, Kind: p.Kind, TeamID: r.team, DefaultRole: p.DefaultRole})
	}
	for _, s := range []*Service{a, b} {
		s.orgSSO = r.providers
		if s.records.backfill.DB == nil {
			s.records.backfill.Evidence = catalog
		}
	}
	r.owner = signInForAct(t, a, u, challengeFixturePassword)
	return r
}

func standingSlug(id string) string {
	return (orgsso.OrgSSOProvider{ID: id}).OIDCSlug()
}

func (r *standingRoster) anchor(id string) mfa.Anchors {
	if id != "github" {
		id = standingSlug(id)
	}
	return mfa.Anchors{mfa.ProviderAnchor(r.org, id)}
}

func (r *standingRoster) register(label string) Identity {
	login, err := r.b.Register(r.Context(), label+"@example.test", challengeFixturePassword, "Subject", "", "ua", "ip")
	checkRecord(r.T, err)
	id, err := r.a.signer.Verify(login.AccessToken)
	checkRecord(r.T, err)
	return id
}

func (r *standingRoster) verify(id string, role identity.OrgRole, want mfa.Anchors) {
	r.Helper()
	row, err := r.b.store.GetOrgMembership(r.Context(), id, r.org)
	checkRecord(r.T, err)
	if row.Role != role || !grantBound(row.Provenance, string(role)) || !row.Provenance.Anchors.Equal(want) {
		r.Fatal("incorrect organization grant or origin")
	}
}

func (r *standingRoster) verifyTeam(id string, role identity.Role, want mfa.Anchors) {
	r.Helper()
	row, err := r.b.store.GetMembership(r.Context(), id, r.team)
	checkRecord(r.T, err)
	if row.Role != role || !grantBound(row.Provenance, string(role)) || !row.Provenance.Anchors.Equal(want) {
		r.Fatal("incorrect team grant or origin")
	}
}

// This uses the same public role operation and transactional grant store
// as the roster routes. A promotion changes only the target's org grant.
func (r *standingRoster) promote(id string, role identity.OrgRole) error {
	u := standingAccount(r.T, r.a, id)
	ctx := WithTarget(policyRequest(r.T, r.a, r.owner), u)
	change := GrantChange{MemberID: id, OrgID: r.org, OrgOnly: true, Kind: "write_org_member", Role: string(role), BindingFields: []string{"PATCH", string(role)}}
	_, err := r.a.GrantMutation(ctx, r.owner, change, func(tx context.Context) error {
		row, err := r.a.store.GetOrgMembership(tx, id, r.org)
		if err != nil {
			return err
		}
		row.Role = role
		return r.a.store.UpsertOrgMembership(tx, row)
	})
	if err == nil {
		after := standingAccount(r.T, r.b, id)
		old, next := u.Grants(r.org, r.team), after.Grants(r.org, r.team)
		if next.Org != old.Org+1 || next.Team != old.Team || after.StandingStamp != u.StandingStamp || after.CredentialVersion != u.CredentialVersion || after.Touch <= u.Touch {
			r.Fatal("promotion moved an unrelated version or failed to touch its target")
		}
	}
	return err
}

func (r *standingRoster) invite(actor, subject Identity, role identity.Role, want mfa.Anchors) {
	r.Helper()
	grant := identity.OrgRoleMember
	if role == identity.RoleAdmin {
		grant = identity.OrgRoleAdmin
	}
	r.inviteRoles(actor, subject, role, grant, want)
}

func (r *standingRoster) inviteRoles(actor, subject Identity, role identity.Role, grant identity.OrgRole, want mfa.Anchors) {
	r.Helper()
	member := standingAccount(r.T, r.b, subject.UserID)
	req := InvitationRequest{InvitedBy: actor.UserID, TeamID: r.team, Email: member.Email, Role: role, OrgRole: grant}
	value, inv, err := standingInvite(r.T, r.a, actor, req)
	checkRecord(r.T, err)
	if !grantBound(inv.Provenance, string(role)+"/"+string(grant)) || !inv.Provenance.Anchors.Equal(want) {
		r.Fatal("invitation lost its sponsor's authority")
	}
	_, err = r.b.AcceptInvitationForExistingUser(policyRequest(r.T, r.b, subject), subject.UserID, value)
	checkRecord(r.T, err)
}

func (r *standingRoster) ordinary(actor Identity, provider string, want bool) {
	r.Helper()
	row, err := r.providers.Get(r.Context(), provider)
	checkRecord(r.T, err)
	change := GrantChange{Kind: "update_provider", OrgID: r.org, TeamID: r.team, OrgOnly: true, Provider: row.OIDCSlug(), BindingFields: []string{row.ID, "renamed"}}
	_, err = r.a.GrantMutation(policyRequest(r.T, r.a, actor), actor, change, func(tx context.Context) error {
		row.DisplayName = "renamed"
		return r.providers.Update(tx, row)
	})
	after, e := r.providers.Get(r.Context(), provider)
	checkRecord(r.T, e)
	if want && err != nil || !want && !errors.Is(err, ErrNotDerivable) || (after.DisplayName == "renamed") != want {
		r.Fatal("ordinary configuration change ignored the grant's origin or role")
	}
}

func (r *standingRoster) providerOwner() Identity {
	ext := oidc.ExternalUser{Provider: standingSlug("p"), Subject: "sponsor", Email: "sponsor@example.test"}
	actor := verifiedLinkLogin(r.T, r.a, ext)
	if !mfa.ProofAnchors(matrixProofs(r.T, r.a, actor)).Equal(r.anchor("p")) {
		r.Fatal("primary proof lacks provider authority")
	}
	checkRecord(r.T, r.b.store.UpsertMembership(r.Context(), identity.Membership{UserID: actor.UserID, TeamID: r.team, Role: identity.RoleOwner, JoinedAt: r.b.now()}))
	checkRecord(r.T, r.b.store.UpsertOrgMembership(r.Context(), identity.OrgMembership{UserID: actor.UserID, OrgID: r.org, Role: identity.OrgRoleOwner, JoinedAt: r.b.now()}))
	return actor
}

// An invitation that upgrades only a team grant must update the member
// mirror just as a provider login does. Higher org grants stand on their own.
func standingInvitationMirror(t *testing.T, pods atomicPods) {
	// The sponsor's team grant is clean and its org grant is not: an
	// invitation that also gives an org role rests on both.
	t.Run("W139/InvitationMirror/OrgGrantOfTheSponsor", func(t *testing.T) {
		r := newStandingRoster(t, pods)
		sponsor, member := r.register("lead"), r.register("joined")
		checkRecord(t, r.b.store.UpsertMembership(r.Context(), identity.Membership{UserID: sponsor.UserID, TeamID: r.team, Role: identity.RoleOwner, JoinedAt: r.b.now()}))
		checkRecord(t, r.b.store.UpsertOrgMembership(withGrantProofs(r.Context(), r.anchor("p")), identity.OrgMembership{UserID: sponsor.UserID, OrgID: r.org, Role: identity.OrgRoleAdmin, JoinedAt: r.b.now()}))
		r.verifyTeam(sponsor.UserID, identity.RoleOwner, mfa.Anchors{})
		sponsor = signInForAct(t, r.a, standingAccount(t, r.a, sponsor.UserID), challengeFixturePassword)
		r.invite(sponsor, member, identity.RoleAdmin, r.anchor("p"))
		r.verify(member.UserID, identity.OrgRoleAdmin, r.anchor("p"))
	})
	for _, path := range []string{"First", "Promotion", "PriorTeamOrigin", "IndependentAdmin"} {
		t.Run("W139/InvitationMirror/"+path, func(t *testing.T) {
			r := newStandingRoster(t, pods)
			sponsor := completeEnrollment(t, r.a, r.providerOwner())
			member := r.register("joined")
			armProofs(r.a.now(), r.a, r.b)
			want := r.anchor("p")
			if path != "First" {
				r.invite(r.owner, member, identity.RoleMember, mfa.Anchors{})
				r.verify(member.UserID, identity.OrgRoleMember, mfa.Anchors{})
			}
			switch path {
			case "PriorTeamOrigin":
				row, err := r.b.store.GetMembership(t.Context(), member.UserID, r.team)
				checkRecord(t, err)
				checkRecord(t, r.b.store.UpsertMembership(withGrantProofs(t.Context(), r.anchor("q")), row))
				r.verifyTeam(member.UserID, identity.RoleMember, r.anchor("q"))
				want = mfa.Union(want, r.anchor("q"))
			case "IndependentAdmin":
				checkRecord(t, r.promote(member.UserID, identity.OrgRoleAdmin))
			}
			r.inviteRoles(sponsor, member, identity.RoleAdmin, identity.OrgRoleMember, r.anchor("p"))
			r.verifyTeam(member.UserID, identity.RoleAdmin, want)
			if path == "IndependentAdmin" {
				r.verify(member.UserID, identity.OrgRoleAdmin, mfa.Anchors{})
				return
			}
			r.verify(member.UserID, identity.OrgRoleMember, want)
			checkRecord(t, r.promote(member.UserID, identity.OrgRoleAdmin))
			r.verify(member.UserID, identity.OrgRoleAdmin, want)
		})
	}
}

func standingGrants(t *testing.T, pods atomicPods) {
	standingInvitationMirror(t, pods)
	standingLegacyGrants(t, pods)
	t.Run("W157/LegacySponsor/FirstReadPromotion", func(t *testing.T) {
		r := newStandingRoster(t, pods)
		member := r.register("prior")
		login := AuditFact{Action: "auth.login.succeeded", Actor: r.admin.UserID}
		login.Meta.Provider = standingSlug("p")
		r.historical(login)
		r.legacyGrant(member.UserID, r.admin.UserID, "", identity.RoleMember, identity.OrgRoleMember)
		checkRecord(t, r.promote(member.UserID, identity.OrgRoleAdmin))
		r.verify(member.UserID, identity.OrgRoleAdmin, r.anchor("p"))
	})
	t.Run("W139/TeamUpgrade/LegacySponsor", func(t *testing.T) {
		r := newStandingRoster(t, pods)
		member := r.register("prior")
		login := AuditFact{Action: "auth.login.succeeded", Actor: r.owner.UserID}
		login.Meta.Provider = standingSlug("p")
		r.historical(login)
		r.legacyGrant(member.UserID, r.owner.UserID, "", identity.RoleMember, identity.OrgRoleMember)
		ctx, err := r.a.providerGrant(t.Context(), r.team, standingSlug("q"))
		checkRecord(t, err)
		checkRecord(t, r.a.grantMembership(ctx, member.UserID, r.team, identity.RoleAdmin, identity.MembershipSourceOIDCSSO, r.a.now()))
		want := mfa.Union(r.anchor("p"), r.anchor("q"))
		r.verify(member.UserID, identity.OrgRoleMember, want)
		r.verifyTeam(member.UserID, identity.RoleAdmin, want)
	})
	t.Run("W2201/HeldOrgMutation/InvitationRank", func(t *testing.T) { standingInvitationRank(t, pods) })
	t.Run("W139/TeamUpgrade/ConcurrentPromotion", func(t *testing.T) { standingConcurrentPromotion(t, pods) })
	t.Run("W141/LegacyAnchor", func(t *testing.T) { standingLegacyAnchor(t, pods) })
	t.Run("W146/FullPatProof", func(t *testing.T) { standingFrozenPAT(t, pods) })
	for _, test := range []string{"W45/InheritedGrant", "W69/PromotedInvitation"} {
		t.Run(test, func(t *testing.T) {
			r := newStandingRoster(t, pods)
			sponsor := completeEnrollment(t, r.a, r.providerOwner())
			invited := r.register("invitee")
			armProofs(r.a.now(), r.a, r.b)
			role := identity.RoleAdmin
			if test == "W69/PromotedInvitation" {
				role = identity.RoleMember
			}
			r.invite(sponsor, invited, role, r.anchor("p"))
			invited = completeEnrollment(t, r.b, invited)
			if role == identity.RoleMember {
				r.verify(invited.UserID, identity.OrgRoleMember, r.anchor("p"))
				checkRecord(t, r.promote(invited.UserID, identity.OrgRoleAdmin))
			}
			r.verify(invited.UserID, identity.OrgRoleAdmin, r.anchor("p"))
			r.ordinary(invited, "p", false)
			r.ordinary(invited, "q", true)
			next := r.register("next")
			r.invite(invited, next, identity.RoleMember, r.anchor("p"))
			r.verify(next.UserID, identity.OrgRoleMember, r.anchor("p"))
		})
	}

	for _, test := range []string{"W85/GitHubCap", "W93/PromotedGitHub", "W177/Reinvited"} {
		t.Run(test, func(t *testing.T) {
			r := newStandingRoster(t, pods)
			github := oidc.ExternalUser{Provider: "github", Subject: "member", Email: "member@example.test", Groups: []string{"example/core"}}
			member := verifiedLinkLogin(t, r.b, github)
			want := r.anchor("github")
			r.verify(member.UserID, identity.OrgRoleMember, want)
			r.verifyTeam(member.UserID, identity.RoleMember, want)
			member = completeEnrollment(t, r.b, member)
			armProofs(r.a.now(), r.a, r.b)
			r.ordinary(member, "q", false)
			switch test {
			case "W93/PromotedGitHub":
				checkRecord(t, r.promote(member.UserID, identity.OrgRoleAdmin))
			case "W177/Reinvited":
				r.invite(r.owner, member, identity.RoleAdmin, mfa.Anchors{})
				r.verifyTeam(member.UserID, identity.RoleAdmin, want)
			default:
				return
			}
			r.verify(member.UserID, identity.OrgRoleAdmin, want)
			r.ordinary(member, "p", true)
		})
	}

	for _, test := range []string{"W108/ProvisionedRole", "W139/TeamUpgrade"} {
		t.Run(test, func(t *testing.T) {
			r := newStandingRoster(t, pods)
			m := r.register("oidc")
			if test == "W139/TeamUpgrade" {
				r.invite(r.owner, m, identity.RoleMember, mfa.Anchors{})
			}
			now := proofClock(t, r.a, r.b)
			m, _, uri := enrollForRemoval(t, r.a, m)
			armProofs(*now, r.a, r.b)
			q := oidc.ExternalUser{Provider: standingSlug("q"), Subject: "account", Email: "oidc@example.test", AuthTime: *now}
			linkFixture(t, r.b, m, q)
			*now = now.Add(time.Minute)
			login, err := r.b.LoginWithExternalForOrg(t.Context(), q, r.team, "q", "ua", "ip")
			question := mustChallengeOnly(t, login, err, mfa.KindTOTP)
			_, err = r.a.VerifySecondFactor(t.Context(), question.Ticket, mfa.KindTOTP, "", confirmBootEnrollment(t, uri, *now), "ua", "ip")
			checkRecord(t, err)
			want := r.anchor("q")
			r.verifyTeam(m.UserID, identity.RoleAdmin, want)
			r.verify(m.UserID, identity.OrgRoleMember, want)
			if test == "W108/ProvisionedRole" {
				checkRecord(t, r.promote(m.UserID, identity.OrgRoleAdmin))
				r.ordinary(m, "q", false)
				r.ordinary(m, "p", true)
			} else {
				seat, err := r.b.store.GetMembership(t.Context(), m.UserID, r.team)
				checkRecord(t, err)
				if seat.InvitedBy != r.owner.UserID || seat.Source == identity.MembershipSourceOIDCSSO {
					t.Fatal("provider upgrade replaced the manual source")
				}
				before := standingAccount(t, r.b, m.UserID).Grants(r.org, r.team)
				ctx, err := r.a.providerGrant(t.Context(), r.team, q.Provider)
				checkRecord(t, err)
				checkRecord(t, r.a.grantMembership(ctx, m.UserID, r.team, identity.RoleAdmin, identity.MembershipSourceOIDCSSO, *now))
				if after := standingAccount(t, r.b, m.UserID).Grants(r.org, r.team); after != before {
					t.Fatal("repeat sign-in rewrote an existing grant")
				}
				next := r.register("next")
				r.invite(m, next, identity.RoleMember, want)
				checkRecord(t, r.promote(next.UserID, identity.OrgRoleAdmin))
				r.verify(next.UserID, identity.OrgRoleAdmin, want)
				r.ordinary(next, "q", false)
			}
		})
	}

	t.Run("W69/PromotedInvitation/Provisioned", func(t *testing.T) {
		r := newStandingRoster(t, pods)
		ctx := t.Context()
		q := oidc.ExternalUser{Provider: standingSlug("q"), Subject: "provisioned", Email: "new@example.test", AuthTime: r.a.now()}
		login, err := r.a.LoginWithExternalForOrg(ctx, q, r.team, "q", "ua", "ip")
		checkRecord(t, err)
		u := standingAccount(t, r.b, login.User.ID)
		r.verify(u.ID, identity.OrgRoleMember, r.anchor("q"))
		askReset(t, r.b, u)
		replacement, err := r.a.ConfirmPasswordReset(ctx, "synthetic", replacementPassword, "ua", "ip")
		checkRecord(t, err)
		actor, err := r.b.signer.Verify(replacement.AccessToken)
		checkRecord(t, err)
		actor = completeEnrollment(t, r.a, actor)
		armProofs(r.b.now(), r.a, r.b)
		checkRecord(t, r.promote(u.ID, identity.OrgRoleAdmin))
		r.verify(u.ID, identity.OrgRoleAdmin, r.anchor("q"))
		r.ordinary(actor, "q", false)
		r.ordinary(actor, "p", true)
	})

	t.Run("W126/BeforeBoth", func(t *testing.T) {
		r := newStandingRoster(t, pods)
		actor := r.providerOwner()
		ext := oidc.ExternalUser{Provider: "google", Subject: "third", Email: "sponsor@example.test"}
		linkFixture(t, r.a, actor, ext)
		link, err := r.b.store.GetOIDCLink(t.Context(), ext.Provider, ext.Subject)
		checkRecord(t, err)
		if !link.Bound() || !link.Provenance.Credential.Anchors.Equal(r.anchor("p")) {
			t.Fatal("dormant link lost the provider anchor")
		}
		actor.OrgID, actor.TeamID = r.org, r.team
		personal := partialPersonalRow(t, r.a, actor)
		r.b.SetPATReader(r.a.readPAT, r.a.writePAT)
		r.a.mailer = &captureMailer{}
		member := r.register("dormant")
		r.invite(personal, member, identity.RoleAdmin, r.anchor("p"))
		r.verify(member.UserID, identity.OrgRoleAdmin, r.anchor("p"))
		r.ordinary(member, "p", false)
	})
	for _, test := range []string{"invite", "promote"} {
		for _, order := range []string{"first", "held", "retry"} {
			t.Run("W2201/HeldOrgMutation/"+test+"/"+order, func(t *testing.T) {
				r := newStandingRoster(t, pods)
				r.owner = completeEnrollment(t, r.a, r.owner)
				m := r.register("subject")
				armProofs(r.a.now(), r.a, r.b)
				if test == "promote" {
					r.invite(r.owner, m, identity.RoleMember, mfa.Anchors{})
				}
				signOut := func() { signOutEverywhere(t, r.b, r.owner) }
				switch order {
				case "held":
					betweenAdmissionAndWrite(t, r.a, signOut)
				case "retry":
					conflictAfterPolicyWrite(t, r.a, signOut)
				}
				var err error
				if test == "promote" {
					err = r.promote(m.UserID, identity.OrgRoleOwner)
				} else {
					_, _, err = standingInvite(t, r.a, r.owner, InvitationRequest{TeamID: r.team, InvitedBy: r.owner.UserID, Email: "pending@example.test", Role: identity.RoleAdmin, OrgRole: identity.OrgRoleAdmin})
				}
				if order == "first" {
					checkRecord(t, err)
					if test == "promote" {
						r.verify(m.UserID, identity.OrgRoleOwner, mfa.Anchors{})
					} else {
						pending, e := r.b.store.PendingByInviter(t.Context(), r.owner.UserID)
						if e != nil || len(pending) != 1 {
							t.Fatal("missing invitation before logout")
						}
					}
					signOut()
				} else if !errors.Is(err, ErrSessionRevoked) {
					t.Fatal("missing owner standing recheck")
				}
				pending, e := r.b.store.PendingByInviter(t.Context(), r.owner.UserID)
				if e != nil || len(pending) != 0 {
					t.Fatal("invitation survived logout")
				}
				if test == "promote" && order != "first" {
					r.verify(m.UserID, identity.OrgRoleMember, mfa.Anchors{})
				}
			})
		}
	}
}

// Populate rows as written before provenance and the policy transition
// hook existed. Restore the normal hook before the migration or any login.
func (r *standingRoster) legacyGrant(user, sponsor, provider string, team identity.Role, org identity.OrgRole) {
	r.Helper()
	ctx := r.Context()
	store := r.a.store.(grantGuard).Store
	hooks := store.(interface {
		SetGrantTransition(identity.GrantTransition)
	})
	hooks.SetGrantTransition(nil)
	defer hooks.SetGrantTransition(r.a.grantTransition)
	u := standingAccount(r.T, r.a, user)
	if provider != "" {
		slug := provider
		if slug != "github" {
			slug = standingSlug(provider)
		}
		checkRecord(r.T, store.UpsertOIDCLink(ctx, identity.OIDCLink{UserID: user, Provider: slug, ProviderUserID: user, CreatedAt: u.CreatedAt}))
	}
	source := ""
	if provider == "github" {
		source = identity.MembershipSourceGitHubSSO
	}
	checkRecord(r.T, store.UpsertMembership(ctx, identity.Membership{UserID: user, TeamID: r.team, InvitedBy: sponsor, Role: team, Source: source, JoinedAt: u.CreatedAt}))
	checkRecord(r.T, store.UpsertOrgMembership(ctx, identity.OrgMembership{UserID: user, OrgID: r.org, Role: org, JoinedAt: u.CreatedAt}))
}

func (r *standingRoster) historical(event AuditFact) {
	r.Helper()
	if db := r.a.records.backfill.DB; db != nil {
		_, err := db.Collection("audit_events").InsertOne(r.Context(), event)
		checkRecord(r.T, err)
	} else {
		history := r.a.records.backfill.Evidence.(*MemoryEvidence)
		history.Trail = append(history.Trail, event)
	}
}

func (r *standingRoster) migrate(user string) {
	r.Helper()
	raw := r.a.store.(grantGuard).Store
	_, _, err := r.a.records.backfill.LoadProvenance(r.Context(), raw, user, time.Time{}, false)
	checkRecord(r.T, err)
}

func standingLegacyGrants(t *testing.T, pods atomicPods) {
	for _, test := range []string{"W127/LegacyGitHub", "W143/DeletedTeamSeat"} {
		t.Run(test, func(t *testing.T) {
			r := newStandingRoster(t, pods)
			old := r.register("old")
			r.legacyGrant(old.UserID, "", "github", identity.RoleMember, identity.OrgRoleMember)
			if test == "W143/DeletedTeamSeat" {
				raw := r.a.store.(grantGuard).Store
				hooks := raw.(interface {
					SetGrantTransition(identity.GrantTransition)
				})
				hooks.SetGrantTransition(nil)
				checkRecord(t, raw.DeleteMembership(t.Context(), old.UserID, r.team))
				hooks.SetGrantTransition(r.a.grantTransition)
			}
			r.migrate(old.UserID)
			want := r.anchor("github")
			r.verify(old.UserID, identity.OrgRoleMember, want)
			checkRecord(t, r.promote(old.UserID, identity.OrgRoleAdmin))
			r.verify(old.UserID, identity.OrgRoleAdmin, want)
			r.ordinary(old, "p", true)
		})
	}
	t.Run("W142/LegacyRoleUpgrade", func(t *testing.T) {
		r := newStandingRoster(t, pods)
		actor := r.register("actor")
		r.legacyGrant(actor.UserID, r.owner.UserID, "q", identity.RoleAdmin, identity.OrgRoleMember)
		r.migrate(actor.UserID)
		want := r.anchor("q")
		r.verifyTeam(actor.UserID, identity.RoleAdmin, want)
		r.verify(actor.UserID, identity.OrgRoleMember, want)
		next := r.register("target")
		r.invite(actor, next, identity.RoleMember, want)
		checkRecord(t, r.promote(next.UserID, identity.OrgRoleAdmin))
		r.verify(next.UserID, identity.OrgRoleAdmin, want)
		r.ordinary(next, "q", false)
		r.ordinary(next, "p", true)
	})
	for _, test := range []string{"W157/LegacySponsor/Invited", "W157/LegacySponsor/Promoted", "W178/MigrationOrder/MiddleFirst", "W178/MigrationOrder/LastFirst"} {
		t.Run(test, func(t *testing.T) {
			r := newStandingRoster(t, pods)
			owner := r.owner.UserID
			middle := r.register("middle")
			last := middle
			invitedBy := owner
			login := AuditFact{Action: "auth.login.succeeded", Actor: owner}
			login.Meta.Provider = standingSlug("p")
			r.historical(login)
			if test == "W157/LegacySponsor/Promoted" {
				invitedBy = ""
				r.historical(AuditFact{Action: "member.role_changed", Tenant: r.team, Actor: owner, Target: middle.UserID})
			}
			r.legacyGrant(middle.UserID, invitedBy, "", identity.RoleAdmin, identity.OrgRoleAdmin)
			switch test {
			case "W178/MigrationOrder/MiddleFirst", "W178/MigrationOrder/LastFirst":
				last = r.register("last")
				r.legacyGrant(last.UserID, middle.UserID, "", identity.RoleAdmin, identity.OrgRoleAdmin)
				if test == "W178/MigrationOrder/LastFirst" {
					r.migrate(last.UserID)
				}
			}
			r.migrate(middle.UserID)
			r.migrate(last.UserID)
			for _, user := range []string{middle.UserID, last.UserID} {
				r.verifyTeam(user, identity.RoleAdmin, r.anchor("p"))
				r.verify(user, identity.OrgRoleAdmin, r.anchor("p"))
			}
			r.ordinary(last, "p", false)
			r.ordinary(last, "q", true)
		})
	}
}

// W146 separates the opening provider proof from a later, clean challenge.
// The token freezes both. The grant to exercise is still live at invite time.
func standingFrozenPAT(t *testing.T, pods atomicPods) {
	r := newStandingRoster(t, pods)
	ctx := t.Context()
	now := proofClock(t, r.a, r.b)
	owner, _, uri := enrollForRemoval(t, r.a, r.owner)
	ext := oidc.ExternalUser{Provider: standingSlug("p"), Subject: "actor", Email: standingAccount(t, r.a, owner.UserID).Email, AuthTime: *now}
	linkFixture(t, r.b, owner, ext)
	*now = now.Add(time.Minute)
	result, err := r.a.LoginWithExternal(ctx, ext, "ua", "ip")
	p := mustChallengeOnly(t, result, err, mfa.KindTOTP)
	result, err = r.b.VerifySecondFactor(ctx, p.Ticket, mfa.KindTOTP, "", confirmBootEnrollment(t, uri, *now), "ua", "ip")
	checkRecord(t, err)
	owner, err = r.a.signer.Verify(result.AccessToken)
	checkRecord(t, err)
	opening := matrixProofs(t, r.a, owner)
	if len(opening) != 2 || opening[1].Method != mfa.KindTOTP || !mfa.ProofAnchors(opening).Equal(r.anchor("p")) {
		t.Fatal("missing provider and TOTP opening")
	}
	*now = now.Add(16 * time.Minute)
	challenge := requireStep(t, r.a, owner, enrollAction(owner), mfa.KindTOTP, nil)
	answer, err := r.b.VerifyStepUp(ctx, owner, challenge.Ticket, mfa.KindTOTP, opening[1].FactorID, confirmBootEnrollment(t, uri, *now), "ua", "ip")
	checkRecord(t, err)
	owner, err = r.a.signer.Verify(answer.AccessToken)
	checkRecord(t, err)
	personal := partialPersonalRow(t, r.a, owner)
	r.b.SetPATReader(r.a.readPAT, r.a.writePAT)
	r.a.mailer = &captureMailer{}
	frozen, err := r.a.readPAT(ctx, personal.CredentialID, *now)
	checkRecord(t, err)
	if frozen.Assurance == nil || len(frozen.Assurance.Latest()) != 1 || len(mfa.ProofAnchors(frozen.Assurance.Latest())) != 0 || !mfa.ProofAnchors(frozen.Assurance.Proofs).Equal(r.anchor("p")) {
		t.Fatal("the mint failed to freeze the opening and later TOTP")
	}
	first := r.register("first")
	r.invite(personal, first, identity.RoleAdmin, r.anchor("p"))
	r.verify(first.UserID, identity.OrgRoleAdmin, r.anchor("p"))
	seat, err := r.b.store.GetMembership(ctx, owner.UserID, r.team)
	checkRecord(t, err)
	checkRecord(t, r.b.store.UpsertMembership(withGrantProofs(ctx, r.anchor("q")), seat))
	want := mfa.Union(r.anchor("p"), r.anchor("q"))
	next := r.register("second")
	r.invite(personal, next, identity.RoleAdmin, want)
	r.verify(next.UserID, identity.OrgRoleAdmin, want)
}

// Legacy PAT rows can be projected through ProofStore without a bearer.
// Use the actual PAT collection on Mongo and the memory projection on
// memory. The typed snapshot feeds the same reader as in partialPersonal.
func (r *standingRoster) legacyPAT() Identity {
	r.Helper()
	ctx := r.Context()
	var store ProofStore
	user := r.owner.UserID
	now := r.a.now()
	const id = "old-pat"
	if db := r.a.records.backfill.DB; db != nil {
		collection := db.Collection(patCollection)
		_, err := collection.InsertOne(ctx, ProofRecord{ID: id, UserID: user, CreatedAt: now.Add(-time.Hour)})
		checkRecord(r.T, err)
		store = mongoProofs{collection: collection}
	} else {
		rows := NewMemorySessionStore()
		checkRecord(r.T, rows.CreateSession(ctx, Session{ID: id, UserID: user, IssuedAt: now.Add(-time.Hour), ExpiresAt: now.Add(time.Hour)}))
		store = rows
	}
	r.a.records.backfill.PATs = store
	r.b.records.backfill.PATs = store
	r.migrate(user)
	records, err := store.ProofRecords(ctx, user)
	checkRecord(r.T, err)
	if len(records) != 1 || !records[0].valid("pat") || !mfa.ProofAnchors(records[0].Assurance.Proofs).Equal(r.anchor("p")) {
		r.Fatal("the legacy token did not acquire the provider anchor")
	}
	row := records[0]
	u := standingAccount(r.T, r.a, user)
	p := &partialPAT{row: PATSnapshot{ID: id, UserID: user, TeamID: r.team, Usable: true, Floor: u.TokenFloor, RevocationFloor: u.TokenRevocationFloor, Assurance: row.Assurance, Stamp: row.ProofStamp}}
	read := func(tx context.Context, key string, _ time.Time) (PATSnapshot, error) {
		if key != id {
			return PATSnapshot{}, ErrTokenInvalid
		}
		rows, e := store.ProofRecords(tx, user)
		if e != nil {
			return PATSnapshot{}, e
		}
		if len(rows) != 1 || !rows[0].valid("pat") {
			return PATSnapshot{}, ErrTokenInvalid
		}
		current := p.row
		current.Assurance, current.Stamp = rows[0].Assurance, rows[0].ProofStamp
		return current, nil
	}
	r.a.SetPATReader(read, p)
	r.b.SetPATReader(read, p)
	return Identity{UserID: user, Credential: CredentialPAT, CredentialID: id, TeamID: r.team, OrgID: r.org, TeamPin: r.team, OrgPin: r.org}
}

func standingLegacyAnchor(t *testing.T, pods atomicPods) {
	r := newStandingRoster(t, pods)
	ctx := t.Context()
	slug := standingSlug("p")
	now := r.a.now()
	for _, id := range []string{r.admin.UserID, r.owner.UserID} {
		u := standingAccount(t, r.a, id)
		checkRecord(t, r.a.store.UpsertOIDCLink(ctx, identity.OIDCLink{UserID: id, Provider: slug, ProviderUserID: id, CreatedAt: u.CreatedAt}))
	}
	const root = "old-session"
	checkRecord(t, r.a.sessions.CreateSession(ctx, Session{ID: root, UserID: r.admin.UserID, TokenHash: "fixture", IssuedAt: now.Add(-time.Hour), ExpiresAt: now.Add(time.Hour)}))
	r.migrate(r.admin.UserID)
	legacy := r.admin
	legacy.SessionLineage = root
	if !mfa.ProofAnchors(matrixProofs(t, r.b, legacy)).Equal(r.anchor("p")) {
		t.Fatal("legacy opening did not acquire the provider anchor")
	}
	checkRecord(t, r.a.UnlinkExternal(WithIdentity(ctx, legacy), legacy.UserID, slug, legacy.UserID))
	google := oidc.ExternalUser{Provider: "google", Subject: "account", Email: standingAccount(t, r.a, legacy.UserID).Email}
	linkFixture(t, r.b, legacy, google)
	got, err := r.a.store.GetOIDCLink(ctx, google.Provider, google.Subject)
	checkRecord(t, err)
	if !got.Bound() || !got.Provenance.Credential.Anchors.Equal(r.anchor("p")) {
		t.Fatal("legacy session lost the provider anchor after unlink")
	}
	actor := verifiedLinkLogin(t, r.b, google)
	if _, err = r.a.BeginTOTP(ctx, actor, mfa.TransportPQ); err == nil {
		t.Fatal("unproven Google link authorized enrolment")
	}
	personal := r.legacyPAT()
	checkRecord(t, r.b.UnlinkExternal(WithIdentity(ctx, personal), personal.UserID, slug, personal.UserID))
	r.a.mailer = &captureMailer{}
	member := r.register("invitee")
	r.invite(personal, member, identity.RoleAdmin, r.anchor("p"))
	r.verify(member.UserID, identity.OrgRoleAdmin, r.anchor("p"))
}

func TestStepUpStandingAvailability(t *testing.T)      { standingAvailability(t, memoryActPods) }
func TestMongoStepUpStandingAvailability(t *testing.T) { standingAvailability(t, mongoActPods) }

func standingAvailability(t *testing.T, pods atomicPods) {
	r := newStandingRoster(t, pods)
	r.owner = completeEnrollment(t, r.b, r.owner)
	armProofs(r.a.now(), r.a, r.b)
	req := policyRequest(t, r.a, r.owner)
	before := standingAccount(t, r.b, r.owner.UserID)
	staged := false
	_, err := r.a.GrantMutation(req, r.owner, GrantChange{TeamID: r.team, OrgID: r.org, Kind: "mint_invitation"}, func(tx context.Context) error {
		if err := r.a.store.CreateInvitation(tx, identity.Invitation{ID: "invitation", TeamID: r.team, Role: identity.RoleMember, InvitedBy: r.owner.UserID, CreatedAt: r.a.now(), ExpiresAt: r.a.now().Add(time.Hour)}); err != nil {
			return err
		}
		staged = true
		r.a.SetStepUpObserver(nil)
		return nil
	})
	if !staged {
		t.Fatal("did not stage the invitation")
	}
	if !errors.Is(err, ErrMFAUnknown) {
		t.Fatal("invitation crossed an unavailable step-up observer")
	}
	row := standingAccount(t, r.b, r.owner.UserID)
	if row.Touch != before.Touch {
		t.Fatal("refusal touched its actor")
	}
	if _, err := r.b.store.GetInvitation(t.Context(), "invitation"); !errors.Is(err, identity.ErrNotFound) {
		t.Fatal("refusal published an invitation")
	}
	_, found, err := r.b.records.acts.history.lookup(t.Context(), ActID(req), true)
	checkRecord(t, err)
	if found {
		t.Fatal("refusal published the act receipt")
	}
}

type standingMirror struct {
	identity.Store
	promote func()
}

func (m *standingMirror) UpsertOrgMembership(ctx context.Context, row identity.OrgMembership) error {
	if promote := m.promote; promote != nil {
		m.promote = nil
		promote()
	}
	return m.Store.UpsertOrgMembership(ctx, row)
}

func standingConcurrentPromotion(t *testing.T, pods atomicPods) {
	r := newStandingRoster(t, pods)
	member := r.register("recipient")
	r.invite(r.owner, member, identity.RoleMember, mfa.Anchors{})
	other := *r
	other.a, other.b = r.b, r.a
	promote := func() { checkRecord(t, other.promote(member.UserID, identity.OrgRoleAdmin)) }
	// Stage both grants and retry on memory. On Mongo the promotion commits
	// after the snapshot read and before the stale member mirror is written.
	if r.a.records.backfill.DB == nil {
		conflictAfterPolicyWrite(t, r.a, promote)
	} else {
		hook := &standingMirror{r.a.store, promote}
		r.a.store = hook
		t.Cleanup(func() {
			if hook.promote != nil {
				t.Error("did not reach the mirror write")
			}
		})
	}
	ctx, err := r.a.providerGrant(t.Context(), r.team, standingSlug("q"))
	checkRecord(t, err)
	checkRecord(t, r.a.grantMembership(ctx, member.UserID, r.team, identity.RoleAdmin, identity.MembershipSourceOIDCSSO, r.a.now()))
	r.verifyTeam(member.UserID, identity.RoleAdmin, r.anchor("q"))
	r.verify(member.UserID, identity.OrgRoleAdmin, mfa.Anchors{})
}

// The local team manager may invite a member. An owner invitation also
// requires the right rank in the parent or a fresh platform override.
func standingInvitationRank(t *testing.T, pods atomicPods) {
	r := newStandingRoster(t, pods)
	ctx := t.Context()
	now := proofClock(t, r.a, r.b)
	admin := completeEnrollment(t, r.a, r.admin)
	checkRecord(t, r.a.store.UpsertMembership(ctx, identity.Membership{UserID: admin.UserID, TeamID: r.team, Role: identity.RoleAdmin, JoinedAt: *now}))
	org := identity.OrgMembership{UserID: admin.UserID, OrgID: r.org, Role: identity.OrgRoleMember, JoinedAt: *now}
	checkRecord(t, r.a.store.UpsertOrgMembership(ctx, org))
	armProofs(*now, r.a, r.b)
	*now = now.Add(11 * time.Minute)
	req := InvitationRequest{InvitedBy: admin.UserID, TeamID: r.team, Email: "member@example.test", Role: identity.RoleMember}
	_, _, err := standingInvite(t, r.a, admin, req)
	checkRecord(t, err)
	req.Email = "next@example.test"
	req.Role = identity.RoleOwner
	_, _, err = standingInvite(t, r.a, admin, req)
	if action, ok := StepUpAction(err); !ok || action.Scope != mfa.PlatformScope() || !errors.Is(err, ErrStepUp) {
		t.Fatal("owner invitation bypassed the age of the platform override")
	}
	pending, e := r.b.store.PendingByInviter(ctx, admin.UserID)
	if e != nil || len(pending) != 1 {
		t.Fatal("held invitation published a second row")
	}
	// The old and requested ranks each matter for a direct role edit.
	member := r.register("role")
	r.invite(r.owner, member, identity.RoleMember, mfa.Anchors{})
	higher := func(c GrantChange) {
		t.Helper()
		req := policyRequest(t, r.a, admin)
		if c.MemberID != "" {
			req = WithTarget(req, standingAccount(t, r.b, c.MemberID))
		}
		wrote := false
		_, err := r.a.GrantMutation(req, admin, c, func(context.Context) error { wrote = true; return nil })
		if a, ok := StepUpAction(err); !ok || a.Scope != mfa.PlatformScope() || !errors.Is(err, ErrStepUp) || wrote {
			t.Fatal("local role was used for a higher rank")
		}
	}
	change := GrantChange{OrgID: r.org, TeamID: r.team, MemberID: member.UserID, Kind: "write_team_member", Role: string(identity.RoleOwner)}
	higher(change)
	checkRecord(t, r.b.store.UpsertMembership(ctx, identity.Membership{UserID: member.UserID, TeamID: r.team, Role: identity.RoleOwner, JoinedAt: *now}))
	change.Role = string(identity.RoleMember)
	higher(change)
	org.Role = identity.OrgRoleAdmin
	checkRecord(t, r.b.store.UpsertOrgMembership(withGrantProofs(ctx, r.anchor("p")), org))
	higher(GrantChange{OrgID: r.org, OrgOnly: true, MemberID: member.UserID, Kind: "write_org_member", Role: string(identity.OrgRoleOwner)})
	higher(GrantChange{OrgID: r.org, TeamID: r.team, MemberID: r.owner.UserID, Kind: "write_team_member", Role: string(identity.RoleAdmin)})
	// The same owner loses their seat when the entire team is deleted.
	higher(GrantChange{OrgID: r.org, TeamID: r.team, OrgOnly: true, Kind: "delete_team"})
	_, inv, err := standingInvite(t, r.a, admin, req)
	checkRecord(t, err)
	if inv.Provenance == nil || !inv.Provenance.Anchors.Equal(r.anchor("p")) {
		t.Fatal("invitation ignored the parent grant that authorized the rank")
	}
}

func TestPlatformWriteAvailability(t *testing.T)      { platformWriteAvailability(t, memoryActPods) }
func TestMongoPlatformWriteAvailability(t *testing.T) { platformWriteAvailability(t, mongoActPods) }

func platformWriteAvailability(t *testing.T, pods atomicPods) {
	a, b, actor, _ := standingAdminPods(pods, false)(t)
	armProofs(a.now(), a, b)
	ctx := policyRequest(t, a, actor)
	// The first policy snapshot after arming can persist a timeline.
	// Take the baseline after that independent write.
	_, _, preErr := a.platformAction(ctx, actor, "platform-observer", actor.UserID)
	checkRecord(t, preErr)
	before := standingAccount(t, b, actor.UserID)
	called := false
	_, err := a.StandingWrite(ctx, actor, "platform-observer", nil, func(w Write) error {
		called = true
		a.SetStepUpObserver(nil)
		return nil
	})
	if !called || a.MFAAvailable() {
		t.Fatal("did not lose the observer during the write")
	}
	after := standingAccount(t, b, actor.UserID)
	_, found, readErr := b.records.acts.history.lookup(t.Context(), ActID(ctx), true)
	checkRecord(t, readErr)
	if !errors.Is(err, ErrMFAUnknown) {
		t.Error("did not return unknown after observer loss")
	}
	if found {
		t.Error("platform receipt survived observer loss")
	}
	if after.Touch != before.Touch {
		t.Error("platform write touched actor after observer loss")
	}
}
