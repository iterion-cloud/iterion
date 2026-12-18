package auth

import (
	"context"
	"errors"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
)

// The gate has finished reading the account. Delay just the publication
// of the resulting session, leaving the other pod free to commit.
type delayedOpening struct {
	SessionStore
	before func()
}

func (d *delayedOpening) CreateSession(ctx context.Context, s Session) error {
	if f := d.before; f != nil {
		d.before = nil
		f()
	}
	return d.SessionStore.CreateSession(ctx, s)
}

func admissionContract(t *testing.T, pods atomicPods) {
	for _, name := range []string{"W292", "W2104"} {
		t.Run(name, func(t *testing.T) {
			a, b, admin, u := pods(t)
			ctx := t.Context()
			now := a.now().Add(20 * time.Minute)
			// Keep the presentation valid beyond the platform maximum age.
			admin.ExpiresAt = now.Add(time.Hour)
			a.now = func() time.Time { return now }
			checkRecord(t, a.adminAuthority(ctx, admin, u, mfa.AdminReset))
			_, _, finish := heldEnrollment(t, b, u)
			betweenAdmissionAndWrite(t, a, func() {
				res, err := finish()
				checkRecord(t, err)
				if res.Session == nil {
					t.Fatal("no session after enrollment")
				}
			})
			res, err := a.ResetAccount(WithTarget(ctx, u), admin, u)
			if !errors.Is(err, ErrCredentialConflict) || res.Temporary != "" {
				t.Fatalf("expected the admitted reset to conflict, got %v", err)
			}
			after, err := b.store.GetUser(ctx, u.ID)
			checkRecord(t, err)
			res, err = a.ResetAccount(WithTarget(ctx, after), admin, after)
			if !errors.Is(err, ErrStepUp) || res.Temporary != "" || factorCount(t, b, u.ID) != 2 {
				t.Fatalf("new reset skipped the newly required challenge or lost a factor: %v", err)
			}
		})
	}
	t.Run("W2003", func(t *testing.T) {
		a, b, _, u := pods(t)
		ctx := t.Context()
		_, _, finish := heldEnrollment(t, b, u)
		d := &delayedOpening{SessionStore: a.sessions, before: func() {
			res, err := finish()
			checkRecord(t, err)
			if res.Session == nil {
				t.Fatal("no session after enrollment")
			}
		}}
		a.sessions = d
		old, err := a.Login(ctx, u.Email, challengeFixturePassword, "ua", "ip")
		checkRecord(t, err)
		if d.before != nil || old.Restricted {
			t.Fatal("expected an opening admitted before enrollment")
		}
		id, err := a.signer.Verify(old.AccessToken)
		checkRecord(t, err)
		expectEnded(t, b, id)
		newer, err := a.Login(ctx, u.Email, challengeFixturePassword, "ua", "ip")
		mustChallengeOnly(t, newer, err, mfa.KindTOTP)
	})
	t.Run("W1500", func(t *testing.T) {
		a, b, admin, u := pods(t)
		ctx := t.Context()
		old, _, finish := heldEnrollment(t, a, u)
		var reset ResetResult
		betweenAdmissionAndWrite(t, a, func() {
			var err error
			reset, err = b.ResetAccount(ctx, admin, u)
			checkRecord(t, err)
		})
		res, err := finish()
		if err == nil || res.Session != nil || len(res.Codes) != 0 || factorCount(t, b, u.ID) != 0 {
			t.Fatal("enrollment survived reset")
		}
		expectEnded(t, b, old)
		after, err := b.store.GetUser(ctx, u.ID)
		checkRecord(t, err)
		if !after.Provenance.Marked {
			t.Fatal("reset designation missing")
		}
		rotated, err := a.ChangePasswordPending(ctx, u.Email, reset.Temporary, replacementPassword, "ua", "ip")
		checkRecord(t, err)
		id, err := a.signer.Verify(rotated.AccessToken)
		checkRecord(t, err)
		current := completeEnrollment(t, b, id)
		_, err = b.CheckStanding(ctx, current)
		checkRecord(t, err)
	})
	t.Run("W1910", func(t *testing.T) {
		a, b, _, u := pods(t)
		ctx := t.Context()
		enrollment, res := enrollChallengeFixture(t, b, u)
		id, err := b.signer.Verify(res.Session.AccessToken)
		checkRecord(t, err)
		login, err := b.Login(ctx, u.Email, challengeFixturePassword, "ua", "ip")
		question := mustChallengeOnly(t, login, err, mfa.KindRecovery)
		other, err := a.VerifySecondFactor(ctx, question.Ticket, mfa.KindRecovery, "", res.Codes[0], "ua", "ip")
		checkRecord(t, err)
		otherID, err := a.signer.Verify(other.AccessToken)
		checkRecord(t, err)
		batch, err := a.records.store.Recovery(ctx, u.ID)
		checkRecord(t, err)
		_, err = a.RemoveFactor(ctx, id, batch.ID, "ua", "ip")
		checkRecord(t, err)
		_, err = b.CheckStanding(ctx, otherID)
		checkRecord(t, err)
		// Drop the reply. All effects, including revocation, belong to the commit.
		_, err = a.RemoveFactor(ctx, id, enrollment.ID, "ua", "ip")
		checkRecord(t, err)
		expectEnded(t, b, otherID)
		if factorCount(t, b, u.ID) != 0 {
			t.Fatal("factor survived removal")
		}
	})
}

