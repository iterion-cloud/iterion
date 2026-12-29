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
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
)

// sessionProofMethods returns the methods of the proof record that carries
// a mailbox proof, the one the email OTP sign-in under test opened.
func sessionProofMethods(t *testing.T, s *Service, userID string) []mfa.Kind {
	t.Helper()
	rows, err := s.sessions.(ProofStore).ProofRecords(t.Context(), userID)
	checkRecord(t, err)
	var found []mfa.Kind
	for _, row := range rows {
		if row.Assurance == nil {
			continue
		}
		var methods []mfa.Kind
		for _, p := range row.Assurance.Proofs {
			methods = append(methods, p.Method)
		}
		if slices.Contains(methods, mfa.KindEmailOTP) {
			if found != nil {
				t.Fatalf("two sessions carry a mailbox proof: %v and %v", found, methods)
			}
			found = methods
		}
	}
	slices.Sort(found)
	return found
}

// heldThenMailbox signs in with the password, answers the TOTP Rule 11 asks
// first, and returns the continuation the gate asks next with the TOTP code
// it spent.
func heldThenMailbox(t *testing.T, f *otpFixture, uri string) (mfa.Prompt, string, string) {
	t.Helper()
	ctx := t.Context()
	first, err := f.a.Login(ctx, f.u.Email, challengeFixturePassword, "ua", "ip")
	held := mustChallengeOnly(t, first, err, mfa.KindTOTP)
	if slices.Contains(held.Methods, mfa.KindEmailOTP) {
		t.Fatalf("Rule 11's opening offered the mailbox beside the held factors: %v", held.Methods)
	}
	*f.now = f.now.Add(time.Minute)
	var factorID string
	for _, c := range held.Factors {
		if c.Kind == mfa.KindTOTP {
			factorID = c.ID
		}
	}
	code := authenticatorCode(t, uri, *f.now)
	_, err = f.b.VerifySecondFactor(ctx, held.Ticket, mfa.KindTOTP, factorID, code, "ua", "ip")
	var next *ChallengeError
	if !errors.As(err, &next) {
		t.Fatalf("a correct TOTP the gate counts did not continue the sign-in: %v", err)
	}
	if !slices.Equal(next.Prompt.Methods, []mfa.Kind{mfa.KindEmailOTP}) || next.Prompt.Ticket == held.Ticket {
		t.Fatalf("the continuation does not ask the mailbox alone on a new ticket: %v", next.Prompt.Methods)
	}
	return next.Prompt, factorID, code
}

