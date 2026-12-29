package auth

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// onRiskSkippedSession opens a session under the platform's on_risk mode
// without a risk signal, so it carries only its primary proof, then lets
// the account's org require aal1 with methods. It returns the enrolled
// TOTP, the session and the requirement step-up its landing now owes.
func onRiskSkippedSession(t *testing.T, f *otpFixture, platform, org []mfa.Kind) (mfa.Enrollment, Identity, mfa.Action) {
	t.Helper()
	ctx := t.Context()
	e, _ := enrollChallengeFixture(t, f.a, f.u)
	*f.now = f.now.Add(time.Minute)
	zero := int64(0)
	withIdPTrust(f.a, func() {
		checkRecord(t, putPolicy(t, f.a, f.actor, mfa.PlatformScope(), mfa.PolicySpec{Methods: platform, GraceSeconds: &zero, Mode: "on_risk", RiskRules: []mfa.RiskRule{}}))
	})
	armEnforcementNow(f.a)
	armEnforcementNow(f.b)
	in := RiskInputs{Network: "10.0.0.1", UserAgent: "ua", Transport: mfa.TransportPQ, Now: *f.now}
	res, err := f.a.Login(WithRiskInputs(ctx, in), f.u.Email, challengeFixturePassword, "ua", "10.0.0.1")
	checkRecord(t, err)
	if res.AccessToken == "" || res.StrongProof {
		t.Fatalf("fixture: the on_risk sign-in did not skip the held factor: token=%t strong=%t", res.AccessToken != "", res.StrongProof)
	}
	id, err := f.a.signer.Verify(res.AccessToken)
	checkRecord(t, err)
	f.a.SetEnforcementObserver(func() (time.Time, time.Time, bool) { return time.Time{}, time.Time{}, true })
	checkRecord(t, putPolicy(t, f.a, f.actor, mfa.ScopeForOrg(f.u.DefaultOrgID), requireAAL1(org...)))
	armEnforcementNow(f.a)
	_, _, err = f.a.StandingAt(ctx, id, landing(id.OrgID, id.TeamID), "")
	action, ok := StepUpAction(err)
	if !ok || action.Operation != mfa.MeetBinding {
		t.Fatalf("fixture: the session was not asked to meet its binding: %v", err)
	}
	return e, id, action
}

func factorOf(t *testing.T, p *mfa.Prompt, kind mfa.Kind) string {
	t.Helper()
	for _, c := range p.Factors {
		if c.Kind == kind {
			return c.ID
		}
	}
	t.Fatalf("the challenge offers no %s: %v", kind, p.Methods)
	return ""
}

// meetsItsLanding checks that the replacing session no longer owes the
// step-up its predecessor owed.
func meetsItsLanding(t *testing.T, s *Service, result LoginResult) {
	t.Helper()
	if result.AccessToken == "" || result.Restricted {
		t.Fatalf("the step-up did not replace the session: token=%t restricted=%t", result.AccessToken != "", result.Restricted)
	}
	next, err := s.signer.Verify(result.AccessToken)
	checkRecord(t, err)
	if _, _, err := s.StandingAt(t.Context(), next, landing(next.OrgID, next.TeamID), ""); err != nil {
		t.Fatalf("the replacing session still owes its landing: %v", err)
	}
}

