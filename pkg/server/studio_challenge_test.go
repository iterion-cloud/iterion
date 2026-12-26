package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/auth/orgsso"
)

func TestStudioChallengeDocument(t *testing.T) {
	const shell = "<html><head><title>Studio</title></head><body></body></html>"
	const next = "/studio/account?tab=security&from=login"
	const mark = "<script id=\"iterion-sign-in\" type=\"application/json\">"
	prompt := mfa.Prompt{Ticket: "</script><div>", ExpiresAt: time.Now().Add(time.Minute), Methods: []mfa.Kind{mfa.KindPassword}, Factors: []mfa.Choice{{ID: "password", Kind: mfa.KindPassword}}}
	for _, test := range []struct {
		html   string
		status int
	}{{shell, 200}, {"", 503}, {"<html>", 503}} {
		w := httptest.NewRecorder()
		w.Header().Set("Content-Security-Policy", "script-src 'self'")
		serveStudioChallenge(w, fstest.MapFS{"static/index.html": {Data: []byte(test.html)}}, prompt, next)
		if w.Code != test.status || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Referrer-Policy") != "no-referrer" || w.Header().Get("Content-Security-Policy") != "script-src 'self'" || len(w.Result().Cookies()) != 0 || w.Header().Get("Location") != "" {
			t.Fatalf("unsafe callback response, status %d", w.Code)
		}
		doc := w.Body.String()
		if strings.Contains(doc, prompt.Ticket) || strings.Count(doc, mark) != map[int]int{200: 1}[test.status] {
			t.Fatal("missing or unsafe Studio bootstrap")
		}
		if test.status != 200 {
			continue
		}
		_, after, _ := strings.Cut(doc, mark)
		data, _, found := strings.Cut(after, "</script>")
		var block struct {
			Challenge mfa.Prompt
			Next      string
		}
		if !found || json.Unmarshal([]byte(data), &block) != nil || block.Challenge.Ticket != prompt.Ticket || block.Next != next {
			t.Fatal("challenge handoff lost its prompt or destination")
		}
	}
}

func TestStudioNavigation(t *testing.T) {
	for _, tc := range []struct {
		method, accept, mode, dest string
		want                       bool
	}{
		{"GET", "text/html", "", "", true}, {"GET", "text/html,application/xhtml+xml", "navigate", "document", true},
		{"GET", "application/json, text/html;q=0", "", "", false},
		{"GET", "TEXT/HTML;q=0.5", "", "", true},
		{"GET", "text/htmlx", "", "", false},
		{"GET", "application/json", "", "", false}, {"POST", "text/html", "", "", false},
		{"GET", "text/html", "cors", "", false}, {"GET", "text/html", "navigate", "iframe", false},
	} {
		r := httptest.NewRequest(tc.method, "/", nil)
		r.Header.Set("Accept", tc.accept)
		r.Header.Set("Sec-Fetch-Mode", tc.mode)
		r.Header.Set("Sec-Fetch-Dest", tc.dest)
		if studioNavigation(r) != tc.want {
			t.Errorf("wrong document decision %s %s %s %s", tc.method, tc.accept, tc.mode, tc.dest)
		}
	}
}

// W168: an observed capability describes this replica, never the whole
// deployment. Both services see identical credentials and account state.
func TestStudioReplicaReadinessAndReceiptLifetime(t *testing.T) {
	a, b, _ := patPods(t, true)
	login, err := a.authSvc.Login(t.Context(), fixtureEmail, fixturePassword, "ua", "ip")
	if err != nil {
		t.Fatal("login failed")
	}
	for _, s := range []*Server{a, b} {
		r := httptest.NewRequest("GET", "/api/auth/me", nil)
		r.Header.Set("Authorization", "Bearer "+login.AccessToken)
		w := httptest.NewRecorder()
		s.requireAuth(http.HandlerFunc(s.handleMe)).ServeHTTP(w, r)
		var me struct {
			Armed *bool `json:"mfa_records_armed"`
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &me) != nil || me.Armed == nil || *me.Armed != (s == a) {
			t.Fatalf("wrong local records capability, status %d", w.Code)
		}
		w = httptest.NewRecorder()
		s.handleServerInfo(w, httptest.NewRequest("GET", "/api/server/info", nil))
		var info struct {
			Lifetime int64 `json:"credential_act_ttl_ms"`
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &info) != nil || info.Lifetime != auth.DefaultActIDTTL.Milliseconds() {
			t.Fatal("missing effective receipt lifetime")
		}
	}
}

