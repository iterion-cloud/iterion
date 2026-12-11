package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/configshare"
	"github.com/iterion-cloud/iterion/pkg/forge"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/secrets"
)

// The config-share mint presents the bot's forge_token to the share's
// repo_url (the projected-read probe, then every read and write of the
// share). These tests hold the mint and the read to the egress binding.

// shareOriginAdmin seeds the team admin who mints shares on team t1.
func shareOriginAdmin(t *testing.T, s *Server) context.Context {
	t.Helper()
	ctx := context.Background()
	if _, err := s.authStore().CreateUser(ctx, identity.User{ID: "op", Email: "op@x", Status: identity.UserStatusActive}); err != nil {
		t.Fatal(err)
	}
	if err := s.authStore().UpsertMembership(ctx, identity.Membership{UserID: "op", TeamID: "t1", Role: identity.RoleAdmin}); err != nil {
		t.Fatal(err)
	}
	return auth.WithIdentity(ctx, auth.Identity{UserID: "op", TeamID: "t1", Role: identity.RoleAdmin})
}

// bindFeedWatchForgeToken binds feed-watch's forge_token to the managed
// secret of a GitHub connection at base: the credential is bound to base.
func bindFeedWatchForgeToken(t *testing.T, s *Server, base, token string) {
	t.Helper()
	seedManagedConnection(t, s, "conn-gh", forge.ProviderGitHub, base, "victim-pat", "sec-gh", token)
	if err := s.botBindings.Create(context.Background(), secrets.BotSecretBinding{
		ID: "b-fw", TenantID: "t1", BotID: "feed-watch", SecretID: "sec-gh",
		SecretNameForWorkflow: "forge_token", CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
}

// newShareEgressServer is the egress test server (non-strict, loopback
// fakes reachable) with the real bots/ catalogue, so a feed-watch category
// mint derives its surface and runs the projected-read probe through the
// real forge client (no configShareFC hook).
func newShareEgressServer(t *testing.T) (*Server, context.Context) {
	t.Helper()
	s := newEgressServer(t)
	s.cfg.Bots.Paths = []string{botsDirAbs(t)}
	if s.configShareFC != nil {
		t.Fatal("a config-share FileClient hook is set: the probe would not reach the forge")
	}
	return s, shareOriginAdmin(t, s)
}

func mintFeedWatchShare(s *Server, adminCtx context.Context, repoURL string) *httptest.ResponseRecorder {
	body := `{"bot_id":"feed-watch","label":"a11y","repo_url":"` + repoURL + `","repo_ref":"main","category":"a11y"}`
	r := httptest.NewRequest("POST", "/api/teams/t1/config-shares", strings.NewReader(body)).WithContext(testMintVerdictContext(adminCtx))
	r.SetPathValue("id", "t1")
	w := httptest.NewRecorder()
	s.handleCreateConfigShare(w, r)
	return w
}

func shareCount(t *testing.T, s *Server) int {
	t.Helper()
	rows, err := s.configShares.ListByTenant(context.Background(), "t1")
	if err != nil {
		t.Fatal(err)
	}
	return len(rows)
}

// In strict outbound mode a plain-http repo_url is refused at the mint:
// the server presents forge credentials over https only.
func TestConfigShareMint_PlainHTTPRefusedInStrictMode(t *testing.T) {
	s := newOrgTestServer(t)
	s.cfg.Mode = "cloud"
	if !s.outboundStrict() {
		t.Fatal("the server is not in strict outbound mode: the scenario would prove nothing")
	}
	seedTeam(t, s, "t1", "acme")
	adminCtx := shareOriginAdmin(t, s)
	body := `{"bot_id":"b","label":"l","repo_url":"http://github.com/o/r","repo_ref":"main","config_path":"b.json","allowed_paths":["categories.x.feeds"]}`
	w := httptest.NewRecorder()
	s.handleCreateConfigShare(w, mintShareReq(t, adminCtx, body))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("plain-http repo_url in strict mode: create = %d, want 400: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "https") {
		t.Fatalf("the refusal does not name the https remedy: %s", w.Body.String())
	}
	if n := shareCount(t, s); n != 0 {
		t.Fatalf("%d share(s) stored after a refused mint", n)
	}
}

// A repo_url carrying a credential (userinfo, a token query) is refused at
// the mint, and the refusal never echoes the credential.
func TestConfigShareMint_CredentialBearingURLRefusedWithoutEcho(t *testing.T) {
	for _, tc := range []struct{ name, url, secret string }{
		{"userinfo", "https://bob:pw-sentinel-71@github.com/o/r", "pw-sentinel-71"},
		{"query", "https://github.com/o/r?private_token=q-sentinel-72", "q-sentinel-72"},
		{"fragment", "https://github.com/o/r#f-sentinel-73", "f-sentinel-73"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newOrgTestServer(t)
			seedTeam(t, s, "t1", "acme")
			adminCtx := shareOriginAdmin(t, s)
			body := `{"bot_id":"b","label":"l","repo_url":"` + tc.url + `","repo_ref":"main","config_path":"b.json","allowed_paths":["categories.x.feeds"]}`
			w := httptest.NewRecorder()
			s.handleCreateConfigShare(w, mintShareReq(t, adminCtx, body))
			if w.Code != http.StatusBadRequest {
				t.Fatalf("create = %d, want 400: %s", w.Code, w.Body.String())
			}
			if strings.Contains(w.Body.String(), tc.secret) {
				t.Fatalf("the refusal echoes the URL's credential: %s", w.Body.String())
			}
			if n := shareCount(t, s); n != 0 {
				t.Fatalf("%d share(s) stored after a refused mint", n)
			}
		})
	}
}

// An attacker-chosen origin is refused at the mint when the bot's
// forge_token is a managed GitHub secret bound to another origin — and the
// attacker receives no request at all, the probe included.
func TestConfigShareMint_AttackerOriginRefusedBeforeTheProbe(t *testing.T) {
	s, adminCtx := newShareEgressServer(t)
	legit, attacker := newCredRecorder(t), newCredRecorder(t)
	bindFeedWatchForgeToken(t, s, legit.url(), "managed-gh-token")

	w := mintFeedWatchShare(s, adminCtx, attacker.url()+"/o/r")
	if w.Code != http.StatusBadRequest {
		t.Fatalf("attacker-origin repo_url: create = %d, want 400: %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "managed-gh-token") {
		t.Fatalf("the refusal echoes the forge token: %s", w.Body.String())
	}
	if n := shareCount(t, s); n != 0 {
		t.Fatalf("%d share(s) stored after a refused mint", n)
	}
	assertNoCredential(t, attacker, "the attacker origin named by the share's repo_url")
	if n := attackerRequestCount(attacker); n != 0 {
		t.Fatalf("the attacker origin received %d request(s) during a refused mint", n)
	}
}

// Positive control on the same path: a repo_url at the credential's own
// origin mints, and the probe presents the token there.
func TestConfigShareMint_BoundOriginAccepted(t *testing.T) {
	s, adminCtx := newShareEgressServer(t)
	legit := newCredRecorder(t)
	bindFeedWatchForgeToken(t, s, legit.url(), "managed-gh-token")

	w := mintFeedWatchShare(s, adminCtx, legit.url()+"/o/r")
	if w.Code != http.StatusCreated {
		t.Fatalf("bound-origin repo_url: create = %d, want 201: %s", w.Code, w.Body.String())
	}
	if !legit.sawToken("managed-gh-token") {
		t.Fatal("the probe never presented the forge token to its own bound origin")
	}
}

func attackerRequestCount(r *credRecorder) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.reqs)
}

