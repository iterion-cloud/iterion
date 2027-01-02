package auth

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/auth/orgsso"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// Partial ADR-191 contracts. No future IdP flags, grace periods,
// provider policies, passkeys or forge callbacks are simulated here.
func TestPartialRecords(t *testing.T) {
	partialPersonal(t)
	partialRemoval(t)
	partialCap(t)
	partialGrants(t)
	partialBootstrap(t)
}

func partialRead(t *testing.T, s *Service, id string) (identity.User, mfa.Account) {
	t.Helper()
	u, err := s.store.GetUser(t.Context(), id)
	checkRecord(t, err)
	u, a, err := s.facts(t.Context(), u)
	checkRecord(t, err)
	return u, a
}

// Use the reader projection consumed by auth. The fixture fixes the
// row's team to the one checked by PATWrite and freezes its verdict.
type partialPAT struct {
	row PATSnapshot
}

func (p *partialPAT) Touch(_ context.Context, id, owner string) error {
	if !p.row.Usable || p.row.UserID != owner || !p.row.Stamp.Matches("pat", owner, id) {
		return ErrTokenInvalid
	}
	return nil
}
func (p *partialPAT) RevokeAllByUser(_ context.Context, owner string, _ time.Time) (int64, error) {
	if owner != p.row.UserID || !p.row.Usable {
		return 0, nil
	}
	p.row.Usable = false
	return 1, nil
}
func partialPersonalRow(t *testing.T, s *Service, actor Identity) Identity {
	t.Helper()
	p := &partialPAT{}
	_, err := s.PATWrite(t.Context(), actor, actor.TeamID, "partial-issue", nil, func(w Write) error {
		a := w.Assurance()
		u := w.Account()
		p.row = PATSnapshot{ID: "grant", TeamID: actor.TeamID, UserID: u.ID, Usable: true, Floor: u.TokenFloor, RevocationFloor: u.TokenRevocationFloor, Assurance: &a, Stamp: identity.StampProvenance(s.now(), "pat", u.ID, "grant")}
		return nil
	})
	checkRecord(t, err)
	s.readPAT = func(_ context.Context, id string, _ time.Time) (PATSnapshot, error) {
		if id != "grant" {
			return PATSnapshot{}, ErrTokenInvalid
		}
		return p.row, nil
	}
	s.writePAT = p
	return Identity{UserID: actor.UserID, Credential: CredentialPAT, CredentialID: "grant", TeamID: actor.TeamID, OrgID: actor.OrgID, TeamPin: actor.TeamID, OrgPin: actor.OrgID}
}

