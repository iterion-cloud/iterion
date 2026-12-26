package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/iterion-cloud/iterion/pkg/audit"
	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/auth/orgsso"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/pat"
)

const (
	policyAllowEmailOTP = `{"grace_seconds":0,"roles":{"super_admin":{"required":false}},"methods":["totp","recovery","email_otp"]}`
	policyRequireAAL1   = `{"roles":{"team:member":{"required":true,"minimum":"aal1"}}}`
	emailOTPSend        = "/api/auth/mfa/email-otp"
	emailOTPStepSend    = "/api/me/mfa/step-up/email-otp"
)

var mailedDigits = regexp.MustCompile(`\b[0-9]{8}\b`)

// emailOTPWitness is the policy fixture with a recording mailer, where the
// platform allows the email OTP (mfa-idp-trust-armed read armed through
// the test seam) and team ty requires aal1 of its members; the member
// signs in at ty.
func emailOTPWitness(t *testing.T, name string, run func(*policyFixture, *recordingMailer)) {
	t.Helper()
	mailer := &recordingMailer{}
	policyScenario(t, name, true, "", func(f *policyFixture) {
		f.selectTeam("ty")
		for _, s := range []*Server{f.a, f.b} {
			s.authSvc.SetIdPTrustObserver(func() (time.Time, time.Time, bool) {
				at := time.Now().Add(-time.Minute)
				return at, at, true
			})
		}
		f.put(policyPlatform, policyAllowEmailOTP)
		f.put(policyY, policyRequireAAL1)
		armStoredRoutes(f)
		run(f, mailer)
	}, func(c *auth.Config) { c.Mailer = mailer })
}

func sendBody(ticket string) string {
	raw, _ := json.Marshal(emailOTPRequest{Ticket: ticket})
	return string(raw)
}

func lastCode(f *policyFixture, mailer *recordingMailer) string {
	f.Helper()
	sent := mailer.messages()
	if len(sent) == 0 {
		f.Fatal("no code was mailed")
	}
	msg := sent[len(sent)-1]
	code := mailedDigits.FindString(msg.TextBody)
	if code == "" || !msg.Confidential || msg.To != policyMemberEmail {
		f.Fatal("unexpected code mail")
	}
	return code
}

func (f *policyFixture) memberChallenge() mfa.Prompt {
	f.Helper()
	prompt := f.pending(f.a.authSvc.Login(f.Context(), policyMemberEmail, fixturePassword, "ua", "ip"))
	if !slices.Contains(prompt.Methods, mfa.KindEmailOTP) {
		f.Fatalf("the sign-in did not offer the mailbox: %v", prompt.Methods)
	}
	return prompt
}

