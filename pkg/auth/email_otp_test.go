package auth

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/mail"
)

// otpFixture is two pods sharing every store, a capture mailer, a frozen
// clock and, when required, the witness world of ADR-191 W01: the platform
// allows the email OTP (the step mfa-idp-trust-armed read armed through
// the test seam) and the account's org requires aal1 of every role.
type otpFixture struct {
	a, b  *Service
	actor Identity
	u     identity.User
	mail  *captureMailer
	now   *time.Time
}

func requireAAL1(methods ...mfa.Kind) mfa.PolicySpec {
	spec := mfa.PolicySpec{Methods: methods, Roles: map[string]mfa.RoleRule{}}
	for _, role := range []string{"org:owner", "org:admin", "org:member"} {
		spec.Roles[role] = mfa.RoleRule{Required: boolPtr(true), Minimum: mfa.AAL1}
	}
	return spec
}

func armEnforcementNow(s *Service) {
	now := s.now()
	if m, ok := s.sessions.(*MemorySessionStore); ok {
		m.SetClock(s.now)
	}
	s.SetEnforcementObserver(func() (time.Time, time.Time, bool) { return now.Add(-time.Hour), now.Add(-time.Minute), true })
}

func newOTPFixture(t *testing.T, pods atomicPods, require bool) *otpFixture {
	t.Helper()
	a, b, actor, u := pods(t)
	m := &captureMailer{}
	a.mailer, b.mailer = m, m
	f := &otpFixture{a: a, b: b, actor: actor, u: u, mail: m, now: proofClock(t, a, b)}
	if require {
		f.allow(t)
		checkRecord(t, putPolicy(t, a, actor, mfa.ScopeForOrg(u.DefaultOrgID), requireAAL1()))
		armEnforcementNow(a)
		armEnforcementNow(b)
	}
	return f
}

// allow lets the platform allow the email OTP, with no grace.
func (f *otpFixture) allow(t *testing.T) {
	t.Helper()
	zero := int64(0)
	withIdPTrust(f.a, func() {
		checkRecord(t, putPolicy(t, f.a, f.actor, mfa.PlatformScope(), mfa.PolicySpec{Methods: emailOTPMethods(), GraceSeconds: &zero}))
	})
}

var mailedCode = regexp.MustCompile(`\b[0-9]{8}\b`)

// code reads the last mailed code and checks the message's confidentiality.
func (f *otpFixture) code(t *testing.T) string {
	t.Helper()
	msg, ok := f.mail.last()
	if !ok {
		t.Fatal("no code was mailed")
	}
	got := mailedCode.FindString(msg.TextBody)
	if msg.To != f.u.Email || !msg.Confidential || got == "" || !strings.Contains(msg.HTMLBody, got) ||
		!strings.HasPrefix(msg.MessageID, "email-otp-") || strings.Contains(msg.MessageID, got) {
		t.Fatalf("unexpected code mail to %s (confidential %t, id %q)", msg.To, msg.Confidential, msg.MessageID)
	}
	return got
}

func (f *otpFixture) sent() int {
	f.mail.mu.Lock()
	defer f.mail.mu.Unlock()
	return len(f.mail.sent)
}

func (f *otpFixture) signIn(t *testing.T, s *Service) mfa.Prompt {
	t.Helper()
	first, err := s.Login(t.Context(), f.u.Email, challengeFixturePassword, "ua", "ip")
	return mustChallengeOnly(t, first, err, mfa.KindEmailOTP)
}

func emailOTPBackends() []struct {
	name string
	pods atomicPods
} {
	return []struct {
		name string
		pods atomicPods
	}{{"Memory", memoryActPods}, {"Mongo", mongoActPods}}
}