// A sign-in admitted before the write sees the old, full credential.
// A successful PAT write touches standing and keeps the credential version.
// The enclosing act must still commit and retire the admitted session.
func concurrentMintContract(t *testing.T, pods atomicPods) {
	for _, name := range []string{"W1004", "W1302", "W1303", "W2500"} {
		t.Run(name, func(t *testing.T) {
			a, b, _, u := pods(t)
			ctx := t.Context()
			var concurrent Identity
			publish := func() {
				concurrent = signInForAct(t, b, u, challengeFixturePassword)
				if concurrent.TeamID == "" {
					t.Fatal("missing member team")
				}
				if name == "W2500" {
					_, err := b.CheckDerivation(ctx, concurrent, MintTeamToken)
					checkRecord(t, err)
					allowed := ContextWithMintVerdict(WithIdentity(ctx, concurrent), NewMintVerdict(MintTeamToken, concurrent.CredentialID))
					_, inv, err := b.CreateInvitation(allowed, InvitationRequest{TeamID: concurrent.TeamID, InvitedBy: u.ID, Role: identity.RoleMember, Email: "other@example.test"})
					checkRecord(t, err)
					if inv.ID == "" {
						t.Fatal("invitation not persisted")
					}
				} else {
					minted := false
					replayed, err := b.PATWrite(ctx, concurrent, concurrent.TeamID, "pat.mint", nil, func(w Write) error {
						minted = w.Account().ID == u.ID && len(w.Assurance().Proofs) > 0
						return nil
					})
					checkRecord(t, err)
					if replayed || !minted {
						t.Fatal("missing frozen proof at mint")
					}
				}
				_, err := b.CheckStanding(ctx, concurrent)
				checkRecord(t, err)
			}
			switch name {
			case "W1302":
				askReset(t, a, u)
				betweenAdmissionAndWrite(t, a, publish)
				result, err := a.ConfirmPasswordReset(ctx, "synthetic", replacementPassword, "ua", "ip")
				checkRecord(t, err)
				if result.AccessToken == "" {
					t.Fatal("missing reset session")
				}
			case "W1303":
				actor := signInForAct(t, a, u, challengeFixturePassword)
				betweenAdmissionAndWrite(t, a, publish)
				result, err := a.ChangePassword(WithIdentity(ctx, actor), u.ID, challengeFixturePassword, replacementPassword, "ua", "ip")
				checkRecord(t, err)
				if result.AccessToken == "" {
					t.Fatal("missing replacement session")
				}
			default:
				_, _, finish := heldEnrollment(t, a, u)
				betweenAdmissionAndWrite(t, a, publish)
				result, err := finish()
				checkRecord(t, err)
				if result.Session == nil || factorCount(t, b, u.ID) != 2 {
					t.Fatal("enrollment did not commit")
				}
			}
			expectEnded(t, b, concurrent)
		})
	}
}

