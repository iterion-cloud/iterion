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

// The first pod has admitted a real operation. The second pod commits
// the standing change before the first transaction opens. Slice 3 adds
// policy effects. Slice 6 adds the provider trust controls.
func TestPartialPlatformAdmission(t *testing.T) {
	for _, tc := range []struct {
		name, write string
		revokeRole  bool
	}{
		{"W2200/erase-admin", "erase", false},
		{"W2200/delete-org", "org", false},
		{"W2302/repoint-after-signout", "provider", false},
		{"W2302/repoint-after-demotion", "provider", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, b, admin, target := memoryActPods(t)
			ctx := t.Context()
			promote := true
			target, _, err := b.ChangeAccount(WithTarget(ctx, target), admin, target, identity.UserPatch{IsSuperAdmin: &promote})
			checkRecord(t, err)
			other := signInForAct(t, b, target, challengeFixturePassword)
			if !other.IsSuperAdmin {
				t.Fatal("second administrator missing")
			}
			u, err := a.CheckStanding(ctx, admin)
			checkRecord(t, err)
			req := WithTarget(WithIdentity(WithAdmission(ctx, u), admin), target)
			betweenAdmissionAndWrite(t, a, func() {
				if !tc.revokeRole {
					signOutEverywhere(t, b, admin)
					return
				}
				no := false
				_, _, err := b.ChangeAccount(WithTarget(ctx, u), other, u, identity.UserPatch{IsSuperAdmin: &no})
				checkRecord(t, err)
				current, err := b.store.GetUser(ctx, u.ID)
				checkRecord(t, err)
				if current.IsSuperAdmin || current.StandingStamp <= u.StandingStamp {
					t.Fatal("revocation left authority or stamp unchanged")
				}
			})
			switch tc.write {
			case "erase":
				result, err := a.EraseUser(req, target.ID, EraseOptions{})
				if !errors.Is(err, ErrSessionRevoked) || result.Marked {
					t.Fatal("erasure crossed sign-out")
				}
				after, err := b.store.GetUser(ctx, target.ID)
				checkRecord(t, err)
				if after.Status != identity.UserStatusActive || !after.IsSuperAdmin || after.Email != target.Email || after.CredentialVersion != target.CredentialVersion {
					t.Fatal("refusal changed the erasure target")
				}
				_, err = b.CheckStanding(ctx, other)
				checkRecord(t, err)
			case "org":
				org, err := a.store.GetOrg(ctx, target.DefaultOrgID)
				checkRecord(t, err)
				_, err = a.StandingWrite(req, admin, "delete_org", []string{org.ID}, func(w Write) error {
					_, err := a.MarkOrgForDeletion(w.Context(), org.ID, time.Hour)
					return err
				})
				if !errors.Is(err, ErrSessionRevoked) {
					t.Fatalf("org deletion: %v", err)
				}
				after, err := b.store.GetOrg(ctx, org.ID)
				checkRecord(t, err)
				if !reflect.DeepEqual(org, after) {
					t.Fatal("refusal changed the organization")
				}
			case "provider":
				rows := orgsso.NewMemoryStore()
				p := orgsso.OrgSSOProvider{ID: "p", Kind: orgsso.KindOIDC, TenantID: target.DefaultTeamID, Enabled: true, IssuerURL: "https://first.example.org"}
				checkRecord(t, rows.Create(ctx, p))
				edit := GrantChange{Kind: "update_provider", OrgID: target.DefaultOrgID, OrgOnly: true, BindingFields: []string{p.ID, "https://second.example.org"}}
				_, err = a.GrantMutation(req, admin, edit, func(tx context.Context) error {
					updated := p
					updated.IssuerURL = "https://second.example.org"
					return rows.Update(tx, updated)
				})
				if !errors.Is(err, ErrSessionRevoked) && !errors.Is(err, ErrNotDerivable) {
					t.Fatalf("provider update: %v", err)
				}
				after, err := rows.Get(ctx, p.ID)
				checkRecord(t, err)
				if after.IssuerURL != p.IssuerURL || !after.Enabled {
					t.Fatal("provider changed on lost authority")
				}
			}
		})
	}
}

