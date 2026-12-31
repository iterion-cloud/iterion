package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/connection"
	"github.com/iterion-cloud/iterion/pkg/forge"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/webhooks"
)

// forgeRouteFixture is the full server handler with the forge layer wired
// through Config, the way New builds it: every request below crosses the
// mux, the auth middleware and the real handler. The fixture's user is an
// admin of team "ta" (seedOrgTreeFor).
type forgeRouteFixture struct {
	*derivationFixture
	sealer secrets.Sealer
}

func newForgeRouteFixture(t *testing.T) *forgeRouteFixture {
	t.Helper()
	sealer, err := secrets.NewAESGCMSealer(bytes.Repeat([]byte{9}, 32))
	if err != nil {
		t.Fatalf("sealer: %v", err)
	}
	f := newDerivationFixtureWith(t, func(c *Config) {
		c.ForgeConnections = connection.NewMemoryForgeStore()
		c.ForgeIntegrations = forge.NewMemoryRepoIntegrationStore()
		c.WebhookConfigs = webhooks.NewMemoryConfigStore()
		c.GenericSecrets = secrets.NewMemoryGenericSecretStore()
		c.ForgeOAuthApps = forge.NewMemoryOAuthAppStore()
		c.Sealer = sealer
		c.PublicURL = "https://iterion.example.com"
	})
	if f.s.forgeOrchestrator == nil {
		t.Fatal("the forge layer is not wired: the forge routes are not registered")
	}
	return &forgeRouteFixture{derivationFixture: f, sealer: sealer}
}

// countingForge answers every request 404 and records each one, so a test
// proves a refused value sent nothing to the forge.
type countingForge struct {
	mu   sync.Mutex
	seen []string
}

func (c *countingForge) server(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		c.seen = append(c.seen, r.Method+" "+r.URL.String())
		c.mu.Unlock()
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func (c *countingForge) requests() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.seen...)
}