// W01 end to end: in org Y, which requires aal1 where the platform allows
// the email OTP, a password sign-in is challenged with the mailbox and
// mails nothing; the send route mails a code; the code opens a full
// session whose assurance carries the mailbox proof, once.
func TestW01EmailOTPSignInEndToEnd(t *testing.T) {
	for _, backend := range emailOTPBackends() {
		t.Run(backend.name, func(t *testing.T) {
			f := newOTPFixture(t, backend.pods, true)
			ctx := t.Context()
			prompt := f.signIn(t, f.a)
			if len(prompt.Factors) != 1 || prompt.Factors[0].ID != mfa.MailboxID || prompt.Factors[0].Kind != mfa.KindEmailOTP {
				t.Fatalf("the challenge did not offer the mailbox alone: %+v", prompt.Factors)
			}
			if f.sent() != 0 {
				t.Fatal("the challenge mailed a code before the user asked")
			}
			sent, err := f.b.SendEmailOTP(ctx, prompt.Ticket)
			checkRecord(t, err)
			if !sent.ExpiresAt.Equal(f.now.Add(mfa.EmailOTPLifetime)) || sent.ResendAfter == nil || !sent.ResendAfter.Equal(f.now.Add(mfa.EmailOTPResendInterval)) {
				t.Fatalf("unexpected send answer: %+v", sent)
			}
			code := f.code(t)
			if _, err := f.a.VerifySecondFactor(ctx, prompt.Ticket, mfa.KindEmailOTP, mfa.MailboxID, wrongOTP(code), "ua", "ip"); !errors.Is(err, mfa.ErrBadCode) {
				t.Fatalf("a wrong code: %v", err)
			}
			result, err := f.a.VerifySecondFactor(ctx, prompt.Ticket, mfa.KindEmailOTP, mfa.MailboxID, code, "ua", "ip")
			checkRecord(t, err)
			if result.Restricted || result.AccessToken == "" || result.User.ID != f.u.ID {
				t.Fatalf("the email OTP answer did not open a full session: restricted=%t", result.Restricted)
			}
			u, err := f.a.store.GetUser(ctx, f.u.ID)
			checkRecord(t, err)
			rows, err := f.a.sessions.(ProofStore).ProofRecords(ctx, f.u.ID)
			checkRecord(t, err)
			found := false
			for _, row := range rows {
				if row.Assurance == nil {
					continue
				}
				for _, p := range row.Assurance.Proofs {
					if p.Method == mfa.KindEmailOTP {
						found = true
						if p.FactorID != mfa.MailboxID || p.FactorVersion != u.CredentialVersion+1 || !p.Anchors.Equal(mfa.Anchors{mfa.Mail}) ||
							p.Level != mfa.AAL1 || p.Class != mfa.Symmetric || p.Algorithm != mfa.HMACSHA384 {
							t.Fatalf("unexpected mailbox proof: %+v", p)
						}
					}
				}
			}
			if !found {
				t.Fatal("the session carries no mailbox proof")
			}
			if _, err := f.b.VerifySecondFactor(ctx, prompt.Ticket, mfa.KindEmailOTP, mfa.MailboxID, code, "ua", "ip"); !errors.Is(err, mfa.ErrExpiredChallenge) {
				t.Fatalf("the code opened a second session: %v", err)
			}
			if _, err := f.b.SendEmailOTP(ctx, prompt.Ticket); !errors.Is(err, mfa.ErrExpiredChallenge) {
				t.Fatalf("a consumed ticket mailed a code: %v", err)
			}
		})
	}
}

func wrongOTP(code string) string {
	if code == "00000000" {
		return "00000001"
	}
	return "00000000"
}