// Only the invitation and role writers are live in slice 1. Neither a
// future provider trust toggle nor a category policy is emulated here.
func TestPartialW2201OrgOwnerWrites(t *testing.T) {
	for _, kind := range []string{"grant", "invite"} {
		t.Run(kind, func(t *testing.T) {
			a, b, _, owner := memoryActPods(t)
			ctx := t.Context()
			actor := signInForAct(t, b, owner, challengeFixturePassword)
			u, err := a.CheckStanding(ctx, actor)
			checkRecord(t, err)
			req := WithAdmission(WithIdentity(ctx, actor), u)
			invited, err := a.Register(ctx, "new-owner@example.org", challengeFixturePassword, "New member", "", "ua", "ip")
			checkRecord(t, err)
			target, err := a.store.GetUser(ctx, invited.User.ID)
			checkRecord(t, err)
			change := GrantChange{Kind: kind, OrgID: u.DefaultOrgID, TeamID: u.DefaultTeamID, OrgOnly: true}
			if kind == "grant" {
				change.MemberID = target.ID
				req = WithTarget(req, target)
			}
			betweenAdmissionAndWrite(t, a, func() { signOutEverywhere(t, b, actor) })
			_, err = a.GrantMutation(req, actor, change, func(tx context.Context) error {
				if kind == "grant" {
					return a.store.UpsertOrgMembership(tx, identity.OrgMembership{UserID: target.ID, OrgID: u.DefaultOrgID, Role: identity.OrgRoleOwner})
				}
				return a.store.CreateInvitation(tx, identity.Invitation{ID: "pending", TeamID: u.DefaultTeamID, InvitedBy: u.ID, Email: target.Email, Role: identity.RoleAdmin, CreatedAt: a.now()})
			})
			if !errors.Is(err, ErrSessionRevoked) {
				t.Fatalf("owner write: %v", err)
			}
			if _, err := b.store.GetOrgMembership(ctx, target.ID, u.DefaultOrgID); !errors.Is(err, identity.ErrNotFound) {
				t.Fatal("seat survived refused grant")
			}
			if _, err := b.store.GetInvitation(ctx, "pending"); !errors.Is(err, identity.ErrNotFound) {
				t.Fatal("invitation survived refusal")
			}
		})
	}
}