// An enrolled member of an org whose requirement only the mailbox can meet
// (the org allows the email OTP alone, or refuses the class of the TOTP Rule
// 11 asks first): the correct TOTP continues the sign-in, the gate asks the
// mailbox, and the mailed code opens a full session carrying all three
// proofs (ADR-191 Rule 10: a challenge at sign-in, Rule 11: the held factor).
func TestEmailOTPEnrolledMemberAnswersTheHeldFactorThenTheMailbox(t *testing.T) {
	orgs := []struct {
		name string
		spec func() mfa.PolicySpec
	}{
		{"OTPOnlyOrg", func() mfa.PolicySpec { return requireAAL1(mfa.KindEmailOTP) }},
		{"OrgRefusesTheTOTPClass", func() mfa.PolicySpec {
			spec := requireAAL1()
			spec.Classes = []mfa.Class{mfa.SymmetricLegacy}
			return spec
		}},
	}
	for _, backend := range emailOTPBackends() {
		for _, org := range orgs {
			t.Run(backend.name+"/"+org.name, func(t *testing.T) {
				f := newOTPFixture(t, backend.pods, false)
				ctx := t.Context()
				e, _ := enrollChallengeFixture(t, f.a, f.u)
				*f.now = f.now.Add(time.Minute)
				f.allow(t)
				checkRecord(t, putPolicy(t, f.a, f.actor, mfa.ScopeForOrg(f.u.DefaultOrgID), org.spec()))
				armEnforcementNow(f.a)
				armEnforcementNow(f.b)
				next, totpID, totpCode := heldThenMailbox(t, f, e.URI)
				// The spent TOTP code answers neither the continuation nor a new
				// sign-in at the same time step.
				if _, err := f.a.VerifySecondFactor(ctx, next.Ticket, mfa.KindTOTP, totpID, totpCode, "ua", "ip"); err == nil {
					t.Fatal("the continuation accepted the TOTP code it already carries")
				}
				replay, err := f.a.Login(ctx, f.u.Email, challengeFixturePassword, "ua", "ip")
				again := mustChallengeOnly(t, replay, err, mfa.KindTOTP)
				if _, err := f.a.VerifySecondFactor(ctx, again.Ticket, mfa.KindTOTP, totpID, totpCode, "ua", "ip"); !errors.Is(err, mfa.ErrBadCode) {
					t.Fatalf("the TOTP code the continuation spent answered another sign-in: %v", err)
				}
				if _, err := f.b.SendEmailOTP(ctx, next.Ticket); err != nil {
					t.Fatalf("the continuation's mailbox could not be mailed: %v", err)
				}
				res, err := f.a.VerifySecondFactor(ctx, next.Ticket, mfa.KindEmailOTP, mfa.MailboxID, f.code(t), "ua", "ip")
				checkRecord(t, err)
				if res.AccessToken == "" || res.Restricted || !res.StrongProof {
					t.Fatalf("password, TOTP and mailbox did not open a full session: token=%t restricted=%t strong=%t", res.AccessToken != "", res.Restricted, res.StrongProof)
				}
				want := []mfa.Kind{mfa.KindEmailOTP, mfa.KindPassword, mfa.KindTOTP}
				if got := sessionProofMethods(t, f.a, f.u.ID); !slices.Equal(got, want) {
					t.Fatalf("the session carries %v, want %v", got, want)
				}
				if _, err := f.b.VerifySecondFactor(ctx, next.Ticket, mfa.KindEmailOTP, mfa.MailboxID, f.code(t), "ua", "ip"); !errors.Is(err, mfa.ErrExpiredChallenge) {
					t.Fatalf("the continuation opened a second session: %v", err)
				}
			})
		}
	}
}

// The control: the same member and org, the platform not allowing the email
// OTP: the correct TOTP keeps its restricted session (Rule 10's restricted
// credential), no continuation.
func TestEmailOTPHeldFactorWithoutTheMailboxKeepsTheRestrictedSession(t *testing.T) {
	for _, backend := range emailOTPBackends() {
		t.Run(backend.name, func(t *testing.T) {
			f := newOTPFixture(t, backend.pods, false)
			ctx := t.Context()
			e, _ := enrollChallengeFixture(t, f.a, f.u)
			*f.now = f.now.Add(time.Minute)
			zero := int64(0)
			checkRecord(t, putPolicy(t, f.a, f.actor, mfa.PlatformScope(), mfa.PolicySpec{Methods: []mfa.Kind{mfa.KindTOTP, mfa.KindRecovery}, GraceSeconds: &zero}))
			spec := requireAAL1()
			spec.Classes = []mfa.Class{mfa.SymmetricLegacy}
			checkRecord(t, putPolicy(t, f.a, f.actor, mfa.ScopeForOrg(f.u.DefaultOrgID), spec))
			armEnforcementNow(f.a)
			armEnforcementNow(f.b)
			first, err := f.a.Login(ctx, f.u.Email, challengeFixturePassword, "ua", "ip")
			held := mustChallengeOnly(t, first, err, mfa.KindTOTP)
			*f.now = f.now.Add(time.Minute)
			res, err := f.b.VerifySecondFactor(ctx, held.Ticket, mfa.KindTOTP, held.Factors[0].ID, authenticatorCode(t, e.URI, *f.now), "ua", "ip")
			checkRecord(t, err)
			if res.AccessToken == "" || !res.Restricted {
				t.Fatalf("without the email OTP the held factor did not reach the restricted session: token=%t restricted=%t", res.AccessToken != "", res.Restricted)
			}
		})
	}
}

