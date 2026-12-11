package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/connection"
	"github.com/iterion-cloud/iterion/pkg/forge"
)

// serveGitLabTokenSelf answers GitLab's token introspection the way an
// access token made for iterion does: scope api, an expiry, active. Fake
// GitLabs that a pat connect or replacement rides register it.
func serveGitLabTokenSelf(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v4/personal_access_tokens/self", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"scopes": []string{"api"}, "expires_at": time.Now().AddDate(0, 6, 0).Format("2006-01-02"),
			"active": true, "revoked": false,
		})
	})
}

// fakeGitHubPAT is a GitHub Enterprise whose /user accepts every bearer and
// answers with the token-fact headers the test sets, counting the requests
// so a test proves a refused token never left iterion.
type fakeGitHubPAT struct {
	mu       sync.Mutex
	scopes   *string // X-OAuth-Scopes; nil = absent
	expires  string  // GitHub-Authentication-Token-Expiration; "" = absent
	requests int
}

func (f *fakeGitHubPAT) server() *httptest.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v3/user", func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.requests++
		if f.scopes != nil {
			w.Header().Set("X-OAuth-Scopes", *f.scopes)
		}
		if f.expires != "" {
			w.Header().Set("GitHub-Authentication-Token-Expiration", f.expires)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": 42, "login": "octo-bot"})
	})
	return httptest.NewServer(mux)
}

func (f *fakeGitHubPAT) seen() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests
}

func githubExpiry(d time.Duration) string {
	return time.Now().Add(d).UTC().Format("2006-01-02 15:04:05 MST")
}

func connectPAT(t *testing.T, s *Server, provider, baseURL, token string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	s.handleConnectForge(w, forgeReq(superAdminCtx(), "POST", "/api/teams/t1/forge/connections",
		`{"provider":"`+provider+`","mode":"pat","forge_base_url":"`+baseURL+`","pat":"`+token+`"}`, "t1"))
	return w
}

func storedConnections(t *testing.T, s *Server) []forge.Connection {
	t.Helper()
	conns, err := s.forgeConnections.ListByTenant(context.Background(), "t1")
	if err != nil {
		t.Fatal(err)
	}
	return conns
}