func TestW2008BootstrapRotationDuringEnrollment(t *testing.T) {
	s, u := passwordFixture(t, true)
	ctx := t.Context()
	prior := signInForAct(t, s, u, initialPassword)
	offer, err := s.BeginTOTP(ctx, prior, mfa.TransportPQ)
	checkRecord(t, err)
	betweenAdmissionAndWrite(t, s, func() {
		s.bootstrapAdminPassword = replacementPassword
		if !boot(t, s).Rotated {
			t.Fatal("declaration was not rotated")
		}
	})
	outcome, err := s.FinishTOTP(ctx, prior, offer.ID, offer.Ticket, confirmBootEnrollment(t, offer.URI, s.now()), mfa.TransportPQ, "ua", "ip")
	if err == nil || outcome.Session != nil || len(outcome.Codes) > 0 || factorCount(t, s, u.ID) != 0 {
		t.Fatal("held request installed an authenticator across rotation")
	}
	expectEnded(t, s, prior)
	id := signInForAct(t, s, u, replacementPassword)
	_, v, err := s.StandingFor(ctx, id, mfa.ReadOwnProfile)
	checkRecord(t, err)
	// The model's world has an armed platform requirement for administrators.
	// Slice 1 supplies the resolved requirement to the gate and keeps the
	// runtime optional until the policy step ships.
	row, account, err := s.facts(ctx, u)
	checkRecord(t, err)
	d := mfa.Evaluate(mfa.Request{AccountID: u.ID, Root: id.SessionLineage, Generation: id.SessionGeneration, Scope: mfa.AccountScope(), Use: mfa.Open, Account: account, Verified: v.Assurance().Proofs, Now: s.now(), RecordsArmed: s.records.Armed(), Policy: mfa.Policy{Binding: []mfa.Requirement{{Scope: mfa.PlatformScope(), Minimum: mfa.AAL2}}}})
	if !row.IsSuperAdmin || !account.Marked || d.Outcome != mfa.Restricted || !d.Verdict.Allows(mfa.EnrollFactor) {
		t.Fatal("rotation did not land on enrollment under the platform requirement")
	}
	completeEnrollment(t, s, id)
}

func retiredPresentationContract(t *testing.T, pods atomicPods) {
	for _, name := range []string{"prior-reuse", "disable", "first-enrollment"} {
		t.Run("W2405/"+name, func(t *testing.T) {
			a, b, op, u := pods(t)
			ctx := t.Context()
			var login LoginResult
			var finish func() (FactorResult, error)
			if name == "first-enrollment" {
				_, _, finish = heldEnrollment(t, a, u)
				var err error
				login, err = b.Login(ctx, u.Email, challengeFixturePassword, "ua", "ip")
				checkRecord(t, err)
			} else {
				_, res := enrollChallengeFixture(t, b, u)
				login = *res.Session
			}
			_, err := b.Refresh(ctx, login.RefreshToken, "ua", "ip")
			checkRecord(t, err)
			old, err := b.sessionByHash(ctx, HashRefreshToken(login.RefreshToken))
			checkRecord(t, err)
			reuse := func() {
				if err := b.reuseDetected(ctx, old); !errors.Is(err, ErrSessionRevoked) {
					t.Fatalf("reuse result %v", err)
				}
			}
			if name != "disable" {
				reuse()
			}
			current := func() identity.User {
				user, err := b.store.GetUser(ctx, u.ID)
				checkRecord(t, err)
				return user
			}
			repeat := func() {
				before := current()
				reuse()
				after := current()
				if after.StandingStamp != before.StandingStamp || after.Touch != before.Touch {
					t.Fatal("retired presentation wrote a row without an effect")
				}
			}
			if name == "first-enrollment" {
				betweenAdmissionAndWrite(t, a, repeat)
				res, err := finish()
				checkRecord(t, err)
				if res.Session == nil || factorCount(t, b, u.ID) != 2 {
					t.Fatal("missing enrollment")
				}
				return
			}
			if name == "prior-reuse" {
				betweenAdmissionAndWrite(t, a, repeat)
			}
			disabled, pending := identity.UserStatusDisabled, identity.UserStatusPendingPasswordChange
			_, _, err = a.ChangeAccount(ctx, op, current(), identity.UserPatch{Status: &disabled})
			checkRecord(t, err)
			betweenAdmissionAndWrite(t, a, repeat)
			res, err := a.ResetAccount(ctx, op, current())
			checkRecord(t, err)
			if res.User.Status != disabled || factorCount(t, b, u.ID) != 0 {
				t.Fatal("reset failed to remove factors in quarantine")
			}
			betweenAdmissionAndWrite(t, a, repeat)
			_, _, err = a.ChangeAccount(ctx, op, current(), identity.UserPatch{Status: &pending})
			checkRecord(t, err)
			if current().Status != pending {
				t.Fatal("account not returned to forced rotation")
			}
		})
	}
}