func partialPersonal(t *testing.T) {
	t.Run("W22/PAT/Slice1", func(t *testing.T) {
		a, b, other, u := memoryActPods(t)
		id := completeEnrollment(t, b, signInForAct(t, a, u, challengeFixturePassword))
		frozen := matrixProofs(t, a, id)
		actor := partialPersonalRow(t, a, id)
		if !actor.PinRefusesTeam("another") || actor.PinRefusesTeam(id.TeamID) {
			t.Fatal("wrong pin")
		}
		_, v, err := a.StandingFor(t.Context(), actor, "")
		checkRecord(t, err)
		if len(frozen) != 2 || !reflect.DeepEqual(frozen, v.Assurance().Proofs) {
			t.Fatal("pinned proof changed")
		}
		_, err = a.PATWrite(t.Context(), id, other.TeamID, "outside-team", nil, func(Write) error { t.Fatal("unheld team accepted"); return nil })
		if err == nil {
			t.Fatal("unheld team not refused")
		}
	})
	t.Run("W124/PAT/Slice1", func(t *testing.T) {
		a, b, adm, u := memoryActPods(t)
		try := func(id Identity, want bool) {
			t.Helper()
			written := false
			_, e := a.PATWrite(t.Context(), id, "", "unpinned", nil, func(Write) error { written = true; return nil })
			if written != want || (e == nil) != want {
				t.Fatal("unbound write ignored live platform role")
			}
		}
		member := signInForAct(t, a, u, challengeFixturePassword)
		try(member, false)
		try(adm, true)
		live, _ := partialRead(t, b, adm.UserID)
		no := false
		_, _, err := b.ChangeAccount(t.Context(), adm, live, identity.UserPatch{IsSuperAdmin: &no})
		checkRecord(t, err)
		try(adm, false)
	})

	t.Run("W76/PAT/Slice1", func(t *testing.T) {
		for _, armed := range []bool{false, true} {
			s, u := passwordFixture(t, armed)
			id := signInForAct(t, s, u, initialPassword)
			if armed {
				id = completeEnrollment(t, s, id)
			}
			actor := partialPersonalRow(t, s, id)
			ctx := WithIdentity(t.Context(), actor)
			end, err := s.EndSessionsAndWhatTheyMinted(ctx, u.ID, nil)
			checkRecord(t, err)
			if !end.Raised || end.SSOLinks != 0 {
				t.Fatal("access-only ending lost")
			}
			expectEnded(t, s, id)
			if _, err = s.CheckStanding(t.Context(), actor); err == nil {
				t.Fatal("PAT remained usable after signout")
			}
		}
	})
	t.Run("W3004/PAT/Slice1", func(t *testing.T) {
		a, b, _, u := memoryActPods(t)
		ctx := t.Context()
		session, err := a.Login(ctx, u.Email, challengeFixturePassword, "ua", "ip")
		checkRecord(t, err)
		id, err := a.signer.Verify(session.AccessToken)
		checkRecord(t, err)
		actor := partialPersonalRow(t, a, id)
		checkRecord(t, b.Logout(ctx, session.RefreshToken))
		expectEnded(t, a, id)
		_, err = a.CheckStanding(ctx, actor)
		checkRecord(t, err)
		// Use a real pinned grant write, independent of the later forge callback.
		write := func(invitation string) error {
			c := WithAdmission(WithIdentity(ctx, actor), u)
			_, e := a.GrantMutation(c, actor, GrantChange{Kind: "invite", OrgID: id.OrgID, TeamID: id.TeamID, InvitationID: invitation}, func(tx context.Context) error {
				return a.store.CreateInvitation(tx, identity.Invitation{ID: invitation, TeamID: id.TeamID, InvitedBy: id.UserID, Role: identity.RoleMember, CreatedAt: a.now()})
			})
			return e
		}
		checkRecord(t, write("first"))
		if _, err = b.store.GetInvitation(ctx, "first"); err != nil {
			t.Fatal("browser logout ended an independent row")
		}
		pending := identity.UserStatusPendingPasswordChange
		_, err = b.store.PatchUser(ctx, u.ID, identity.UserPatch{Status: &pending})
		checkRecord(t, err)
		if _, err = a.CheckStanding(ctx, actor); err == nil || write("late") == nil {
			t.Fatal("pending account admitted PAT")
		}
		if _, err = b.store.GetInvitation(ctx, "late"); !errors.Is(err, identity.ErrNotFound) {
			t.Fatal("refusal wrote an invitation")
		}
	})
}

// Only the missing or unproven removal history is in scope. Deciding
// whether a later provider trust flag protects an account remains open.
func partialProvider(s *Service, u identity.User) oidc.ExternalUser {
	s.records.backfill.Evidence = &MemoryEvidence{Catalog: []ProviderFact{{ID: "p", TeamID: u.DefaultTeamID, Kind: orgsso.KindOIDC, DefaultRole: identity.RoleMember}}}
	return oidc.ExternalUser{Provider: (orgsso.OrgSSOProvider{ID: "p"}).OIDCSlug(), Subject: "p-user", Email: u.Email}
}

func partialRemoved(t *testing.T, s *Service, id string, ext oidc.ExternalUser) identity.LinkEntry {
	t.Helper()
	if _, err := s.store.GetOIDCLink(t.Context(), ext.Provider, ext.Subject); !errors.Is(err, identity.ErrNotFound) {
		t.Fatal("retained a login")
	}
	u, _ := partialRead(t, s, id)
	for _, entry := range u.Provenance.Removed {
		if entry.Provider == ext.Provider && entry.Subject == ext.Subject && entry.RemovedAt.Matches("removal", ext.Provider, ext.Subject) {
			return entry
		}
	}
	t.Fatal("missing removal history")
	return identity.LinkEntry{}
}

