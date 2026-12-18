package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/mfaclient"
	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/desktopsso"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

func mailResetWithLinkedIdentity(t *testing.T) (*Server, *Server, auth.Identity) {
	t.Helper()
	return linkedIdentityPods(t, platformTestConfig{})
}
func linkedIdentityPods(t *testing.T, options platformTestConfig) (*Server, *Server, auth.Identity) {
	t.Helper()
	a, b, id, _ := platformTestPods(t, "", nil, options)
	ctx := t.Context()
	ext := oidc.ExternalUser{Provider: "testsso", Subject: "synthetic", Email: fixtureEmail}
	reg := oidc.NewRegistry()
	reg.Register(stubSSO{ext: ext})
	states := oidc.NewMemoryStateStore(time.Minute)
	for _, pod := range []*Server{a, b} {
		pod.oidcRegistry, pod.oidcStates = reg, states
	}
	_, err := a.authSvc.ConnectExternal(ctx, ext, id.UserID, id.SessionLineage, id.SessionGeneration)
	if err != nil {
		t.Fatal(err)
	}
	u, err := a.authStore().GetUser(ctx, id.UserID)
	if err != nil {
		t.Fatal(err)
	}
	p := u.Provenance.Clone()
	p.Sticky = true
	p.Password.Anchors = mfa.Anchors{mfa.Mail}
	_, err = b.authStore().PatchUser(ctx, id.UserID, identity.UserPatch{Provenance: p})
	if err != nil {
		t.Fatal(err)
	}
	return a, b, id
}

func TestMailResetBrowserLinkAnswer(t *testing.T) {
	a, b, _ := mailResetWithLinkedIdentity(t)
	ctx := t.Context()
	_, err := a.authSvc.Login(ctx, fixtureEmail, fixturePassword, "ua", "ip")
	var c *auth.ChallengeError
	if !errors.As(err, &c) || len(c.Prompt.Factors) != 1 || c.Prompt.Factors[0].Kind != mfa.KindLink {
		t.Fatal("missing independent primary")
	}
	body, err := json.Marshal(verifyFactorRequest{Next: "/studio/account?tab=security", Ticket: c.Prompt.Ticket, Method: mfa.KindLink, FactorID: c.Prompt.Factors[0].ID})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/auth/mfa/verify", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	a.handleVerifyFactor(w, req)
	var start struct {
		URL string `json:"authorize_url"`
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &start) != nil || strings.Contains(start.URL, c.Prompt.Ticket) {
		t.Fatalf("invalid OIDC start, status %d", w.Code)
	}
	target, err := url.Parse(start.URL)
	if err != nil || target.Query().Get("state") == "" {
		t.Fatal("missing state")
	}
	cookies := w.Result().Cookies()
	if len(cookies) != 1 || !cookies[0].HttpOnly || cookies[0].Name != a.authCookieWriteName(oidcAgentBindingCookie) {
		t.Fatal("expected browser binding only")
	}
	callback := func() *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/auth/oidc/testsso/callback?code=synthetic&"+target.RawQuery, nil)
		r.SetPathValue("provider", "testsso")
		r.AddCookie(cookies[0])
		got := httptest.NewRecorder()
		b.handleOIDCCallback(got, r)
		return got
	}
	reply := callback()
	if reply.Code != http.StatusFound || len(reply.Result().Cookies()) < 3 {
		t.Fatalf("no session on second pod, status %d", reply.Code)
	}
	if reply.Header().Get("Location") != "/studio/account?tab=security" {
		t.Error("linked sign-in lost the browser destination")
	}
	if len(callback().Result().Cookies()) != 0 {
		t.Fatal("consumed state issued a cookie")
	}
}

func TestMailResetNativeLinkAnswer(t *testing.T) {
	a, b, id := mailResetWithLinkedIdentity(t)
	shared := desktopsso.NewMemoryStore(time.Minute)
	a.desktopTickets, b.desktopTickets = shared, shared
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	// Login and exchange go to one replica. The simulated system browser
	// returns the provider's state to another, with no browser session.
	api := httptest.NewServer(a.authMiddleware(a.mux))
	defer api.Close()
	hc := api.Client()
	form, _ := json.Marshal(map[string]string{"email": fixtureEmail, "password": fixturePassword})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, api.URL+"/api/auth/login", bytes.NewReader(form))
	if err != nil {
		t.Fatal("login request")
	}
	req.Header.Set("Content-Type", "application/json")
	login, err := hc.Do(req)
	if err != nil {
		t.Fatal("login failed")
	}
	var challengeBody bytes.Buffer
	_, err = challengeBody.ReadFrom(login.Body)
	login.Body.Close()
	if err != nil {
		t.Fatal("could not read login result")
	}
	challenge, err := mfaclient.Required(login.StatusCode, challengeBody.Bytes())
	if err != nil || challenge == nil || len(challenge.Factors) != 1 || challenge.Factors[0].Kind != "link" {
		t.Fatalf("no native linked identity choice, HTTP %d", login.StatusCode)
	}
	if _, err = challenge.Answer(0, "unexpected"); err == nil {
		t.Fatal("link choice accepted a code")
	}
	open := func(link string) error {
		target, err := url.Parse(link)
		if err != nil || target.Query().Get("state") == "" || strings.Contains(link, challenge.Ticket) {
			t.Fatal("wrong authorization URL")
		}
		callback := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/auth/oidc/testsso/callback?code=synthetic&"+target.RawQuery, nil)
		callback.SetPathValue("provider", "testsso")
		recorder := httptest.NewRecorder()
		b.handleOIDCCallback(recorder, callback)
		if recorder.Code != http.StatusFound || len(recorder.Result().Cookies()) != 0 {
			t.Fatal("expected a redirect without a browser session")
		}
		loc, err := url.Parse(recorder.Header().Get("Location"))
		if err != nil || loc.Scheme != "http" || loc.Hostname() != "127.0.0.1" || loc.Query().Get("ticket") == "" || len(loc.Query()) != 1 {
			t.Fatal("expected a loopback ticket")
		}
		r, err := http.NewRequestWithContext(ctx, http.MethodGet, loc.String(), nil)
		if err != nil {
			t.Fatal("invalid loopback request")
		}
		out, err := hc.Do(r)
		if err != nil {
			t.Fatal("loopback failed")
		}
		out.Body.Close()
		if out.StatusCode != http.StatusOK {
			t.Fatal("loopback refused the ticket")
		}
		return nil
	}
	ticket, err := challenge.LinkTicket(ctx, hc, api.URL+mfaclient.VerifyPath, 0, open)
	if err != nil {
		t.Fatal("native SSO failed")
	}
	exchange := func() *httptest.ResponseRecorder {
		payload, _ := json.Marshal(desktopExchangeReq{Ticket: ticket})
		r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/auth/desktop/exchange", bytes.NewReader(payload))
		r.Header.Set("Content-Type", "application/json")
		recorder := httptest.NewRecorder()
		a.authMiddleware(a.mux).ServeHTTP(recorder, r)
		return recorder
	}
	out := exchange()
	var session AuthSessionResponse
	if out.Code != http.StatusOK || json.Unmarshal(out.Body.Bytes(), &session) != nil || session.User.ID != id.UserID || session.AccessToken == "" || session.Restricted {
		t.Fatalf("no native login on the original user, HTTP %d", out.Code)
	}
	if again := exchange(); again.Code != http.StatusUnauthorized {
		t.Fatalf("expected single-use exchange, HTTP %d", again.Code)
	}
}