// Slice 4 owns the public Forge callback and its retained state. These
// tests exercise the slice 1 transaction contract using a real scoped
// invitation as the protected write. The original signed identity and
// scoped versions cross the delay by value, even after a new sign-in.
func TestPartialStarterStanding(t *testing.T) {
	for _, tc := range []struct {
		name, between string
		allowed       bool
	}{
		{"W2404/password", "password", false},
		{"W2404/W2501/signout", "generation", false},
		{"W2406/team-role", "demotion", false},
		{"W2501/unchanged", "", true},
		{"W2602/another-invitation", "invite", true},
		{"W2605/pending", "pending", false},
		{"W2606/retired-lineage", "retire", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, b, admin, user := memoryActPods(t)
			ctx := t.Context()
			login, err := a.Login(ctx, user.Email, challengeFixturePassword, "ua", "ip")
			checkRecord(t, err)
			actor, err := a.signer.Verify(login.AccessToken)
			checkRecord(t, err)
			start, err := a.CheckStanding(ctx, actor)
			checkRecord(t, err)
			team, org := start.DefaultTeamID, start.DefaultOrgID
			req := WithIdentity(WithAdmission(ctx, start), actor)
			invite := func(s *Service, id string) error {
				_, err := s.GrantMutation(req, actor, GrantChange{Kind: "mint_invitation", OrgID: org, TeamID: team, BindingFields: []string{id}}, func(tx context.Context) error {
					return s.store.CreateInvitation(tx, identity.Invitation{ID: id, TeamID: team, Email: id + "@example.org", InvitedBy: start.ID, Role: identity.RoleMember, CreatedAt: s.now()})
				})
				return err
			}
			switch tc.between {
			case "generation":
				signOutEverywhere(t, b, actor)
				fresh := signInForAct(t, b, start, challengeFixturePassword)
				if fresh.SessionGeneration <= actor.SessionGeneration {
					t.Fatal("generation did not advance")
				}
			case "password":
				result, err := b.ChangePassword(req, start.ID, challengeFixturePassword, replacementPassword, "ua", "ip")
				checkRecord(t, err)
				fresh, err := a.signer.Verify(result.AccessToken)
				checkRecord(t, err)
				if fresh.SessionGeneration <= actor.SessionGeneration || fresh.SessionLineage == actor.SessionLineage {
					t.Fatal("password change kept the old root")
				}
				live, err := a.CheckStanding(ctx, fresh)
				checkRecord(t, err)
				if live.StandingStamp != start.StandingStamp {
					t.Fatal("a session password change moved the standing stamp")
				}
				if live.CredentialVersion != start.CredentialVersion+1 || live.Touch <= start.Touch {
					t.Fatal("password change missed the credential write")
				}
			case "demotion":
				member, err := b.store.GetMembership(ctx, start.ID, team)
				checkRecord(t, err)
				member.Role = identity.RoleMember
				change := GrantChange{Kind: "write_team_member", MemberID: start.ID, TeamID: team, OrgID: org, Demote: true, Role: string(member.Role)}
				_, err = b.GrantMutation(WithTarget(ctx, start), admin, change, func(tx context.Context) error {
					return b.store.UpsertMembership(tx, member)
				})
				checkRecord(t, err)
				live, err := a.CheckStanding(ctx, actor)
				checkRecord(t, err)
				if live.Grants(org, team).Team == start.Grants(org, team).Team || live.StandingStamp != start.StandingStamp {
					t.Fatal("team write moved the wrong clock")
				}
			case "invite":
				checkRecord(t, invite(b, "first"))
				first, err := a.store.GetInvitation(ctx, "first")
				checkRecord(t, err)
				if first.TeamID != team || first.InvitedBy != start.ID {
					t.Fatal("missing intervening invitation")
				}
				after, err := a.store.GetUser(ctx, start.ID)
				checkRecord(t, err)
				if after.Touch <= start.Touch || after.StandingStamp != start.StandingStamp || after.CredentialVersion != start.CredentialVersion || after.Grants(org, team) != start.Grants(org, team) {
					t.Fatal("invitation did not touch only the actor conflict point")
				}
			case "pending":
				status := identity.UserStatusPendingPasswordChange
				_, _, err := b.ChangeAccount(WithTarget(ctx, start), admin, start, identity.UserPatch{Status: &status})
				checkRecord(t, err)
				after, err := a.store.GetUser(ctx, start.ID)
				checkRecord(t, err)
				if after.Status != status || after.StandingStamp <= start.StandingStamp {
					t.Fatal("pending status did not move standing")
				}
			case "retire":
				// General step-up is deferred. Isolate lineage revocation
				// from generation changes with a real single-session logout.
				peer := signInForAct(t, b, start, challengeFixturePassword)
				checkRecord(t, b.Logout(ctx, login.RefreshToken))
				if peer.SessionLineage == actor.SessionLineage || peer.SessionGeneration != actor.SessionGeneration {
					t.Fatal("expected a peer in the same generation")
				}
				_, err := a.CheckStanding(ctx, peer)
				checkRecord(t, err)
			}
			err = invite(a, "last")
			row, readErr := b.store.GetInvitation(ctx, "last")
			if tc.allowed {
				checkRecord(t, err)
				checkRecord(t, readErr)
				if row.TeamID != team || row.InvitedBy != start.ID || row.Provenance == nil {
					t.Fatal("fresh grant missing")
				}
				return
			}
			if err == nil || !errors.Is(readErr, identity.ErrNotFound) {
				t.Fatal("protected write survived a stale starter")
			}
			if tc.between == "demotion" && !errors.Is(err, ErrNotDerivable) {
				t.Fatalf("wrong grant refusal: %v", err)
			}
			if tc.between != "demotion" && !errors.Is(err, ErrSessionRevoked) && !errors.Is(err, ErrPasswordChangeRequired) {
				t.Fatalf("wrong standing refusal: %v", err)
			}
		})
	}
}