// mailLinkFixture links a GitHub identity anchored on anchors (one that
// carries `mail` is an auto-linked provider's, which protects nothing), the
// account left unmarked.
func mailLinkFixture(t *testing.T, s *Service, u identity.User, anchors mfa.Anchors) identity.OIDCLink {
	t.Helper()
	return anchoredLinkFixture(t, s, u, "github", "continuation-subject", anchors)
}

func anchoredLinkFixture(t *testing.T, s *Service, u identity.User, provider, subject string, anchors mfa.Anchors) identity.OIDCLink {
	t.Helper()
	ctx := t.Context()
	u, err := s.store.GetUser(ctx, u.ID)
	checkRecord(t, err)
	link := identity.OIDCLink{UserID: u.ID, Provider: provider, ProviderUserID: subject, CreatedAt: s.now().UTC().Truncate(time.Millisecond)}
	link.Provenance = link.BindLink(mfa.Credential{Version: 1, Anchors: anchors, Unproven: anchors.Contains(mfa.Mail)}, link.CreatedAt)
	checkRecord(t, s.store.UpsertOIDCLink(ctx, link))
	u.Provenance.RecordLink(link, link.CreatedAt, 0)
	_, err = s.store.PatchUser(ctx, u.ID, identity.UserPatch{Provenance: u.Provenance})
	checkRecord(t, err)
	return link
}

// openThroughLink opens a sign-in through the link and returns its
// challenge.
func openThroughLink(t *testing.T, s *Service, link identity.OIDCLink) mfa.Prompt {
	t.Helper()
	ctx := t.Context()
	root, err := NewSessionRoot(ctx, s.sessions, link.UserID)
	checkRecord(t, err)
	u, err := s.store.GetUser(ctx, link.UserID)
	checkRecord(t, err)
	lc, err := s.prepareLogin(ctx, u, "")
	checkRecord(t, err)
	proof, err := s.primary(ctx, u, link.Provenance.Credential.ID)
	checkRecord(t, err)
	_, err = s.opening(ctx, lc, root, proof)
	var ask *ChallengeError
	if !errors.As(err, &ask) {
		t.Fatalf("the opening through the link was not challenged: %v", err)
	}
	return ask.Prompt
}

// answerToTheEnd answers every challenge of a sign-in, the mailbox first
// wherever it is offered, the password otherwise, and requires each
// answer to continue or open the session: an offered method is never a
// dead end.
func answerToTheEnd(t *testing.T, f *otpFixture, prompt mfa.Prompt) LoginResult {
	t.Helper()
	ctx := t.Context()
	for range 4 {
		var res LoginResult
		var err error
		t.Logf("the ticket offers %v", prompt.Methods)
		if slices.Contains(prompt.Methods, mfa.KindEmailOTP) {
			before := f.sent()
			if _, err := f.b.SendEmailOTP(ctx, prompt.Ticket); err != nil {
				t.Fatalf("an offered mailbox could not be mailed: %v", err)
			}
			if f.sent() != before+1 {
				t.Fatal("the send mailed no code")
			}
			res, err = f.a.VerifySecondFactor(ctx, prompt.Ticket, mfa.KindEmailOTP, mfa.MailboxID, f.code(t), "ua", "ip")
		} else if slices.Contains(prompt.Methods, mfa.KindPassword) {
			if _, err := f.b.SendEmailOTP(ctx, prompt.Ticket); !errors.Is(err, mfa.ErrEmailOTPNotOffered) {
				t.Fatalf("a ticket that does not offer the mailbox answered the send: %v", err)
			}
			res, err = f.a.VerifySecondFactor(ctx, prompt.Ticket, mfa.KindPassword, "password", challengeFixturePassword, "ua", "ip")
		} else {
			t.Fatalf("unexpected methods %v", prompt.Methods)
		}
		var next *ChallengeError
		if errors.As(err, &next) {
			prompt = next.Prompt
			continue
		}
		if err != nil {
			t.Fatalf("an answer to an offered method of %v was refused: %v", prompt.Methods, err)
		}
		return res
	}
	t.Fatal("the sign-in did not end")
	return LoginResult{}
}