// An email OTP answer through finishAnswer never clears the clone warning:
// the end-to-end half TestEmailOTPNeverClearsTheCloneWarning defers. A
// full sign-in answered by the mailbox leaves the warning raised.
func TestEmailOTPSignInLeavesTheCloneWarning(t *testing.T) {
	f := newOTPFixture(t, memoryActPods, true)
	ctx := t.Context()
	warned := func() bool {
		t.Helper()
		sig, err := f.a.Signals(ctx, RiskInputs{AccountID: f.u.ID, Transport: mfa.TransportPQ, Now: *f.now})
		checkRecord(t, err)
		return sig&mfa.SignalCloneWarning != 0
	}
	f.a.RaiseCloneWarning(ctx, f.u.ID, *f.now)
	prompt := f.signIn(t, f.a)
	_, err := f.a.SendEmailOTP(ctx, prompt.Ticket)
	checkRecord(t, err)
	result, err := f.a.VerifySecondFactor(ctx, prompt.Ticket, mfa.KindEmailOTP, mfa.MailboxID, f.code(t), "ua", "ip")
	checkRecord(t, err)
	if result.Restricted {
		t.Fatal("fixture: the email OTP sign-in was restricted")
	}
	if !warned() {
		t.Fatal("a full sign-in answered by the email OTP cleared the clone warning")
	}
}

// A full sign-in that proved a held factor before its final answer clears
// the clone warning: password, then the TOTP, then the mailbox, at an org
// only the mailbox meets. The warning reads every proof the sign-in
// verified, not its final answer alone.
func TestEmailOTPContinuedSignInThroughTheHeldFactorClearsTheCloneWarning(t *testing.T) {
	f := newOTPFixture(t, memoryActPods, false)
	ctx := t.Context()
	e, _ := enrollChallengeFixture(t, f.a, f.u)
	*f.now = f.now.Add(time.Minute)
	f.allow(t)
	checkRecord(t, putPolicy(t, f.a, f.actor, mfa.ScopeForOrg(f.u.DefaultOrgID), requireAAL1(mfa.KindEmailOTP)))
	armEnforcementNow(f.a)
	armEnforcementNow(f.b)
	warned := func() bool {
		t.Helper()
		sig, err := f.a.Signals(ctx, RiskInputs{AccountID: f.u.ID, Transport: mfa.TransportPQ, Now: *f.now})
		checkRecord(t, err)
		return sig&mfa.SignalCloneWarning != 0
	}
	f.a.RaiseCloneWarning(ctx, f.u.ID, *f.now)
	next, _, _ := heldThenMailbox(t, f, e.URI)
	if !warned() {
		t.Fatal("the held factor's continuation cleared the warning before any session opened")
	}
	_, err := f.b.SendEmailOTP(ctx, next.Ticket)
	checkRecord(t, err)
	result, err := f.a.VerifySecondFactor(ctx, next.Ticket, mfa.KindEmailOTP, mfa.MailboxID, f.code(t), "ua", "ip")
	checkRecord(t, err)
	if result.Restricted || result.AccessToken == "" {
		t.Fatalf("fixture: password, TOTP and mailbox did not open a full session: restricted=%t", result.Restricted)
	}
	if warned() {
		t.Fatal("a full sign-in that proved the held factor left the clone warning")
	}
}

