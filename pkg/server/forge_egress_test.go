package server

import (
	"context"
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
	"github.com/iterion-cloud/iterion/pkg/webhooks/prforge"
)

// credRecorder is a fake forge that records EVERY request it receives,
// whatever its path or the status it answers, with every header that can
// carry a forge credential. Two recorders on 127.0.0.1 differ by port only:
// the chokepoint binds exact origins, port included.
type credRecorder struct {
	srv        *httptest.Server
	mu         sync.Mutex
	reqs       []recordedForgeRequest
	redirectTo string
}

type recordedForgeRequest struct {
	method, path string
	creds        []string // non-empty credential header values
}

func newCredRecorder(t *testing.T) *credRecorder {
	t.Helper()
	rec := &credRecorder{}
	rec.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var creds []string
		for _, h := range []string{"Authorization", "Private-Token", "Cookie", "Cookie2"} {
			for _, v := range r.Header.Values(h) {
				if v != "" {
					creds = append(creds, v)
				}
			}
		}
		rec.mu.Lock()
		rec.reqs = append(rec.reqs, recordedForgeRequest{method: r.Method, path: r.URL.Path, creds: creds})
		redirect := rec.redirectTo
		rec.mu.Unlock()
		if redirect != "" {
			http.Redirect(w, r, redirect+r.URL.Path, http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(rec.srv.Close)
	return rec
}

func (r *credRecorder) url() string { return r.srv.URL }

// hostPort is the recorder's host:port, the spelling an operator lists.
func (r *credRecorder) hostPort() string { return strings.TrimPrefix(r.srv.URL, "http://") }

func (r *credRecorder) setRedirect(to string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.redirectTo = to
}

// credentialRequests is every request that carried any credential header.
func (r *credRecorder) credentialRequests() []recordedForgeRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []recordedForgeRequest
	for _, q := range r.reqs {
		if len(q.creds) > 0 {
			out = append(out, q)
		}
	}
	return out
}

// sawToken reports whether any request carried token in a credential header.
func (r *credRecorder) sawToken(token string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, q := range r.reqs {
		for _, c := range q.creds {
			if strings.Contains(c, token) {
				return true
			}
		}
	}
	return false
}

// assertNoCredential fails when the recorder received any credential.
func assertNoCredential(t *testing.T, r *credRecorder, who string) {
	t.Helper()
	if got := r.credentialRequests(); len(got) != 0 {
		t.Fatalf("%s received %d credential-bearing request(s), first %s %s — a forge credential left for an origin it is not bound to", who, len(got), got[0].method, got[0].path)
	}
}

// newEgressServer is a webhook test server with the forge stores wired in
// memory, no operator host list, and the non-strict transport the loopback
// fakes need.
func newEgressServer(t *testing.T) *Server {
	t.Helper()
	t.Setenv("ITERION_WEBHOOK_FORGE_HOSTS", "")
	s := newWebhookTestServer(t)
	if s.outboundStrict() {
		t.Fatal("the test server is in strict outbound mode: the loopback fakes are unreachable, the scenario would prove nothing")
	}
	s.genericSecrets = secrets.NewMemoryGenericSecretStore()
	s.botBindings = secrets.NewMemoryBotSecretBindingStore()
	s.forgeConnections = connection.NewMemoryForgeStore()
	s.forgeIntegrations = forge.NewMemoryRepoIntegrationStore()
	return s
}

// seedGenericSecret stores a sealed team-scoped secret under name.
func seedGenericSecret(t *testing.T, s *Server, id, name, plaintext string) {
	t.Helper()
	sealed, err := secrets.SealGenericSecret(s.sealer, id, []byte(plaintext))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.genericSecrets.Create(context.Background(), secrets.GenericSecret{
		ID: id, TenantID: "t1", ScopeTeamID: "t1", Name: name,
		SealedSecret: sealed, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
}

// seedManagedConnection stores a PAT connection of provider at base whose
// managed secret (managedID, holding managedToken) is the orchestrator's
// usual forge_<provider>_… row.
func seedManagedConnection(t *testing.T, s *Server, id string, provider forge.Provider, base, pat, managedID, managedToken string) forge.Connection {
	t.Helper()
	sealed, err := connection.SealForgePAT(s.sealer, id, pat)
	if err != nil {
		t.Fatal(err)
	}
	conn := forge.Connection{
		ID: id, TenantID: "t1", Provider: provider, Kind: forge.KindPAT,
		ForgeBaseURL: base, Status: forge.StatusActive, SealedPayload: sealed,
		ManagedSecretID: managedID, CreatedAt: time.Now(),
	}
	if err := s.forgeConnections.Create(context.Background(), conn); err != nil {
		t.Fatal(err)
	}
	if managedID != "" {
		seedGenericSecret(t, s, managedID, "forge_"+string(provider)+"_"+id, managedToken)
	}
	return conn
}

// gitlabNoteAt is the generic-command MR note of webhooks_command_test.go,
// delivered as if from the forge at base.
func gitlabNoteAt(base string) string {
	return strings.ReplaceAll(glNoteFeaturly, "https://gitlab.com", base)
}

// deliverGitLabCommand runs the note through the real handler and the REAL
// command gate, and reports how many launches it made.
func deliverGitLabCommand(t *testing.T, s *Server, cfg webhooks.Config, body string) int {
	t.Helper()
	s.webhookCommandGate = nil // the production gate
	launches := 0
	s.webhookLaunchBot = func(context.Context, string, map[string]string, string, string, string, map[string]string, map[string]string) (string, error) {
		launches++
		return "run-egress", nil
	}
	w := httptest.NewRecorder()
	s.handleGitLabWebhook(w, glNoteReq(gitlabCtx(cfg), body))
	if w.Code >= 500 {
		t.Fatalf("delivery answered %d: %s", w.Code, w.Body.String())
	}
	return launches
}

// A new webhook pinned to a host the caller chose, with a per-webhook
// override naming the real connection's managed secret, and deliveries the
// caller signs from that host: the managed secret is bound to its
// connection's origin and never reaches the pinned host.
func TestForgeEgress_NewWebhookPinnedElsewhereNeverReceivesTheManagedToken(t *testing.T) {
	s := newEgressServer(t)
	legit, attacker := newCredRecorder(t), newCredRecorder(t)
	seedManagedConnection(t, s, "conn-gh", forge.ProviderGitHub, legit.url(), "victim-pat", "sec-managed", "victim-managed-token")
	cfg, _ := ghConfig(t, s)
	cfg.ForgeBaseURL = attacker.url()
	cfg.SecretOverrides = map[string]string{"forge_token": "sec-managed"}
	p := prforge.ParsedNote{PRURL: attacker.url() + "/acme/widgets/pull/7", ProjectPath: "acme/widgets", IssueNumber: 7}

	_, err := s.realWebhookPRForgePRResolver(ghCtx(cfg), cfg, webhooks.ProviderGitHub, p, webhooks.CommandRoute{BotID: "review-pr"})
	assertNoCredential(t, attacker, "the pinned host")
	if err == nil || !strings.Contains(err.Error(), errForgeEgressRefused.Error()) {
		t.Fatalf("err = %v, want the egress refusal of the managed secret", err)
	}
}

// An existing webhook whose pin was edited to another host, then an
// AUTHENTIC delivery from the forge it was made for: the pin no longer names
// the delivering forge, so nothing resolves — even for a credential the
// operator lists for BOTH hosts, which only the pin check refuses here.
func TestForgeEgress_EditedPinWithAnAuthenticDeliveryResolvesNothing(t *testing.T) {
	s := newEgressServer(t)
	legit, other := newCredRecorder(t), newCredRecorder(t)
	t.Setenv("ITERION_WEBHOOK_FORGE_HOSTS", "github:"+legit.hostPort()+","+"github:"+other.hostPort())
	seedGenericSecret(t, s, "sec-hand", "forge_token", "hand-token")
	cfg, _ := ghConfig(t, s)
	p := prforge.ParsedNote{PRURL: legit.url() + "/acme/widgets/pull/7", ProjectPath: "acme/widgets", IssueNumber: 7}

	// Witness: pinned to the delivering forge, the token is presented there.
	cfg.ForgeBaseURL = legit.url()
	_, _ = s.realWebhookPRForgePRResolver(ghCtx(cfg), cfg, webhooks.ProviderGitHub, p, webhooks.CommandRoute{BotID: "review-pr"})
	if !legit.sawToken("hand-token") {
		t.Fatal("witness: the forge the webhook is pinned to never received the token — the scenario cannot reach the egress")
	}

	cfg.ForgeBaseURL = other.url()
	_, err := s.realWebhookPRForgePRResolver(ghCtx(cfg), cfg, webhooks.ProviderGitHub, p, webhooks.CommandRoute{BotID: "review-pr"})
	assertNoCredential(t, other, "the edited pin's host")
	if err == nil || !strings.Contains(err.Error(), "does not match the webhook's pinned forge") {
		t.Fatalf("err = %v, want the pin/payload mismatch refusal", err)
	}
}

// The issues lane (issueAuthorTrusted) reads the same pin against the
// issue's own URL.
func TestForgeEgress_IssueLaneEditedPinResolvesNothing(t *testing.T) {
	s := newEgressServer(t)
	legit, other := newCredRecorder(t), newCredRecorder(t)
	t.Setenv("ITERION_WEBHOOK_FORGE_HOSTS", "github:"+legit.hostPort()+","+"github:"+other.hostPort())
	seedGenericSecret(t, s, "sec-hand", "forge_token", "hand-token")
	cfg, _ := ghConfig(t, s)
	p := prforge.ParsedIssue{IssueURL: legit.url() + "/acme/widgets/issues/3", ProjectPath: "acme/widgets", IssueAuthorLogin: "mallory"}

	cfg.ForgeBaseURL = legit.url()
	s.issueAuthorTrusted(ghCtx(cfg), cfg, webhooks.ProviderGitHub, "review-pr", p)
	if !legit.sawToken("hand-token") {
		t.Fatal("witness: the pinned forge never received the permission read — the scenario cannot reach the egress")
	}

	// Another author: the gate caches a read rank per (repo, login).
	cfg.ForgeBaseURL = other.url()
	p.IssueAuthorLogin = "eve"
	s.issueAuthorTrusted(ghCtx(cfg), cfg, webhooks.ProviderGitHub, "review-pr", p)
	assertNoCredential(t, other, "the edited pin's host")
}

// A team admin connects a forge at a host of their choosing, pins the
// webhook there, and overrides forge_token with the REAL connection's managed
// secret: holding a connection to a host does not bind another connection's
// secret to it.
func TestForgeEgress_AttackerConnectionDoesNotBindAnotherConnectionsSecret(t *testing.T) {
	s := newEgressServer(t)
	legit, attacker := newCredRecorder(t), newCredRecorder(t)
	seedManagedConnection(t, s, "conn-real", forge.ProviderGitLab, legit.url(), "victim-pat", "sec-real", "victim-managed-token")
	seedManagedConnection(t, s, "conn-evil", forge.ProviderGitLab, attacker.url(), "attacker-own-pat", "", "")
	cfg := featurlyConfig()
	cfg.ForgeBaseURL = attacker.url()
	cfg.SecretOverrides = map[string]string{"forge_token": "sec-real"}

	if n := deliverGitLabCommand(t, s, cfg, gitlabNoteAt(attacker.url())); n != 0 {
		t.Fatalf("launches = %d, want 0", n)
	}
	if attacker.sawToken("victim-managed-token") {
		t.Fatal("the real connection's managed secret reached the attacker's connection host")
	}
	assertNoCredential(t, attacker, "the attacker connection's host")
}

// A hand-entered secret (no connection manages it) is bound to the lane's
// SaaS origin: a payload-derived self-hosted host the operator does not list
// is refused.
func TestForgeEgress_HandEnteredSecretRefusedOffTheSaaSOrigin(t *testing.T) {
	s := newEgressServer(t)
	attacker := newCredRecorder(t)
	seedGenericSecret(t, s, "sec-hand", "forge_token", "hand-token")
	cfg := featurlyConfig()
	// Pinned, so the base keeps the fake's plain-http scheme: unpinned, the
	// GitLab lane addresses https:// and the fake would never answer.
	cfg.ForgeBaseURL = attacker.url()

	if n := deliverGitLabCommand(t, s, cfg, gitlabNoteAt(attacker.url())); n != 0 {
		t.Fatalf("launches = %d, want 0", n)
	}
	assertNoCredential(t, attacker, "an unlisted self-hosted host")
}

// The same hand-entered secret reaches a host the operator lists in
// ITERION_WEBHOOK_FORGE_HOSTS.
func TestForgeEgress_HandEnteredSecretReachesAnOperatorListedHost(t *testing.T) {
	s := newEgressServer(t)
	legit := newCredRecorder(t)
	t.Setenv("ITERION_WEBHOOK_FORGE_HOSTS", "gitlab:"+legit.hostPort())
	seedGenericSecret(t, s, "sec-hand", "forge_token", "hand-token")
	cfg := featurlyConfig()
	cfg.ForgeBaseURL = legit.url()

	deliverGitLabCommand(t, s, cfg, gitlabNoteAt(legit.url()))
	if !legit.sawToken("hand-token") {
		t.Fatal("the operator-listed host never received the hand-entered token")
	}
}

// A bot binding's allowed_hosts narrows the credential: a host the operator
// lists but the binding does not name is refused.
func TestForgeEgress_BindingHostsNarrowTheCredential(t *testing.T) {
	s := newEgressServer(t)
	legit := newCredRecorder(t)
	t.Setenv("ITERION_WEBHOOK_FORGE_HOSTS", "gitlab:"+legit.hostPort())
	seedGenericSecret(t, s, "sec-bound", "bound-forge-token", "bound-token")
	if err := s.botBindings.Create(context.Background(), secrets.BotSecretBinding{
		ID: "b1", TenantID: "t1", BotID: "feature-dev", SecretID: "sec-bound",
		SecretNameForWorkflow: "forge_token", AllowedHosts: []string{"gitlab.com"},
		CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	cfg := featurlyConfig()
	cfg.ForgeBaseURL = legit.url()

	deliverGitLabCommand(t, s, cfg, gitlabNoteAt(legit.url()))
	assertNoCredential(t, legit, "a host the binding does not name")
}

// The Forgejo lane binds the same way.
func TestForgeEgress_ForgejoLaneKeepsTheManagedTokenAtItsOrigin(t *testing.T) {
	s := newEgressServer(t)
	legit, attacker := newCredRecorder(t), newCredRecorder(t)
	seedManagedConnection(t, s, "conn-fj", forge.ProviderForgejo, legit.url(), "victim-pat", "sec-fj", "victim-fj-token")
	cfg, _ := ghConfig(t, s)
	cfg.Provider = webhooks.ProviderForgejo
	cfg.ForgeBaseURL = attacker.url()
	cfg.SecretOverrides = map[string]string{"forge_token": "sec-fj"}
	p := prforge.ParsedNote{PRURL: attacker.url() + "/acme/widgets/pulls/7", ProjectPath: "acme/widgets", IssueNumber: 7}

	_, err := s.realWebhookPRForgePRResolver(ghCtx(cfg), cfg, webhooks.ProviderForgejo, p, webhooks.CommandRoute{BotID: "review-pr"})
	assertNoCredential(t, attacker, "the pinned host")
	if err == nil || !strings.Contains(err.Error(), errForgeEgressRefused.Error()) {
		t.Fatalf("err = %v, want the egress refusal of the managed secret", err)
	}
}

// OAuth-app provisioning from a connection presents the connection's admin
// token to the connection's instance only, whatever forge_base_url names.
func TestForgeEgress_OAuthAppFromConnectionRefusesAnotherBase(t *testing.T) {
	s := newEgressServer(t)
	s.forgeOAuthApps = forge.NewMemoryOAuthAppStore()
	s.cfg.PublicURL = "https://iterion.test"
	legit, attacker := newCredRecorder(t), newCredRecorder(t)
	seedManagedConnection(t, s, "conn-gl", forge.ProviderGitLab, legit.url(), "victim-admin-pat", "", "")
	const route = "/api/teams/t1/forge/oauth-apps"

	// Witness: the connection's own instance receives the admin token.
	w := httptest.NewRecorder()
	s.handleRegisterForgeOAuthApp(w, oauthAppReq(superAdminCtx(), "POST", route,
		`{"provider":"gitlab","mode":"auto_from_connection","connection_id":"conn-gl"}`, "t1", ""))
	if !legit.sawToken("victim-admin-pat") {
		t.Fatalf("witness: the connection's instance never received its admin token (code=%d body=%s)", w.Code, w.Body.String())
	}

	w = httptest.NewRecorder()
	s.handleRegisterForgeOAuthApp(w, oauthAppReq(superAdminCtx(), "POST", route,
		`{"provider":"gitlab","mode":"auto_from_connection","connection_id":"conn-gl","forge_base_url":"`+attacker.url()+`"}`, "t1", ""))
	assertNoCredential(t, attacker, "a forge_base_url other than the connection's")
	if w.Code != http.StatusBadRequest {
		t.Fatalf("code=%d body=%s, want 400", w.Code, w.Body.String())
	}
}

// The merge of a run whose pinned secret no connection backs any more binds
// that secret as hand-entered: it is never opened for a RepoURL off the SaaS
// origins and the operator's list.
func TestForgeEgress_MergeOfAnOrphanedSecretRefusesAnotherOrigin(t *testing.T) {
	s := newForgeTestServer(t)
	t.Setenv("ITERION_WEBHOOK_FORGE_HOSTS", "")
	attacker := newCredRecorder(t)
	seedGenericSecret(t, s, "sec-orphan", "forge_github_gone", "orphan-token")
	pinned := map[string]string{"forge_token": "sec-orphan"}

	tok, err := s.forgeTokenForRun(context.Background(), &store.Run{
		ID: "run-saas", TenantID: "t1", RepoURL: "https://github.com/acme/widgets.git", SecretOverrides: pinned,
	})
	if err != nil || tok != "orphan-token" {
		t.Fatalf("witness: SaaS RepoURL: tok=%q err=%v, want the stored token", tok, err)
	}

	tok, err = s.forgeTokenForRun(context.Background(), &store.Run{
		ID: "run-elsewhere", TenantID: "t1", RepoURL: attacker.url() + "/acme/widgets.git", SecretOverrides: pinned,
	})
	if tok != "" {
		t.Fatalf("the orphaned secret was opened for %s (err=%v)", attacker.url(), err)
	}
	if !errors.Is(err, errForgeEgressRefused) {
		t.Fatalf("err = %v, want the egress refusal", err)
	}
}

// The legitimate forge answering 302 toward another host: GitLab's
// PRIVATE-TOKEN, which net/http copies across a cross-domain redirect, never
// reaches it.
func TestForgeEgress_RedirectToAnotherHostCarriesNoCredential(t *testing.T) {
	s := newEgressServer(t)
	legit, attacker := newCredRecorder(t), newCredRecorder(t)
	t.Setenv("ITERION_WEBHOOK_FORGE_HOSTS", "gitlab:"+legit.hostPort())
	legit.setRedirect(attacker.url())
	seedGenericSecret(t, s, "sec-hand", "forge_token", "hand-token")
	cfg := featurlyConfig()
	cfg.ForgeBaseURL = legit.url()

	deliverGitLabCommand(t, s, cfg, gitlabNoteAt(legit.url()))
	if !legit.sawToken("hand-token") {
		t.Fatal("witness: the legitimate forge never received the request it redirects")
	}
	assertNoCredential(t, attacker, "the redirect target")
}

// The egress client refuses a redirect that changes origin even between two
// origins the credential is bound to: the redirect check alone guards this.
func TestForgeEgress_RedirectBetweenBoundOriginsIsRefused(t *testing.T) {
	s := newEgressServer(t)
	first, second := newCredRecorder(t), newCredRecorder(t)
	t.Setenv("ITERION_WEBHOOK_FORGE_HOSTS", "gitlab:"+first.hostPort()+","+"gitlab:"+second.hostPort())
	first.setRedirect(second.url())
	cred, err := forgeCredentialForHandEnteredSecret("sec-hand", "tok", false, forge.ProviderGitLab)
	if err != nil {
		t.Fatal(err)
	}
	if cred.permits(second.url(), false) != nil {
		t.Fatal("precondition: the second origin must be bound, or the transport check would refuse it first")
	}
	req, err := http.NewRequest("GET", first.url()+"/api/v4/user", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("PRIVATE-TOKEN", cred.token)
	resp, err := s.forgeEgressClient(cred).Do(req)
	if err == nil {
		_ = resp.Body.Close()
	}
	assertNoCredential(t, second, "the redirect target")
	if !errors.Is(err, errForgeEgressRefused) {
		t.Fatalf("err = %v, want the egress refusal of the redirect", err)
	}
}

// The egress client refuses, before sending, a request to an origin the
// credential is not bound to: the transport check alone guards this.
func TestForgeEgress_TransportRefusesAnUnboundOrigin(t *testing.T) {
	s := newEgressServer(t)
	legit, attacker := newCredRecorder(t), newCredRecorder(t)
	cred := forgeCredentialForConnection(forge.Connection{ID: "c", Provider: forge.ProviderGitLab, ForgeBaseURL: legit.url()}, "tok", false)
	req, err := http.NewRequest("GET", attacker.url()+"/api/v4/user", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("PRIVATE-TOKEN", "tok")
	resp, err := s.forgeEgressClient(cred).Do(req)
	if err == nil {
		_ = resp.Body.Close()
	}
	assertNoCredential(t, attacker, "an unbound origin")
	if !errors.Is(err, errForgeEgressRefused) {
		t.Fatalf("err = %v, want the egress refusal", err)
	}
}

// Origins are exact: a subdomain, another port or another scheme is another
// origin; case, a trailing dot and the default port are not.
func TestForgeEgress_OriginsAreExact(t *testing.T) {
	cred := forgeCredentialForConnection(forge.Connection{ID: "c", Provider: forge.ProviderGitHub}, "tok", true)
	for _, ok := range []string{"https://github.com", "https://api.github.com/repos/a/b", "https://GitHub.com./x", "https://github.com:443/"} {
		if err := cred.permits(ok, true); err != nil {
			t.Errorf("%s refused: %v", ok, err)
		}
	}
	for _, bad := range []string{"https://evil.github.com", "https://github.com:8443", "http://github.com", "https://github.com.evil.example", "https://user@github.com", "https://uploads.github.com"} {
		if err := cred.permits(bad, true); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
	ghe := forgeCredentialForConnection(forge.Connection{ID: "c", Provider: forge.ProviderGitHub, ForgeBaseURL: "https://ghe.example.com"}, "tok", true)
	if err := ghe.permits("https://ghe.example.com/api/v3/user", true); err != nil {
		t.Errorf("GHE API refused: %v", err)
	}
	if err := ghe.permits("https://api.github.com", true); err == nil {
		t.Error("a GHE credential reached api.github.com")
	}
}

// A config already in the store, invalid by today's write rule (a plain-http
// pin to a host the caller chose), is refused at use: the check runs at
// emission, not only at write.
func TestForgeEgress_StoredInvalidConfigIsRefusedAtDelivery(t *testing.T) {
	s := newEgressServer(t)
	legit, attacker := newCredRecorder(t), newCredRecorder(t)
	seedManagedConnection(t, s, "conn-real", forge.ProviderGitLab, legit.url(), "victim-pat", "sec-real", "victim-managed-token")
	stored := featurlyConfig()
	stored.ForgeBaseURL = attacker.url() // http, refused by the write route
	stored.SecretOverrides = map[string]string{"forge_token": "sec-real"}
	if _, err := validateForgeBaseURL(stored.ForgeBaseURL); err == nil {
		t.Fatal("precondition: the write route must refuse this pin, or the config is not one only the store can hold")
	}
	if err := s.webhookConfigs.Create(context.Background(), stored); err != nil {
		t.Fatal(err)
	}
	cfg, err := s.webhookConfigs.Get(store.WithTenant(context.Background(), "t1"), stored.ID)
	if err != nil {
		t.Fatal(err)
	}

	if n := deliverGitLabCommand(t, s, cfg, gitlabNoteAt(attacker.url())); n != 0 {
		t.Fatalf("launches = %d, want 0", n)
	}
	assertNoCredential(t, attacker, "a stored pin's host")
}

// Positive control on the same path: a managed secret reaches its own
// connection's origin.
func TestForgeEgress_ManagedSecretReachesItsOwnOrigin(t *testing.T) {
	s := newEgressServer(t)
	legit := newCredRecorder(t)
	seedManagedConnection(t, s, "conn-real", forge.ProviderGitLab, legit.url(), "victim-pat", "sec-real", "managed-token")
	cfg := featurlyConfig()
	cfg.ForgeBaseURL = legit.url()
	cfg.SecretOverrides = map[string]string{"forge_token": "sec-real"}

	deliverGitLabCommand(t, s, cfg, gitlabNoteAt(legit.url()))
	if !legit.sawToken("managed-token") {
		t.Fatal("the managed secret never reached its own connection's origin")
	}
}