// The sign-in send route: the ticket is the only credential. A forged,
// consumed or step-up ticket is gone (410); a valid one mails (202) once
// per resend interval (429 with Retry-After); the mailed code answers the
// verify route. A bearer on the public route changes nothing.
func TestEmailOTPSendRouteMatrix(t *testing.T) {
	emailOTPWitness(t, "SignIn", func(f *policyFixture, mailer *recordingMailer) {
		f.code(f.do(f.b, "", "POST", emailOTPSend, sendBody("forged.ticket"), 410), "mfa_challenge_gone")
		f.do(f.b, "", "POST", emailOTPSend, `{}`, 400)
		prompt := f.memberChallenge()
		if len(mailer.messages()) != 0 {
			f.Fatal("the challenge mailed before the user asked")
		}
		w := f.do(f.b, "", "POST", emailOTPSend, sendBody(prompt.Ticket), 202)
		sent := policyResult[auth.EmailOTPSent](f.T, w)
		if sent.ExpiresAt.IsZero() || sent.ResendAfter == nil || w.Header().Get("Cache-Control") != "no-store" {
			f.Fatalf("unexpected send answer: %s", w.Body.String())
		}
		code := lastCode(f, mailer)
		w = f.do(f.a, f.admin.AccessToken, "POST", emailOTPSend, sendBody(prompt.Ticket), 429)
		f.code(w, "email_otp_throttled")
		if got := w.Header().Get("Retry-After"); got != "60" {
			f.Fatalf("Retry-After %q, want 60", got)
		}
		w = f.do(f.a, "", "POST", "/api/auth/mfa/verify", `{"ticket":"`+prompt.Ticket+`","method":"email_otp","factor_id":"mailbox","code":"`+code+`"}`, 200)
		var session struct {
			AccessToken string `json:"access_token"`
		}
		if json.Unmarshal(w.Body.Bytes(), &session) != nil {
			f.Fatal("malformed session")
		}
		f.code(f.do(f.b, "", "POST", emailOTPSend, sendBody(prompt.Ticket), 410), "mfa_challenge_gone")
	})
	emailOTPWitness(t, "MailFailure", func(f *policyFixture, mailer *recordingMailer) {
		prompt := f.memberChallenge()
		mailer.mu.Lock()
		mailer.fail = errors.New("smtp: 451 try again later")
		mailer.mu.Unlock()
		f.code(f.do(f.b, "", "POST", emailOTPSend, sendBody(prompt.Ticket), 503), "email_otp_unavailable")
		mailer.mu.Lock()
		mailer.fail = nil
		mailer.mu.Unlock()
		f.code(f.do(f.b, "", "POST", emailOTPSend, sendBody(prompt.Ticket), 429), "email_otp_throttled")
	})
}

// The platform's allowance waits for mfa-idp-trust-armed: until then no
// challenge offers the mailbox and the send route refuses a held factor's
// ticket (403 email_otp_not_offered).
func TestEmailOTPSendRouteWithoutAllowance(t *testing.T) {
	policyWitness(t, "NotAllowed", func(f *policyFixture) {
		f.selectTeam("ty")
		f.enroll(false)
		f.put(policyPlatform, `{"grace_seconds":0,"roles":{"super_admin":{"required":false}}}`)
		f.do(f.a, f.admin.AccessToken, "PUT", policyPlatform, policyBody(f.get(policyPlatform).Revision, policyAllowEmailOTP), 403)
		f.put(policyY, policyRequire)
		armStoredRoutes(f)
		prompt := f.pending(f.a.authSvc.Login(f.Context(), policyMemberEmail, fixturePassword, "ua", "ip"))
		if slices.Contains(prompt.Methods, mfa.KindEmailOTP) {
			f.Fatal("the mailbox was offered before the platform may allow it")
		}
		f.code(f.do(f.b, "", "POST", emailOTPSend, sendBody(prompt.Ticket), 403), "email_otp_not_offered")
	})
}