// The send route refuses where the mailbox is not offered: a platform that
// does not allow the email OTP (its production state until
// mfa-idp-trust-armed), a mailer that cannot reach the account, a gate that
// asks the account's held factor instead (Rule 11), or an org that refused
// the method since the challenge was issued (nothing answers it any more).
func TestEmailOTPSendRefusedWhereNotOffered(t *testing.T) {
	for _, backend := range emailOTPBackends() {
		t.Run(backend.name, func(t *testing.T) {
			t.Run("PlatformDoesNotAllow", func(t *testing.T) {
				f := newOTPFixture(t, backend.pods, false)
				ctx := t.Context()
				enrollChallengeFixture(t, f.a, f.u)
				notices := f.sent() // the enrolment's notice
				*f.now = f.now.Add(time.Minute)
				first, err := f.a.Login(ctx, f.u.Email, challengeFixturePassword, "ua", "ip")
				prompt := mustChallengeOnly(t, first, err, mfa.KindTOTP)
				if slices.Contains(prompt.Methods, mfa.KindEmailOTP) {
					t.Fatal("the mailbox was offered where the platform does not allow the email OTP")
				}
				if _, err := f.b.SendEmailOTP(ctx, prompt.Ticket); !errors.Is(err, mfa.ErrEmailOTPNotOffered) {
					t.Fatalf("a send for a TOTP challenge: %v", err)
				}
				if f.sent() != notices {
					t.Fatal("a refused send mailed")
				}
			})
			t.Run("DisabledMailer", func(t *testing.T) {
				f := newOTPFixture(t, backend.pods, true)
				prompt := f.signIn(t, f.a)
				f.b.mailer = &disabledMailer{}
				if _, err := f.b.SendEmailOTP(t.Context(), prompt.Ticket); !errors.Is(err, mfa.ErrEmailOTPNotOffered) {
					t.Fatalf("a send behind a disabled mailer: %v", err)
				}
			})
			t.Run("HeldFactorAsked", func(t *testing.T) {
				// A ticket that names the mailbox while the gate asks the
				// account's held factor (Rule 11) mails nothing: the send
				// judges what the gate offers now, not what the ticket lists.
				f := newOTPFixture(t, backend.pods, false)
				ctx := t.Context()
				enrollChallengeFixture(t, f.a, f.u)
				*f.now = f.now.Add(time.Minute)
				f.allow(t)
				checkRecord(t, putPolicy(t, f.a, f.actor, mfa.ScopeForOrg(f.u.DefaultOrgID), requireAAL1()))
				armEnforcementNow(f.a)
				armEnforcementNow(f.b)
				first, err := f.a.Login(ctx, f.u.Email, challengeFixturePassword, "ua", "ip")
				held := mustChallengeOnly(t, first, err, mfa.KindTOTP)
				if slices.Contains(held.Methods, mfa.KindEmailOTP) {
					t.Fatal("fixture: Rule 11's challenge offered the mailbox")
				}
				b, err := f.a.records.factors.BindingFor(ctx, held.Ticket, false)
				checkRecord(t, err)
				u, err := f.a.store.GetUser(ctx, f.u.ID)
				checkRecord(t, err)
				var listed mfa.Prompt
				checkRecord(t, f.a.records.acts.runner.Run(ctx, func(tx context.Context) error {
					listed, err = f.a.records.factors.Challenge(tx, b, []mfa.Credential{mfa.MailboxCredential(u.CredentialVersion)}, nil)
					return err
				}))
				notices := f.sent()
				if _, err := f.b.SendEmailOTP(ctx, listed.Ticket); !errors.Is(err, mfa.ErrEmailOTPNotOffered) {
					t.Fatalf("a send the gate does not offer: %v", err)
				}
				if f.sent() != notices {
					t.Fatal("a refused send mailed")
				}
			})
			t.Run("OrgRefusesAgain", func(t *testing.T) {
				f := newOTPFixture(t, backend.pods, true)
				prompt := f.signIn(t, f.a)
				// The administrator's own password session writes the policy on
				// a pod that has not read enforcement armed.
				f.a.SetEnforcementObserver(func() (time.Time, time.Time, bool) { return time.Time{}, time.Time{}, true })
				checkRecord(t, putPolicy(t, f.a, f.actor, mfa.ScopeForOrg(f.u.DefaultOrgID), requireAAL1(mfa.KindTOTP, mfa.KindRecovery)))
				_, err := f.b.SendEmailOTP(t.Context(), prompt.Ticket)
				if !errors.Is(err, mfa.ErrExpiredChallenge) {
					t.Fatalf("a send for a ticket nothing can answer any more: %v", err)
				}
				if f.sent() != 0 {
					t.Fatal("a refused send mailed")
				}
			})
		})
	}
}

type failingMailer struct{ captureMailer }

func (m *failingMailer) Send(context.Context, mail.Message) error {
	return errors.New("smtp: 451 try again later")
}