func TestStudioWritePreconditions(t *testing.T) {
	s, _, _ := patPods(t, true)
	login, err := s.authSvc.Login(t.Context(), fixtureEmail, fixturePassword, "ua", "ip")
	if err != nil {
		t.Fatal("login failed")
	}
	id, err := s.signer.Verify(login.AccessToken)
	if err != nil || id.SessionLineage == "" {
		t.Fatal("missing lineage")
	}
	for _, tc := range []struct {
		name, actor, root string
		twice             bool
		want              int
	}{
		{"legacy", "", "", false, 204}, {"bound", id.UserID, id.SessionLineage, false, 204},
		{"other actor", "another", id.SessionLineage, false, 409}, {"other session", id.UserID, "other", false, 409},
		{"ambiguous", id.UserID, id.SessionLineage, true, 409},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest("POST", "/api/me/password", strings.NewReader("{}"))
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Authorization", "Bearer "+login.AccessToken)
			if tc.actor != "" {
				r.Header.Set("X-Iterion-Expected-Actor", tc.actor)
			}
			if tc.root != "" {
				r.Header.Set("X-Iterion-Expected-Lineage", tc.root)
			}
			if tc.twice {
				r.Header.Add("X-Iterion-Expected-Actor", tc.actor)
			}
			w := httptest.NewRecorder()
			dispatched := false
			s.requireAuth(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { dispatched = true; w.WriteHeader(204) })).ServeHTTP(w, r)
			if w.Code != tc.want || dispatched != (tc.want == 204) || (tc.want == 409 && !strings.Contains(w.Body.String(), "session_changed")) {
				t.Fatalf("unexpected dispatch=%t status=%d", dispatched, w.Code)
			}
		})
	}
}

// The state, connector and account are shared across two servers. A
// synthetic exchange keeps provider I/O offline. The org login must
// honor the server's pending tenant, including its provider recheck.
func TestStudioSSOCallback(t *testing.T) {
	for _, tc := range []struct {
		name, accept, tenant string
		want                 int
	}{
		{"global", "text/html", "", 200},
		{"tenant", "text/html", "t1", 200},
		{"disabled", "text/html", "t1", 302},
		{"json", "application/json", "", 403},
		{"wrong browser", "text/html", "", 302},
	} {
		t.Run(tc.name, func(t *testing.T) {
			providers := orgsso.NewMemoryStore()
			a, b, id, _ := platformTestPods(t, "", nil, platformTestConfig{providers: providers})
			for _, pod := range []*Server{a, b} {
				if err := pod.authSvc.ArmRecords(t.Context(), time.Now(), map[string]bool{id.UserID: true}); err != nil {
					t.Fatal("arm test records")
				}
			}
			id = activateAuthenticator(t, a, id)
			ext := oidc.ExternalUser{Provider: "testsso", Subject: "synthetic", Email: fixtureEmail}
			if _, err := a.authSvc.ConnectExternal(t.Context(), ext, id.UserID, id.SessionLineage, id.SessionGeneration); err != nil {
				t.Fatal("connect provider")
			}
			a.oidcStates = oidc.NewMemoryStateStore(time.Minute)
			b.oidcStates = a.oidcStates
			b.oidcRegistry = oidc.NewRegistry()
			b.oidcRegistry.Register(stubSSO{ext: ext})
			b.studioAssets = fstest.MapFS{"static/index.html": {Data: []byte("<html><head></head></html>")}}
			flow := oidc.PendingAuth{Provider: "testsso", State: "once", IssuedAt: time.Now(), NextURL: "/studio/account?tab=security", AgentBinding: "bound", TenantID: tc.tenant}
			if tc.tenant != "" {
				seedTeam(t, a, tc.tenant, "studio")
				flow.OrgProviderID = "org-provider"
				err := providers.Create(t.Context(), orgsso.OrgSSOProvider{Kind: orgsso.KindOIDC, ID: flow.OrgProviderID, TenantID: tc.tenant, Enabled: tc.name != "disabled"})
				if err != nil {
					t.Fatal("provider fixture")
				}
			}
			if err := a.oidcStates.Put(t.Context(), flow); err != nil {
				t.Fatal("state fixture")
			}
			send := func() *httptest.ResponseRecorder {
				r := httptest.NewRequest("GET", "/api/auth/oidc/testsso/callback?state=once&code=ok&tenant=other", nil)
				r.SetPathValue("provider", "testsso")
				r.Header.Set("Accept", tc.accept)
				if tc.name != "wrong browser" {
					r.AddCookie(&http.Cookie{Name: b.authCookieWriteName(oidcAgentBindingCookie), Value: flow.AgentBinding})
				}
				w := httptest.NewRecorder()
				b.handleOIDCCallback(w, r)
				return w
			}
			w := send()
			if w.Code != tc.want {
				t.Fatalf("unexpected callback status %d", w.Code)
			}
			for _, c := range w.Result().Cookies() {
				if c.Value != "" {
					t.Fatal("session issued before MFA")
				}
			}
			if tc.want == 200 && (!strings.Contains(w.Body.String(), "iterion-sign-in") || !strings.Contains(w.Body.String(), flow.NextURL) || w.Header().Get("Cache-Control") != "no-store") {
				t.Fatal("missing document challenge")
			}
			if tc.want == 403 && !strings.Contains(w.Body.String(), "mfa_required") {
				t.Fatal("JSON challenge changed")
			}
			if again := send(); again.Code != 302 || len(again.Result().Cookies()) != 0 {
				t.Fatal("consumed state replayed")
			}
		})
	}
}