// The step-up send route: the requirement step-up's ticket mails only for
// the session that it binds. No credential is refused (401); another
// account's full session, the sign-in route and a restricted session's
// bearer with a ticket that is not its own are refused (410).
func TestEmailOTPStepUpSendRouteMatrix(t *testing.T) {
	emailOTPWitness(t, "StepUp", func(f *policyFixture, mailer *recordingMailer) {
		f.do(f.b, "", "POST", emailOTPStepSend, sendBody("forged.ticket"), 401)
		// The member's password session, opened before ty's requirement,
		// asks to land at ty: the switch answers the requirement step-up.
		w := f.do(f.b, f.member.AccessToken, "POST", "/api/auth/me/team/ty", "", 403)
		step := policyResult[stepUpResponse](f.T, w)
		if step.ErrorCode != "step_up_required" || step.Challenge == nil || !slices.Contains(step.Challenge.Methods, mfa.KindEmailOTP) {
			f.Fatalf("the requirement step-up did not offer the mailbox: %s", w.Body.String())
		}
		ticket := step.Challenge.Ticket
		f.code(f.do(f.b, "", "POST", emailOTPSend, sendBody(ticket), 410), "mfa_challenge_gone")
		f.code(f.do(f.b, f.admin.AccessToken, "POST", emailOTPStepSend, sendBody(ticket), 410), "mfa_challenge_gone")
		if len(mailer.messages()) != 0 {
			f.Fatal("a refused send mailed")
		}
		f.do(f.a, f.member.AccessToken, "POST", emailOTPStepSend, sendBody(ticket), 202)
		code := lastCode(f, mailer)
		w = f.do(f.a, f.member.AccessToken, "POST", "/api/me/mfa/step-up/verify", `{"ticket":"`+ticket+`","method":"email_otp","factor_id":"mailbox","code":"`+code+`"}`, 200)
		var replaced struct {
			AccessToken string `json:"access_token"`
		}
		if json.Unmarshal(w.Body.Bytes(), &replaced) != nil || replaced.AccessToken == "" {
			f.Fatal("the step-up did not replace the session")
		}

		// The org refuses the method again: the member's password sign-in at
		// ty lands restricted (W51). The restricted bearer reaches the route
		// (prove_held_factor) and mails nothing without a ticket of its own.
		f.put(policyY, `{"roles":{"team:member":{"required":true,"minimum":"aal1"}},"methods":["totp","recovery"]}`)
		restricted := f.signIn("ty", "", "", true)
		f.code(f.do(f.b, restricted.AccessToken, "POST", emailOTPStepSend, sendBody(ticket), 410), "mfa_challenge_gone")
		f.code(f.do(f.b, restricted.AccessToken, "POST", emailOTPStepSend, sendBody("forged.ticket"), 410), "mfa_challenge_gone")
		f.do(f.b, restricted.AccessToken, "POST", emailOTPStepSend, `{}`, 400)
	})
}

// The route keys its bucket on the client; the handler keys a second one
// on the ticket, so a ticket asked from many networks shares one budget:
// the sixth ask of one ticket from six addresses is throttled before the
// challenge store reads it.
func TestEmailOTPSendTicketBucket(t *testing.T) {
	emailOTPWitness(t, "TicketBucket", func(f *policyFixture, _ *recordingMailer) {
		ask := func(addr string) int {
			r := httptest.NewRequestWithContext(f.Context(), "POST", emailOTPSend, bytes.NewBufferString(sendBody("shared-id.forged")))
			r.RemoteAddr = addr + ":4242"
			w := httptest.NewRecorder()
			f.b.authMiddleware(f.b.mux).ServeHTTP(w, r)
			return w.Code
		}
		for i := range int(loginRouteBucket.burst) {
			if got := ask(fmt.Sprintf("198.51.100.%d", i+1)); got != 410 {
				f.Fatalf("ask %d answered %d, want 410", i+1, got)
			}
		}
		if got := ask("203.0.113.9"); got != 429 {
			f.Fatalf("the ticket's budget did not hold across addresses: %d", got)
		}
	})
}

// A personal access token never asks the step-up route (403).
func TestEmailOTPStepUpSendRefusesAPersonalAccessToken(t *testing.T) {
	emailOTPWitness(t, "PAT", func(f *policyFixture, _ *recordingMailer) {
		token := f.mint(f.admin.AccessToken, "tx")
		f.do(f.b, token.Token, "POST", emailOTPStepSend, sendBody("forged.ticket"), 403)
	})
}

// askSend posts the sign-in send route from addr (the recorder's default
// address when empty), through the whole middleware chain.
func askSend(f *policyFixture, s *Server, ticket, addr string) *httptest.ResponseRecorder {
	r := httptest.NewRequestWithContext(f.Context(), "POST", emailOTPSend, bytes.NewBufferString(sendBody(ticket)))
	if addr != "" {
		r.RemoteAddr = addr
	}
	w := httptest.NewRecorder()
	s.authMiddleware(s.mux).ServeHTTP(w, r)
	return w
}

func codeMails(m *recordingMailer) int {
	n := 0
	for _, msg := range m.messages() {
		if msg.Confidential {
			n++
		}
	}
	return n
}