// A session opened under on_risk without a risk signal skipped its held
// factor; at an org where only the email OTP counts, the requirement
// step-up needs both (ADR-191 Rule 10: step_up_required afterwards; Rule
// 11: the held factor is asked where enrolment is not optional). The
// step-up asks the held factor, continues on a ticket that asks the
// mailbox, and the mailed code replaces the session with one that meets
// the org.
func TestStepUpOnRiskSkippedSessionAsksTheHeldFactorThenTheMailbox(t *testing.T) {
	for _, backend := range emailOTPBackends() {
		t.Run(backend.name, func(t *testing.T) {
			f := newOTPFixture(t, backend.pods, false)
			ctx := t.Context()
			e, id, action := onRiskSkippedSession(t, f, emailOTPMethods(), []mfa.Kind{mfa.KindEmailOTP})
			step, err := f.a.IssueStepUp(ctx, id, action, nil)
			checkRecord(t, err)
			if step.Challenge == nil {
				t.Fatal("the requirement step-up issued no challenge")
			}
			totpID := factorOf(t, step.Challenge, mfa.KindTOTP)
			*f.now = f.now.Add(time.Minute)
			code := authenticatorCode(t, e.URI, *f.now)
			if _, err := f.b.VerifyStepUp(ctx, id, step.Challenge.Ticket, mfa.KindEmailOTP, mfa.MailboxID, "00000000", "ua", "ip"); err == nil {
				t.Fatal("fixture: an unsent mailbox code was accepted")
			}
			_, err = f.b.VerifyStepUp(ctx, id, step.Challenge.Ticket, mfa.KindTOTP, totpID, code, "ua", "ip")
			var next *StepContinuation
			if !errors.As(err, &next) || next.Prompt.Challenge == nil {
				t.Fatalf("the held factor did not continue the step-up: %v", err)
			}
			cont := next.Prompt.Challenge
			if !slices.Equal(cont.Methods, []mfa.Kind{mfa.KindEmailOTP}) || cont.Ticket == step.Challenge.Ticket {
				t.Fatalf("the continuation does not ask the mailbox alone on a new ticket: %v", cont.Methods)
			}
			// The spent TOTP answers neither the continuation nor the first
			// ticket, which the continuation consumed.
			if _, err := f.a.VerifyStepUp(ctx, id, cont.Ticket, mfa.KindTOTP, totpID, code, "ua", "ip"); !errors.Is(err, mfa.ErrBadCode) {
				t.Fatalf("the continuation accepted the TOTP it carries: %v", err)
			}
			if _, err := f.a.VerifyStepUp(ctx, id, step.Challenge.Ticket, mfa.KindTOTP, totpID, code, "ua", "ip"); !errors.Is(err, mfa.ErrExpiredChallenge) {
				t.Fatalf("the first ticket answered again: %v", err)
			}
			// The continuation spent the TOTP step: a new step-up ticket
			// refuses the same code.
			again, err := f.a.IssueStepUp(ctx, id, action, nil)
			checkRecord(t, err)
			if again.Challenge == nil {
				t.Fatal("a second requirement step-up issued no challenge")
			}
			if _, err := f.a.VerifyStepUp(ctx, id, again.Challenge.Ticket, mfa.KindTOTP, totpID, code, "ua", "ip"); !errors.Is(err, mfa.ErrBadCode) {
				t.Fatalf("the TOTP code the continuation spent answered another step-up: %v", err)
			}
			// A personal access token never answers the step route.
			pat := id
			pat.Credential = CredentialPAT
			if _, err := f.a.VerifyStepUp(ctx, pat, cont.Ticket, mfa.KindTOTP, totpID, code, "ua", "ip"); !errors.Is(err, ErrNotDerivable) {
				t.Fatalf("a personal access token answered the step route: %v", err)
			}
			if _, err := f.a.IssueStepUp(ctx, pat, action, nil); !errors.Is(err, ErrNotDerivable) {
				t.Fatalf("a personal access token issued a step-up: %v", err)
			}
			if _, err := f.b.SendStepUpEmailOTP(ctx, id, cont.Ticket); err != nil {
				t.Fatalf("the continuation's mailbox could not be mailed: %v", err)
			}
			mailed := f.code(t)
			result, err := f.a.VerifyStepUp(ctx, id, cont.Ticket, mfa.KindEmailOTP, mfa.MailboxID, mailed, "ua", "ip")
			checkRecord(t, err)
			meetsItsLanding(t, f.a, result)
			want := []mfa.Kind{mfa.KindEmailOTP, mfa.KindPassword, mfa.KindTOTP}
			if got := sessionProofMethods(t, f.a, f.u.ID); !slices.Equal(got, want) {
				t.Fatalf("the session carries %v, want %v", got, want)
			}
			if _, err := f.b.VerifyStepUp(ctx, id, cont.Ticket, mfa.KindEmailOTP, mfa.MailboxID, mailed, "ua", "ip"); err == nil {
				t.Fatal("the continuation replaced the session twice")
			}
		})
	}
}

