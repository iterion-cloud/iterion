package auth

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/migrate"
)

// Drive the same resolver the migration uses, including an interrupted
// apply. The actual claim and its majority read are the migration suite's.
func claimWitnesses(t *testing.T) {
	t.Run("W146/Grants", steppedGrant)
	t.Run("W193/Grants", func(t *testing.T) {
		f := newRecordsFixture(t, "a")
		ctx := t.Context()
		const step = "mfa-records-armed"
		ledger := migrate.NewFSLedger(t.TempDir())
		_, err := ledger.Swap(ctx, migrate.Entry{}, migrate.Entry{StepID: step, State: migrate.StateApplying, Apply: &migrate.ApplyRecord{}})
		checkRecord(t, err)
		// The earlier binary has no registry entry for this claim.
		old, err := migrate.NewRegistry()
		checkRecord(t, err)
		caps := migrate.NewCapabilities()
		if !errors.Is(migrate.EnforceFloor(ctx, ledger, old, caps, false, nil), migrate.ErrFloor) {
			t.Fatal("unrecognized claim did not stop boot")
		}
		var warnings []string
		checkRecord(t, migrate.EnforceFloor(ctx, ledger, old, caps, true, func(format string, args ...any) {
			warnings = append(warnings, fmt.Sprintf(format, args...))
		}))
		if len(warnings) != 1 || !strings.Contains(warnings[0], step) || !strings.Contains(warnings[0], migrate.FloorHatchFlag) {
			t.Fatal("override did not identify claim")
		}
		hash := "legacy-write"
		_, err = f.store.PatchUser(ctx, "a", identity.UserPatch{PasswordHash: &hash})
		checkRecord(t, err)
		user, _, err := f.b.LoadProvenance(ctx, f.store, "a", f.now, false)
		checkRecord(t, err)
		if !user.Provenance.Password.Anchors.Equal(mfa.Anchors{mfa.Mail}) || user.Provenance.Password.Designated {
			t.Fatal("post-claim writer widened authority")
		}
	})
	t.Run("W1001/Admin", func(t *testing.T) {
		s, u := passwordFixture(t, true)
		s.bootstrapAdminPassword = ""
		ctx := t.Context()
		actor := signInForAct(t, s, u, initialPassword)
		enrolled, code, uri := enrollForRemoval(t, s, actor)
		ext := oidc.ExternalUser{Provider: "oidc", Subject: "o", Email: u.Email}
		_, err := s.LinkExternalToUser(ctx, ext, u.ID, enrolled.SessionLineage, enrolled.SessionGeneration)
		checkRecord(t, err)
		askReset(t, s, u)
		_, err = s.ConfirmPasswordReset(ctx, "synthetic", replacementPassword, "ua", "ip")
		var challenge *ChallengeError
		if !errors.As(err, &challenge) || !bootUser(t, s).Provenance.Password.Anchors.Contains(mfa.Mail) {
			t.Fatal("mail did not require a second proof")
		}
		// Start a second verifier in the next time step. Reusing the code
		// consumed by enrollment is intentionally impossible.
		later := s.now().Add(31 * time.Second)
		s.now = func() time.Time { return later }
		s.records.factors, err = mfa.NewService(s.records.store, s.records.acts.ring.(mfa.KeyRing), mfa.Options{Now: s.now, RecordsArmed: s.records.Armed})
		checkRecord(t, err)
		login := func() (LoginResult, error) { return s.LoginWithExternal(ctx, ext, "ua", "ip") }
		_, err = login()
		if !errors.As(err, &challenge) {
			t.Fatal("second proof not requested on link")
		}
		var id string
		for _, c := range challenge.Prompt.Factors {
			if c.Kind == mfa.KindTOTP {
				id = c.ID
			}
		}
		res, err := s.VerifySecondFactor(ctx, challenge.Prompt.Ticket, mfa.KindTOTP, id, confirmBootEnrollment(t, uri, later), "ua", "ip")
		checkRecord(t, err)
		owner, err := s.signer.Verify(res.AccessToken)
		checkRecord(t, err)
		removeBootCredentials(t, s, owner, code, login)
		after := bootUser(t, s)
		if !after.Provenance.Marked || after.Provenance.Password.Designated {
			t.Fatal("mailed password designated on removal")
		}
		mailed := signInForAct(t, s, u, replacementPassword)
		assertPlatform(t, s, mailed, true)
		if _, err = s.BeginTOTP(ctx, mailed, mfa.TransportPQ); err == nil {
			t.Fatal("mailed password enrolled")
		}
	})

	t.Run("W901/Grants", func(t *testing.T) {
		s, admin := passwordFixture(t, false)
		other, err := s.Register(t.Context(), "member@example.org", replacementPassword, "member", "", "ua", "ip")
		checkRecord(t, err)
		actor := signInForAct(t, s, admin, initialPassword)
		grant := true
		promoted, _, err := s.ChangeAccount(t.Context(), actor, other.User, identity.UserPatch{IsSuperAdmin: &grant})
		checkRecord(t, err)
		revoke := false
		revoked, _, err := s.ChangeAccount(t.Context(), actor, promoted, identity.UserPatch{IsSuperAdmin: &revoke})
		checkRecord(t, err)
		if revoked.IsSuperAdmin {
			t.Fatal("role unchanged")
		}
		stale, err := s.store.PatchUser(t.Context(), revoked.ID, identity.UserPatch{IsSuperAdmin: &grant})
		checkRecord(t, err)
		for _, claimed := range []bool{false, true} {
			if claimed {
				checkRecord(t, s.ArmRecords(t.Context(), s.now(), map[string]bool{stale.ID: true, admin.ID: true}))
			}
			read, _, err := s.facts(t.Context(), stale)
			checkRecord(t, err)
			if read.IsSuperAdmin {
				t.Fatal("legacy writer undid annotated revocation")
			}
		}
	})
	for _, test := range []string{"W303", "W404"} {
		t.Run(test+"/Grants", func(t *testing.T) {
			s, u := passwordFixture(t, false)
			ctx := t.Context()
			p := u.Provenance.Clone()
			p.PlatformRole = nil
			_, err := s.store.PatchUser(ctx, u.ID, identity.UserPatch{Provenance: p})
			checkRecord(t, err)
			ext := identity.OIDCLink{UserID: u.ID, Provider: "google", ProviderUserID: "g", Email: u.Email, CreatedAt: u.CreatedAt}
			checkRecord(t, s.store.UpsertOIDCLink(ctx, ext))
			target, err := s.Register(ctx, "member@example.org", replacementPassword, "member", "", "ua", "ip")
			checkRecord(t, err)
			claim := s.now().Add(-time.Minute)
			prior, _, err := s.records.backfill.LoadProvenance(ctx, s.store, u.ID, claim, true)
			checkRecord(t, err)
			if !prior.IsSuperAdmin {
				t.Fatal("interrupted apply dropped existing role")
			}
			actor := signInForAct(t, s, u, initialPassword)
			if !actor.IsSuperAdmin {
				t.Fatal("login stamp dropped snapshotted role")
			}
			_, err = s.ResetAccount(ctx, actor, target.User)
			checkRecord(t, err)
			if test == "W303" {
				result := boot(t, s)
				if result.Installed || result.Rotated {
					t.Fatal("aligned reconciliation rewrote a grant")
				}
				if _, err = s.store.GetOIDCLink(ctx, ext.Provider, ext.ProviderUserID); err != nil {
					t.Fatal("aligned boot removed existing link")
				}
			}
			late := true
			_, err = s.store.PatchUser(ctx, target.User.ID, identity.UserPatch{IsSuperAdmin: &late})
			checkRecord(t, err)
			b := s.records.backfill
			b.eager = test == "W404"
			read, _, err := b.LoadProvenance(ctx, s.store, target.User.ID, claim, false)
			checkRecord(t, err)
			if read.IsSuperAdmin {
				t.Fatal("grant absent from claim accepted")
			}
		})
	}
	t.Run("W2205/Admin", func(t *testing.T) {
		s, u := unmanagedPasswordFixture(t, false)
		askReset(t, s, u)
		_, err := s.ConfirmPasswordReset(t.Context(), "synthetic", replacementPassword, "ua", "ip")
		checkRecord(t, err)
		thief := signInForAct(t, s, u, replacementPassword)
		installBootPassword(t, s, initialPassword, false)
		mark := "legacy-grant"
		_, err = s.store.PatchUser(t.Context(), u.ID, identity.UserPatch{GrantRevocationPending: &mark})
		checkRecord(t, err)
		s.bootstrapAdminPassword = initialPassword
		boot(t, s)
		expectEnded(t, s, thief)
		if _, err = s.CheckDerivation(t.Context(), thief, MintPAT); err == nil {
			t.Fatal("mint from legacy session after interrupted grant")
		}
		if bootUser(t, s).GrantRevocationPending != "" {
			t.Fatal("pending mark survived reconcile")
		}
	})
	t.Run("W1411/Admin", func(t *testing.T) {
		s, u := passwordFixture(t, false)
		s.bootstrapAdminPassword = ""
		ctx := t.Context()
		before := signInForAct(t, s, u, initialPassword)
		ext := oidc.ExternalUser{Provider: "google", Subject: "g", Email: u.Email}
		_, err := s.ConnectExternal(ctx, ext, u.ID, before.SessionLineage, before.SessionGeneration)
		checkRecord(t, err)
		linked, err := s.LoginWithExternal(ctx, ext, "ua", "ip")
		checkRecord(t, err)
		actor, err := s.signer.Verify(linked.AccessToken)
		checkRecord(t, err)
		_, v, err := s.presentation(ctx, actor, mfa.PlatformScope(), mfa.Check)
		checkRecord(t, err)
		a := v.Assurance()
		if _, err = s.CheckDerivation(ctx, actor, MintPAT); err != nil {
			t.Fatal("pre-arm mint refused")
		}
		armBoot(t, s)
		assertPlatform(t, s, actor, true)
		if _, err = s.CheckDerivation(ctx, actor, MintPAT); err == nil {
			t.Fatal("marked lineage minted")
		}
		now := s.now()
		s.readPAT = func(context.Context, string, time.Time) (PATSnapshot, error) {
			return PATSnapshot{ID: "earlier", Usable: true, UserID: u.ID, Floor: u.TokenFloor, RevocationFloor: u.TokenRevocationFloor, Assurance: &a, Stamp: identity.StampProvenance(now, "pat", u.ID, "earlier")}, nil
		}
		actor.Credential = CredentialPAT
		actor.CredentialID = "earlier"
		if _, _, err = s.presentation(ctx, actor, mfa.PlatformScope(), mfa.Check); err == nil {
			t.Fatal("old token escaped marking")
		}
	})
	t.Run("W285/Admin/Slice1", func(t *testing.T) {
		s, u := unmanagedPasswordFixture(t, true)
		old := signInForAct(t, s, u, initialPassword)
		_, err := s.ChangePassword(WithIdentity(t.Context(), old), u.ID, initialPassword, replacementPassword, "ua", "ip")
		checkRecord(t, err)
		current := bootUser(t, s)
		if !current.Provenance.Password.Designated || current.Provenance.Password.Unproven {
			t.Fatal("proven re-proof did not transfer designation")
		}
		completeEnrollment(t, s, signInForAct(t, s, u, replacementPassword))
	})
}