// The ticket bucket's Retry-After rounds up: a client that waits the
// announced seconds is never throttled again by the same bucket.
func TestEmailOTPTicketBucketRetryAfterIsNeverEarly(t *testing.T) {
	emailOTPWitness(t, "TicketBucketRetryAfter", func(f *policyFixture, _ *recordingMailer) {
		n := 0
		ask := func() *httptest.ResponseRecorder {
			n++
			return askSend(f, f.b, "retry-id.forged", fmt.Sprintf("198.51.100.%d:4242", n))
		}
		for i := range int(loginRouteBucket.burst) {
			if w := ask(); w.Code != 410 {
				f.Fatalf("ask %d answered %d, want 410", i+1, w.Code)
			}
		}
		time.Sleep(6500 * time.Millisecond)
		w := ask()
		if w.Code != 429 {
			f.Fatalf("the ticket's bucket did not throttle: %d", w.Code)
		}
		wait, err := strconv.Atoi(w.Header().Get("Retry-After"))
		if err != nil {
			f.Fatal(err)
		}
		time.Sleep(time.Duration(wait) * time.Second)
		if w := ask(); w.Code == 429 {
			f.Fatalf("waited the announced %ds and was throttled again (Retry-After %q)", wait, w.Header().Get("Retry-After"))
		}
	})
}

// A ticket that mailed its last code answers 429 email_otp_sends_exhausted
// with no Retry-After: no wait makes it mail another; its last code still
// answers.
func TestEmailOTPExhaustedTicketAnnouncesNoWait(t *testing.T) {
	emailOTPWitness(t, "Exhausted", func(f *policyFixture, mailer *recordingMailer) {
		prompt := f.memberChallenge()
		for i := range mfa.EmailOTPSendsPerTicket {
			if i > 0 {
				time.Sleep(mfa.EmailOTPResendInterval)
			}
			f.do(f.b, "", "POST", emailOTPSend, sendBody(prompt.Ticket), 202)
		}
		time.Sleep(mfa.EmailOTPResendInterval)
		w := f.do(f.b, "", "POST", emailOTPSend, sendBody(prompt.Ticket), 429)
		f.code(w, "email_otp_sends_exhausted")
		if got := w.Header().Get("Retry-After"); got != "" {
			f.Fatalf("an exhausted ticket announced Retry-After %q", got)
		}
		if codeMails(mailer) != mfa.EmailOTPSendsPerTicket {
			f.Fatalf("%d codes mailed, want %d", codeMails(mailer), mfa.EmailOTPSendsPerTicket)
		}
		f.do(f.a, "", "POST", "/api/auth/mfa/verify", `{"ticket":"`+prompt.Ticket+`","method":"email_otp","factor_id":"mailbox","code":"`+lastCode(f, mailer)+`"}`, 200)
	})
}

// A store throttle of 29.5 s is announced as 30, never 29.
func TestEmailOTPRetryAfterRoundsUp(t *testing.T) {
	emailOTPWitness(t, "RetryAfterRoundsUp", func(f *policyFixture, _ *recordingMailer) {
		prompt := f.memberChallenge()
		f.do(f.b, "", "POST", emailOTPSend, sendBody(prompt.Ticket), 202)
		time.Sleep(30500 * time.Millisecond)
		w := f.do(f.b, "", "POST", emailOTPSend, sendBody(prompt.Ticket), 429)
		if got := w.Header().Get("Retry-After"); got != "30" {
			f.Fatalf("Retry-After %q, want 30 (29.5 s rounded up)", got)
		}
	})
}