// assertPATRefused checks a refusal: 400, the remedy named, the token never
// echoed, nothing stored, and — for a refusal by shape — no request sent.
func assertPATRefused(t *testing.T, s *Server, w *httptest.ResponseRecorder, token, want string) {
	t.Helper()
	if w.Code != http.StatusBadRequest {
		t.Fatalf("code=%d, want 400; body=%s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if !strings.Contains(body, want) {
		t.Fatalf("the refusal does not say %q: %s", want, body)
	}
	if !strings.Contains(body, "fine-grained personal access token") || !strings.Contains(body, "mode=app") {
		t.Fatalf("the refusal does not name the remedy: %s", body)
	}
	if strings.Contains(body, token) {
		t.Fatal("the refusal echoes the token")
	}
	if n := len(storedConnections(t, s)); n != 0 {
		t.Fatalf("%d connection(s) stored for a refused token", n)
	}
}

// The shape refusals hold under every provider: a GitHub pat connect is
// refused for its mode first (TestConnectForgePAT_AGitHubPATConnectIsRefusedWhateverItsToken),
// so the person-reach and installation kinds are proven on a GitLab connect,
// where only their shape refuses them before the token leaves iterion.
func TestConnectForgePAT_RefusesAGitHubOAuthUserToken(t *testing.T) {
	gh := &fakeGitHubPAT{expires: githubExpiry(24 * time.Hour)}
	srv := gh.server()
	defer srv.Close()
	s := newForgeTestServer(t)
	const token = "gho_16C7e42F292c6912E7710c838347Ae178B4a"
	w := connectPAT(t, s, "gitlab", srv.URL, token)
	assertPATRefused(t, s, w, token, "GitHub OAuth user token")
	if n := gh.seen(); n != 0 {
		t.Fatalf("the refused token reached the forge (%d request(s))", n)
	}
}

func TestConnectForgePAT_RefusesAGitHubAppUserToken(t *testing.T) {
	gh := &fakeGitHubPAT{expires: githubExpiry(8 * time.Hour)}
	srv := gh.server()
	defer srv.Close()
	s := newForgeTestServer(t)
	const token = "ghu_16C7e42F292c6912E7710c838347Ae178B4a"
	w := connectPAT(t, s, "gitlab", srv.URL, token)
	assertPATRefused(t, s, w, token, "GitHub App user-to-server token")
	if n := gh.seen(); n != 0 {
		t.Fatalf("the refused token reached the forge (%d request(s))", n)
	}
}

// assertInstallationTokenRefused checks the refusal of a GitHub App
// installation token: 400, the token kind and the App-mode remedy named,
// the token never echoed.
func assertInstallationTokenRefused(t *testing.T, w *httptest.ResponseRecorder, token string) {
	t.Helper()
	if w.Code != http.StatusBadRequest {
		t.Fatalf("code=%d, want 400; body=%s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if !strings.Contains(body, "GitHub App installation token") || !strings.Contains(body, "mode=app") {
		t.Fatalf("the refusal does not name the token kind and the App-mode remedy: %s", body)
	}
	if strings.Contains(body, token) {
		t.Fatal("the refusal echoes the token")
	}
}

// An installation token passes every fact the forge reports — it expires
// and carries no classic scopes — so only its shape refuses it.
func TestConnectForgePAT_RefusesAGitHubAppInstallationToken(t *testing.T) {
	gh := &fakeGitHubPAT{expires: githubExpiry(time.Hour)}
	srv := gh.server()
	defer srv.Close()
	s := newForgeTestServer(t)
	const token = "ghs_16C7e42F292c6912E7710c838347Ae178B4a"
	w := connectPAT(t, s, "gitlab", srv.URL, token)
	assertInstallationTokenRefused(t, w, token)
	if n := len(storedConnections(t, s)); n != 0 {
		t.Fatalf("%d connection(s) stored for a refused token", n)
	}
	if n := gh.seen(); n != 0 {
		t.Fatalf("the refused token reached the forge (%d request(s))", n)
	}
}

// A GitHub pat connect is refused for its mode, whatever its token: even a
// fine-grained token that expires, which the token policy alone admits, is
// not stored, and never leaves iterion.
func TestConnectForgePAT_AGitHubPATConnectIsRefusedWhateverItsToken(t *testing.T) {
	gh := &fakeGitHubPAT{expires: githubExpiry(90 * 24 * time.Hour)}
	srv := gh.server()
	defer srv.Close()
	s := newForgeTestServer(t)
	const token = "github_pat_11ABCDEFG0123456789_abcdefghijklmnopqrstuvwxyz"
	w := connectPAT(t, s, "github", srv.URL, token)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("code=%d, want 400; body=%s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if !strings.Contains(body, "personal access token connection is refused") || !strings.Contains(body, "mode=app") {
		t.Fatalf("the refusal does not name the mode and the App-mode remedy: %s", body)
	}
	if strings.Contains(body, token) {
		t.Fatal("the refusal echoes the token")
	}
	if n := len(storedConnections(t, s)); n != 0 {
		t.Fatalf("%d connection(s) stored for a refused GitHub pat connect", n)
	}
	if n := gh.seen(); n != 0 {
		t.Fatalf("the refused token reached the forge (%d request(s))", n)
	}
}

// replaceGitHubPAT seeds an existing GitHub pat connection on the fake and
// replaces its token through PATCH pat.
func replaceGitHubPAT(t *testing.T, gh *fakeGitHubPAT, token string) (*forgeRouteFixture, int, string) {
	t.Helper()
	srv := gh.server()
	t.Cleanup(srv.Close)
	f := newForgeRouteFixture(t)
	seedStoredPAT(t, f, "c-gh", forge.ProviderGitHub, srv.URL, "ghp_06C7e42F292c6912E7710c838347Ae178B4a")
	code, _, body := f.call(t, http.MethodPatch, "/api/teams/ta/forge/connections/c-gh", f.user.AccessToken, `{"pat":"`+token+`"}`)
	return f, code, body
}

// The positive control of the GitHub token facts, on the replacement of an
// existing GitHub pat connection: a fine-grained token that expires is
// stored.
func TestForgeConnectionReplaceToken_AcceptsAnExpiringFineGrainedGitHubToken(t *testing.T) {
	const token = "github_pat_11ABCDEFG0123456789_abcdefghijklmnopqrstuvwxyz"
	f, code, body := replaceGitHubPAT(t, &fakeGitHubPAT{expires: githubExpiry(90 * 24 * time.Hour)}, token)
	if code != http.StatusOK {
		t.Fatalf("code=%d body=%s", code, body)
	}
	if got := storedGitHubPAT(t, f); got != token {
		t.Fatal("the accepted replacement was not stored")
	}
}

// The facts the forge answers decide on a GitHub replacement: a classic
// token that never expires is refused even though its scopes are fine, and
// the stored token stays.
func TestForgeConnectionReplaceToken_RefusesANeverExpiringClassicGitHubToken(t *testing.T) {
	scopes := "repo, workflow"
	const token = "ghp_16C7e42F292c6912E7710c838347Ae178B4a"
	f, code, body := replaceGitHubPAT(t, &fakeGitHubPAT{scopes: &scopes}, token)
	if code != http.StatusBadRequest || !strings.Contains(body, "never expires") {
		t.Fatalf("code=%d body=%s, want 400 naming the missing expiry", code, body)
	}
	if strings.Contains(body, token) {
		t.Fatal("the refusal echoes the token")
	}
	if got := storedGitHubPAT(t, f); got != "ghp_06C7e42F292c6912E7710c838347Ae178B4a" {
		t.Fatal("the connection's stored token changed on a refused replacement")
	}
}

// storedGitHubPAT opens the token replaceGitHubPAT's connection holds.
func storedGitHubPAT(t *testing.T, f *forgeRouteFixture) string {
	t.Helper()
	got, err := f.s.forgeConnections.Get(context.Background(), "ta", "c-gh")
	if err != nil {
		t.Fatal(err)
	}
	tok, err := connection.ForgeAdminToken(context.Background(), f.s.credentialUses(), f.s.sealer, got)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func newPATRotateGitLab(users map[string]map[string]any) (*patRotateGitLab, *httptest.Server) {
	gl := &patRotateGitLab{users: users}
	return gl, gl.server()
}

func TestForgeConnectionReplaceToken_RefusesAGitHubOAuthUserToken(t *testing.T) {
	const token = "gho_16C7e42F292c6912E7710c838347Ae178B4a"
	gl, srv := newPATRotateGitLab(map[string]map[string]any{
		"glpat-old": {"id": 7, "username": "botuser"},
		// The forge would accept it as the same account: only the shape
		// check stands between this token and the stored connection.
		token: {"id": 7, "username": "botuser"},
	})
	defer srv.Close()
	s := newForgeTestServer(t)
	conn := seedPATConnectionWithRepo(t, s, srv.URL, "glpat-old")

	w := patchConnection(t, s, conn.ID, `{"pat":"`+token+`"}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("code=%d, want 400; body=%s", w.Code, w.Body.String())
	}
	if body := w.Body.String(); !strings.Contains(body, "GitHub OAuth user token") || strings.Contains(body, token) {
		t.Fatalf("the refusal does not name the token kind, or echoes the token: %s", body)
	}
	got, err := s.forgeConnections.Get(context.Background(), conn.TenantID, conn.ID)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := connection.ForgeAdminToken(context.Background(), s.credentialUses(), s.sealer, got)
	if err != nil {
		t.Fatal(err)
	}
	if stored != "glpat-old" {
		t.Fatal("the connection's stored token changed on a refused replacement")
	}
	if got := managedSecretPlaintext(t, s, conn.ManagedSecretID); got != "glpat-old" {
		t.Fatal("the managed secret changed on a refused replacement")
	}
	gl.mu.Lock()
	defer gl.mu.Unlock()
	for _, seen := range gl.whoamiSeen {
		if seen == token {
			t.Fatal("the refused token reached the forge")
		}
	}
}

func TestForgeConnectionReplaceToken_RefusesAGitHubAppInstallationToken(t *testing.T) {
	const token = "ghs_16C7e42F292c6912E7710c838347Ae178B4a"
	gl, srv := newPATRotateGitLab(map[string]map[string]any{
		"glpat-old": {"id": 7, "username": "botuser"},
		// The forge would accept it as the same account, expiring, scope
		// api: only the shape check stands between this token and the
		// stored connection.
		token: {"id": 7, "username": "botuser"},
	})
	defer srv.Close()
	s := newForgeTestServer(t)
	conn := seedPATConnectionWithRepo(t, s, srv.URL, "glpat-old")

	w := patchConnection(t, s, conn.ID, `{"pat":"`+token+`"}`)
	assertInstallationTokenRefused(t, w, token)
	if got := managedSecretPlaintext(t, s, conn.ManagedSecretID); got != "glpat-old" {
		t.Fatal("the managed secret changed on a refused replacement")
	}
	gl.mu.Lock()
	defer gl.mu.Unlock()
	for _, seen := range gl.whoamiSeen {
		if seen == token {
			t.Fatal("the refused token reached the forge")
		}
	}
}

// A replacement is vetted on the forge's facts too: a GitLab token that
// never expires is refused and the old token stays.
func TestForgeConnectionReplaceToken_RefusesANeverExpiringToken(t *testing.T) {
	gl, srv := newPATRotateGitLab(map[string]map[string]any{
		"glpat-old":     {"id": 7, "username": "botuser"},
		"glpat-forever": {"id": 7, "username": "botuser"},
	})
	gl.mu.Lock()
	gl.selfFor = map[string]map[string]any{
		"glpat-forever": {"scopes": []string{"api"}, "expires_at": nil, "active": true, "revoked": false},
	}
	gl.mu.Unlock()
	defer srv.Close()
	s := newForgeTestServer(t)
	conn := seedPATConnectionWithRepo(t, s, srv.URL, "glpat-old")

	w := patchConnection(t, s, conn.ID, `{"pat":"glpat-forever"}`)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "never expires") {
		t.Fatalf("code=%d body=%s, want 400 naming the missing expiry", w.Code, w.Body.String())
	}
	if got := managedSecretPlaintext(t, s, conn.ManagedSecretID); got != "glpat-old" {
		t.Fatal("the managed secret changed on a refused replacement")
	}
}

// A GitLab OAuth access token pasted as a pat is not an access token the
// forge can describe: refused, with the remedy.
func TestConnectForgePAT_RefusesAGitLabTokenTheForgeCannotDescribe(t *testing.T) {
	gl, srv := newPATRotateGitLab(map[string]map[string]any{
		"oauth-access-token": {"id": 7, "username": "jo"},
	})
	gl.mu.Lock()
	gl.selfFor = map[string]map[string]any{"oauth-access-token": nil} // 404
	gl.mu.Unlock()
	defer srv.Close()
	s := newForgeTestServer(t)
	w := connectPAT(t, s, "gitlab", srv.URL, "oauth-access-token")
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "personal_access_tokens/self answered 404") {
		t.Fatalf("code=%d body=%s, want 400 naming the failed introspection", w.Code, w.Body.String())
	}
	if n := len(storedConnections(t, s)); n != 0 {
		t.Fatalf("%d connection(s) stored", n)
	}
}

func TestPastedTokenPrefixRefusal(t *testing.T) {
	for _, tc := range []struct {
		provider forge.Provider
		token    string
		refuse   bool
	}{
		{forge.ProviderGitHub, "gho_abc", true},
		{forge.ProviderGitHub, "ghu_abc", true},
		{forge.ProviderGitHub, "ghs_abc", true},
		{forge.ProviderGitHub, "ghp_abc", false},
		{forge.ProviderGitHub, "github_pat_abc", false},
		{forge.ProviderGitLab, "glpat-abc", false},
		{forge.ProviderForgejo, "0123456789abcdef0123456789abcdef01234567", false},
		// A token another forge issued is refused whatever its kind.
		{forge.ProviderForgejo, "ghp_abc", true},
		{forge.ProviderForgejo, "github_pat_abc", true},
		{forge.ProviderForgejo, "ghr_abc", true},
		{forge.ProviderGitLab, "ghp_abc", true},
		{forge.ProviderGitLab, "github_pat_abc", true},
		{forge.ProviderGitHub, "glpat-abc", true},
		{forge.ProviderForgejo, "glpat-abc", true},
		{forge.ProviderGitHub, "gldt-abc", true},
	} {
		if got := pastedTokenPrefixRefusal(tc.provider, tc.token) != nil; got != tc.refuse {
			t.Errorf("%s under %s: refused=%v, want %v", tc.token[:4], tc.provider, got, tc.refuse)
		}
	}
}

func TestPastedTokenFactsRefusal(t *testing.T) {
	exp := time.Now().Add(30 * 24 * time.Hour)
	scopes := func(s ...string) []string { return s }
	for _, tc := range []struct {
		name     string
		provider forge.Provider
		token    string
		facts    *forge.TokenFacts
		want     string // "" = admitted
	}{
		{"fine-grained with expiry", forge.ProviderGitHub, "github_pat_x", &forge.TokenFacts{ExpiresAt: &exp}, ""},
		{"fine-grained without expiry", forge.ProviderGitHub, "github_pat_x", &forge.TokenFacts{}, "never expires"},
		{"classic, needed scopes, expiry", forge.ProviderGitHub, "ghp_x", &forge.TokenFacts{ScopesReported: true, Scopes: scopes("repo", "workflow"), ExpiresAt: &exp}, ""},
		{"classic without expiry", forge.ProviderGitHub, "ghp_x", &forge.TokenFacts{ScopesReported: true, Scopes: scopes("repo"), ExpiresAt: nil}, "never expires"},
		{"classic with admin:org", forge.ProviderGitHub, "ghp_x", &forge.TokenFacts{ScopesReported: true, Scopes: scopes("repo", "admin:org"), ExpiresAt: &exp}, "(admin:org)"},
		{"classic with delete_repo", forge.ProviderGitHub, "ghp_x", &forge.TokenFacts{ScopesReported: true, Scopes: scopes("repo", "delete_repo"), ExpiresAt: &exp}, "(delete_repo)"},
		{"classic with no scopes header", forge.ProviderGitHub, "ghp_x", &forge.TokenFacts{ExpiresAt: &exp}, "reported no scopes"},
		{"gitlab api with expiry", forge.ProviderGitLab, "glpat-x", &forge.TokenFacts{ScopesReported: true, Scopes: scopes("api"), ExpiresAt: &exp}, ""},
		{"gitlab without expiry", forge.ProviderGitLab, "glpat-x", &forge.TokenFacts{ScopesReported: true, Scopes: scopes("api")}, "never expires"},
		{"gitlab with sudo", forge.ProviderGitLab, "glpat-x", &forge.TokenFacts{ScopesReported: true, Scopes: scopes("api", "sudo"), ExpiresAt: &exp}, "(sudo)"},
		{"gitlab with admin_mode", forge.ProviderGitLab, "glpat-x", &forge.TokenFacts{ScopesReported: true, Scopes: scopes("api", "admin_mode"), ExpiresAt: &exp}, "(admin_mode)"},
		{"gitlab revoked", forge.ProviderGitLab, "glpat-x", &forge.TokenFacts{ScopesReported: true, Scopes: scopes("api"), ExpiresAt: &exp, Inactive: true}, "revoked or inactive"},
		{"forgejo, no facts", forge.ProviderForgejo, "0123abcd", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := pastedTokenFactsRefusal(tc.provider, tc.token, tc.facts)
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("refused: %v", err)
			case tc.want != "" && err == nil:
				t.Fatalf("admitted, want a refusal saying %q", tc.want)
			case tc.want != "" && !strings.Contains(err.Error(), tc.want):
				t.Fatalf("refusal %q does not say %q", err, tc.want)
			case err != nil && !strings.Contains(err.Error(), "mode=app"):
				t.Fatalf("refusal %q does not name the remedy", err)
			}
		})
	}
}