// W195. Records alone never start the transport deadline of slice 3.
// Both an existing session and its frozen personal grant remain full.
func TestPartialW195NoEnforcementAtRecordsClaim(t *testing.T) {
	s, _, actor := removalFixture(t)
	ctx := t.Context()
	row, found, err := s.sessions.LiveLineageSession(ctx, actor.UserID, actor.SessionLineage)
	if err != nil || !found || row.Assurance == nil || s.records.Armed() {
		t.Fatal("missing pre-claim opening")
	}
	account, err := s.store.GetUser(ctx, actor.UserID)
	checkRecord(t, err)
	personal := Identity{UserID: actor.UserID, Credential: CredentialPAT, CredentialID: "frozen", TeamID: actor.TeamID, OrgID: actor.OrgID}
	frozen := row.Assurance.Clone()
	s.SetPATReader(func(context.Context, string, time.Time) (PATSnapshot, error) {
		return PATSnapshot{ID: personal.CredentialID, UserID: account.ID, Usable: true, Floor: account.TokenFloor, RevocationFloor: account.TokenRevocationFloor, Assurance: &frozen, Stamp: identity.StampProvenance(row.IssuedAt, "pat", account.ID, personal.CredentialID)}, nil
	}, nil)
	for _, armed := range []bool{false, true} {
		if armed {
			checkRecord(t, s.ArmRecords(ctx, s.now(), map[string]bool{}))
		}
		for _, id := range []Identity{actor, personal} {
			_, v, err := s.StandingFor(ctx, id, "")
			checkRecord(t, err)
			if v.Restricted() || s.records.Armed() != armed {
				t.Fatal("records alone restricted an ordinary account")
			}
		}
	}
}

// W231. Preserve a mailbox anchor across a real session change and a
// credential-preserving rewrite. A flagged IdP and tenant enforcement
// are deferred to slice 6.
func TestPartialW231CredentialWriter(t *testing.T) {
	s, u := unmanagedPasswordFixture(t, false)
	ctx := t.Context()
	installBootPassword(t, s, initialPassword, true)
	actor := signInForAct(t, s, u, initialPassword)
	before := bootUser(t, s)
	_, err := s.ChangePassword(WithIdentity(WithAdmission(ctx, before), actor), u.ID, initialPassword, replacementPassword, "ua", "ip")
	checkRecord(t, err)
	after := bootUser(t, s)
	p := after.Provenance
	if !p.PasswordStamp.Matches("password", after.PasswordHash) || !p.Password.Anchors.Contains(mfa.Mail) || p.Password.Version <= before.Provenance.Password.Version {
		t.Fatal("change lost writer evidence")
	}
	original := p.Clone()
	rewrite, err := s.passwords.Hash(ctx, after.ID, replacementPassword)
	checkRecord(t, err)
	if !p.RebindPassword(after.PasswordHash, rewrite) || !p.PasswordStamp.Matches("password", rewrite) || !reflect.DeepEqual(original.Password, p.Password) || !p.PasswordStamp.At.Equal(original.PasswordStamp.At) || !slices.Equal(p.PasswordStamp.Steps, original.PasswordStamp.Steps) {
		t.Fatal("credential-preserving rewrite changed the original provenance")
	}
}

// A binary that lacks slice 6's step enrols a factor after its claim: the
// factor and its codes are never held. One it enrolled before the claim is,
// and none is without the records capability.
func TestPartialW234FactorWriter(t *testing.T) {
	s, _, _, u := memoryActPods(t)
	enrollChallengeFixture(t, s, u)
	ctx := t.Context()
	factors, err := s.records.store.Factors(ctx, u.ID)
	checkRecord(t, err)
	batch, err := s.records.store.Recovery(ctx, u.ID)
	checkRecord(t, err)
	svc := s.records.factors
	if len(factors) != 1 || !svc.SeedReadable(factors[0]) || !svc.RecoveryReadable(batch) {
		t.Fatal("enrollment did not yield two readable credentials")
	}
	factor := factors[0]
	for _, stamp := range []mfa.FactorStamp{factor.Stamp, batch.Stamp} {
		claims := map[string]time.Time{identity.RecordsStep: stamp.WrittenAt, mfa.IdPTrustStep: stamp.WrittenAt.Add(time.Minute)}
		older := slices.DeleteFunc(slices.Clone(stamp.Steps), func(step string) bool { return step == mfa.IdPTrustStep })
		if len(older) == len(stamp.Steps) || !mfa.WriterKnown(stamp.WrittenAt, stamp.Steps, claims, 5*time.Minute) {
			t.Fatal("this binary's own factor is refused")
		}
		if !mfa.WriterKnown(stamp.WrittenAt, older, claims, 0) || mfa.WriterKnown(stamp.WrittenAt, older, claims, 5*time.Minute) {
			t.Fatal("wrong capability decision across skew boundary")
		}
	}
	factor.Stamp.Steps = nil
	batch.Stamp.Steps = nil
	if svc.SeedReadable(factor) || svc.RecoveryReadable(batch) {
		t.Fatal("accepted a factor without its records writer")
	}
}