// An administrator moves the member's address between the challenge and
// the send (the credential version advances): the send answers 410, never
// the verify route's 401, and mails nothing.
func TestEmailOTPSendAfterTheMailboxMovedIsGone(t *testing.T) {
	emailOTPWitness(t, "MailboxMoved", func(f *policyFixture, mailer *recordingMailer) {
		prompt := f.memberChallenge()
		r := httptest.NewRequestWithContext(f.Context(), "PATCH", "/api/admin/users/"+f.member.User.ID, bytes.NewBufferString(`{"email":"moved-mfa-member@example.test"}`))
		r.Header.Set("Authorization", "Bearer "+f.admin.AccessToken)
		rec := httptest.NewRecorder()
		f.a.authMiddleware(f.a.mux).ServeHTTP(rec, r)
		if rec.Code != 200 {
			f.Fatalf("the admin address change answered %d", rec.Code)
		}
		w := askSend(f, f.b, prompt.Ticket, "")
		if w.Code != 410 || codeMails(mailer) != 0 {
			f.Fatalf("the send after the mailbox moved answered %d (mails %d), want 410 and none", w.Code, codeMails(mailer))
		}
		f.code(w, "mfa_challenge_gone")
	})
}

// The public route's bucket keys on the client at the login shape: the
// sixth ask of distinct forged tickets from one address is 429.
func TestEmailOTPSendRouteBucketIsTheLoginShape(t *testing.T) {
	emailOTPWitness(t, "RouteBucket", func(f *policyFixture, _ *recordingMailer) {
		for i := range int(loginRouteBucket.burst) {
			if w := askSend(f, f.b, fmt.Sprintf("bucket-%d.forged", i), "198.51.100.7:4242"); w.Code != 410 {
				f.Fatalf("ask %d answered %d, want 410", i+1, w.Code)
			}
		}
		if w := askSend(f, f.b, "bucket-x.forged", "198.51.100.7:4242"); w.Code != 429 {
			f.Fatalf("the sixth ask from one address answered %d, want the route bucket's 429", w.Code)
		}
	})
}

// A sign-in the gate asks a second answer of, where no answer the account
// holds can be offered at the real bound (mfa.MaxFurtherAnswers): the
// member's password was written under an untrusted party
// (org:elsewhere/github), so the gate asks the pair (its trusted link, the
// mailbox), and no sign-in ticket beside a primary carrying no mail asks a
// link. The password route refuses it 403 mfa_policy_not_met with no
// challenge, a status its served document publishes, and mails nothing.
func TestPasswordSignInWithNothingAnswerableIsRefusedPolicyNotMet(t *testing.T) {
	emailOTPWitness(t, "NothingAnswerable", func(f *policyFixture, mailer *recordingMailer) {
		ctx := f.Context()
		store := f.a.authStore()
		u, err := store.GetUser(ctx, f.member.User.ID)
		if err != nil {
			f.Fatal(err)
		}
		link := identity.OIDCLink{UserID: u.ID, Provider: "google", ProviderUserID: "trusted-subject", CreatedAt: time.Now().UTC().Truncate(time.Millisecond)}
		link.Provenance = link.BindLink(mfa.Credential{Version: 1, Anchors: mfa.Anchors{}}, link.CreatedAt)
		if err := store.UpsertOIDCLink(ctx, link); err != nil {
			f.Fatal(err)
		}
		p := u.Provenance.Clone()
		p.RecordLink(link, link.CreatedAt)
		p.Password.Anchors = mfa.Anchors{mfa.ProviderAnchor("elsewhere", "github")}
		if _, err := store.PatchUser(ctx, u.ID, identity.UserPatch{Provenance: p}); err != nil {
			f.Fatal(err)
		}
		w := f.do(f.a, "", "POST", "/api/auth/login", `{"email":"`+policyMemberEmail+`","password":"`+fixturePassword+`"}`, 403)
		f.code(w, "mfa_policy_not_met")
		var body map[string]any
		if json.Unmarshal(w.Body.Bytes(), &body) != nil || body["challenge"] != nil || body["ticket"] != nil {
			f.Fatalf("the refusal carries a challenge: %s", w.Body.String())
		}
		if len(mailer.messages()) != 0 {
			f.Fatal("a code was mailed")
		}
		login := f.a.buildOpenAPI()["paths"].(map[string]any)["/api/auth/login"].(map[string]any)["post"].(map[string]any)
		refusal, _ := login["responses"].(map[string]any)["403"].(map[string]any)
		if text, _ := refusal["description"].(string); !strings.Contains(text, "mfa_policy_not_met") {
			f.Fatalf("the served document's 403 of POST /api/auth/login does not name mfa_policy_not_met: %q", text)
		}
	})
}