// storeShare writes a share directly to the store — a row minted before the
// mint checked its origin — and returns its bearer token.
func storeShare(t *testing.T, s *Server, id, repoURL string) string {
	t.Helper()
	plaintext, hash, last4, fp, err := configshare.MintToken(testMintVerdictContext(context.Background()))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.configShares.Create(context.Background(), &configshare.Share{
		ID: id, TenantID: "t1", BotID: "feed-watch", Label: "a11y",
		RepoURL: repoURL, RepoRef: "main", ConfigPath: "feed-watch.json", Category: "a11y",
		AllowedPaths: []string{"categories.a11y.feeds"}, VisiblePaths: []string{"categories.a11y.feeds"},
		TokenHash: hash, TokenLast4: last4, Fingerprint: fp, Enabled: true, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	return plaintext
}

// A share stored with an attacker origin is refused at read, at emission:
// the share's bearer reads nothing and the attacker receives no credential.
func TestConfigShareRead_StoredAttackerOriginRefusedAtEmission(t *testing.T) {
	s, _ := newShareEgressServer(t)
	legit, attacker := newCredRecorder(t), newCredRecorder(t)
	bindFeedWatchForgeToken(t, s, legit.url(), "managed-gh-token")
	token := storeShare(t, s, "sh-evil", attacker.url()+"/o/r")

	w := httptest.NewRecorder()
	s.configShareAuth(http.HandlerFunc(s.handleConfigShareGet)).ServeHTTP(w, shareReq("GET", "/api/config-share/sh-evil/config", "sh-evil", token, ""))
	if w.Code == http.StatusOK {
		t.Fatalf("a stored attacker-origin share was read: %s", w.Body.String())
	}
	assertNoCredential(t, attacker, "a stored share's attacker origin")
	if attacker.sawToken("managed-gh-token") {
		t.Fatal("the managed forge token reached a stored share's attacker origin")
	}
}

// A share stored with a plain-http repo_url is refused at read in strict
// mode on its scheme, before any credential is bound to it.
func TestConfigShareRead_StoredPlainHTTPRefusedInStrictMode(t *testing.T) {
	s := newEgressServer(t)
	s.cfg.Mode = "cloud"
	if !s.outboundStrict() {
		t.Fatal("the server is not in strict outbound mode: the scenario would prove nothing")
	}
	seedGenericSecret(t, s, "sec-hand", "forge_token", "hand-token")
	_, err := s.shareFileClient(context.Background(), &configshare.Share{TenantID: "t1", BotID: "feed-watch", RepoURL: "http://github.com/o/r"})
	if !errors.Is(err, errShareRepoURL) {
		t.Fatalf("stored plain-http share in strict mode: shareFileClient err = %v, want a repo-url refusal", err)
	}
}