// The mailbox answered first leaves the held factor owed: the step-up
// continues on a ticket asking it, and the TOTP completes it.
func TestStepUpOnRiskSkippedSessionMailboxFirst(t *testing.T) {
	f := newOTPFixture(t, memoryActPods, false)
	ctx := t.Context()
	e, id, action := onRiskSkippedSession(t, f, emailOTPMethods(), []mfa.Kind{mfa.KindEmailOTP})
	step, err := f.a.IssueStepUp(ctx, id, action, nil)
	checkRecord(t, err)
	if step.Challenge == nil || !slices.Contains(step.Challenge.Methods, mfa.KindEmailOTP) {
		t.Fatalf("the requirement step-up does not offer the mailbox: %+v", step.Challenge)
	}
	_, err = f.b.SendStepUpEmailOTP(ctx, id, step.Challenge.Ticket)
	checkRecord(t, err)
	_, err = f.a.VerifyStepUp(ctx, id, step.Challenge.Ticket, mfa.KindEmailOTP, mfa.MailboxID, f.code(t), "ua", "ip")
	var next *StepContinuation
	if !errors.As(err, &next) || next.Prompt.Challenge == nil || !slices.Equal(next.Prompt.Challenge.Methods, []mfa.Kind{mfa.KindTOTP}) {
		t.Fatalf("the mailbox did not continue to the held factor: %v", err)
	}
	cont := next.Prompt.Challenge
	*f.now = f.now.Add(time.Minute)
	result, err := f.a.VerifyStepUp(ctx, id, cont.Ticket, mfa.KindTOTP, factorOf(t, cont, mfa.KindTOTP), authenticatorCode(t, e.URI, *f.now), "ua", "ip")
	checkRecord(t, err)
	meetsItsLanding(t, f.a, result)
}

// The control: the same session at an org whose requirement the TOTP meets
// alone, the platform not allowing the email OTP: one answer meets it.
func TestStepUpOnRiskSkippedSessionHeldFactorAlone(t *testing.T) {
	for _, backend := range emailOTPBackends() {
		t.Run(backend.name, func(t *testing.T) {
			f := newOTPFixture(t, backend.pods, false)
			ctx := t.Context()
			e, id, action := onRiskSkippedSession(t, f, []mfa.Kind{mfa.KindTOTP, mfa.KindRecovery}, nil)
			f.a.RaiseCloneWarning(ctx, f.u.ID, *f.now)
			step, err := f.a.IssueStepUp(ctx, id, action, nil)
			checkRecord(t, err)
			if step.Challenge == nil || !slices.Equal(step.Challenge.Methods, []mfa.Kind{mfa.KindPassword, mfa.KindTOTP}) {
				t.Fatalf("the step-up does not offer the password and the TOTP: %+v", step.Challenge)
			}
			*f.now = f.now.Add(time.Minute)
			result, err := f.a.VerifyStepUp(ctx, id, step.Challenge.Ticket, mfa.KindTOTP, factorOf(t, step.Challenge, mfa.KindTOTP), authenticatorCode(t, e.URI, *f.now), "ua", "ip")
			checkRecord(t, err)
			meetsItsLanding(t, f.a, result)
			sig, err := f.a.Signals(ctx, RiskInputs{AccountID: f.u.ID, Transport: mfa.TransportPQ, Now: *f.now})
			checkRecord(t, err)
			if sig&mfa.SignalCloneWarning != 0 {
				t.Fatal("a step-up that proved the held factor left the clone warning")
			}
		})
	}
}