// A committed send whose mail does not leave answers unavailable and
// refunds nothing: the ticket waits the resend interval like after a
// delivered code.
func TestEmailOTPMailFailureRefundsNothing(t *testing.T) {
	f := newOTPFixture(t, memoryActPods, true)
	ctx := t.Context()
	prompt := f.signIn(t, f.a)
	f.a.mailer = &failingMailer{}
	if _, err := f.a.SendEmailOTP(ctx, prompt.Ticket); !errors.Is(err, ErrEmailOTPUnavailable) {
		t.Fatalf("a failed delivery: %v", err)
	}
	f.a.mailer = f.mail
	_, err := f.a.SendEmailOTP(ctx, prompt.Ticket)
	var throttle *mfa.MailThrottle
	if !errors.As(err, &throttle) || throttle.RetryAfter != mfa.EmailOTPResendInterval {
		t.Fatalf("the failed send was refunded: %v", err)
	}
	*f.now = f.now.Add(mfa.EmailOTPResendInterval)
	_, err = f.a.SendEmailOTP(ctx, prompt.Ticket)
	checkRecord(t, err)
	if _, err := f.a.VerifySecondFactor(ctx, prompt.Ticket, mfa.KindEmailOTP, mfa.MailboxID, f.code(t), "ua", "ip"); err != nil {
		t.Fatal(err)
	}
}

// mailedTicket issues a challenge offering u's mailbox straight through the
// challenge store, whatever the policy, and mails its code: the acts below
// are judged on the code alone. It answers the mailbox it was mailed to.
func (f *otpFixture) mailedTicket(t *testing.T, s *Service) (string, string, mfa.Mailbox) {
	t.Helper()
	ctx := t.Context()
	u, err := s.store.GetUser(ctx, f.u.ID)
	checkRecord(t, err)
	row, account, err := s.facts(ctx, u)
	checkRecord(t, err)
	box, ok := mailboxOf(row, account)
	if !ok {
		t.Fatal("fixture: no mailbox")
	}
	generation, err := s.sessions.SessionGeneration(ctx, u.ID)
	checkRecord(t, err)
	b := mfa.Binding{UserID: u.ID, Root: "otp-root-" + fmt.Sprint(f.sent()), Generation: generation, Use: mfa.Open, Scope: mfa.ScopeForOrg(u.DefaultOrgID),
		Primary: mfa.Proof{FactorID: "password", FactorVersion: 1, Method: mfa.KindPassword, Level: mfa.AAL1, At: *f.now, Anchors: mfa.Anchors{}}}
	var prompt mfa.Prompt
	var sent mfa.MailedCodeSend
	checkRecord(t, s.records.acts.runner.Run(ctx, func(tx context.Context) error {
		if prompt, err = s.records.factors.Challenge(tx, b, []mfa.Credential{mfa.MailboxCredential(row.CredentialVersion)}, nil); err != nil {
			return err
		}
		sent, err = s.records.factors.MailCode(tx, prompt.Ticket, box)
		return err
	}))
	return prompt.Ticket, sent.Code, box
}

// alive reports whether the mailed code still verifies for the mailbox it
// was mailed to: the act's own clear, isolated from the mailbox version
// guard, which a fresh read of the account would apply first.
func alive(t *testing.T, s *Service, ticket, code string, box mfa.Mailbox) error {
	t.Helper()
	_, err := s.records.factors.PrepareMailedCode(t.Context(), ticket, mfa.MailboxID, code, box)
	return err
}