func partialRemoval(t *testing.T) {
	t.Run("W57/Grants/Slice1", func(t *testing.T) {
		for _, linked := range []bool{false, true} {
			a, b, admin, u := memoryActPods(t)
			ext := oidc.ExternalUser{Provider: "google", Subject: "w57", Email: u.Email}
			if linked {
				linkFixture(t, a, signInForAct(t, a, u, challengeFixturePassword), ext)
			}
			caller := matrixRestricted(t, a, b, admin, u)
			end, err := a.EndSessionsAndWhatTheyMinted(WithIdentity(t.Context(), caller), u.ID, nil)
			if !linked {
				checkRecord(t, err)
				if !end.Raised || end.SSOLinks != 0 {
					t.Fatal("access-only signout refused")
				}
				continue
			}
			if !errors.Is(err, ErrRestricted) {
				t.Fatal("restricted principal removed a link")
			}
			_, err = b.store.GetOIDCLink(t.Context(), ext.Provider, ext.Subject)
			checkRecord(t, err)
			_, v, err := b.StandingFor(t.Context(), caller, mfa.ReadOwnProfile)
			if err != nil || !v.Restricted() {
				t.Fatal("refusal did not roll back")
			}
		}
	})

	t.Run("W67/Grants/Slice1", func(t *testing.T) {
		for _, legacy := range []bool{false, true} {
			s, result, id := removalFixture(t)
			ctx := t.Context()
			u, _ := partialRead(t, s, id.UserID)
			ext := partialProvider(s, u)
			linkFixture(t, s, id, ext)
			row, err := s.sessionByHash(ctx, HashRefreshToken(result.RefreshToken))
			checkRecord(t, err)
			other := signInForAct(t, s, u, "only-a-synthetic-fixture")
			if legacy {
				row = Session{ID: "prior", UserID: u.ID, IssuedAt: s.now(), ExpiresAt: s.now().Add(time.Hour)}
				checkRecord(t, s.sessions.CreateSession(ctx, row))
			}
			if !errors.Is(s.reuseDetected(ctx, row), ErrSessionRevoked) {
				t.Fatal("reuse not rejected")
			}
			entry := partialRemoved(t, s, u.ID, ext)
			if entry.Anchor != mfa.ProviderAnchor(u.DefaultOrgID, ext.Provider) {
				t.Fatal("lost provider evidence")
			}
			expectEnded(t, s, id)
			if legacy {
				expectEnded(t, s, other)
			} else {
				_, err = s.CheckStanding(ctx, other)
				checkRecord(t, err)
			}
		}
	})
	t.Run("W111/Grants/Slice1", func(t *testing.T) {
		s, _, admin, u := memoryActPods(t)
		ext := partialProvider(s, u)
		linkFixture(t, s, signInForAct(t, s, u, challengeFixturePassword), ext)
		for _, status := range []identity.UserStatus{identity.UserStatusDisabled, identity.UserStatusActive} {
			live, _ := partialRead(t, s, u.ID)
			_, _, err := s.ChangeAccount(t.Context(), admin, live, identity.UserPatch{Status: &status})
			checkRecord(t, err)
			e := partialRemoved(t, s, u.ID, ext)
			if e.Anchor != mfa.ProviderAnchor(u.DefaultOrgID, ext.Provider) {
				t.Fatal("status update dropped provider")
			}
		}
	})
	t.Run("W602/Grants/Slice1", func(t *testing.T) {
		s, _, _, u := memoryActPods(t)
		id := signInForAct(t, s, u, challengeFixturePassword)
		ext := partialProvider(s, u)
		linkFixture(t, s, id, ext)
		before, _ := partialRead(t, s, u.ID)
		checkRecord(t, s.UnlinkExternal(WithIdentity(t.Context(), id), u.ID, ext.Provider, ext.Subject))
		after, _ := partialRead(t, s, u.ID)
		if after.ProtectionVersion != before.ProtectionVersion+1 {
			t.Fatal("unlink did not advance source version")
		}
	})
	t.Run("W807/Grants/Slice1", func(t *testing.T) {
		s, _, _, u := memoryActPods(t)
		id := signInForAct(t, s, u, challengeFixturePassword)
		ext := partialProvider(s, u)
		linkFixture(t, s, id, ext)
		end, err := s.EndSessionsAndWhatTheyMinted(WithIdentity(t.Context(), id), u.ID, nil)
		checkRecord(t, err)
		if end.SSOLinks != 1 || partialRemoved(t, s, u.ID, ext).Anchor != mfa.ProviderAnchor(u.DefaultOrgID, ext.Provider) {
			t.Fatal("source missing from signout")
		}
	})
	t.Run("W110/Grants/Slice1", func(t *testing.T) {
		s, _, _, u := memoryActPods(t)
		id := signInForAct(t, s, u, challengeFixturePassword)
		ext := partialProvider(s, u)
		linkFixture(t, s, id, ext)
		actor := partialPersonalRow(t, s, id)
		checkRecord(t, s.UnlinkExternal(WithIdentity(t.Context(), actor), u.ID, ext.Provider, ext.Subject))
		if partialRemoved(t, s, u.ID, ext).CountedFor == nil {
			t.Fatal("lost unproven contribution")
		}
	})
}