// A sign-in through a link the landing org's pair cannot complete alone
// with the mailbox (a link carrying `mail`, Rule 6; a link anchored on a
// provider the org does not trust): whatever the ticket offers can be
// answered, so no code that cannot work is ever mailed, and the sign-in
// ends in a full session.
func TestEmailOTPLinkOpeningMailsOnlyAnswerableCodes(t *testing.T) {
	links := []struct {
		name    string
		anchors mfa.Anchors
	}{
		{"MailPrimary", mfa.Anchors{mfa.Mail}},
		{"UntrustedPrimary", mfa.Anchors{"org:elsewhere/github"}},
	}
	for _, backend := range emailOTPBackends() {
		for _, l := range links {
			t.Run(backend.name+"/"+l.name, func(t *testing.T) {
				f := newOTPFixture(t, backend.pods, true)
				link := mailLinkFixture(t, f.a, f.u, l.anchors)
				prompt := openThroughLink(t, f.a, link)
				res := answerToTheEnd(t, f, prompt)
				if res.AccessToken == "" || res.Restricted {
					t.Fatalf("the link sign-in did not end in a full session: token=%t restricted=%t", res.AccessToken != "", res.Restricted)
				}
			})
		}
	}
}

// The order the gate always accepted: the password first, then the mailbox.
func TestEmailOTPMailPrimaryPasswordFirst(t *testing.T) {
	for _, backend := range emailOTPBackends() {
		t.Run(backend.name, func(t *testing.T) {
			f := newOTPFixture(t, backend.pods, true)
			ctx := t.Context()
			prompt := openThroughLink(t, f.a, mailLinkFixture(t, f.a, f.u, mfa.Anchors{mfa.Mail}))
			if !slices.Contains(prompt.Methods, mfa.KindPassword) {
				t.Fatalf("the opening does not offer the password: %v", prompt.Methods)
			}
			_, err := f.a.VerifySecondFactor(ctx, prompt.Ticket, mfa.KindPassword, "password", challengeFixturePassword, "ua", "ip")
			var next *ChallengeError
			if !errors.As(err, &next) || !slices.Equal(next.Prompt.Methods, []mfa.Kind{mfa.KindEmailOTP}) {
				t.Fatalf("the password did not continue to the mailbox: %v", err)
			}
			_, err = f.b.SendEmailOTP(ctx, next.Prompt.Ticket)
			checkRecord(t, err)
			res, err := f.a.VerifySecondFactor(ctx, next.Prompt.Ticket, mfa.KindEmailOTP, mfa.MailboxID, f.code(t), "ua", "ip")
			checkRecord(t, err)
			if res.AccessToken == "" || res.Restricted {
				t.Fatalf("password then mailbox did not open a full session: token=%t restricted=%t", res.AccessToken != "", res.Restricted)
			}
		})
	}
}