// A restricted session answers no other session's step-up continuation:
// the ticket binds the lineage that asked it.
func TestStepUpContinuationRefusesARestrictedSession(t *testing.T) {
	f := newOTPFixture(t, memoryActPods, false)
	ctx := t.Context()
	e, id, action := onRiskSkippedSession(t, f, emailOTPMethods(), []mfa.Kind{mfa.KindEmailOTP})
	step, err := f.a.IssueStepUp(ctx, id, action, nil)
	checkRecord(t, err)
	if step.Challenge == nil {
		t.Fatal("the requirement step-up issued no challenge")
	}
	*f.now = f.now.Add(time.Minute)
	_, err = f.b.VerifyStepUp(ctx, id, step.Challenge.Ticket, mfa.KindTOTP, factorOf(t, step.Challenge, mfa.KindTOTP), authenticatorCode(t, e.URI, *f.now), "ua", "ip")
	var next *StepContinuation
	if !errors.As(err, &next) || next.Prompt.Challenge == nil {
		t.Fatalf("the held factor did not continue the step-up: %v", err)
	}
	// A pod that cannot mail offers no mailbox: the held factor alone
	// reaches the restricted credential at the OTP-only org.
	mailer := f.b.mailer
	f.b.mailer = nil
	first, err := f.b.Login(ctx, f.u.Email, challengeFixturePassword, "ua", "ip")
	held := mustChallengeOnly(t, first, err, mfa.KindTOTP)
	*f.now = f.now.Add(time.Minute)
	res, err := f.b.VerifySecondFactor(ctx, held.Ticket, mfa.KindTOTP, factorOf(t, &held, mfa.KindTOTP), authenticatorCode(t, e.URI, *f.now), "ua", "ip")
	checkRecord(t, err)
	f.b.mailer = mailer
	if res.AccessToken == "" || !res.Restricted {
		t.Fatalf("fixture: the sign-in is not restricted: token=%t restricted=%t", res.AccessToken != "", res.Restricted)
	}
	restricted, err := f.b.signer.Verify(res.AccessToken)
	checkRecord(t, err)
	if _, err := f.a.SendStepUpEmailOTP(ctx, restricted, next.Prompt.Challenge.Ticket); !errors.Is(err, mfa.ErrExpiredChallenge) {
		t.Fatalf("a restricted session mailed for another session's continuation: %v", err)
	}
	if _, err := f.a.VerifyStepUp(ctx, restricted, next.Prompt.Challenge.Ticket, mfa.KindEmailOTP, mfa.MailboxID, "00000000", "ua", "ip"); !errors.Is(err, mfa.ErrExpiredChallenge) {
		t.Fatalf("a restricted session answered another session's continuation: %v", err)
	}
}

// The step-up link exchange begins only for a link the ticket still
// accepts beside the answers it verified (mfa.Answerable): a ticket that
// already carries a verified primary asks no link, so the exchange is
// refused before any provider round trip, as the commit would refuse it.
func TestStepUpLinkBeginsOnlyForAnAnswerableLink(t *testing.T) {
	a, b, _, _ := memoryActPods(t)
	ctx := t.Context()
	now := proofClock(t, a, b)
	ext := oidc.ExternalUser{Provider: "sso", Subject: "provider-one", Email: "step-link@example.test", AuthTime: now.Add(-16 * time.Minute)}
	open, err := a.LoginWithExternal(ctx, ext, "ua", "ip")
	checkRecord(t, err)
	id, err := a.signer.Verify(open.AccessToken)
	checkRecord(t, err)
	prompt := requireStep(t, a, id, enrollAction(id), mfa.KindLink, func(_ context.Context, provider string, age time.Duration) (bool, error) {
		return provider == ext.Provider && age == 15*time.Minute, nil
	})
	bound, err := a.records.factors.BindingFor(ctx, prompt.Ticket, false)
	checkRecord(t, err)
	linkID := identity.LinkCredentialID(ext.Provider, ext.Subject)
	var choice mfa.Choice
	for _, c := range prompt.Factors {
		if c.ID == linkID {
			choice = c
		}
	}
	if choice.ID == "" {
		t.Fatalf("fixture: the step-up does not offer the link: %+v", prompt.Factors)
	}
	c, _, err := b.offeredLink(ctx, id, bound, choice)
	checkRecord(t, err)
	proof := c.Proof(*now)
	proof.AssertedTime = true
	carried, ok := bound.With(proof)
	if !ok {
		t.Fatal("fixture: no continuation carries the verified link")
	}
	if _, _, err := b.offeredLink(ctx, id, carried, choice); !errors.Is(err, mfa.ErrExpiredChallenge) {
		t.Fatalf("a ticket carrying a verified primary began a link exchange: %v", err)
	}
}