func partialLogin(t *testing.T, s *Service, ext oidc.ExternalUser) Identity {
	t.Helper()
	res, err := s.LoginWithExternal(t.Context(), ext, "ua", "ip")
	return checkSessionMatrix(t, s, res, err, "full")
}

// After losing the two clean links, p is the last sign-in method. The
// previous clean contribution still bounds the intersection. The later
// requirement to challenge on that basis does not ship with the record.
func partialCap(t *testing.T) {
	for _, test := range []string{"W90", "W129", "W144"} {
		t.Run(test+"/Grants/Slice1", func(t *testing.T) {
			s, _, admin, _ := memoryActPods(t)
			ctx := t.Context()
			google := oidc.ExternalUser{Provider: "google", Subject: "g", Email: "initial@example.org"}
			first := partialLogin(t, s, google)
			u, _ := partialRead(t, s, first.UserID)
			p := partialProvider(s, u)
			linkFixture(t, s, first, p)
			next := partialLogin(t, s, google)
			github := oidc.ExternalUser{Provider: "github", Subject: "h", Email: u.Email}
			linkFixture(t, s, next, github)
			through := partialLogin(t, s, p)
			// The current service retains the last non-session login on a
			// passwordless account. Exercise the historical state immediately
			// after the row disappeared under an older writer instead.
			if !errors.Is(s.UnlinkExternal(WithIdentity(ctx, through), u.ID, google.Provider, google.Subject), ErrLastSSOIdentity) {
				t.Fatal("last independent identity was not retained")
			}
			checkRecord(t, s.store.DeleteOIDCLink(ctx, google.Provider, google.Subject))
			if entry := partialRemoved(t, s, u.ID, google); entry.CountedFor == nil || len(entry.CountedFor) != 0 {
				t.Fatal("lost clean contribution")
			}
			switch test {
			case "W90":
				live, ok, err := s.sessions.LiveLineageSession(ctx, u.ID, next.SessionLineage)
				if err != nil || !ok {
					t.Fatal("second lineage missing")
				}
				if !errors.Is(s.reuseDetected(ctx, live), ErrSessionRevoked) {
					t.Fatal("reuse not rejected")
				}
			case "W129":
				for _, state := range []identity.UserStatus{identity.UserStatusDisabled, identity.UserStatusActive} {
					current, _ := partialRead(t, s, u.ID)
					_, _, err := s.ChangeAccount(ctx, admin, current, identity.UserPatch{Status: &state})
					checkRecord(t, err)
				}
			case "W144":
				actor := partialPersonalRow(t, s, through)
				checkRecord(t, s.UnlinkExternal(WithIdentity(ctx, actor), u.ID, github.Provider, github.Subject))
			}
			partialRemoved(t, s, u.ID, github)
			links, err := s.store.ListOIDCLinksByUser(ctx, u.ID)
			checkRecord(t, err)
			_, a := partialRead(t, s, u.ID)
			anchor := mfa.ProviderAnchor(u.DefaultOrgID, p.Provider)
			if len(links) != 1 || links[0].Provider != p.Provider || !a.Providers.Contains(anchor) || len(a.AccountTrust()) != 0 || a.Trusts(mfa.AccountScope(), mfa.Anchors{anchor}) {
				t.Fatal("last link widened account trust")
			}
		})
	}
	t.Run("W233/Grants/Slice1", func(t *testing.T) {
		s, _, _, u := memoryActPods(t)
		ctx := t.Context()
		ext := partialProvider(s, u)
		owner := signInForAct(t, s, u, challengeFixturePassword)
		linkFixture(t, s, owner, ext)
		link, err := s.store.GetOIDCLink(ctx, ext.Provider, ext.Subject)
		checkRecord(t, err)
		expected := link.Provenance.Credential.CountedFor()
		checkRecord(t, s.UnlinkExternal(WithIdentity(ctx, owner), u.ID, ext.Provider, ext.Subject))
		dropped := partialRemoved(t, s, u.ID, ext)
		_, a := partialRead(t, s, u.ID)
		if !expected.Contains(mfa.ProviderAnchor(u.DefaultOrgID, ext.Provider)) || !dropped.CountedFor.Equal(expected) || len(a.Retained) != 1 || !a.Retained[0].Equal(expected) {
			t.Fatal("unproven removal discarded source cap")
		}
	})

	// W91 covers the held TOTP branch. Public-key enrollment comes later.
	t.Run("W91/Grants/Slice1", func(t *testing.T) {
		s, _, _, u := memoryActPods(t)
		ctx := t.Context()
		ext := partialProvider(s, u)
		owner, _, uri := enrollForRemoval(t, s, signInForAct(t, s, u, challengeFixturePassword))
		linkFixture(t, s, owner, ext)
		_, err := s.LoginWithExternal(ctx, ext, "ua", "ip")
		id := partialAnswer(t, s, err, uri)
		_, err = s.ChangePassword(WithIdentity(ctx, id), u.ID, challengeFixturePassword, replacementPassword, "ua", "ip")
		checkRecord(t, err)
		live, a := partialRead(t, s, u.ID)
		anchor := mfa.ProviderAnchor(u.DefaultOrgID, ext.Provider)
		next := a.MailedPassword("password", live.Provenance.Password.Version+1)
		if !live.Provenance.Password.Anchors.Equal(mfa.Anchors{anchor}) || len(a.AccountTrust()) != 0 || !next.Anchors.Contains(mfa.Mail) || len(next.CountedFor()) != 0 {
			t.Fatal("password reproof or mailbox reset widened account trust")
		}
	})
	t.Run("W162/Grants/Slice1", func(t *testing.T) {
		f := newRecordsFixture(t, "a")
		f.link(t, "a", "google", "", f.now.Add(-time.Hour))
		f.link(t, "a", f.slug, "first", f.now)
		f.link(t, "a", "github", "second", f.now)
		f.signIn("a")
		u, a := f.load(t, "a")
		linked, err := f.store.GetOIDCLink(t.Context(), "github", "a")
		checkRecord(t, err)
		if !u.Provenance.StandIn.Contains(f.anchor) || !linked.Provenance.Credential.Anchors.Contains(f.anchor) || len(a.AccountTrust()) != 0 {
			t.Fatal("historical sessions lost audited provider")
		}
	})
}