// A sign-in ticket whose landing no longer resolves at the send (the
// account left the team it was issued for, staying in the org whose
// requirement still asks the mailbox) mails nothing: the send judges the
// landing the commit will, not the ticket's stale one.
func TestEmailOTPSendRefusesALandingThatMoved(t *testing.T) {
	f := newOTPFixture(t, memoryActPods, true)
	ctx := t.Context()
	prompt := f.signIn(t, f.a)
	b, err := f.a.records.factors.BindingFor(ctx, prompt.Ticket, false)
	checkRecord(t, err)
	if b.Scope.TeamID == "" {
		t.Fatalf("fixture: the ticket lands on no team: %+v", b.Scope)
	}
	checkRecord(t, f.a.store.DeleteMembership(ctx, f.u.ID, b.Scope.TeamID))
	if _, err := f.b.SendEmailOTP(ctx, prompt.Ticket); !errors.Is(err, mfa.ErrExpiredChallenge) {
		t.Fatalf("a ticket whose landing moved answered the send: %v", err)
	}
	if f.sent() != 0 {
		t.Fatal("a ticket whose landing moved mailed a code")
	}
}

// A requirement step-up whose carried primary the landing does not trust
// asks a primary first, then the mailbox: the send on the continuation
// judges the mailbox beside that verified first answer, as the commit
// does, and the answer replaces the session.
func TestEmailOTPStepUpMailsBesideItsVerifiedFirstAnswer(t *testing.T) {
	for _, backend := range emailOTPBackends() {
		t.Run(backend.name, func(t *testing.T) {
			f := newOTPFixture(t, backend.pods, false)
			ctx := t.Context()
			link := mailLinkFixture(t, f.a, f.u, mfa.Anchors{"org:elsewhere/github"})
			res, err := f.a.LoginWithExternal(ctx, oidc.ExternalUser{Provider: link.Provider, Subject: link.ProviderUserID, Email: f.u.Email}, "ua", "ip")
			checkRecord(t, err)
			id, err := f.a.signer.Verify(res.AccessToken)
			checkRecord(t, err)
			f.allow(t)
			checkRecord(t, putPolicy(t, f.a, f.actor, mfa.ScopeForOrg(f.u.DefaultOrgID), requireAAL1()))
			armEnforcementNow(f.a)
			armEnforcementNow(f.b)
			_, _, err = f.a.StandingAt(ctx, id, landing(id.OrgID, id.TeamID), "")
			action, ok := StepUpAction(err)
			if !ok || action.Operation != mfa.MeetBinding {
				t.Fatalf("the link session was not asked to meet its binding: %v", err)
			}
			step, err := f.a.IssueStepUp(ctx, id, action, nil)
			checkRecord(t, err)
			if step.Challenge == nil || !slices.Equal(step.Challenge.Methods, []mfa.Kind{mfa.KindPassword}) {
				t.Fatalf("the requirement step-up does not ask the password first: %+v", step.Challenge)
			}
			_, err = f.a.VerifyStepUp(ctx, id, step.Challenge.Ticket, mfa.KindPassword, "password", challengeFixturePassword, "ua", "ip")
			var next *StepContinuation
			if !errors.As(err, &next) || next.Prompt.Challenge == nil || !slices.Equal(next.Prompt.Challenge.Methods, []mfa.Kind{mfa.KindEmailOTP}) {
				t.Fatalf("the password did not continue to the mailbox: %v", err)
			}
			if _, err := f.b.SendStepUpEmailOTP(ctx, id, next.Prompt.Challenge.Ticket); err != nil {
				t.Fatalf("the continuation's mailbox could not be mailed: %v", err)
			}
			result, err := f.a.VerifyStepUp(ctx, id, next.Prompt.Challenge.Ticket, mfa.KindEmailOTP, mfa.MailboxID, f.code(t), "ua", "ip")
			checkRecord(t, err)
			if result.Restricted || result.AccessToken == "" {
				t.Fatalf("password then mailbox did not replace the session: restricted=%t", result.Restricted)
			}
		})
	}
}