func jsonBody(t *testing.T, v map[string]any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestForgeBaseURL_EveryWriteRouteRefusesAnUnsafeBase drives each route that
// stores a caller-supplied forge base URL with each shape the gate refuses.
// A row is one route; every refusal is a 400 naming forge_base_url and why,
// that stores nothing and sends nothing to the forge.
func TestForgeBaseURL_EveryWriteRouteRefusesAnUnsafeBase(t *testing.T) {
	fake := &countingForge{}
	srv := fake.server(t)
	host := strings.TrimPrefix(srv.URL, "http://")
	bases := []struct {
		name, base, want string
	}{
		{"userinfo", "http://user:pw@" + host, "must not carry credentials"},
		{"user only", "http://user@" + host, "must not carry credentials"},
		{"query", srv.URL + "/user?x=1", "must not carry a query"},
		{"bare question mark", srv.URL + "/user?", "must not carry a query"},
		{"fragment", srv.URL + "#x", "must not carry a fragment"},
		{"bare hash", srv.URL + "/user#", "must not carry a fragment"},
		{"scheme", "ftp://" + host, "must be an http(s) URL"},
		{"no host", "https:///gitlab", "has no host"},
	}
	routes := []struct {
		name  string
		path  string
		admin bool // the platform route takes a super-admin
		body  func(base string) map[string]any
	}{
		{"pat connect", "/api/teams/ta/forge/connections", false, func(base string) map[string]any {
			return map[string]any{"provider": "forgejo", "mode": "pat", "forge_base_url": base, "pat": "0123456789abcdef0123456789abcdef01234567"}
		}},
		{"oauth connect", "/api/teams/ta/forge/connections", false, func(base string) map[string]any {
			return map[string]any{"provider": "gitlab", "mode": "oauth", "forge_base_url": base}
		}},
		{"team oauth app, manual", "/api/teams/ta/forge/oauth-apps", false, func(base string) map[string]any {
			return map[string]any{"provider": "gitlab", "mode": "manual", "forge_base_url": base, "client_id": "cid", "client_secret": "csecret"}
		}},
		{"team oauth app, auto", "/api/teams/ta/forge/oauth-apps", false, func(base string) map[string]any {
			return map[string]any{"provider": "gitlab", "mode": "auto", "forge_base_url": base, "admin_token": "glpat-admin"}
		}},
		{"github app manifest", "/api/teams/ta/forge/oauth-apps/github-manifest", false, func(base string) map[string]any {
			return map[string]any{"forge_base_url": base}
		}},
		{"platform oauth app", "/api/admin/forge/oauth-apps", true, func(base string) map[string]any {
			return map[string]any{"provider": "gitlab", "forge_base_url": base, "client_id": "cid", "client_secret": "csecret"}
		}},
	}
	f := newForgeRouteFixture(t)
	superAdmin := f.superAdmin(t)
	for _, rt := range routes {
		for _, b := range bases {
			t.Run(rt.name+"/"+b.name, func(t *testing.T) {
				bearer := f.user.AccessToken
				if rt.admin {
					bearer = superAdmin.AccessToken
				}
				code, _, body := f.call(t, http.MethodPost, rt.path, bearer, jsonBody(t, rt.body(b.base)))
				if code != http.StatusBadRequest {
					t.Fatalf("code=%d, want 400; body=%s", code, body)
				}
				if !strings.Contains(body, "forge_base_url") || !strings.Contains(body, b.want) {
					t.Fatalf("the refusal does not name forge_base_url and %q: %s", b.want, body)
				}
				if strings.Contains(body, "pw@") {
					t.Fatalf("the refusal echoes the credentials: %s", body)
				}
			})
		}
	}
	if seen := fake.requests(); len(seen) != 0 {
		t.Fatalf("a refused base reached the forge: %v", seen)
	}
	conns, err := f.s.forgeConnections.ListByTenant(context.Background(), "ta")
	if err != nil {
		t.Fatal(err)
	}
	apps, err := f.s.forgeOAuthApps.ListByTenant(context.Background(), "ta")
	if err != nil {
		t.Fatal(err)
	}
	platform, err := f.s.forgeOAuthApps.ListByTenant(context.Background(), secrets.PlatformTenantID)
	if err != nil {
		t.Fatal(err)
	}
	if len(conns)+len(apps)+len(platform) != 0 {
		t.Fatalf("a refused base was stored: %d connection(s), %d team app(s), %d platform app(s)", len(conns), len(apps), len(platform))
	}
}

// The positive control: a base on a sub-path (a GitLab served under
// /gitlab) is a real instance and is stored as sent, minus the trailing
// slash.
func TestForgeBaseURL_ASubPathBaseIsStored(t *testing.T) {
	f := newForgeRouteFixture(t)
	code, _, body := f.call(t, http.MethodPost, "/api/teams/ta/forge/oauth-apps", f.user.AccessToken, jsonBody(t, map[string]any{
		"provider": "gitlab", "mode": "manual", "forge_base_url": "https://git.example.com/gitlab/", "client_id": "cid", "client_secret": "csecret",
	}))
	if code != http.StatusOK {
		t.Fatalf("code=%d body=%s", code, body)
	}
	apps, err := f.s.forgeOAuthApps.ListByTenant(context.Background(), "ta")
	if err != nil {
		t.Fatal(err)
	}
	if len(apps) != 1 || apps[0].ForgeBaseURL != "https://git.example.com/gitlab" {
		t.Fatalf("stored = %+v, want one app on https://git.example.com/gitlab", apps)
	}
}

// The reviewer's proof: under provider forgejo, a base whose query swallows
// the API path let a classic GitHub token with no expiry pass the
// shape-only Forgejo check. The base is refused now, before the token is
// presented anywhere.
func TestForgeBaseURL_AQueryCannotSwallowTheForgejoAPIPath(t *testing.T) {
	f := newForgeRouteFixture(t)
	code, _, body := f.call(t, http.MethodPost, "/api/teams/ta/forge/connections", f.user.AccessToken, jsonBody(t, map[string]any{
		"provider": "forgejo", "mode": "pat", "forge_base_url": "https://api.github.com/user?", "pat": "ghp_16C7e42F292c6912E7710c838347Ae178B4a",
	}))
	if code != http.StatusBadRequest || !strings.Contains(body, "must not carry a query") {
		t.Fatalf("code=%d body=%s, want 400 refusing the query", code, body)
	}
}

// TestForgePAT_ATokenAnotherForgeIssuedIsRefused: a pat connection holds
// only a token its own provider issued. Each base is clean, so only the
// provider/prefix check refuses, before the token leaves iterion. A GitHub
// pat connection is no longer created (githubPersonalConnectRefusal), so the
// check under provider github is proven on the replacement of an existing
// one.
func TestForgePAT_ATokenAnotherForgeIssuedIsRefused(t *testing.T) {
	fake := &countingForge{}
	srv := fake.server(t)
	f := newForgeRouteFixture(t)
	for _, tc := range []struct {
		provider, token, want string
	}{
		{"forgejo", "ghp_16C7e42F292c6912E7710c838347Ae178B4a", "a GitHub token (ghp_…)"},
		{"forgejo", "github_pat_11ABCDEFG0123456789_abcdefghijklmnopqrstuvwxyz", "a GitHub token (github_pat_…)"},
		{"gitlab", "ghp_16C7e42F292c6912E7710c838347Ae178B4a", "a GitHub token (ghp_…)"},
		{"forgejo", "glpat-abcdefghijklmnopqrst", "a GitLab token (glpat-…)"},
	} {
		t.Run(tc.provider+"/"+tc.token[:5], func(t *testing.T) {
			code, _, body := f.call(t, http.MethodPost, "/api/teams/ta/forge/connections", f.user.AccessToken, jsonBody(t, map[string]any{
				"provider": tc.provider, "mode": "pat", "forge_base_url": srv.URL, "pat": tc.token,
			}))
			if code != http.StatusBadRequest {
				t.Fatalf("code=%d, want 400; body=%s", code, body)
			}
			if !strings.Contains(body, tc.want) || !strings.Contains(body, "provider is "+tc.provider) {
				t.Fatalf("the refusal does not name %q under provider %s: %s", tc.want, tc.provider, body)
			}
			if strings.Contains(body, tc.token) {
				t.Fatal("the refusal echoes the token")
			}
		})
	}
	// The replacement route applies the same check.
	conn := seedStoredPAT(t, f, "c-gl", forge.ProviderGitLab, srv.URL, "glpat-current-token-abcdef")
	code, _, body := f.call(t, http.MethodPatch, "/api/teams/ta/forge/connections/"+conn.ID, f.user.AccessToken,
		`{"pat":"ghp_16C7e42F292c6912E7710c838347Ae178B4a"}`)
	if code != http.StatusBadRequest || !strings.Contains(body, "a GitHub token (ghp_…)") {
		t.Fatalf("PATCH pat: code=%d body=%s, want 400 naming the GitHub token", code, body)
	}
	if seen := fake.requests(); len(seen) != 0 {
		t.Fatalf("a refused token reached the forge: %v", seen)
	}
	if n := len(mustListConns(t, f)); n != 1 {
		t.Fatalf("%d connection(s) stored, want only the seeded one", n)
	}
	// Under provider github, on an existing pat connection's replacement.
	gh := seedStoredPAT(t, f, "c-gh", forge.ProviderGitHub, srv.URL, "ghp_16C7e42F292c6912E7710c838347Ae178B4a")
	code, _, body = f.call(t, http.MethodPatch, "/api/teams/ta/forge/connections/"+gh.ID, f.user.AccessToken,
		`{"pat":"glpat-abcdefghijklmnopqrst"}`)
	if code != http.StatusBadRequest || !strings.Contains(body, "a GitLab token (glpat-…)") || !strings.Contains(body, "provider is github") {
		t.Fatalf("PATCH pat under github: code=%d body=%s, want 400 naming the GitLab token under provider github", code, body)
	}
	if strings.Contains(body, "glpat-abcdefghijklmnopqrst") {
		t.Fatal("the refusal echoes the token")
	}
	if seen := fake.requests(); len(seen) != 0 {
		t.Fatalf("a refused token reached the forge: %v", seen)
	}
}

// seedStoredPAT stores a pat connection holding token, as a connect made
// before the pasted-token policy would have.
func seedStoredPAT(t *testing.T, f *forgeRouteFixture, id string, provider forge.Provider, baseURL, token string) forge.Connection {
	t.Helper()
	sealed, err := connection.SealForgePAT(f.sealer, id, token)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	conn := forge.Connection{
		ID: id, TenantID: "ta", Provider: provider, Kind: forge.KindPAT, ForgeBaseURL: baseURL,
		AccountLogin: "octo-bot", AccountID: "42", Status: forge.StatusActive, SealedPayload: sealed,
		CreatedAt: now, UpdatedAt: now,
	}
	if err := f.s.forgeConnections.Create(context.Background(), conn); err != nil {
		t.Fatal(err)
	}
	return conn
}

func mustListConns(t *testing.T, f *forgeRouteFixture) []forge.Connection {
	t.Helper()
	conns, err := f.s.forgeConnections.ListByTenant(context.Background(), "ta")
	if err != nil {
		t.Fatal(err)
	}
	return conns
}

// fakeGHE is a GitHub Enterprise answering GET /user (with an expiry, so a
// fine-grained replacement passes the policy) and GET /user/repos,
// recording the bearer of every request.
type fakeGHE struct {
	mu      sync.Mutex
	bearers []string
}

func (g *fakeGHE) server(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	record := func(r *http.Request) {
		g.mu.Lock()
		g.bearers = append(g.bearers, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		g.mu.Unlock()
	}
	mux.HandleFunc("GET /api/v3/user", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		w.Header().Set("GitHub-Authentication-Token-Expiration", githubExpiry(90*24*time.Hour))
		_ = json.NewEncoder(w).Encode(map[string]any{"id": 42, "login": "octo-bot"})
	})
	mux.HandleFunc("GET /api/v3/user/repos", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		_ = json.NewEncoder(w).Encode([]map[string]any{{"id": 1, "full_name": "acme/widgets", "name": "widgets", "owner": map[string]any{"login": "acme"}}})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func (g *fakeGHE) presented(token string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, b := range g.bearers {
		if strings.Contains(b, token) {
			return true
		}
	}
	return false
}

// TestForgePAT_AStoredRefusedTokenIsNotServed: a pat connection stored
// before the policy, holding a token the policy refuses, is not opened for
// use — its repository listing is refused and the token never reaches the
// forge, and its health names the connection, the token kind and the
// remedy — while
// a stored fine token on the same route still works. Replacing the token
// through PATCH pat brings the connection back.
func TestForgePAT_AStoredRefusedTokenIsNotServed(t *testing.T) {
	gh := &fakeGHE{}
	srv := gh.server(t)
	f := newForgeRouteFixture(t)
	const good = "ghp_16C7e42F292c6912E7710c838347Ae178B4a"
	refused := []struct {
		id       string
		provider forge.Provider
		token    string
		kind     string
	}{
		{"c-gho", forge.ProviderGitHub, "gho_16C7e42F292c6912E7710c838347Ae178B4a", "a GitHub OAuth user token (gho_…)"},
		{"c-ghu", forge.ProviderGitHub, "ghu_16C7e42F292c6912E7710c838347Ae178B4a", "a GitHub App user-to-server token (ghu_…)"},
		{"c-ghs", forge.ProviderGitHub, "ghs_16C7e42F292c6912E7710c838347Ae178B4a", "a GitHub App installation token (ghs_…)"},
		{"c-mismatch", forge.ProviderForgejo, "ghp_26C7e42F292c6912E7710c838347Ae178B4a", "a GitHub token (ghp_…)"},
	}
	for _, rc := range refused {
		seedStoredPAT(t, f, rc.id, rc.provider, srv.URL, rc.token)
	}
	seedStoredPAT(t, f, "c-good", forge.ProviderGitHub, srv.URL, good)

	for _, rc := range refused {
		t.Run(rc.id, func(t *testing.T) {
			// The lane refuses (its 500 carries the refusal to the log, not
			// the body) and sends nothing.
			code, _, body := f.call(t, http.MethodGet, "/api/teams/ta/forge/connections/"+rc.id+"/repos", f.user.AccessToken, "")
			if code != http.StatusInternalServerError {
				t.Fatalf("code=%d, want the refusal; body=%s", code, body)
			}
			if gh.presented(rc.token) {
				t.Fatal("the refused stored token reached the forge")
			}
			// The connection's health is where the team reads why.
			code, _, body = f.call(t, http.MethodGet, "/api/teams/ta/forge/connections/"+rc.id+"/health", f.user.AccessToken, "")
			if code != http.StatusOK || !strings.Contains(body, `"live_error"`) {
				t.Fatalf("health: code=%d body=%s, want a live_error", code, body)
			}
			for _, want := range []string{"forge connection " + rc.id, rc.kind, `\"pat\"`, "mode=app"} {
				if !strings.Contains(body, want) {
					t.Fatalf("the health's refusal does not say %q: %s", want, body)
				}
			}
			if strings.Contains(body, rc.token) {
				t.Fatal("the health echoes the token")
			}
		})
	}

	// The positive witness: the same route serves a stored fine token.
	code, _, body := f.call(t, http.MethodGet, "/api/teams/ta/forge/connections/c-good/repos", f.user.AccessToken, "")
	if code != http.StatusOK || !strings.Contains(body, "acme/widgets") {
		t.Fatalf("a stored fine token: code=%d body=%s, want the repository list", code, body)
	}
	if !gh.presented(good) {
		t.Fatal("the stored fine token was not presented to the forge")
	}
	if _, _, body := f.call(t, http.MethodGet, "/api/teams/ta/forge/connections/c-good/health", f.user.AccessToken, ""); strings.Contains(body, `"live_error"`) {
		t.Fatalf("health of a fine token reports a live_error: %s", body)
	}

	// The remedy: replace the token in place.
	const replacement = "github_pat_11ABCDEFG0123456789_abcdefghijklmnopqrstuvwxyz"
	code, _, body = f.call(t, http.MethodPatch, "/api/teams/ta/forge/connections/c-gho", f.user.AccessToken, `{"pat":"`+replacement+`"}`)
	if code != http.StatusOK {
		t.Fatalf("PATCH pat: code=%d body=%s", code, body)
	}
	code, _, body = f.call(t, http.MethodGet, "/api/teams/ta/forge/connections/c-gho/repos", f.user.AccessToken, "")
	if code != http.StatusOK || !strings.Contains(body, "acme/widgets") {
		t.Fatalf("after the replacement: code=%d body=%s, want the repository list", code, body)
	}
}

// TestForgePAT_AManagedSecretCopyingARefusedTokenReachesNothing: a pat
// connection's managed secret is a copy of its token, bound by
// forgeCredentialForManagedSecret, not opened by ForgeAdminToken. A copy of
// a refused token reaches no origin; a copy of a fine token reaches the
// connection's forge.
func TestForgePAT_AManagedSecretCopyingARefusedTokenReachesNothing(t *testing.T) {
	gh := &fakeGHE{}
	srv := gh.server(t)
	f := newForgeRouteFixture(t)
	for _, tc := range []struct {
		id, token string
		refused   bool
	}{
		{"c-gho", "gho_16C7e42F292c6912E7710c838347Ae178B4a", true},
		{"c-good", "ghp_16C7e42F292c6912E7710c838347Ae178B4a", false},
	} {
		t.Run(tc.id, func(t *testing.T) {
			conn := seedStoredPAT(t, f, tc.id, forge.ProviderGitHub, srv.URL, tc.token)
			secretID := "sec-" + tc.id
			conn.ManagedSecretID = secretID
			if err := f.s.forgeConnections.Update(context.Background(), conn); err != nil {
				t.Fatal(err)
			}
			cred, err := f.s.forgeCredentialForSecret(context.Background(), "ta", forge.ProviderGitHub, secretID, tc.token, nil)
			if err != nil {
				t.Fatal(err)
			}
			err = cred.permits(srv.URL+"/api/v3/user", false)
			if !tc.refused {
				if err != nil {
					t.Fatalf("a copy of a fine token is refused: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("a copy of a refused token may reach the connection's forge")
			}
			for _, want := range []string{"copy of its connection's token", "forge connection " + tc.id, "a GitHub OAuth user token (gho_…)"} {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("the refusal does not say %q: %v", want, err)
				}
			}
			if strings.Contains(err.Error(), tc.token) {
				t.Fatal("the refusal echoes the token")
			}
		})
	}
}

// TestForgePAT_TheMergeDoesNotOpenACopyOfARefusedToken: the merge of a
// repo-targeted run opens the managed secret its launch pinned, binding it
// before the value is known; a pat connection's copy of a refused token is
// not handed to the merge, a copy of a fine token is.
func TestForgePAT_TheMergeDoesNotOpenACopyOfARefusedToken(t *testing.T) {
	s := newForgeTestServer(t)
	const base = "https://ghe.example.com"
	for _, tc := range []struct {
		id, token string
		refused   bool
	}{
		{"c-gho", "gho_16C7e42F292c6912E7710c838347Ae178B4a", true},
		{"c-good", "ghp_16C7e42F292c6912E7710c838347Ae178B4a", false},
	} {
		t.Run(tc.id, func(t *testing.T) {
			secretID := "sec-" + tc.id
			seedManagedConnection(t, s, tc.id, forge.ProviderGitHub, base, tc.token, secretID, tc.token)
			tok, err := s.forgeTokenForRun(context.Background(), &store.Run{
				ID: "run-" + tc.id, TenantID: "t1", RepoURL: base + "/acme/widgets.git",
				SecretOverrides: map[string]string{"forge_token": secretID},
			})
			if !tc.refused {
				if err != nil || tok != tc.token {
					t.Fatalf("a copy of a fine token: err=%v, opened=%v", err, tok == tc.token)
				}
				return
			}
			if tok != "" {
				t.Fatal("the merge opened a copy of a refused token")
			}
			if !errors.Is(err, connection.ErrStoredPATRefused) || !strings.Contains(err.Error(), "forge connection "+tc.id) {
				t.Fatalf("err = %v, want the stored-pat refusal naming the connection", err)
			}
			if strings.Contains(err.Error(), tc.token) {
				t.Fatal("the refusal echoes the token")
			}
		})
	}
}