// The same refusal on the SSO callback: an SSO-only member signs in through
// a link written under an untrusted party, the gate asks the pair (its
// trusted link, the mailbox), and no sign-in ticket beside a primary
// carrying no mail asks a link. The callback lands on
// sso_error=policy_not_met, opens no session and mails nothing.
func TestSSOSignInWithNothingAnswerableLandsOnPolicyNotMet(t *testing.T) {
	emailOTPWitness(t, "SSONothingAnswerable", func(f *policyFixture, mailer *recordingMailer) {
		ctx := f.Context()
		store := f.a.authStore()
		ext := oidc.ExternalUser{Provider: "testsso", Subject: "untrusted-subject", Email: policyMemberEmail}
		reg := oidc.NewRegistry()
		reg.Register(stubSSO{ext: ext})
		states := oidc.NewMemoryStateStore(time.Minute)
		for _, s := range []*Server{f.a, f.b} {
			s.oidcRegistry, s.oidcStates = reg, states
		}
		u, err := store.GetUser(ctx, f.member.User.ID)
		if err != nil {
			f.Fatal(err)
		}
		p := u.Provenance.Clone()
		for _, l := range []struct {
			provider, subject string
			anchors           mfa.Anchors
		}{{"google", "trusted-subject", mfa.Anchors{}}, {ext.Provider, ext.Subject, mfa.Anchors{mfa.ProviderAnchor("elsewhere", "github")}}} {
			link := identity.OIDCLink{UserID: u.ID, Provider: l.provider, ProviderUserID: l.subject, CreatedAt: time.Now().UTC().Truncate(time.Millisecond)}
			link.Provenance = link.BindLink(mfa.Credential{Version: 1, Anchors: l.anchors}, link.CreatedAt)
			if err := store.UpsertOIDCLink(ctx, link); err != nil {
				f.Fatal(err)
			}
			p.RecordLink(link, link.CreatedAt)
		}
		none := ""
		if _, err := store.PatchUser(ctx, u.ID, identity.UserPatch{Provenance: p, PasswordHash: &none}); err != nil {
			f.Fatal(err)
		}
		start := f.do(f.a, "", "GET", "/api/auth/oidc/testsso/start", "", 302)
		target, err := url.Parse(start.Header().Get("Location"))
		if err != nil || target.Query().Get("state") == "" {
			f.Fatalf("the start redirected to %q", start.Header().Get("Location"))
		}
		r := httptest.NewRequestWithContext(ctx, "GET", "/api/auth/oidc/testsso/callback?code=synthetic&state="+url.QueryEscape(target.Query().Get("state")), nil)
		for _, c := range start.Result().Cookies() {
			r.AddCookie(c)
		}
		w := httptest.NewRecorder()
		f.b.authMiddleware(f.b.mux).ServeHTTP(w, r)
		landing, err := url.Parse(w.Header().Get("Location"))
		if w.Code != 302 || err != nil || landing.Query().Get("sso_error") != ssoErrPolicyNotMet {
			f.Fatalf("the callback answered %d to %q, want sso_error=%s", w.Code, w.Header().Get("Location"), ssoErrPolicyNotMet)
		}
		for _, c := range w.Result().Cookies() {
			if c.Value != "" && c.MaxAge >= 0 && strings.Contains(c.Name, "session") {
				f.Fatalf("the refused callback set %s", c.Name)
			}
		}
		if len(mailer.messages()) != 0 {
			f.Fatal("a code was mailed")
		}
	})
}