// Open registration is covered by TestSessionMatrixRegistration. The
// other creation paths must refuse the same normalized address before
// bootstrap creates the administrator. Passkeys arrive in slice 8.
func TestPartialW242DeclaredAddress(t *testing.T) {
	for _, kind := range []string{"invitation", "first-sign-in"} {
		t.Run(kind, func(t *testing.T) {
			a, b, owner, _ := memoryActPods(t)
			ctx := t.Context()
			const email = "Reserved@Example.org"
			b.bootstrapAdminEmail = identity.NormalizeEmail(email)
			if kind == "invitation" {
				value, inv := matrixInvite(t, a, owner, email)
				b.signupMode = SignupInviteOnly
				result, err := b.Register(ctx, email, challengeFixturePassword, "Unknown", value, "ua", "ip")
				if !errors.Is(err, identity.ErrEmailAlreadyTaken) || result.User.ID != "" {
					t.Fatalf("reserved invitation: %v", err)
				}
				pending, err := a.store.GetInvitation(ctx, inv.ID)
				checkRecord(t, err)
				if pending.AcceptedAt != nil {
					t.Fatal("reservation consumed the invitation")
				}
			} else {
				ext := oidc.ExternalUser{Provider: "google", Subject: "external", Email: email}
				result, err := b.LoginWithExternal(ctx, ext, "ua", "ip")
				if err == nil || result.User.ID != "" {
					t.Fatal("first external sign-in claimed the declared address")
				}
				if _, err := a.store.GetOIDCLink(ctx, ext.Provider, ext.Subject); !errors.Is(err, identity.ErrNotFound) {
					t.Fatal("refusal wrote a link")
				}
			}
			if _, err := a.store.GetUserByEmail(ctx, email); !errors.Is(err, identity.ErrNotFound) {
				t.Fatal("reservation wrote a user")
			}
		})
	}
}

// The retirement inventory and batch regeneration run against Mongo in
// passwordseal. Here a bootstrap verifier that is absent or unreadable
// must trigger a new enrollment. W277 covers the known verifier.
func TestPartialW282BootstrapVerifier(t *testing.T) {
	for _, state := range []string{"absent", "lost"} {
		t.Run(state, func(t *testing.T) {
			s, u := passwordFixture(t, true)
			enrollBoot(t, s)
			checkBootFactors(t, s, 2)
			if state == "absent" {
				current := bootUser(t, s)
				p := current.Provenance.Clone()
				p.BootstrapVerifier = ""
				_, err := s.store.PatchUser(t.Context(), u.ID, identity.UserPatch{Provenance: p})
				checkRecord(t, err)
			}
			// Write a mailbox replacement using the active password
			// hasher. Only the lost-verifier case drops the first key.
			if state == "lost" {
				s.passwords = newArmedHasher(t, PasswordHasherOptions{Sealer: sealerOver(t, testKeyRing(t, "k2"), "k2")})
			}
			s.bootstrapAdminPassword = ""
			askReset(t, s, u)
			session, err := s.ConfirmPasswordReset(t.Context(), "synthetic", replacementPassword, "ua", "ip")
			var pending *ChallengeError
			if !errors.As(err, &pending) || !slices.Contains(pending.Prompt.Methods, mfa.KindTOTP) || session.AccessToken != "" || session.RefreshToken != "" {
				t.Fatal("mailbox replacement did not require the enrolled factor")
			}
			if !bootUser(t, s).Provenance.Password.Anchors.Contains(mfa.Mail) {
				t.Fatal("mailbox replacement lost its anchor")
			}
			s.bootstrapAdminPassword = initialPassword
			result := boot(t, s)
			if !result.Installed || !result.Rotated {
				t.Fatal("bad declaration decision")
			}
			checkBootFactors(t, s, 0)
			next := bootUser(t, s)
			if !next.Provenance.Marked || !next.Provenance.Password.Designated {
				t.Fatal("rotation did not require a fresh enrollment")
			}
			enrollBoot(t, s)
			checkBootFactors(t, s, 2)
		})
	}
}
