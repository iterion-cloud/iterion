package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/mfatest"
)

const stepUpVerify = "/api/me/mfa/step-up/verify"
const stepUpBegin = "/api/me/mfa/totp/begin"

func stepBody(t *testing.T, p mfa.Prompt, method mfa.Kind, response string) string {
	t.Helper()
	for _, c := range p.Factors {
		if c.Kind == method {
			body, err := json.Marshal(verifyFactorRequest{Ticket: p.Ticket, FactorID: c.ID, Method: method, Code: response})
			if err != nil {
				t.Fatal("cannot encode answer")
			}
			return string(body)
		}
	}
	t.Fatal("wanted method unavailable")
	return ""
}

func stepDenied(f *policyFixture, access string, kind mfa.Kind) mfa.Prompt {
	f.Helper()
	w := f.do(f.a, access, "POST", stepUpBegin, "", 403)
	response := policyResult[stepUpResponse](f.T, w)
	if response.ErrorCode != "step_up_required" || response.RequiredProof == "" || response.Category != mfa.AccountSecurity ||
		response.ActID == "" || response.ActID != w.Header().Get("Idempotency-Key") || response.MaximumAgeSeconds != 900 ||
		response.Scope != mfa.AccountScope() || response.Challenge == nil || !slices.Contains(response.Challenge.Methods, kind) ||
		len(w.Result().Cookies()) != 0 || w.Header().Get("Cache-Control") != "no-store" {
		f.Fatal("step-up response lost action, destination, freshness, choices or cache protection")
	}
	return *response.Challenge
}

func TestStepUpTransport(t *testing.T) {
	accountMinimumTransport(t)
	migratedProviderCases(t, true)
	for _, name := range []string{"W114/ConsumeOnce", "W2208/ReplacedCopy", "Password"} {
		policyWitness(t, name, func(f *policyFixture) {
			method, answer := mfa.KindPassword, func() string { return fixturePassword }
			if name != "Password" {
				options := f.enroll(false)
				method, answer = mfa.KindTOTP, options.totp
				if name == "W114/ConsumeOnce" {
					method, answer = mfa.KindRecovery, func() string { return options.recovery }
				}
			}
			time.Sleep(16 * time.Minute)
			rotated, err := f.b.authSvc.Refresh(f.Context(), f.member.RefreshToken, "ua", "ip")
			if err != nil {
				f.Fatal("fixture cannot renew")
			}
			access := rotated.AccessToken
			p := stepDenied(f, access, method)
			body := stepBody(f.T, p, method, answer())
			f.do(f.b, "", "POST", stepUpVerify, body, 401)
			f.do(f.b, "", "POST", "/api/auth/mfa/verify", body, 401)
			f.do(f.b, access, "POST", stepUpVerify, body, 403, "Origin", "https://unrelated.example")
			r := httptest.NewRequestWithContext(f.Context(), "POST", stepUpVerify, strings.NewReader(body))
			r.Header.Set("Authorization", "Bearer "+access)
			r.ContentLength = defaultBodyBytes + 1
			tooLarge := httptest.NewRecorder()
			f.a.authMiddleware(f.a.mux).ServeHTTP(tooLarge, r)
			if tooLarge.Code != http.StatusRequestEntityTooLarge {
				f.Fatal("no request limit")
			}
			w := f.do(f.b, access, "POST", stepUpVerify, body, 200)
			reply := policyResult[AuthSessionResponse](f.T, w)
			me := policyResult[AuthMeResponse](f.T, f.do(f.a, reply.AccessToken, "GET", "/api/auth/me", "", 200))
			if reply.SessionLineage == "" || reply.SessionLineage != me.SessionLineage || reply.ActID == "" || reply.ActID != w.Header().Get("Idempotency-Key") || reply.AccessToken == "" || reply.User.ID != f.member.User.ID || reply.Restricted || len(w.Result().Cookies()) != 2 || w.Header().Get("Cache-Control") != "no-store" {
				f.Fatal("missing or wrong replacement session")
			}
			f.do(f.a, access, "GET", "/api/auth/me", "", 401)
			f.do(f.b, access, "POST", stepUpBegin, "", 401)
			f.do(f.a, reply.AccessToken, "POST", stepUpVerify, body, 401)
			f.do(f.a, reply.AccessToken, "POST", stepUpBegin, "", 200)
			if method == mfa.KindRecovery {
				initial, err := f.b.authSvc.Login(f.Context(), policyMemberEmail, fixturePassword, "ua", "ip")
				newPrompt := f.pending(initial, err)
				f.do(f.a, "", "POST", "/api/auth/mfa/verify", stepBody(f.T, newPrompt, method, answer()), 401)
			}
		})
	}
	policyWitness(t, "OIDC", stepProviderTransport)
	// TestPolicyWriterStamp exercises the sealed factor from either side
	// of the same boundary. Here the password is written by a slice-3
	// process while the old provider still has an authenticated session.
	for _, late := range []bool{false, true} {
		name := "early"
		if late {
			name = "late"
		}
		policyWitness(t, "W305/PreviousWriter/"+name, func(f *policyFixture) {
			ctx := f.Context()
			f.arm()
			time.Sleep(6 * time.Minute)
			claim := time.Now()
			row, err := f.a.authStore().GetUser(ctx, f.member.User.ID)
			if err != nil {
				f.Fatal(err)
			}
			p := row.Provenance.Clone()
			p.PasswordStamp.Steps = []string{mfa.RecordsStep, mfa.EnforcementStep}
			p.PasswordStamp.At = claim.Add(-6 * time.Minute)
			if late {
				p.PasswordStamp.At = claim.Add(time.Second)
			}
			time.Sleep(time.Second)
			if _, err = f.a.authStore().PatchUser(ctx, row.ID, identity.UserPatch{Provenance: p}); err != nil {
				f.Fatal(err)
			}
			for _, s := range []*Server{f.a, f.b} {
				s.authSvc.SetStepUpObserver(func() (time.Time, time.Time, bool) { return claim, claim, true })
			}
			login, err := f.b.authSvc.Login(ctx, policyMemberEmail, fixturePassword, "ua", "ip")
			if err != nil {
				f.Fatal("previous writer sign-in failed")
			}
			f.do(f.a, login.AccessToken, "GET", policyMe, "", 200)
			after, err := f.a.authStore().GetUser(ctx, row.ID)
			if err != nil || after.Provenance.Password.Anchors.Contains(mfa.Mail) != late {
				f.Fatal("prior writer password cap did not follow claim")
			}
		})
	}
}

