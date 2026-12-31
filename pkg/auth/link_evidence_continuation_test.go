package auth

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

func TestLinkAnswerAlone(t *testing.T) {
	for _, mode := range []string{"Browser", "Desktop"} {
		t.Run("Continuation/"+mode, func(t *testing.T) {
			ctx := t.Context()
			a, b, _, u := memoryActPods(t)
			f := warningFixtureOn(t, a, b)
			checkRecord(t, a.store.UpsertMembership(ctx, identity.Membership{UserID: u.ID, TeamID: f.scope.TeamID, Role: identity.RoleMember, JoinedAt: f.now}))
			p := u.Provenance.Clone()
			p.Marked, p.Password.Designated = true, true
			p.Sticky = true
			p.Password.Anchors = mfa.Anchors{}
			var err error
			f.owner, err = a.store.PatchUser(ctx, u.ID, identity.UserPatch{DefaultTeamID: &f.scope.TeamID, Provenance: p})
			checkRecord(t, err)
			_, _, trusted := timelineLink(t, f, mfa.FamilyEntra, []string{"fido"})
			now := proofClock(t, a, b)
			f.now = *now
			trusted.Email = u.Email
			trusted.Proof.AMR = []string{"fido", "mfa"}
			link := identity.LinkCredentialID(trusted.Provider, trusted.Subject)
			_, err = a.LoginWithExternalDesktop(ctx, trusted, "ua", "ip")
			checkRecord(t, err)
			other := oidc.ExternalUser{Provider: "other", Subject: "opening", Email: u.Email}
			row := identity.OIDCLink{UserID: u.ID, Provider: other.Provider, ProviderUserID: other.Subject, CreatedAt: f.now}
			row.Provenance = row.BindLink(mfa.Credential{Version: 1, SessionWritten: true, Anchors: mfa.Anchors{}}, f.now)
			checkRecord(t, b.store.UpsertOIDCLink(ctx, row))
			_, err = b.LoginWithExternal(ctx, other, "ua", "ip")
			var first *ChallengeError
			if !errors.As(err, &first) || len(first.Prompt.Factors) != 1 || first.Prompt.Factors[0].Kind != mfa.KindPassword {
				t.Fatalf("expected password alone after opening link: %v", err)
			}
			_, err = a.VerifySecondFactor(ctx, first.Prompt.Ticket, mfa.KindPassword, "password", "synthetic fixture only", "ua", "ip")
			var next *ChallengeError
			if !errors.As(err, &next) || len(next.Prompt.Factors) != 1 || next.Prompt.Factors[0].ID != link || next.Prompt.Factors[0].Kind != mfa.KindLink {
				t.Fatalf("expected trusted link alone after password: %v", err)
			}
			pending, err := b.BeginLinkAnswer(ctx, next.Prompt.Ticket, link)
			checkRecord(t, err)
			*now = now.Add(time.Second)
			f.now = *now
			trusted.Proof.ACR = "continuation"
			var login LoginResult
			if mode == "Desktop" {
				d, err := a.DeferLinkAnswer(ctx, pending, trusted)
				checkRecord(t, err)
				login, err = b.RedeemDesktopLogin(ctx, d, "ua", "ip")
				checkRecord(t, err)
			} else {
				login, err = a.FinishLinkAnswer(ctx, pending, trusted, "ua", "ip")
				checkRecord(t, err)
			}
			id, err := b.signer.Verify(login.AccessToken)
			checkRecord(t, err)
			proofs := matrixProofs(t, b, id)
			if login.Restricted || id.UserID != u.ID || id.TeamID != f.scope.TeamID || len(proofs) != 3 || proofs[0].FactorID != identity.LinkCredentialID(other.Provider, other.Subject) || proofs[1].Method != mfa.KindPassword || proofs[2].FactorID != link || proofs[2].IdP == nil || proofs[2].IdP.ACR != "continuation" {
				t.Fatalf("expected unrestricted three-proof session, got %d proofs", len(proofs))
			}
			// The answer is an observation of its own: the row takes it too.
			_, account, err := b.facts(ctx, f.owner)
			checkRecord(t, err)
			if row, ok := account.IdPEvidence[link]; !ok || !mfa.SameEvidenceContent(row.Evidence, *proofs[2].IdP) || !row.Evidence.VerifiedAt.Equal(proofs[2].IdP.VerifiedAt) {
				t.Fatalf("the answered link left the observation of its opening: %+v", row)
			}
		})
	}
}