func partialAnswer(t *testing.T, s *Service, err error, uri string) Identity {
	t.Helper()
	ctx := t.Context()
	var ask *ChallengeError
	if !errors.As(err, &ask) {
		t.Fatal("missing second proof request")
	}
	var factor string
	for _, c := range ask.Prompt.Factors {
		if c.Kind == mfa.KindTOTP {
			factor = c.ID
		}
	}
	answer := authenticatorCode(t, uri, s.now().Add(30*time.Second))
	result, err := s.VerifySecondFactor(ctx, ask.Prompt.Ticket, mfa.KindTOTP, factor, answer, "ua", "ip")
	return checkSessionMatrix(t, s, result, err, "full")
}

func partialGrants(t *testing.T) {
	// Promotion cannot clear the authority that first installed a role,
	// and an SSO upgrade cannot silently take ownership of an invitation.
	// Provider edits and their mandatory step-ups come later.
	for _, name := range []string{"W69", "W108", "W139"} {
		t.Run(name+"/Grants/Slice1", func(t *testing.T) {
			s, _, admin, u := memoryActPods(t)
			ctx := t.Context()
			provider := (orgsso.OrgSSOProvider{ID: "q"}).OIDCSlug()
			linked, err := s.providerGrant(ctx, admin.TeamID, provider)
			checkRecord(t, err)
			anchor := mfa.ProviderAnchor(admin.OrgID, provider)
			if name == "W108" {
				checkRecord(t, s.grantMembership(linked, u.ID, admin.TeamID, identity.RoleMember, identity.MembershipSourceOIDCSSO, s.now()))
			} else {
				issue := ctx
				if name == "W69" {
					issue = linked
				}
				value, _, e := s.CreateInvitation(mintVerdictCtx(issue), InvitationRequest{Email: u.Email, TeamID: admin.TeamID, InvitedBy: admin.UserID, Role: identity.RoleMember, OrgRole: identity.OrgRoleMember})
				checkRecord(t, e)
				member := signInForAct(t, s, u, challengeFixturePassword)
				_, e = s.AcceptInvitationForExistingUser(WithIdentity(ctx, member), u.ID, value)
				checkRecord(t, e)
			}
			before, err := s.store.GetMembership(ctx, u.ID, admin.TeamID)
			checkRecord(t, err)
			if before.Role != identity.RoleMember || before.Provenance.Anchors.Contains(anchor) != (name != "W139") {
				t.Fatal("incorrect initial attribution")
			}
			if name == "W139" {
				checkRecord(t, s.grantMembership(linked, u.ID, admin.TeamID, identity.RoleAdmin, identity.MembershipSourceOIDCSSO, s.now()))
			} else {
				promoted := before
				promoted.Role = identity.RoleAdmin
				checkRecord(t, s.store.UpsertMembership(ctx, promoted))
			}
			after, err := s.store.GetMembership(ctx, u.ID, admin.TeamID)
			checkRecord(t, err)
			org, err := s.store.GetOrgMembership(ctx, u.ID, admin.OrgID)
			checkRecord(t, err)
			if after.Source != before.Source || after.InvitedBy != before.InvitedBy || after.Role != identity.RoleAdmin || !grantBound(after.Provenance, "admin") || !after.Provenance.Anchors.Equal(mfa.Anchors{anchor}) || org.Role != identity.OrgRoleMember {
				t.Fatal("role transition rewrote source or lost grant authority")
			}
		})
	}

	// A mismatched role stamp means an older writer changed the role.
	// First read includes the owner's own primaries. Once bound, the
	// grant cannot acquire fresh authority from a later owner login.
	t.Run("W218/Grants/Slice1", func(t *testing.T) {
		f := newRecordsFixture(t, "owner", "invitee")
		f.link(t, "owner", f.slug, "", f.now.Add(-time.Hour))
		moved := identity.Membership{UserID: "invitee", TeamID: "T", Role: identity.RoleAdmin, InvitedBy: "owner", Provenance: identity.NewGrantProvenance("member", f.now, mfa.Anchors{})}
		checkRecord(t, f.store.UpsertMembership(t.Context(), moved))
		f.load(t, "invitee")
		after, err := f.store.GetMembership(t.Context(), "invitee", "T")
		checkRecord(t, err)
		if !grantBound(after.Provenance, "admin") || !after.Provenance.Anchors.Equal(mfa.Anchors{mfa.Mail, f.anchor}) {
			t.Fatal("untracked upgrade discarded owner primaries")
		}
	})
	t.Run("W230/Grants/Slice1", func(t *testing.T) {
		a, b, _, owner := memoryActPods(t)
		ctx := t.Context()
		invited, err := a.Register(ctx, "w230@example.org", challengeFixturePassword, "Member", "", "ua", "ip")
		checkRecord(t, err)
		raw := a.store.(grantGuard).Store
		moved := identity.Membership{UserID: invited.User.ID, TeamID: owner.DefaultTeamID, Role: identity.RoleAdmin, InvitedBy: owner.ID, Provenance: identity.NewGrantProvenance("member", a.now(), mfa.Anchors{})}
		checkRecord(t, raw.UpsertMembership(ctx, moved))
		partialRead(t, b, invited.User.ID)
		before, err := a.store.GetMembership(ctx, invited.User.ID, owner.DefaultTeamID)
		checkRecord(t, err)
		_, _, uri := enrollForRemoval(t, b, signInForAct(t, a, owner, challengeFixturePassword))
		_, err = a.Login(ctx, owner.Email, challengeFixturePassword, "ua", "ip")
		partialAnswer(t, b, err, uri)
		partialRead(t, a, owner.ID)
		after, err := b.store.GetMembership(ctx, invited.User.ID, owner.DefaultTeamID)
		checkRecord(t, err)
		if !grantBound(after.Provenance, "admin") || !after.Provenance.Anchors.Contains(mfa.Mail) || !reflect.DeepEqual(before.Provenance, after.Provenance) {
			t.Fatal("later proof rewrote a grant")
		}
	})
	t.Run("W173/Grants/Slice1", func(t *testing.T) {
		for _, readFirst := range []bool{false, true} {
			s, _, owner := removalFixture(t)
			ctx := t.Context()
			u, _ := partialRead(t, s, owner.UserID)
			ext := partialProvider(s, u)
			checkRecord(t, s.store.UpsertOIDCLink(ctx, identity.OIDCLink{UserID: u.ID, Provider: ext.Provider, ProviderUserID: ext.Subject, CreatedAt: u.CreatedAt}))
			legacy := NewMemorySessionStore()
			checkRecord(t, legacy.CreateSession(ctx, Session{ID: "prior", UserID: u.ID, IssuedAt: u.CreatedAt}))
			s.records.backfill.PATs = legacy
			if readFirst {
				partialRead(t, s, u.ID)
			}
			checkRecord(t, s.UnlinkExternal(WithIdentity(ctx, owner), u.ID, ext.Provider, ext.Subject))
			partialRead(t, s, u.ID)
			rows, err := legacy.ProofRecords(ctx, u.ID)
			checkRecord(t, err)
			if len(rows) != 1 || !rows[0].valid("pat") || !mfa.ProofAnchors(rows[0].Assurance.Proofs).Contains(mfa.ProviderAnchor(u.DefaultOrgID, ext.Provider)) {
				t.Fatal("legacy snapshot forgot removed provider")
			}
		}
	})
}