// Only the issuer and serving store of this PAT are synthetic. Drive
// acquisition, mint, standing and grant through their production gates.
type witnessPAT struct{ touched bool }

func (w *witnessPAT) Touch(_ context.Context, id, user string) error {
	if id != "grant" || user != "a" {
		return ErrTokenInvalid
	}
	w.touched = true
	return nil
}
func (*witnessPAT) RevokeAllByUser(context.Context, string, time.Time) (int64, error) {
	return 0, ErrTokenInvalid
}

func steppedGrant(t *testing.T) {
	f := newRecordsFixture(t, "a")
	s := legacyService(t, f)
	ctx := t.Context()
	s.store = grantGuard{Store: f.store, records: true}
	// An independently-established owner grant must not color the invitation.
	checkRecord(t, s.store.UpsertMembership(ctx, identity.Membership{TeamID: "T", UserID: "a", Role: identity.RoleOwner}))
	f.link(t, "a", f.slug, "", f.now.Add(-time.Hour))
	u, a := f.load(t, "a")
	if len(a.Credentials) != 1 || a.Credentials[0].Provider != f.slug {
		t.Fatal("missing primary provider")
	}
	r := mfa.Request{AccountID: u.ID, Root: "login", Use: mfa.Open, Scope: mfa.AccountScope(), Account: a, Now: f.now, Verified: []mfa.Proof{a.Credentials[0].Proof(f.now)}}
	d := mfa.Evaluate(r)
	if d.Outcome != mfa.Full {
		t.Fatal("primary not admitted")
	}
	c := mfa.Credential{ID: "otp", Version: 1, Method: mfa.KindTOTP, Level: mfa.AAL2, Class: mfa.Symmetric, Algorithm: mfa.SHA512, Transport: mfa.TransportPQ, Anchors: mfa.Anchors{}}
	r.Account.Credentials = append(r.Account.Credentials, c)
	r.Use = mfa.StepUp
	r.Category = mfa.AccountSecurity
	r.Carried = d.Verdict.Assurance()
	r.Verified = []mfa.Proof{c.Proof(f.now)}
	d = mfa.Evaluate(r)
	if d.Outcome != mfa.Full {
		t.Fatal("step-up not admitted")
	}
	proof := d.Verdict.Assurance()
	checkRecord(t, f.sessions.CreateSession(ctx, Session{ID: "login", UserID: u.ID, IssuedAt: f.now, ExpiresAt: f.now.Add(time.Hour), Assurance: &proof, ProofStamp: identity.StampProvenance(f.now, "session", u.ID, "login")}))

	actor := Identity{UserID: u.ID, Credential: CredentialAccessToken, SessionLineage: "login", TeamID: "T", OrgID: "X"}
	// T declares a parent. Losing that parent cannot turn T into a standalone team.
	_, missing := s.PATWrite(ctx, actor, "T", "absent-parent", nil, func(Write) error { t.Fatal("mint reached without a declared parent"); return nil })
	if missing == nil {
		t.Fatal("unresolved parent accepted")
	}
	_, createErr := f.store.CreateOrg(ctx, identity.Org{ID: "X", Slug: "org-x"})
	checkRecord(t, createErr)
	var minted mfa.Assurance
	_, err := s.PATWrite(ctx, actor, "T", "grant-proof", nil, func(w Write) error { minted = w.Assurance(); return nil })
	checkRecord(t, err)
	if len(minted.Proofs) != 2 || minted.Proofs[0].Provider != f.slug || len(minted.Proofs[1].Anchors) != 0 {
		t.Fatal("wrong proof frozen")
	}
	writer := &witnessPAT{}
	s.SetPATReader(func(context.Context, string, time.Time) (PATSnapshot, error) {
		return PATSnapshot{ID: "grant", TeamID: "T", Usable: true, UserID: u.ID, Floor: u.TokenFloor, RevocationFloor: u.TokenRevocationFloor, Assurance: &minted, Stamp: identity.StampProvenance(f.now, "pat", u.ID, "grant")}, nil
	}, writer)
	owner := Identity{UserID: u.ID, Credential: CredentialPAT, CredentialID: "grant", TeamPin: "T", OrgPin: "X", TeamID: "T", OrgID: "X"}
	ctx = WithAdmission(WithIdentity(ctx, owner), u)
	_, err = s.GrantMutation(ctx, owner, GrantChange{Kind: "invite", OrgID: "X", TeamID: "T", InvitationID: "i"}, func(tx context.Context) error {
		return s.store.CreateInvitation(tx, identity.Invitation{ID: "i", TeamID: "T", InvitedBy: u.ID, Role: identity.RoleAdmin, CreatedAt: f.now})
	})
	checkRecord(t, err)
	inv, err := s.store.GetInvitation(ctx, "i")
	checkRecord(t, err)
	if !writer.touched || inv.Provenance == nil || !inv.Provenance.Anchors.Equal(mfa.Anchors{f.anchor}) {
		t.Fatal("invitation lost opening proof")
	}
}