// D4: the acts that move or replace the mailbox end the codes mailed to
// it, in their own transaction. An address change by the account or by an
// administrator clears the code (U1-d: it ends neither a hold nor a carried
// proof); a reset or an erasure ends the challenge itself.
func TestEmailOTPCodesEndWithTheMailbox(t *testing.T) {
	for _, backend := range emailOTPBackends() {
		t.Run(backend.name, func(t *testing.T) {
			t.Run("AdminAddressChange", func(t *testing.T) {
				f := newOTPFixture(t, backend.pods, false)
				ctx := t.Context()
				ticket, code, box := f.mailedTicket(t, f.a)
				checkRecord(t, alive(t, f.b, ticket, code, box))
				u, err := f.b.store.GetUser(ctx, f.u.ID)
				checkRecord(t, err)
				_, _, err = f.b.ChangeAccount(WithTarget(ctx, u), f.actor, u, identity.UserPatch{Email: ptrTo("moved-otp@example.org")})
				checkRecord(t, err)
				if err := alive(t, f.a, ticket, code, box); !errors.Is(err, mfa.ErrBadCode) {
					t.Fatalf("a code mailed to the address left still verifies: %v", err)
				}
			})
			t.Run("CredentialVersionGuard", func(t *testing.T) {
				// Without any clear, a credential act's version advance alone
				// refuses the code read against the live mailbox.
				f := newOTPFixture(t, backend.pods, false)
				ctx := t.Context()
				ticket, code, box := f.mailedTicket(t, f.a)
				before, err := f.a.store.GetUser(ctx, f.u.ID)
				checkRecord(t, err)
				checkRecord(t, f.a.records.acts.runner.Run(ctx, func(tx context.Context) error {
					_, err := f.a.store.WriteCredential(tx, f.u.ID, identity.CredentialWrite{IfVersion: &before.CredentialVersion, Advance: true})
					return err
				}))
				checkRecord(t, alive(t, f.a, ticket, code, box))
				u, err := f.a.store.GetUser(ctx, f.u.ID)
				checkRecord(t, err)
				row, account, err := f.a.facts(ctx, u)
				checkRecord(t, err)
				live, _ := mailboxOf(row, account)
				if err := alive(t, f.a, ticket, code, live); !errors.Is(err, mfa.ErrFactorChanged) {
					t.Fatalf("a code verified against a mailbox of another version: %v", err)
				}
			})
			t.Run("MailedReset", func(t *testing.T) {
				f := newOTPFixture(t, backend.pods, false)
				ticket, code, box := f.mailedTicket(t, f.a)
				askReset(t, f.b, f.u)
				if _, err := f.b.ConfirmPasswordReset(t.Context(), "synthetic", "a-replacement-password-of-length", "ua", "ip"); err != nil {
					checkRecord(t, err)
				}
				if err := alive(t, f.a, ticket, code, box); !errors.Is(err, mfa.ErrExpiredChallenge) {
					t.Fatalf("a code survived the mailed reset: %v", err)
				}
			})
			t.Run("AdminReset", func(t *testing.T) {
				f := newOTPFixture(t, backend.pods, false)
				ctx := t.Context()
				ticket, code, box := f.mailedTicket(t, f.a)
				u, err := f.b.store.GetUser(ctx, f.u.ID)
				checkRecord(t, err)
				key, err := WithActID(WithTarget(ctx, u), "")
				checkRecord(t, err)
				_, err = f.b.ResetAccount(key, f.actor, u)
				checkRecord(t, err)
				if err := alive(t, f.a, ticket, code, box); !errors.Is(err, mfa.ErrExpiredChallenge) {
					t.Fatalf("a code survived the administrator's reset: %v", err)
				}
			})
			t.Run("Erasure", func(t *testing.T) {
				f := newOTPFixture(t, backend.pods, false)
				ticket, code, box := f.mailedTicket(t, f.a)
				ctx, err := WithActID(WithIdentity(t.Context(), f.actor), "")
				checkRecord(t, err)
				_, err = f.b.EraseUser(ctx, f.u.ID, EraseOptions{})
				checkRecord(t, err)
				if err := alive(t, f.a, ticket, code, box); !errors.Is(err, mfa.ErrExpiredChallenge) {
					t.Fatalf("a code survived the erasure: %v", err)
				}
			})
		})
	}
}

