package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/connection"
	"github.com/iterion-cloud/iterion/pkg/forge"
	"github.com/iterion-cloud/iterion/pkg/server/cloudpublisher"
)

// newMockGitHubUser is a GitHub Enterprise API answering the identity call a
// PAT connect makes.
func newMockGitHubUser(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/user") {
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 9, "login": "octo", "type": "User"})
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func countForgeConnections(t *testing.T, s *Server) int {
	t.Helper()
	conns, err := s.forgeConnections.ListByTenant(context.Background(), "t1")
	if err != nil {
		t.Fatal(err)
	}
	return len(conns)
}

// A new GitHub personal-access-token connection is refused with the App
// remedy and nothing is stored, though the forge would vouch for the token;
// a GitLab one still connects.
func TestConnectForgeRefusesAGitHubPATConnection(t *testing.T) {
	s := newForgeTestServer(t)
	gh := newMockGitHubUser(t)
	w := httptest.NewRecorder()
	s.handleConnectForge(w, forgeReq(superAdminCtx(), "POST", "/api/teams/t1/forge/connections",
		`{"provider":"github","mode":"pat","forge_base_url":"`+gh.URL+`","pat":"ghp_personaltoken"}`, "t1"))
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "GitHub personal access token connection is refused") || !strings.Contains(w.Body.String(), "mode=app") {
		t.Fatalf("GitHub PAT connect: code=%d body=%s, want 400 naming the App mode", w.Code, w.Body.String())
	}
	if n := countForgeConnections(t, s); n != 0 {
		t.Fatalf("a refused GitHub PAT connect stored %d connection(s)", n)
	}

	gl := newMockGitLab()
	glSrv := gl.server()
	defer glSrv.Close()
	w = httptest.NewRecorder()
	s.handleConnectForge(w, forgeReq(superAdminCtx(), "POST", "/api/teams/t1/forge/connections",
		`{"provider":"gitlab","mode":"pat","forge_base_url":"`+glSrv.URL+`","pat":"glpat-token"}`, "t1"))
	if w.Code != http.StatusOK {
		t.Fatalf("witness: GitLab PAT connect: code=%d body=%s", w.Code, w.Body.String())
	}
}

// A new GitHub OAuth connection is refused at its start, before any
// authorize URL is handed out, though a GitHub OAuth app is registered.
func TestConnectForgeRefusesAGitHubOAuthConnection(t *testing.T) {
	s := newProjectBotTestServer(t)
	ctx := superAdminCtx()
	w := httptest.NewRecorder()
	s.handleAdminRegisterForgeOAuthApp(w, forgeReq(ctx, "POST", "/api/admin/forge/oauth-apps",
		`{"provider":"github","client_id":"cid","client_secret":"csecret"}`, ""))
	if w.Code != http.StatusOK {
		t.Fatalf("register: %d %s", w.Code, w.Body.String())
	}
	for _, body := range []string{`{"provider":"github","mode":"oauth"}`, `{"provider":"github"}`} {
		w = httptest.NewRecorder()
		s.handleConnectForge(w, forgeReq(ctx, "POST", "/api/teams/t1/forge/connections", body, "t1"))
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "GitHub OAuth connection is refused") || strings.Contains(w.Body.String(), "authorize_url") {
			t.Fatalf("%s: code=%d body=%s, want 400 naming the App mode and no authorize URL", body, w.Code, w.Body.String())
		}
	}
}