// An invited registration is a sign-in: the invitation joins the new
// account to team ty, whose requirement (aal1, the email OTP allowed with
// IdP trust armed) the fresh account meets with its password and its
// mailbox. POST /api/auth/register answers 403 mfa_required with a
// challenge offering the mailbox and opens no session, a status its served
// document publishes; the mailed code then answers the challenge.
func TestInvitedRegistrationAnswersTheSignInChallenge(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mailer := &recordingMailer{}
		f := &policyFixture{T: t, users: identity.NewMemoryStore(), known: true, providers: orgsso.NewMemoryStore(), audit: audit.NewMemoryStore()}
		// Pod a stays open, where the fixture registers its administrator;
		// pod b, which serves the registration, is invite-only.
		pods := 0
		f.a, f.b, _, _ = platformTestPods(t, "", pat.NewMemoryStore(), platformTestConfig{users: f.users, authOnly: true, providers: f.providers, evidence: &f.evidence,
			configure: []func(*auth.Config){func(c *auth.Config) {
				c.Mailer = mailer
				if pods++; pods == 2 {
					c.SignupMode = auth.SignupInviteOnly
				}
			}}})
		ctx := t.Context()
		var err error
		f.admin, err = f.b.authSvc.Login(ctx, fixtureEmail, fixturePassword, "ua", "ip")
		if err != nil {
			t.Fatal(err)
		}
		seedOrg(t, f.a, "oy", "org-y")
		seedTeamInOrg(t, f.a, "ty", "oy")
		seedTeamGrant(t, f.a, f.admin.User.ID, "ty", identity.RoleAdmin)
		seedOrgRow(t, f.a, f.admin.User.ID, "oy", identity.OrgRoleAdmin)
		for _, s := range []*Server{f.a, f.b} {
			s.auditStore = f.audit
			s.authSvc.SetEnforcementObserver(func() (time.Time, time.Time, bool) { return f.claim, f.armed, f.known })
			s.authSvc.SetIdPTrustObserver(func() (time.Time, time.Time, bool) {
				at := time.Now().Add(-time.Minute)
				return at, at, true
			})
			f.armRecords(s)
		}
		const invitee, token = "invitee@example.test", "invited-registration-token"
		if err := f.a.authStore().CreateInvitation(ctx, identity.Invitation{ID: "inv-ty", TeamID: "ty", Email: invitee, Role: identity.RoleMember, OrgRole: identity.OrgRoleMember,
			TokenHash: auth.HashRefreshToken(token), InvitedBy: f.admin.User.ID, CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}
		f.put(policyPlatform, policyAllowEmailOTP)
		f.put(policyY, policyRequireAAL1)
		armStoredRoutes(f)
		w := f.do(f.b, "", "POST", "/api/auth/register", `{"email":"`+invitee+`","password":"`+fixturePassword+`","name":"Invitee","invitation":"`+token+`"}`, 403)
		f.code(w, "mfa_required")
		reply := policyResult[challengeResponse](t, w)
		if reply.Challenge == nil || reply.Challenge.Ticket == "" || !slices.Equal(reply.Challenge.Methods, []mfa.Kind{mfa.KindEmailOTP}) || strings.Contains(w.Body.String(), "access_token") {
			t.Fatalf("the invited registration answered %s", w.Body.String())
		}
		register := f.a.buildOpenAPI()["paths"].(map[string]any)["/api/auth/register"].(map[string]any)["post"].(map[string]any)
		refusal, _ := register["responses"].(map[string]any)["403"].(map[string]any)
		if text, _ := refusal["description"].(string); !strings.Contains(text, "mfa_required") || refusal["content"] == nil {
			t.Fatalf("the served document's 403 of POST /api/auth/register does not carry the challenge: %v", refusal)
		}
		f.do(f.b, "", "POST", emailOTPSend, sendBody(reply.Challenge.Ticket), 202)
		code := mailedDigits.FindString(mailer.messages()[len(mailer.messages())-1].TextBody)
		f.do(f.a, "", "POST", "/api/auth/mfa/verify", `{"ticket":"`+reply.Challenge.Ticket+`","method":"email_otp","factor_id":"mailbox","code":"`+code+`"}`, 200)
	})
}