// The account's own address change, confirmed through its link, clears the
// codes mailed to the address left in the same act.
func TestEmailOTPSelfServiceAddressChangeEndsTheCode(t *testing.T) {
	f := newOTPFixture(t, memoryActPods, false)
	ctx := t.Context()
	changes := NewMemoryEmailChangeStore()
	f.a.emailChanges, f.b.emailChanges = changes, changes
	id := signInForAct(t, f.a, f.u, challengeFixturePassword)
	ticket, code, box := f.mailedTicket(t, f.a)
	current, err := f.a.store.GetUser(ctx, f.u.ID)
	checkRecord(t, err)
	row := EmailChange{ID: f.u.ID, UserID: f.u.ID, FromEmail: current.Email, ToEmail: "self-moved@example.org", TokenHash: HashRefreshToken("otp-change"),
		Generation: id.SessionGeneration, StandingStamp: current.StandingStamp, CreatedAt: f.a.now(), ExpiresAt: f.a.now().Add(time.Hour)}
	checkRecord(t, f.a.putEmailAct(WithIdentity(ctx, id), current, row))
	checkRecord(t, alive(t, f.b, ticket, code, box))
	act, err := WithActID(ctx, "")
	checkRecord(t, err)
	result, err := f.b.ConfirmEmailChange(act, "otp-change")
	checkRecord(t, err)
	if result.User.Email != row.ToEmail {
		t.Fatalf("fixture: the address did not move: %s", result.User.Email)
	}
	if err := alive(t, f.a, ticket, code, box); !errors.Is(err, mfa.ErrBadCode) {
		t.Fatalf("a code mailed to the address left still verifies: %v", err)
	}
}

func ptrTo[T any](v T) *T { return &v }

// Q10: the requirement step-up (MeetBinding) offers the mailbox for the
// binding's requirement, mails through the authenticated route and is
// answered on the caller's session. A ticket answers only its own route
// and its own lineage.
func TestEmailOTPMeetsTheBindingStepUp(t *testing.T) {
	for _, backend := range emailOTPBackends() {
		t.Run(backend.name, func(t *testing.T) {
			f := newOTPFixture(t, backend.pods, false)
			ctx := t.Context()
			id := signInForAct(t, f.a, f.u, challengeFixturePassword)
			f.allow(t)
			checkRecord(t, putPolicy(t, f.a, f.actor, mfa.ScopeForOrg(f.u.DefaultOrgID), requireAAL1()))
			armEnforcementNow(f.a)
			armEnforcementNow(f.b)
			_, _, err := f.a.StandingAt(ctx, id, landing(id.OrgID, id.TeamID), "")
			action, ok := StepUpAction(err)
			if !ok || action.Operation != mfa.MeetBinding {
				t.Fatalf("the session was not asked to meet its binding: %v", err)
			}
			step, err := f.a.IssueStepUp(ctx, id, action, nil)
			checkRecord(t, err)
			if step.Challenge == nil || !slices.Contains(step.Challenge.Methods, mfa.KindEmailOTP) {
				t.Fatalf("the requirement step-up did not offer the mailbox: %+v", step.Challenge)
			}
			ticket := step.Challenge.Ticket
			if f.sent() != 0 {
				t.Fatal("the step-up mailed a code before the user asked")
			}
			if _, err := f.b.SendEmailOTP(ctx, ticket); !errors.Is(err, mfa.ErrExpiredChallenge) {
				t.Fatalf("the public route mailed for a step-up ticket: %v", err)
			}
			if _, err := f.b.SendStepUpEmailOTP(ctx, f.actor, ticket); !errors.Is(err, mfa.ErrExpiredChallenge) {
				t.Fatalf("another account's session mailed for this ticket: %v", err)
			}
			if f.sent() != 0 {
				t.Fatal("a refused send mailed")
			}
			sent, err := f.b.SendStepUpEmailOTP(ctx, id, ticket)
			checkRecord(t, err)
			if sent.ExpiresAt.After(id.ExpiresAt) {
				t.Fatalf("the code outlives the access token: %s > %s", sent.ExpiresAt, id.ExpiresAt)
			}
			result, err := f.a.VerifyStepUp(ctx, id, ticket, mfa.KindEmailOTP, mfa.MailboxID, f.code(t), "ua", "ip")
			checkRecord(t, err)
			if result.Restricted || result.AccessToken == "" {
				t.Fatalf("the step-up did not replace the session: restricted=%t", result.Restricted)
			}
			next, err := f.a.signer.Verify(result.AccessToken)
			checkRecord(t, err)
			if _, _, err := f.a.StandingAt(ctx, next, landing(next.OrgID, next.TeamID), ""); err != nil {
				t.Fatalf("the replacing session still owes its binding: %v", err)
			}

			// An opening ticket never mails through the step-up route.
			opening := f.signIn(t, f.a)
			if _, err := f.b.SendStepUpEmailOTP(ctx, next, opening.Ticket); !errors.Is(err, mfa.ErrExpiredChallenge) {
				t.Fatalf("the step-up route mailed for a sign-in ticket: %v", err)
			}
		})
	}
}