// A GitHub OAuth flow pending from before the refusal creates nothing: the
// callback refuses it before redeeming its code.
func TestForgeOAuthCallbackRefusesAPendingGitHubConnect(t *testing.T) {
	s := newProjectBotTestServer(t)
	if err := s.forgeStates.put(forgePending{
		State: "pending-gh", Provider: forge.ProviderGitHub, ForgeBaseURL: forge.DefaultBaseURL(forge.ProviderGitHub),
		TenantID: "t1", UserID: "u1", IssuedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	s.handleForgeOAuthCallback(w, httptest.NewRequest("GET", "/api/forge/oauth/callback?state=pending-gh&code=abc", nil))
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "GitHub OAuth connection is refused") {
		t.Fatalf("callback: code=%d body=%s, want 400 naming the App mode", w.Code, w.Body.String())
	}
	if n := countForgeConnections(t, s); n != 0 {
		t.Fatalf("a refused callback stored %d connection(s)", n)
	}
}

// seedForgeConnectionKind stores a connection of kind whose managed secret
// managedID holds managedToken.
func seedForgeConnectionKind(t *testing.T, s *Server, id string, provider forge.Provider, kind forge.Kind, botIdentity, managedID, managedToken string) forge.Connection {
	t.Helper()
	conn := seedManagedConnection(t, s, id, provider, forge.DefaultBaseURL(provider), "stored-token", managedID, managedToken)
	conn.Kind = kind
	conn.BotIdentity = botIdentity
	if err := s.forgeConnections.Update(context.Background(), conn); err != nil {
		t.Fatal(err)
	}
	return conn
}

func vetOne(t *testing.T, s *Server, lane, repoURL, name, secretID, value string) ([]string, error) {
	t.Helper()
	return s.RunForgeSecretsVetter()(context.Background(), cloudpublisher.RunForgeSecretsRequest{
		TenantID: "t1", RunID: "run-1", RepoURL: repoURL, ForgeProvider: lane,
		Secrets: []cloudpublisher.RunForgeSecret{{Name: name, SecretID: secretID, Value: value}},
	})
}

// A run whose forge credential is the managed copy of a GitHub PAT or OAuth
// connection's token is refused with the App remedy, whatever lane launched
// it and whatever name pins it; an App connection's managed secret is served.
func TestRunForgeSecretsVetterRefusesAGitHubPersonalConnectionsManagedSecret(t *testing.T) {
	s := newEgressServer(t)
	seedForgeConnectionKind(t, s, "c-pat", forge.ProviderGitHub, forge.KindPAT, "", "sec-pat", "ghp_managedcopy")
	seedForgeConnectionKind(t, s, "c-oauth", forge.ProviderGitHub, forge.KindOAuthApp, "", "sec-oauth", "gho_managedcopy")
	seedForgeConnectionKind(t, s, "c-app", forge.ProviderGitHub, forge.KindGitHubApp, "", "sec-app", "ghs_installationtoken")
	for _, tc := range []struct{ id, secret, name, lane, kind string }{
		{"c-pat", "sec-pat", "forge_token", "github", "personal access token"},
		{"c-oauth", "sec-oauth", "forge_token", "github", "OAuth"},
		{"c-pat", "sec-pat", "deploy_token", "", "personal access token"},
	} {
		_, err := vetOne(t, s, tc.lane, "https://github.com/acme/w.git", tc.name, tc.secret, "managed-value")
		if !errors.Is(err, cloudpublisher.ErrRunForgeCredentialRefused) ||
			!strings.Contains(err.Error(), "forge connection "+tc.id+" is a GitHub "+tc.kind+" connection") ||
			!strings.Contains(err.Error(), "migrate to a GitHub App connection") {
			t.Fatalf("%s pinned as %s: err = %v, want the typed refusal naming the connection and the App remedy", tc.secret, tc.name, err)
		}
	}
	if warnings, err := vetOne(t, s, "github", "https://github.com/acme/w.git", "forge_token", "sec-app", "ghs_installationtoken"); err != nil || len(warnings) != 0 {
		t.Fatalf("witness: an App connection's managed secret: warnings %v, err %v; want served", warnings, err)
	}
}

// A pat connection holding a token of a refused kind (step 9's stored-PAT
// policy) does not hand its managed copy to a run, on a forge where the PAT
// kind itself is served; the same connection's admitted token is served.
func TestRunForgeSecretsVetterRefusesTheManagedCopyOfARefusedStoredPAT(t *testing.T) {
	s := newEgressServer(t)
	seedForgeConnectionKind(t, s, "c-gl", forge.ProviderGitLab, forge.KindPAT, "", "sec-gl", "")
	_, err := vetOne(t, s, "gitlab", "https://gitlab.com/acme/w.git", "forge_token", "sec-gl", "ghp_aGitHubTokenOnAGitLabConnection")
	if !errors.Is(err, cloudpublisher.ErrRunForgeCredentialRefused) || !errors.Is(err, connection.ErrStoredPATRefused) {
		t.Fatalf("a GitLab pat connection's managed copy of a GitHub token: err = %v, want ErrRunForgeCredentialRefused and ErrStoredPATRefused", err)
	}
	if strings.Contains(err.Error(), "aGitHubTokenOnAGitLabConnection") {
		t.Fatalf("the refusal echoes the token: %v", err)
	}
	if warnings, err := vetOne(t, s, "gitlab", "https://gitlab.com/acme/w.git", "forge_token", "sec-gl", "glpat-admitted"); err != nil || len(warnings) != 0 {
		t.Fatalf("witness: an admitted GitLab PAT copy: warnings %v, err %v; want served", warnings, err)
	}
}

// A hand-entered forge credential is a GitHub personal token when its value
// carries a GitHub prefix (any lane), when the lane is GitHub's, or when a
// laneless run clones github.com: each alone refuses it. An unprefixed
// value on a GitLab lane, and an unprefixed non-forge secret on a GitHub
// lane, are served (a prefixed one is refused whatever its name:
// TestRunForgeSecretsVetterRefusesAForgeIssuedTokenItDidNotProvide).
func TestRunForgeSecretsVetterRefusesAHandEnteredGitHubForgeCredential(t *testing.T) {
	s := newEgressServer(t)
	seedGenericSecret(t, s, "sec-hand", "forge_token", "unused")
	for _, tc := range []struct{ name, lane, repo, secretID, value, why string }{
		{"a GitHub prefix on a GitLab lane", "gitlab", "https://gitlab.com/acme/w.git", "sec-hand", "github_pat_fine", "carrying a GitHub-issued token (github_pat_…)"},
		{"a plain value on a GitHub lane", "github", "", "sec-hand", "40hexclassictoken", "on a GitHub lane"},
		{"a laneless run cloning github.com", "", "https://github.com/acme/w.git", "", "40hexclassictoken", "cloning a repository on a GitHub forge"},
	} {
		_, err := vetOne(t, s, tc.lane, tc.repo, "forge_token", tc.secretID, tc.value)
		if !errors.Is(err, cloudpublisher.ErrRunForgeCredentialRefused) || !strings.Contains(err.Error(), tc.why) || !strings.Contains(err.Error(), "migrate to a GitHub App connection") {
			t.Fatalf("%s: err = %v, want the typed refusal saying %q", tc.name, err, tc.why)
		}
	}
	for _, tc := range []struct{ name, lane, repo, secret, value string }{
		{"a plain value on a GitLab lane", "gitlab", "https://gitlab.com/acme/w.git", "forge_token", "unprefixed-gitlab-token"},
		{"a laneless run cloning gitlab.com", "", "https://gitlab.com/acme/w.git", "forge_token", "unprefixed-gitlab-token"},
		{"a non-forge secret on a GitHub lane", "github", "https://github.com/acme/w.git", "slack_token", "xoxb-notAForgeToken"},
	} {
		if warnings, err := vetOne(t, s, tc.lane, tc.repo, tc.secret, "sec-hand", tc.value); err != nil || len(warnings) != 0 {
			t.Fatalf("witness: %s: warnings %v, err %v; want served", tc.name, warnings, err)
		}
	}
}

// A GitLab OAuth connection's own token is served with a flag naming the
// project-bot remedy; one posting as project bots carries no flag.
func TestRunForgeSecretsVetterFlagsAGitLabOAuthConnectionsOwnToken(t *testing.T) {
	s := newEgressServer(t)
	seedForgeConnectionKind(t, s, "c-gl-oauth", forge.ProviderGitLab, forge.KindOAuthApp, "", "sec-gl-oauth", "oauth-access")
	seedForgeConnectionKind(t, s, "c-gl-bots", forge.ProviderGitLab, forge.KindOAuthApp, forge.BotIdentityProjectToken, "sec-gl-bots", "oauth-access")
	warnings, err := vetOne(t, s, "gitlab", "https://gitlab.com/acme/w.git", "forge_token", "sec-gl-oauth", "oauth-access")
	if err != nil {
		t.Fatalf("a GitLab OAuth connection's token: %v, want served", err)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "forge connection c-gl-oauth is a GitLab OAuth connection") || !strings.Contains(warnings[0], "bot_identity=project_token") {
		t.Fatalf("warnings = %q, want one flag naming the connection and the project-bot remedy", warnings)
	}
	if warnings, err := vetOne(t, s, "gitlab", "https://gitlab.com/acme/w.git", "forge_token", "sec-gl-bots", "oauth-access"); err != nil || len(warnings) != 0 {
		t.Fatalf("witness: a project-bot GitLab OAuth connection: warnings %v, err %v; want served unflagged", warnings, err)
	}
}

// The connection views report a GitHub PAT or OAuth connection degraded with
// the App remedy and a GitLab OAuth connection flagged, without touching the
// stored row; an App connection reads as stored.
func TestForgeConnectionViewsReportTheRunCredentialPosture(t *testing.T) {
	s := newForgeTestServer(t)
	seedForgeConnectionKind(t, s, "c-pat", forge.ProviderGitHub, forge.KindPAT, "", "", "")
	seedForgeConnectionKind(t, s, "c-gl-oauth", forge.ProviderGitLab, forge.KindOAuthApp, "", "", "")
	seedForgeConnectionKind(t, s, "c-app", forge.ProviderGitHub, forge.KindGitHubApp, "", "", "")

	w := httptest.NewRecorder()
	s.handleListForgeConnections(w, forgeReq(superAdminCtx(), "GET", "/api/teams/t1/forge/connections", "", "t1"))
	if w.Code != http.StatusOK {
		t.Fatalf("list: code=%d body=%s", w.Code, w.Body.String())
	}
	var list struct {
		Connections []map[string]any `json:"connections"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	byID := map[string]map[string]any{}
	for _, c := range list.Connections {
		byID[c["id"].(string)] = c
	}
	if c := byID["c-pat"]; c["status"] != "degraded" || c["run_credential"] != "refused" || !strings.Contains(c["status_reason"].(string), "migrate to a GitHub App connection") {
		t.Fatalf("GitHub PAT connection listed as %v, want degraded and refused with the App remedy", c)
	}
	if c := byID["c-gl-oauth"]; c["status"] != "active" || c["run_credential"] != "flagged" {
		t.Fatalf("GitLab OAuth connection listed as %v, want active and flagged", c)
	}
	if c := byID["c-app"]; c["status"] != "active" || c["run_credential"] != nil {
		t.Fatalf("GitHub App connection listed as %v, want active and unflagged", c)
	}
	stored, err := s.forgeConnections.Get(context.Background(), "t1", "c-pat")
	if err != nil || stored.Status != forge.StatusActive {
		t.Fatalf("the stored row changed: status %q, err %v", stored.Status, err)
	}

	req := forgeReq(superAdminCtx(), "GET", "/api/teams/t1/forge/connections/c-pat/health", "", "t1")
	req.SetPathValue("conn_id", "c-pat")
	w = httptest.NewRecorder()
	s.handleForgeConnectionHealth(w, req)
	var h forgeConnectionHealth
	if err := json.Unmarshal(w.Body.Bytes(), &h); err != nil || w.Code != http.StatusOK {
		t.Fatalf("health: code=%d body=%s err=%v", w.Code, w.Body.String(), err)
	}
	if h.Status != "degraded" || h.RunCredential != "refused" || !strings.Contains(h.RunCredentialReason, "migrate to a GitHub App connection") {
		t.Fatalf("health = {status %q run_credential %q reason %q}, want degraded and refused with the App remedy", h.Status, h.RunCredential, h.RunCredentialReason)
	}
}

// manageCloneLaneSecret makes the clone lane's forge_token (sec-hand) the
// managed secret of a github.com connection of kind.
func manageCloneLaneSecret(t *testing.T, s *Server, kind forge.Kind) {
	t.Helper()
	if err := s.forgeConnections.Create(context.Background(), forge.Connection{
		ID: "c-lane", TenantID: "t1", Provider: forge.ProviderGitHub, Kind: kind,
		ForgeBaseURL: "https://github.com", Status: forge.StatusActive,
		ManagedSecretID: "sec-hand", CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
}

// Through the real GitHub webhook lane and the real cloud publisher: a
// forge_token that is a GitHub PAT or OAuth connection's managed secret, or
// a hand-entered token, refuses the launch — no bundle is sealed or
// published, and the delivery names the App remedy. An App connection's
// managed secret launches.
func TestAGitHubLaneLaunchRefusesAPersonalForgeTokenAndSealsNothing(t *testing.T) {
	for _, tc := range []struct {
		name string
		kind forge.Kind // "" leaves the secret hand-entered
		why  string
	}{
		{"a PAT connection's managed secret", forge.KindPAT, "is a GitHub personal access token connection"},
		{"an OAuth connection's managed secret", forge.KindOAuthApp, "is a GitHub OAuth connection"},
		{"a hand-entered token", "", "on a GitHub lane"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, pub := newCloneLaneServer(t)
			if tc.kind != "" {
				manageCloneLaneSecret(t, s, tc.kind)
			}
			cfg, pt := ghConfig(t, s)
			w := httptest.NewRecorder()
			s.handleGitHubWebhook(w, ghReq(ghCtx(cfg), ghOpenPRCloning(t, "https://github.com/acme/widgets.git"), "pull_request", pt))
			if n := pub.count(); n != 0 {
				t.Fatalf("published %d run(s) carrying a GitHub personal token", n)
			}
			got := lastDeliveryError(t, s, cfg)
			if !strings.Contains(got, tc.why) || !strings.Contains(got, "migrate to a GitHub App connection") {
				t.Fatalf("delivery error = %q, want the refusal saying %q with the App remedy", got, tc.why)
			}
			if strings.Contains(got, cloneLaneToken) {
				t.Fatalf("the delivery error echoes the token: %q", got)
			}
		})
	}
	t.Run("witness: an App connection's managed secret", func(t *testing.T) {
		s, pub := newCloneLaneServer(t)
		manageCloneLaneSecret(t, s, forge.KindGitHubApp)
		cfg, pt := ghConfig(t, s)
		w := httptest.NewRecorder()
		s.handleGitHubWebhook(w, ghReq(ghCtx(cfg), ghOpenPRCloning(t, "https://github.com/acme/widgets.git"), "pull_request", pt))
		if n := pub.count(); n != 1 {
			t.Fatalf("published %d run(s), want 1 (delivery error=%q)", n, lastDeliveryError(t, s, cfg))
		}
	})
}