type reauthConnector struct {
	stubSSO
	age       time.Duration
	exchanges int
}

func (c *reauthConnector) AuthorizeFreshURL(ctx context.Context, redirect, state, verifier string, age time.Duration) (string, error) {
	c.age = age
	return c.AuthorizeURL(ctx, redirect, state, verifier)
}
func (c *reauthConnector) ExchangeCode(context.Context, string, string, string) (oidc.ExternalUser, error) {
	c.exchanges++
	return c.ext, nil
}

func stepProviderTransport(f *policyFixture) {
	f.Helper()
	c := &reauthConnector{stubSSO: stubSSO{ext: oidc.ExternalUser{Provider: "testsso", Subject: "step-subject", Email: "oidc-step@example.test", AuthTime: time.Now().Add(-time.Hour)}}}
	f.a.oidcRegistry = oidc.NewRegistry()
	f.a.oidcRegistry.Register(c)
	f.b.oidcRegistry = f.a.oidcRegistry
	f.a.oidcStates = oidc.NewMemoryStateStore(time.Minute)
	f.b.oidcStates = f.a.oidcStates
	login, err := f.a.authSvc.LoginWithExternal(f.Context(), c.ext, "ua", "ip")
	if err != nil {
		f.Fatal("fixture cannot sign in")
	}
	prompt := stepDenied(f, login.AccessToken, mfa.KindLink)
	request := stepBody(f.T, prompt, mfa.KindLink, "")
	c.ext.AuthTime = time.Now()
	begin := func() *httptest.ResponseRecorder {
		w := f.do(f.b, login.AccessToken, "POST", stepUpVerify, request, 200)
		if len(w.Result().Cookies()) != 1 || c.age != 15*time.Minute {
			f.Fatal("provider request did not bind browser and proof age")
		}
		return w
	}
	callback := func(start *httptest.ResponseRecorder, access string) *httptest.ResponseRecorder {
		v := policyResult[linkAuthorization](f.T, start)
		uri, err := url.Parse(v.URL)
		if err != nil || uri.Query().Get("state") == "" {
			f.Fatal("missing authorization handoff")
		}
		req := httptest.NewRequestWithContext(f.Context(), "GET", "/api/auth/oidc/testsso/callback?code=example&state="+url.QueryEscape(uri.Query().Get("state")), nil)
		req.AddCookie(start.Result().Cookies()[0])
		req.AddCookie(&http.Cookie{Name: authCookieName, Value: access})
		w := httptest.NewRecorder()
		f.a.authMiddleware(f.a.mux).ServeHTTP(w, req)
		return w
	}
	if w := callback(begin(), f.member.AccessToken); w.Code != 302 || c.exchanges != 0 {
		f.Fatal("OIDC exchanged for a changed browser session")
	}
	pending := begin()
	w := callback(pending, login.AccessToken)
	if w.Code != 302 || c.exchanges != 1 || w.Header().Get("Cache-Control") != "no-store" {
		f.Fatal("missing callback or cache guard")
	}
	var next string
	for _, ck := range w.Result().Cookies() {
		if ck.Name == authCookieName {
			next = ck.Value
		}
	}
	if next == "" {
		f.Fatal("no successor cookie")
	}
	f.do(f.b, login.AccessToken, "GET", "/api/auth/me", "", 401)
	f.do(f.b, next, "POST", stepUpBegin, "", 200)
	if w = callback(pending, next); w.Code != 302 || c.exchanges != 1 {
		f.Fatal("provider state reused")
	}
}