// The gate asks the pair (another link, mailbox) of a sign-in through a
// primary carrying no mail, where no sign-in ticket can ask a link: the
// mailbox alone would be a dead end, so the opening offers nothing, refuses
// the sign-in ErrPolicyNotMet and never mails a code.
func TestEmailOTPOpeningOffersNoMailboxWhoseOtherHalfNoTicketAsks(t *testing.T) {
	f := newOTPFixture(t, memoryActPods, true)
	ctx := t.Context()
	u, err := f.a.store.GetUser(ctx, f.u.ID)
	checkRecord(t, err)
	_, err = f.a.store.PatchUser(ctx, u.ID, identity.UserPatch{PasswordHash: ptrTo("")})
	checkRecord(t, err)
	anchoredLinkFixture(t, f.a, f.u, "google", "trusted-subject", mfa.Anchors{})
	link := anchoredLinkFixture(t, f.a, f.u, "github", "untrusted-subject", mfa.Anchors{"org:elsewhere/github"})
	root, err := NewSessionRoot(ctx, f.a.sessions, link.UserID)
	checkRecord(t, err)
	u, err = f.a.store.GetUser(ctx, link.UserID)
	checkRecord(t, err)
	lc, err := f.a.prepareLogin(ctx, u, "")
	checkRecord(t, err)
	proof, err := f.a.primary(ctx, u, link.Provenance.Credential.ID)
	checkRecord(t, err)
	_, err = f.a.opening(ctx, lc, root, proof)
	var ask *ChallengeError
	if errors.As(err, &ask) {
		if _, sendErr := f.b.SendEmailOTP(ctx, ask.Prompt.Ticket); sendErr == nil {
			t.Fatalf("the opening offered %v and mailed a code no answer can complete", ask.Prompt.Methods)
		}
		t.Fatalf("the opening offered %v, none of which can end the sign-in", ask.Prompt.Methods)
	}
	if !errors.Is(err, ErrPolicyNotMet) {
		t.Fatalf("the opening with nothing answerable: %v", err)
	}
	if f.sent() != 0 {
		t.Fatal("a code was mailed")
	}
}

// otpOnlyMember enrolls the fixture's account (TOTP and ten recovery
// codes), spends all but keep of its codes on ordinary sign-ins, then lets
// its org require aal1 with the email OTP alone.
func otpOnlyMember(t *testing.T, f *otpFixture, keep int) (mfa.Enrollment, []string) {
	t.Helper()
	ctx := t.Context()
	e, enrolled := enrollChallengeFixture(t, f.a, f.u)
	codes := enrolled.Codes
	for len(codes) > keep {
		first, err := f.a.Login(ctx, f.u.Email, challengeFixturePassword, "ua", "ip")
		p := mustChallengeOnly(t, first, err, mfa.KindRecovery)
		if _, err := f.b.VerifySecondFactor(ctx, p.Ticket, mfa.KindRecovery, "", codes[0], "ua", "ip"); err != nil {
			t.Fatalf("fixture recovery sign-in: %v", err)
		}
		codes = codes[1:]
	}
	*f.now = f.now.Add(time.Minute)
	f.allow(t)
	checkRecord(t, putPolicy(t, f.a, f.actor, mfa.ScopeForOrg(f.u.DefaultOrgID), requireAAL1(mfa.KindEmailOTP)))
	armEnforcementNow(f.a)
	armEnforcementNow(f.b)
	return e, codes
}