// TestLinkAnswerCarried: the provider answers a chosen link with its first
// factor alone, and the ceremony ends on another factor. The link's answer was
// observed all the same.
func TestLinkAnswerCarried(t *testing.T) {
	weak := func(ext oidc.ExternalUser, at time.Time) oidc.ExternalUser {
		proof := *ext.Proof
		proof.AMR, proof.ACR = []string{"pwd"}, "first-factor"
		ext.Proof, ext.AuthTime = &proof, at
		return ext
	}
	observed := func(t *testing.T, s *Service, u identity.User, link string, at time.Time) {
		t.Helper()
		_, a, err := s.facts(t.Context(), u)
		checkRecord(t, err)
		if row, ok := a.IdPEvidence[link]; !ok || row.Evidence.ACR != "first-factor" || !row.Evidence.VerifiedAt.Equal(at) {
			t.Fatalf("the carried answer was not observed: %+v (stored %t)", row, ok)
		}
	}
	t.Run("Opening", func(t *testing.T) {
		ctx := t.Context()
		o := newOTPFixture(t, memoryActPods, true)
		_, _, ext := timelineLink(t, &warningFixture{T: t, a: o.a, b: o.b, owner: o.u, now: *o.now}, mfa.FamilyEntra, []string{"fido"})
		link := identity.LinkCredentialID(ext.Provider, ext.Subject)
		ext.Email, ext.Proof.AMR = o.u.Email, []string{"fido", "mfa"}
		_, err := o.a.LoginWithExternalDesktop(ctx, ext, "ua", "ip")
		checkRecord(t, err)
		*o.now = o.now.Add(time.Minute)
		first := o.signIn(t, o.a)
		pending, err := o.b.BeginLinkAnswer(ctx, first.Ticket, link)
		checkRecord(t, err)
		at := *o.now
		_, err = o.a.FinishLinkAnswer(ctx, pending, weak(ext, at), "ua", "ip")
		var next *ChallengeError
		if !errors.As(err, &next) {
			t.Fatalf("the first factor at the provider did not continue: %v", err)
		}
		*o.now = o.now.Add(time.Minute)
		_, err = o.b.SendEmailOTP(ctx, next.Prompt.Ticket)
		checkRecord(t, err)
		login, err := o.a.VerifySecondFactor(ctx, next.Prompt.Ticket, mfa.KindEmailOTP, mfa.MailboxID, o.code(t), "ua", "ip")
		checkRecord(t, err)
		if login.AccessToken == "" || login.Restricted {
			t.Fatal("the mailed code did not open a full session")
		}
		observed(t, o.b, o.u, link, at)
	})
	t.Run("StepUp", func(t *testing.T) {
		ctx := t.Context()
		a, b, _, u := memoryActPods(t)
		e, _ := enrollChallengeFixture(t, a, u)
		f := warningFixtureOn(t, a, b)
		f.owner = u
		_, _, ext := timelineLink(t, f, mfa.FamilyEntra, []string{"fido"})
		now := proofClock(t, a, b)
		link := identity.LinkCredentialID(ext.Provider, ext.Subject)
		ext.Email, ext.Proof.AMR = u.Email, []string{"fido", "mfa"}
		_, err := a.LoginWithExternalDesktop(ctx, ext, "ua", "ip")
		checkRecord(t, err)
		*now = now.Add(time.Minute)
		_, err = a.Login(ctx, u.Email, challengeFixturePassword, "ua", "ip")
		var opening *ChallengeError
		if !errors.As(err, &opening) {
			t.Fatalf("the password alone: %v", err)
		}
		login, err := b.VerifySecondFactor(ctx, opening.Prompt.Ticket, mfa.KindTOTP, factorOf(t, &opening.Prompt, mfa.KindTOTP), authenticatorCode(t, e.URI, *now), "ua", "ip")
		checkRecord(t, err)
		id, err := a.signer.Verify(login.AccessToken)
		checkRecord(t, err)
		*now = now.Add(20 * time.Minute)
		prompt := requireStep(t, a, id, enrollAction(id), mfa.KindLink, func(context.Context, string, time.Duration) (bool, error) { return true, nil })
		pending, err := b.BeginStepUpLink(ctx, id, prompt.Ticket, link)
		checkRecord(t, err)
		at := *now
		_, err = a.FinishStepUpLink(ctx, id, pending, weak(ext, at), "ua", "ip")
		var next *StepContinuation
		if !errors.As(err, &next) || next.Prompt.Challenge == nil {
			t.Fatalf("the first factor at the provider did not continue: %v", err)
		}
		*now = now.Add(time.Minute)
		_, err = b.VerifyStepUp(ctx, id, next.Prompt.Challenge.Ticket, mfa.KindTOTP, factorOf(t, next.Prompt.Challenge, mfa.KindTOTP), authenticatorCode(t, e.URI, *now), "ua", "ip")
		checkRecord(t, err)
		observed(t, b, u, link, at)
	})
}
