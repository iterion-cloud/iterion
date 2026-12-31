package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"slices"
	"strconv"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// publishedStatuses lists the statuses the OpenAPI document publishes for
// POST path.
func publishedStatuses(t *testing.T, path string) map[int]bool {
	t.Helper()
	paths := newCloudWalkServer(t).buildOpenAPI()["paths"].(map[string]any)
	item, _ := paths[path].(map[string]any)
	post, ok := item["post"].(map[string]any)
	if !ok {
		t.Fatalf("the spec does not publish POST %s", path)
	}
	out := map[int]bool{}
	for key := range post["responses"].(map[string]any) {
		status, err := strconv.Atoi(key)
		if err != nil {
			t.Fatalf("POST %s publishes the response key %q", path, key)
		}
		out[status] = true
	}
	return out
}

// contractAsk posts body to path through the whole middleware chain, with
// access as the bearer when set.
func contractAsk(f *policyFixture, s *Server, access, path, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequestWithContext(f.Context(), "POST", path, bytes.NewBufferString(body))
	if access != "" {
		r.Header.Set("Authorization", "Bearer "+access)
	}
	w := httptest.NewRecorder()
	s.authMiddleware(s.mux).ServeHTTP(w, r)
	return w
}

func contractCode(w *httptest.ResponseRecorder) string {
	var body struct {
		Code string `json:"error_code"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	return body.Code
}

// accountEnd is a state an account can reach between a challenge and its
// answer that ends what the challenge was for.
type accountEnd struct {
	name  string
	apply func(*policyFixture)
}

func setMemberStatus(f *policyFixture, status identity.UserStatus) {
	f.Helper()
	u, err := f.users.GetUser(f.Context(), f.member.User.ID)
	if err != nil {
		f.Fatal(err)
	}
	u.Status = status
	if err := f.users.UpdateUser(f.Context(), u); err != nil {
		f.Fatal(err)
	}
}

var accountEnds = []accountEnd{
	{"SessionsRevoked", func(f *policyFixture) {
		if err := f.a.authSvc.RevokeUserSessions(f.Context(), f.member.User.ID); err != nil {
			f.Fatal(err)
		}
	}},
	{"Disabled", func(f *policyFixture) { setMemberStatus(f, identity.UserStatusDisabled) }},
	{"PendingPasswordChange", func(f *policyFixture) { setMemberStatus(f, identity.UserStatusPendingPasswordChange) }},
	// An erasure marks the row erased (its step 3) before it revokes the
	// account's sessions (its step 5): a challenge answered in between reads
	// the mark alone.
	{"MarkedErased", func(f *policyFixture) {
		if _, err := f.users.MarkUserErased(f.Context(), f.member.User.ID); err != nil {
			f.Fatal(err)
		}
	}},
}

// A sign-in challenge whose account's sessions were revoked, or that was
// disabled, erased or set to change its password since, is gone at the
// send route (410 mfa_challenge_gone, nothing mailed) and refused at the
// verify route (401); each status is one the route publishes.
func TestEmailOTPSignInRoutesAnswerAnEndedAccountAsPublished(t *testing.T) {
	sendPublished, verifyPublished := publishedStatuses(t, emailOTPSend), publishedStatuses(t, "/api/auth/mfa/verify")
	for _, end := range accountEnds {
		emailOTPWitness(t, end.name, func(f *policyFixture, mailer *recordingMailer) {
			prompt := f.memberChallenge()
			end.apply(f)
			w := contractAsk(f, f.b, "", emailOTPSend, sendBody(prompt.Ticket))
			if w.Code != 410 || contractCode(w) != "mfa_challenge_gone" || !sendPublished[w.Code] {
				f.Fatalf("the send answered %d %s, want the published 410 mfa_challenge_gone", w.Code, w.Body.String())
			}
			if len(mailer.messages()) != 0 {
				f.Fatal("the send mailed a code for an ended account")
			}
			w = contractAsk(f, f.b, "", "/api/auth/mfa/verify", `{"ticket":"`+prompt.Ticket+`","method":"email_otp","factor_id":"mailbox","code":"12345678"}`)
			if w.Code != 401 || !verifyPublished[w.Code] {
				f.Fatalf("the verify answered %d %s, want the published 401", w.Code, w.Body.String())
			}
		})
	}
}

// The requirement step-up's routes refuse an ended account's bearer before
// the handler (401); each status is one the route publishes.
func TestEmailOTPStepUpRoutesAnswerAnEndedAccountAsPublished(t *testing.T) {
	sendPublished, verifyPublished := publishedStatuses(t, emailOTPStepSend), publishedStatuses(t, "/api/me/mfa/step-up/verify")
	for _, end := range accountEnds {
		emailOTPWitness(t, end.name, func(f *policyFixture, _ *recordingMailer) {
			w := f.do(f.b, f.member.AccessToken, "POST", "/api/auth/me/team/ty", "", 403)
			step := policyResult[stepUpResponse](f.T, w)
			if step.Challenge == nil || !slices.Contains(step.Challenge.Methods, mfa.KindEmailOTP) {
				f.Fatalf("the requirement step-up did not offer the mailbox: %s", w.Body.String())
			}
			end.apply(f)
			w = contractAsk(f, f.b, f.member.AccessToken, emailOTPStepSend, sendBody(step.Challenge.Ticket))
			if w.Code != 401 || !sendPublished[w.Code] {
				f.Fatalf("the step-up send answered %d %s, want the published 401", w.Code, w.Body.String())
			}
			w = contractAsk(f, f.b, f.member.AccessToken, "/api/me/mfa/step-up/verify", `{"ticket":"`+step.Challenge.Ticket+`","method":"email_otp","factor_id":"mailbox","code":"12345678"}`)
			if w.Code != 401 || !verifyPublished[w.Code] {
				f.Fatalf("the step-up verify answered %d %s, want the published 401", w.Code, w.Body.String())
			}
		})
	}
}

// A body the verify routes cannot read is refused with the 400 they
// publish: malformed JSON, a missing ticket or code, a link answer that
// carries a code.
func TestVerifyRoutesPublishTheirBadRequest(t *testing.T) {
	published := map[string]map[int]bool{}
	for _, path := range []string{"/api/auth/mfa/verify", "/api/me/mfa/step-up/verify"} {
		published[path] = publishedStatuses(t, path)
	}
	emailOTPWitness(t, "BadRequest", func(f *policyFixture, _ *recordingMailer) {
		for _, route := range []struct{ path, access string }{{"/api/auth/mfa/verify", ""}, {"/api/me/mfa/step-up/verify", f.member.AccessToken}} {
			published := published[route.path]
			for _, body := range []string{`{"ticket":`, `{"method":"totp","code":"123456"}`, `{"ticket":"a.b","method":"totp"}`, `{"ticket":"a.b","method":"link","factor_id":"x","code":"1"}`} {
				w := contractAsk(f, f.b, route.access, route.path, body)
				if w.Code != 400 || !published[w.Code] {
					f.Fatalf("POST %s %s answered %d %s, want the published 400", route.path, body, w.Code, w.Body.String())
				}
			}
		}
	})
}

// contractAskFrom is contractAsk from the client address addr.
func contractAskFrom(f *policyFixture, s *Server, access, path, body, addr string) *httptest.ResponseRecorder {
	r := httptest.NewRequestWithContext(f.Context(), "POST", path, bytes.NewBufferString(body))
	if access != "" {
		r.Header.Set("Authorization", "Bearer "+access)
	}
	r.RemoteAddr = addr
	w := httptest.NewRecorder()
	s.authMiddleware(s.mux).ServeHTTP(w, r)
	return w
}

// The step-up send's route buckets are the login shape, keyed on the client
// and on the account; the account's bucket is the one every credential
// route of the account shares. Five sends from five addresses spend it: a
// sixth send, the step-up verify and the TOTP enrolment's begin, each from
// a new address, answer 429 with Retry-After and no error_code. Five sends
// from one address spend the client's bucket for another account too.
func TestEmailOTPStepUpSendSharesTheAccountBucket(t *testing.T) {
	emailOTPWitness(t, "AccountBucket", func(f *policyFixture, _ *recordingMailer) {
		for i := range int(loginRouteBucket.burst) {
			if w := contractAskFrom(f, f.b, f.member.AccessToken, emailOTPStepSend, sendBody(fmt.Sprintf("forged-%d.ticket", i)), fmt.Sprintf("198.51.100.%d:4242", i+1)); w.Code != 410 {
				f.Fatalf("send %d answered %d, want 410", i+1, w.Code)
			}
		}
		for i, ask := range []struct{ path, body string }{
			{emailOTPStepSend, sendBody("forged-x.ticket")},
			{"/api/me/mfa/step-up/verify", `{"ticket":"forged.ticket","method":"email_otp","factor_id":"mailbox","code":"12345678"}`},
			{"/api/me/mfa/totp/begin", `{}`},
		} {
			w := contractAskFrom(f, f.b, f.member.AccessToken, ask.path, ask.body, fmt.Sprintf("203.0.113.%d:4242", i+1))
			wait, err := strconv.Atoi(w.Header().Get("Retry-After"))
			if w.Code != 429 || contractCode(w) != "" || err != nil || wait < 1 || wait > 12 {
				f.Fatalf("POST %s after the account's five sends answered %d %s (Retry-After %q), want 429 with Retry-After and no error_code", ask.path, w.Code, w.Body.String(), w.Header().Get("Retry-After"))
			}
		}
	})
	emailOTPWitness(t, "ClientBucket", func(f *policyFixture, _ *recordingMailer) {
		for i := range int(loginRouteBucket.burst) {
			if w := contractAskFrom(f, f.b, f.member.AccessToken, emailOTPStepSend, sendBody(fmt.Sprintf("forged-%d.ticket", i)), "198.51.100.77:4242"); w.Code != 410 {
				f.Fatalf("send %d answered %d, want 410", i+1, w.Code)
			}
		}
		if w := contractAskFrom(f, f.b, f.admin.AccessToken, emailOTPStepSend, sendBody("forged-x.ticket"), "198.51.100.77:4242"); w.Code != 429 || w.Header().Get("Retry-After") == "" {
			f.Fatalf("another account's send from the spent client answered %d (Retry-After %q), want 429", w.Code, w.Header().Get("Retry-After"))
		}
	})
}