// A recovery code that Rule 11 counts continues the sign-in like the TOTP:
// the code is spent by the continuation, never answers again, and the
// mailbox ends the sign-in.
func TestEmailOTPRecoveryCodeThenTheMailbox(t *testing.T) {
	for _, backend := range emailOTPBackends() {
		t.Run(backend.name, func(t *testing.T) {
			f := newOTPFixture(t, backend.pods, false)
			ctx := t.Context()
			_, codes := otpOnlyMember(t, f, 10)
			first, err := f.a.Login(ctx, f.u.Email, challengeFixturePassword, "ua", "ip")
			held := mustChallengeOnly(t, first, err, mfa.KindRecovery)
			_, err = f.b.VerifySecondFactor(ctx, held.Ticket, mfa.KindRecovery, "", codes[0], "ua", "ip")
			var next *ChallengeError
			if !errors.As(err, &next) || !slices.Equal(next.Prompt.Methods, []mfa.Kind{mfa.KindEmailOTP}) {
				t.Fatalf("a recovery code the gate counts did not continue to the mailbox: %v", err)
			}
			again, err := f.a.Login(ctx, f.u.Email, challengeFixturePassword, "ua", "ip")
			replay := mustChallengeOnly(t, again, err, mfa.KindRecovery)
			if _, err := f.a.VerifySecondFactor(ctx, replay.Ticket, mfa.KindRecovery, "", codes[0], "ua", "ip"); !errors.Is(err, mfa.ErrBadCode) {
				t.Fatalf("the recovery code the continuation spent answered again: %v", err)
			}
			_, err = f.b.SendEmailOTP(ctx, next.Prompt.Ticket)
			checkRecord(t, err)
			res, err := f.a.VerifySecondFactor(ctx, next.Prompt.Ticket, mfa.KindEmailOTP, mfa.MailboxID, f.code(t), "ua", "ip")
			checkRecord(t, err)
			if res.AccessToken == "" || res.Restricted {
				t.Fatalf("recovery code and mailbox did not open a full session: token=%t restricted=%t", res.AccessToken != "", res.Restricted)
			}
			want := []mfa.Kind{mfa.KindEmailOTP, mfa.KindPassword, mfa.KindRecovery}
			if got := sessionProofMethods(t, f.a, f.u.ID); !slices.Equal(got, want) {
				t.Fatalf("the session carries %v, want %v", got, want)
			}
		})
	}
}

// A batch's last recovery code cannot continue a sign-in that asks for
// more: spending it would remove the credential the continuation carries.
// It is refused by name and stays unspent.
func TestEmailOTPLastRecoveryCodeDoesNotContinue(t *testing.T) {
	for _, backend := range emailOTPBackends() {
		t.Run(backend.name, func(t *testing.T) {
			f := newOTPFixture(t, backend.pods, false)
			ctx := t.Context()
			_, codes := otpOnlyMember(t, f, 1)
			first, err := f.a.Login(ctx, f.u.Email, challengeFixturePassword, "ua", "ip")
			held := mustChallengeOnly(t, first, err, mfa.KindRecovery)
			key, err := WithActID(ctx, "")
			checkRecord(t, err)
			if _, err := f.b.VerifySecondFactor(key, held.Ticket, mfa.KindRecovery, "", codes[0], "ua", "ip"); !errors.Is(err, mfa.ErrLastCodeLeavesChallenge) {
				t.Fatalf("the last recovery code: %v, want %v", err, mfa.ErrLastCodeLeavesChallenge)
			}
			_, a, err := f.a.facts(ctx, identity.User{ID: f.u.ID})
			checkRecord(t, err)
			if !slices.ContainsFunc(a.Credentials, func(c mfa.Credential) bool { return c.Method == mfa.KindRecovery }) {
				t.Fatal("the refused last code was spent")
			}
		})
	}
}

// changeInsideSend runs change on the other pod while the send's
// transaction is open (after its writes, before its commit), and waits for
// it at most wait: it reports whether the change committed first.
type changeInsideSend struct {
	credentialtx.Runner
	change       func() error
	wait         time.Duration
	done         chan error
	changedFirst bool
}

func (r *changeInsideSend) Run(ctx context.Context, fn func(context.Context) error) error {
	change := r.change
	r.change = nil
	if change == nil {
		return r.Runner.Run(ctx, fn)
	}
	return r.Runner.Run(ctx, func(tx context.Context) error {
		if err := fn(tx); err != nil {
			return err
		}
		go func() { r.done <- change() }()
		select {
		case err := <-r.done:
			r.changedFirst = err == nil
		case <-time.After(r.wait):
		}
		return nil
	})
}