func partialBootstrap(t *testing.T) {
	t.Run("W208/Rollout/Slice1", func(t *testing.T) {
		// A later authenticator exists but this binary cannot hold it.
		s, _, _, u := memoryActPods(t)
		current, a := partialRead(t, s, u.ID)
		now := s.now()
		req := mfa.Request{AccountID: u.ID, Root: "later", Use: mfa.Open, Scope: mfa.AccountScope(), RecordsArmed: true, Now: now, Account: a, Verified: []mfa.Proof{current.Provenance.Password.Proof(now)}}
		if mfa.Evaluate(req).Outcome != mfa.Full {
			t.Fatal("fresh password refused")
		}
		req.Account.Credentials = append(a.Credentials, mfa.Credential{ID: "later-factor", Version: 1, Method: "later", Level: mfa.AAL2})
		d := mfa.Evaluate(req)
		if d.Outcome != mfa.Restricted || !d.Verdict.Restricted() || len(d.Candidates) > 0 {
			t.Fatal("unknown method treated as available or absent")
		}
	})
	t.Run("W228/Rollout/Slice6", func(t *testing.T) {
		// A binary of slices 1 to 5 registers the account; slice 6's step is
		// claimed after it.
		s, result, id := removalFixture(t)
		original, _ := partialRead(t, s, result.User.ID)
		stamp := original.Provenance.PasswordStamp
		stamp.Steps = slices.DeleteFunc(stamp.Steps, func(step string) bool { return step == mfa.IdPTrustStep })
		_, err := s.store.PatchUser(t.Context(), id.UserID, identity.UserPatch{Provenance: original.Provenance})
		checkRecord(t, err)
		future := map[string]time.Time{mfa.IdPTrustStep: stamp.At.Add(time.Hour)}
		if !mfa.WriterKnown(stamp.At, stamp.Steps, future, 5*time.Minute) || mfa.WriterKnown(stamp.At.Add(time.Hour), stamp.Steps, future, 5*time.Minute) {
			t.Fatal("wrong capability cutoff")
		}
		checkRecord(t, s.ArmRecords(t.Context(), stamp.At.Add(time.Second), map[string]bool{}))
		armProofs(stamp.At.Add(time.Second), s)
		claim := stamp.At.Add(time.Hour)
		s.SetIdPTrustObserver(func() (time.Time, time.Time, bool) { return claim, claim, true })
		current, _ := partialRead(t, s, id.UserID)
		if len(current.Provenance.Password.Anchors) != 0 || !reflect.DeepEqual(stamp, current.Provenance.PasswordStamp) {
			t.Fatal("registration provenance lost")
		}
		completeEnrollment(t, s, id)
	})
	t.Run("W264/Admin/Slice1", func(t *testing.T) {
		// Exercise the administrator's reset mark independently of the
		// future additional protection supplied by an IdP flag.
		s, u := passwordFixture(t, false)
		owner := signInForAct(t, s, u, initialPassword)
		linkFixture(t, s, owner, oidc.ExternalUser{Provider: "oidc", Subject: "w264", Email: u.Email})
		armBoot(t, s)
		for _, pw := range []string{replacementPassword, "second-mail-reset"} {
			s.bootstrapAdminPassword = ""
			askReset(t, s, u)
			session, err := s.ConfirmPasswordReset(t.Context(), "synthetic", pw, "ua", "ip")
			restricted := checkSessionMatrix(t, s, session, err, "restricted")
			if !bootUser(t, s).Provenance.Password.Anchors.Contains(mfa.Mail) {
				t.Fatal("mail became trusted")
			}
			if _, err = s.BeginTOTP(t.Context(), restricted, mfa.TransportClassical); err == nil {
				t.Fatal("untrusted mailbox enrolled")
			}
			s.bootstrapAdminPassword = initialPassword
			boot(t, s)
			u = bootUser(t, s)
			if !u.Provenance.Marked || !u.Provenance.Password.Designated {
				t.Fatal("declaration lost designation")
			}
		}
		completeEnrollment(t, s, signInForAct(t, s, u, initialPassword))
	})

	t.Run("W268/Admin/Slice1", func(t *testing.T) {
		// The verifier and role are real. Use the supported held factor;
		// the passwordless passkey leg belongs to slice eight.
		s := bootService(t, initialPassword, true)
		address := s.bootstrapAdminEmail
		s.bootstrapAdminEmail = ""
		ctx := t.Context()
		result, err := s.Register(ctx, address, initialPassword, "Before", "", "ua", "ip")
		checkRecord(t, err)
		actor, err := s.signer.Verify(result.AccessToken)
		checkRecord(t, err)
		held := completeEnrollment(t, s, actor)
		user, _ := partialRead(t, s, actor.UserID)
		p := user.Provenance.Clone()
		p.PlatformRole = nil
		yes := true
		_, err = s.store.PatchUser(ctx, user.ID, identity.UserPatch{IsSuperAdmin: &yes, Provenance: p})
		checkRecord(t, err)
		before, _ := partialRead(t, s, user.ID)
		if before.IsSuperAdmin || before.Provenance.BootstrapVerifier != "" {
			t.Fatal("unannotated grant trusted")
		}
		s.bootstrapAdminEmail = address
		installed := boot(t, s)
		after, _ := partialRead(t, s, user.ID)
		if !installed.Rotated || !after.IsSuperAdmin || after.Provenance.PlatformRole == nil {
			t.Fatal("aligned declaration accepted the older writer's role")
		}
		expectEnded(t, s, held)
		checkBootFactors(t, s, 0)
	})
	t.Run("W87/Grants/Slice1", func(t *testing.T) {
		s, _, _, u := memoryActPods(t)
		ctx := t.Context()
		provider := partialProvider(s, u)
		anchor := mfa.ProviderAnchor(u.DefaultOrgID, provider.Provider)
		linkFixture(t, s, signInForAct(t, s, u, challengeFixturePassword), provider)
		history := s.records.backfill.Evidence.(*MemoryEvidence)
		if rec := trustRecord(t, history, anchor); !rec.Exists() || rec.Stood() {
			t.Fatal("missing initial provider history")
		}
		_, err := s.MarkOrgForDeletion(ctx, u.DefaultOrgID, time.Hour)
		checkRecord(t, err)
		pending, _ := partialRead(t, s, u.ID)
		if len(pending.Provenance.Links) != 1 || pending.Provenance.Links[0].Anchor != anchor {
			t.Fatal("pending deletion lost history")
		}
		checkRecord(t, s.DeleteOrgCascade(ctx, u.DefaultOrgID))
		history.Catalog = nil
		after, a := partialRead(t, s, u.ID)
		if rec := trustRecord(t, history, anchor); !rec.Exists() || rec.Stood() || len(after.Provenance.Links) != 1 || after.Provenance.Links[0].Anchor != anchor || a.Providers.Contains(anchor) {
			t.Fatal("provider history followed the deleted org")
		}
	})
}