func accountMinimumTransport(t *testing.T) {
	for _, name := range []string{"W82/AccountMinimum", "W99/StrongestAge"} {
		policyWitness(t, name, func(f *policyFixture) {
			f.selectTeam("ty")
			// Y holds the account to AAL2 in the model. The user already
			// has a TOTP and will prove it again to enroll a second one.
			answers := f.enroll(false)
			age, want := 10*time.Minute, 300
			if name == "W82/AccountMinimum" {
				f.put(policyOrg, `{"roles":{"org:member":{"required":true,"minimum":"aal2"}},"totp_algorithms":["SHA512"],"categories":{"account_security":{"max_age_seconds":300}}}`)
			} else {
				age, want = 12*time.Minute, 600
				f.put(policyOrg, `{"roles":{"org:member":{"required":true,"minimum":"aal2"}},"categories":{"account_security":{"max_age_seconds":900}}}`)
				f.put(policyPlatform, `{"categories":{"account_security":{"max_age_seconds":600}}}`)
			}
			armStoredRoutes(f)
			time.Sleep(time.Minute)
			login := f.signIn("ty", mfa.KindTOTP, answers.totp(), false)
			time.Sleep(age)
			stale := policyResult[stepUpResponse](f.T, f.do(f.b, login.AccessToken, "POST", stepUpBegin, "", 403))
			if stale.ErrorCode != "step_up_required" || stale.Category != mfa.AccountSecurity ||
				stale.Scope != mfa.AccountScope() || int(stale.MaximumAgeSeconds) != want || stale.Challenge == nil {
				f.Fatal("account enrollment did not use the tightest freshness limit")
			}
			if name != "W82/AccountMinimum" {
				return
			}
			proof := stepBody(f.T, *stale.Challenge, mfa.KindTOTP, answers.totp())
			fresh := policyResult[AuthSessionResponse](f.T, f.do(f.a, login.AccessToken, "POST", stepUpVerify, proof, 200))
			count := func(want int) {
				rows := policyResult[factorListResponse](f.T, f.do(f.a, fresh.AccessToken, "GET", "/api/me/mfa", "", 200))
				n := 0
				for _, row := range rows.Factors {
					if row.Method == mfa.KindTOTP {
						if row.Algorithm != mfa.SHA512 {
							f.Fatal("disallowed factor committed")
						}
						n++
					}
				}
				if n != want {
					f.Fatal("wrong number of enrolled authenticators")
				}
			}
			count(1)
			for _, legacy := range []bool{true, false} {
				e := policyResult[beginFactorResponse](f.T, f.do(f.a, fresh.AccessToken, "POST", stepUpBegin, "", 200))
				code, status := mfatest.Code, http.StatusOK
				if legacy {
					code, status = mfatest.LegacyCode, http.StatusForbidden
				}
				body, err := json.Marshal(enrollFactorRequest{ID: e.ID, Ticket: e.Ticket, Code: code(f.T, e.URI, time.Now())})
				if err != nil {
					f.Fatal("cannot encode enrollment")
				}
				w := f.do(f.b, fresh.AccessToken, "POST", "/api/me/mfa/totp/finish", string(body), status)
				if legacy {
					f.code(w, "mfa_policy_not_met")
					count(1)
					continue
				}
				reply := policyResult[factorResponse](f.T, w)
				if reply.Legacy || !reply.Done || reply.Replayed {
					f.Fatal("allowed algorithm did not complete enrollment")
				}
				count(2)
			}
		})
	}
}