// The send writes the account document in its transaction, so an address
// change committing while the send is open serialises with it: a code is
// never mailed to an address the account left before the send committed
// (Mongo only: the memory store serialises every transaction).
func TestMongoEmailOTPSendSerialisesWithAnAddressChange(t *testing.T) {
	f := newOTPFixture(t, mongoActPods, true)
	ctx := t.Context()
	prompt := f.signIn(t, f.a)
	u, err := f.b.store.GetUser(ctx, f.u.ID)
	checkRecord(t, err)
	f.b.SetEnforcementObserver(func() (time.Time, time.Time, bool) { return time.Time{}, time.Time{}, true })
	runner := &changeInsideSend{Runner: f.a.records.acts.runner, wait: 3 * time.Second, done: make(chan error, 1), change: func() error {
		_, _, err := f.b.ChangeAccount(WithTarget(ctx, u), f.actor, u, identity.UserPatch{Email: ptrTo("moved-during-send@example.org")})
		return err
	}}
	f.a.records.acts.runner = runner
	_, sendErr := f.a.SendEmailOTP(ctx, prompt.Ticket)
	f.a.records.acts.runner = runner.Runner
	if !runner.changedFirst {
		if err := <-runner.done; err != nil {
			t.Fatalf("the address change after the send: %v", err)
		}
	}
	mailedOld := 0
	f.mail.mu.Lock()
	for _, m := range f.mail.sent {
		if m.Confidential && m.To == f.u.Email {
			mailedOld++
		}
	}
	f.mail.mu.Unlock()
	if runner.changedFirst && mailedOld > 0 {
		t.Fatalf("a code reached the address the account left before the send committed (send err %v)", sendErr)
	}
}

// dropOrgRequirement lets the org stop requiring a level, written from a
// pod that has not read enforcement armed.
func dropOrgRequirement(t *testing.T, f *otpFixture) {
	t.Helper()
	f.a.SetEnforcementObserver(func() (time.Time, time.Time, bool) { return time.Time{}, time.Time{}, true })
	checkRecord(t, putPolicy(t, f.a, f.actor, mfa.ScopeForOrg(f.u.DefaultOrgID), mfa.PolicySpec{}))
}

// A ticket whose evaluation no longer asks for anything (the org dropped
// its requirement between the send and the answer) accepts no answer: the
// commit judges what the ticket asks now, as the send does.
func TestEmailOTPAnswerToATicketNoLongerAskedIsRefused(t *testing.T) {
	t.Run("SignIn", func(t *testing.T) {
		f := newOTPFixture(t, memoryActPods, true)
		ctx := t.Context()
		prompt := f.signIn(t, f.a)
		_, err := f.b.SendEmailOTP(ctx, prompt.Ticket)
		checkRecord(t, err)
		code := f.code(t)
		dropOrgRequirement(t, f)
		if res, err := f.b.VerifySecondFactor(ctx, prompt.Ticket, mfa.KindEmailOTP, mfa.MailboxID, code, "ua", "ip"); !errors.Is(err, mfa.ErrExpiredChallenge) {
			t.Fatalf("an answer to a ticket no longer asked: token=%t err=%v", res.AccessToken != "", err)
		}
	})
	t.Run("StepUp", func(t *testing.T) {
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
		_, err = f.b.SendStepUpEmailOTP(ctx, id, step.Challenge.Ticket)
		checkRecord(t, err)
		code := f.code(t)
		dropOrgRequirement(t, f)
		if res, err := f.b.VerifyStepUp(ctx, id, step.Challenge.Ticket, mfa.KindEmailOTP, mfa.MailboxID, code, "ua", "ip"); !errors.Is(err, mfa.ErrExpiredChallenge) {
			t.Fatalf("an answer to a step-up no longer owed: token=%t err=%v", res.AccessToken != "", err)
		}
	})
}