// Only an interactive session's access token asks the step-up route: a
// personal access token or an incomplete identity is refused before any
// ticket is read.
func TestEmailOTPStepUpSendNeedsAnAccessToken(t *testing.T) {
	f := newOTPFixture(t, memoryActPods, false)
	id := signInForAct(t, f.b, f.u, challengeFixturePassword)
	for name, bad := range map[string]func(Identity) Identity{
		"PAT":        func(i Identity) Identity { i.Credential = CredentialPAT; return i },
		"NoLineage":  func(i Identity) Identity { i.SessionLineage = ""; return i },
		"NoExpiry":   func(i Identity) Identity { i.ExpiresAt = time.Time{}; return i },
		"NoAccount":  func(i Identity) Identity { i.UserID = ""; return i },
		"DevMode":    func(i Identity) Identity { i.Credential = CredentialDevMode; return i },
		"Unverified": func(i Identity) Identity { i.Credential = ""; return i },
	} {
		if _, err := f.a.SendStepUpEmailOTP(t.Context(), bad(id), "forged.ticket"); !errors.Is(err, ErrNotDerivable) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if _, err := f.a.SendStepUpEmailOTP(t.Context(), id, "forged.ticket"); !errors.Is(err, mfa.ErrExpiredChallenge) {
		t.Fatalf("control: a forged ticket on a valid session: %v", err)
	}
}

// A requirement step-up ticket mails only while the session still owes the
// step-up: once the requirement is gone the ticket is gone.
func TestEmailOTPStepUpSendNeedsAnOwedStepUp(t *testing.T) {
	f := newOTPFixture(t, memoryActPods, false)
	ctx := t.Context()
	id := signInForAct(t, f.a, f.u, challengeFixturePassword)
	f.allow(t)
	checkRecord(t, putPolicy(t, f.a, f.actor, mfa.ScopeForOrg(f.u.DefaultOrgID), requireAAL1()))
	armEnforcementNow(f.a)
	armEnforcementNow(f.b)
	_, _, err := f.a.StandingAt(ctx, id, landing(id.OrgID, id.TeamID), "")
	action, ok := StepUpAction(err)
	if !ok {
		t.Fatalf("fixture: no requirement step-up: %v", err)
	}
	step, err := f.a.IssueStepUp(ctx, id, action, nil)
	checkRecord(t, err)
	if step.Challenge == nil {
		t.Fatal("fixture: no challenge")
	}
	// The administrator's password session writes the policy on a pod that
	// has not read enforcement armed.
	f.a.SetEnforcementObserver(func() (time.Time, time.Time, bool) { return time.Time{}, time.Time{}, true })
	checkRecord(t, putPolicy(t, f.a, f.actor, mfa.ScopeForOrg(f.u.DefaultOrgID), mfa.PolicySpec{}))
	if _, err := f.b.SendStepUpEmailOTP(ctx, id, step.Challenge.Ticket); !errors.Is(err, mfa.ErrExpiredChallenge) {
		t.Fatalf("a step-up the session no longer owes mailed: %v", err)
	}
	if f.sent() != 0 {
		t.Fatal("a refused send mailed")
	}
}
