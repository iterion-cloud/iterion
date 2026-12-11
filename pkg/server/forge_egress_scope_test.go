package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/connection"
	"github.com/iterion-cloud/iterion/pkg/forge"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/webhooks"
	"github.com/iterion-cloud/iterion/pkg/webhooks/gitlab"
	"github.com/iterion-cloud/iterion/pkg/webhooks/prforge"
)

// githubOrgAdminFake is a GitHub API that answers every org membership read
// "active admin", and counts the reads.
func githubOrgAdminFake(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var reads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reads.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"state":"active","role":"admin"}`))
	}))
	t.Cleanup(srv.Close)
	return srv, &reads
}

// seedGitHubPATConnection stores an active GitHub PAT connection at base.
func seedGitHubPATConnection(t *testing.T, s *Server, id, base string) {
	t.Helper()
	sealed, err := connection.SealForgePAT(s.sealer, id, "ghp_"+id)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.forgeConnections.Create(context.Background(), forge.Connection{
		ID: id, TenantID: "t1", Provider: forge.ProviderGitHub, Kind: forge.KindPAT,
		ForgeBaseURL: base, Status: forge.StatusActive, SealedPayload: sealed, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
}

// TestOrgSSOProofIgnoresAConnectionToAnotherGitHubInstance: a team admin's
// PAT connection to a GitHub of their own that answers "admin" for any org
// never verifies a grant on the github.com org of that name.
func TestOrgSSOProofIgnoresAConnectionToAnotherGitHubInstance(t *testing.T) {
	s := newEgressServer(t)
	fake, reads := githubOrgAdminFake(t)
	seedGitHubPATConnection(t, s, "conn-fake-ghe", fake.URL)
	if s.teamControlsGitHubOrg(context.Background(), "t1", "victim-org") {
		t.Fatalf("a connection to %s proved control of the github.com org victim-org (%d membership reads)", fake.URL, reads.Load())
	}
}

// TestOrgSSOProofAcceptsAGitHubComConnectionThatIsAnOrgAdmin: the proof
// still passes on a github.com connection whose token is an org admin (the
// API host is rewritten to a local fake below the egress check).
func TestOrgSSOProofAcceptsAGitHubComConnectionThatIsAnOrgAdmin(t *testing.T) {
	s := newEgressServer(t)
	fake, reads := githubOrgAdminFake(t)
	seedGitHubPATConnection(t, s, "conn-github", "https://github.com")
	ct := s.forgeHTTPClient().Transport.(countingTransport)
	ct.base = rewriteHostTransport{target: fake.URL}
	s.forgeHTTP.Transport = ct
	if !s.teamControlsGitHubOrg(context.Background(), "t1", "acme") {
		t.Fatalf("a github.com connection whose token is an acme admin did not prove control (%d membership reads)", reads.Load())
	}
}

// launchCounter replaces the launch seam and counts launches with the clone
// URL each one received.
func launchCounter(s *Server) (*int, *string) {
	n, repo := new(int), new(string)
	s.webhookLaunchBot = func(_ context.Context, _ string, _ map[string]string, repoURL, _, _ string, _, _ map[string]string) (string, error) {
		*n++
		*repo = repoURL
		return "run-pin", nil
	}
	return n, repo
}

// lastDeliveryError is the Error of the webhook's latest delivery row.
func lastDeliveryError(t *testing.T, s *Server, cfg webhooks.Config) string {
	t.Helper()
	rows, err := s.webhookDeliveries.ListByWebhook(store.WithTenant(context.Background(), cfg.TenantID), cfg.TenantID, cfg.ID, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) == 0 {
		t.Fatal("no delivery row recorded")
	}
	return rows[0].Error
}

// TestPinnedWebhookRefusesACommandLaunchOnACloneURLOffThePin: a delivery
// signed with the webhook's secret whose PR URL names the pinned forge and
// whose repository.clone_url names another host launches nothing — the
// launch tail compares the clone URL's origin with the pin.
func TestPinnedWebhookRefusesACommandLaunchOnACloneURLOffThePin(t *testing.T) {
	s, f, cfg, pt := appConnWorld(t, true, true)
	f.perms["dev-dan"] = "write"
	cfg.BotIDs = []string{"review-pr", "branch-improve-loop"}
	cfg.CommandMap = map[string][]webhooks.CommandRoute{"billy": {{BotID: "branch-improve-loop"}}}
	launched, gotRepoURL := launchCounter(s)
	body := func(cloneURL string) string {
		return `{"action":"created","repository":{"full_name":"acme/widgets","clone_url":"` + cloneURL + `"},"issue":{"number":7,"title":"t","body":"","state":"open","user":{"login":"alice"},"pull_request":{"html_url":"https://github.com/acme/widgets/pull/7"}},"comment":{"id":558,"body":"/billy","html_url":"https://github.com/acme/widgets/pull/7#issuecomment-558"},"sender":{"login":"dev-dan"}}`
	}

	// Witness: the clone URL on the pinned forge launches.
	w := httptest.NewRecorder()
	s.handleGitHubWebhook(w, ghReqFromPinnedForge(ghCtx(cfg), body("https://github.com/acme/widgets.git"), prforge.EventHeaderIssueComment, pt))
	if *launched != 1 || !strings.HasPrefix(*gotRepoURL, strings.TrimRight(cfg.ForgeBaseURL, "/")+"/") {
		t.Fatalf("witness: a delivery entirely on the pin %s did not launch on it (launches=%d repo=%q code=%d body=%s)", cfg.ForgeBaseURL, *launched, *gotRepoURL, w.Code, w.Body.String())
	}

	w = httptest.NewRecorder()
	s.handleGitHubWebhook(w, ghReqFromPinnedForge(ghCtx(cfg), strings.ReplaceAll(body("https://evil.example/acme/widgets.git"), `"id":558`, `"id":559`), prforge.EventHeaderIssueComment, pt))
	if *launched != 1 {
		t.Fatalf("a delivery whose PR URL matched the pin %s launched on clone_url %s", cfg.ForgeBaseURL, *gotRepoURL)
	}
	if got := lastDeliveryError(t, s, cfg); !strings.Contains(got, "clone URL") {
		t.Fatalf("delivery error = %q, want the clone URL refusal", got)
	}
}

// TestPinnedWebhookRefusesAPROpenWhosePRURLIsOffThePin: the GitHub PR-open
// lane answers only for its pinned forge — a pull request URL elsewhere is
// refused even when the clone URL names the pin.
func TestPinnedWebhookRefusesAPROpenWhosePRURLIsOffThePin(t *testing.T) {
	s := newWebhookTestServer(t)
	launched, _ := launchCounter(s)
	cfg, pt := ghConfig(t, s)
	cfg.ForgeBaseURL = "https://ghe.example"
	cloneOnPin := strings.ReplaceAll(ghOpenPR, `"clone_url": "https://github.com/acme/widgets.git"`, `"clone_url": "https://ghe.example/acme/widgets.git"`)
	if cloneOnPin == ghOpenPR {
		t.Fatal("precondition: the fixture's clone_url was not rewritten")
	}

	w := httptest.NewRecorder()
	s.handleGitHubWebhook(w, ghReq(ghCtx(cfg), cloneOnPin, prforge.EventHeaderPullRequest, pt))
	if *launched != 0 {
		t.Fatalf("a pull_request whose html_url is off the pin %s launched (code=%d body=%s)", cfg.ForgeBaseURL, w.Code, w.Body.String())
	}
	if got := lastDeliveryError(t, s, cfg); !strings.Contains(got, "does not match the webhook's pinned forge") {
		t.Fatalf("delivery error = %q, want the pin mismatch", got)
	}

	// Witness: the same event entirely on the pin launches.
	w = httptest.NewRecorder()
	s.handleGitHubWebhook(w, ghReq(ghCtx(cfg), strings.ReplaceAll(ghOpenPR, "https://github.com", "https://ghe.example"), prforge.EventHeaderPullRequest, pt))
	if *launched != 1 {
		t.Fatalf("witness: a pull_request on the pin did not launch (code=%d body=%s)", w.Code, w.Body.String())
	}
}

// TestPinnedWebhookRefusesAnMROpenWhoseMRURLIsOffThePin: the GitLab twin
// of the PR-open lane.
func TestPinnedWebhookRefusesAnMROpenWhoseMRURLIsOffThePin(t *testing.T) {
	s := newWebhookTestServer(t)
	launched, _ := launchCounter(s)
	cfg := glConfig()
	cfg.ForgeBaseURL = "https://gitlab.corp.example"
	cloneOnPin := strings.ReplaceAll(glOpenMR, `"git_http_url": "https://gitlab.com/acme/widgets.git"`, `"git_http_url": "https://gitlab.corp.example/acme/widgets.git"`)
	if cloneOnPin == glOpenMR {
		t.Fatal("precondition: the fixture's git_http_url was not rewritten")
	}

	w := httptest.NewRecorder()
	s.handleGitLabWebhook(w, glReq(gitlabCtx(cfg), cloneOnPin, gitlab.EventHeaderMergeRequest))
	if *launched != 0 {
		t.Fatalf("a merge_request whose url is off the pin %s launched (code=%d body=%s)", cfg.ForgeBaseURL, w.Code, w.Body.String())
	}
	if got := lastDeliveryError(t, s, cfg); !strings.Contains(got, "does not match the webhook's pinned forge") {
		t.Fatalf("delivery error = %q, want the pin mismatch", got)
	}

	w = httptest.NewRecorder()
	s.handleGitLabWebhook(w, glReq(gitlabCtx(cfg), strings.ReplaceAll(glOpenMR, "https://gitlab.com", "https://gitlab.corp.example"), gitlab.EventHeaderMergeRequest))
	if *launched != 1 {
		t.Fatalf("witness: a merge_request on the pin did not launch (code=%d body=%s)", w.Code, w.Body.String())
	}
}

// TestHandEnteredSecretReachesOnlyTheListedHostsOfItsLaneProvider: a host
// the operator lists for GitLab is not an origin of a hand-entered secret
// on the GitHub lane.
func TestHandEnteredSecretReachesOnlyTheListedHostsOfItsLaneProvider(t *testing.T) {
	s := newEgressServer(t)
	rec := newCredRecorder(t)
	t.Setenv("ITERION_WEBHOOK_FORGE_HOSTS", "gitlab:"+rec.hostPort())
	seedGenericSecret(t, s, "sec-hand", "forge_token", "hand-token")
	ctx := context.Background()

	gl, err := s.forgeCredentialForSecret(ctx, "t1", forge.ProviderGitLab, "sec-hand", "hand-token", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := gl.permits(rec.url(), false); err != nil {
		t.Fatalf("witness: the GitLab lane's hand-entered secret cannot reach the host listed for gitlab: %v", err)
	}
	gh, err := s.forgeCredentialForSecret(ctx, "t1", forge.ProviderGitHub, "sec-hand", "hand-token", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := gh.permits(rec.url(), false); err == nil {
		t.Fatalf("the GitHub lane's hand-entered secret reaches %s, a host the operator listed for gitlab only", rec.url())
	}
}

// TestUnscopedOperatorForgeHostIsRefused: an entry without a provider is an
// error naming the accepted syntax — at boot and at every read — never a
// host bound on every lane.
func TestUnscopedOperatorForgeHostIsRefused(t *testing.T) {
	s := newEgressServer(t)
	t.Setenv("ITERION_WEBHOOK_FORGE_HOSTS", "gitlab.corp.example")
	seedGenericSecret(t, s, "sec-hand", "forge_token", "hand-token")
	err := validateOperatorForgeHosts()
	if err == nil || !strings.Contains(err.Error(), "<provider>:<host[:port]>") {
		t.Fatalf("validateOperatorForgeHosts = %v, want the refusal naming the provider-scoped syntax", err)
	}
	if cred, err := s.forgeCredentialForSecret(context.Background(), "t1", forge.ProviderGitLab, "sec-hand", "hand-token", nil); err == nil {
		t.Fatalf("an unscoped entry bound a hand-entered secret (%s), want an error", cred.describe())
	}
	if refusal := forgeHostRefusal(forge.ProviderGitLab, "gitlab.corp.example"); refusal == "" {
		t.Fatal("an unscoped entry admitted a payload host, want a refusal")
	}
}

// TestServerRefusesToStartOnAnUnscopedOperatorForgeHost: the boot check
// fails ListenAndServe and StartEmbedded before anything serves.
func TestServerRefusesToStartOnAnUnscopedOperatorForgeHost(t *testing.T) {
	t.Setenv("ITERION_WEBHOOK_FORGE_HOSTS", "gitlab.corp.example:8443")
	s := New(Config{DisableAuth: true, Port: 0}, iterlog.New(iterlog.LevelError, nil))
	done := make(chan error, 1)
	go func() { done <- s.ListenAndServe() }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "ITERION_WEBHOOK_FORGE_HOSTS") {
			t.Fatalf("ListenAndServe = %v, want the operator host list's refusal", err)
		}
	case <-time.After(10 * time.Second):
		_ = s.Shutdown(context.Background())
		t.Fatal("ListenAndServe started serving with an unscoped ITERION_WEBHOOK_FORGE_HOSTS entry")
	}
	s2 := New(Config{DisableAuth: true}, iterlog.New(iterlog.LevelError, nil))
	if err := s2.StartEmbedded(); err == nil || !strings.Contains(err.Error(), "ITERION_WEBHOOK_FORGE_HOSTS") {
		t.Fatalf("StartEmbedded = %v, want the operator host list's refusal", err)
	}
}

// gravatarFake answers the Gravatar probe 404 ("no registered image") and
// records whether any probe carried a credential header; every other
// request goes to the network stack unchanged.
type gravatarFake struct {
	mu       sync.Mutex
	probes   int
	withCred int
	next     http.RoundTripper
}

func (g *gravatarFake) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Host != "secure.gravatar.com" {
		return g.next.RoundTrip(r)
	}
	g.mu.Lock()
	g.probes++
	if r.Header.Get("Authorization") != "" || r.Header.Get("Private-Token") != "" {
		g.withCred++
	}
	g.mu.Unlock()
	return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody, Header: http.Header{}, Request: r}, nil
}

// TestGitLabAvatarProbeLeavesThroughThePublicClientWithoutCredential: the
// credential-less Gravatar probe of a connection's GitLab client is not
// refused by the connection-bound egress client, and carries no credential.
func TestGitLabAvatarProbeLeavesThroughThePublicClientWithoutCredential(t *testing.T) {
	s := newEgressServer(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"avatar_url":"https://secure.gravatar.com/avatar/0123456789abcdef0123456789abcdef?s=80&d=identicon"}`))
	}))
	t.Cleanup(srv.Close)
	ct := s.forgeHTTPClient().Transport.(countingTransport)
	fake := &gravatarFake{next: ct.base}
	ct.base = fake
	s.forgeHTTP.Transport = ct
	sealed, err := connection.SealForgePAT(s.sealer, "conn-gl", "glpat-bot")
	if err != nil {
		t.Fatal(err)
	}
	conn := forge.Connection{ID: "conn-gl", TenantID: "t1", Provider: forge.ProviderGitLab, Kind: forge.KindPAT,
		ForgeBaseURL: srv.URL, Status: forge.StatusActive, SealedPayload: sealed}
	admin, err := s.forgeAdminFor(context.Background(), conn)
	if err != nil {
		t.Fatal(err)
	}
	_, exists, err := admin.(forge.AvatarReader).CurrentAvatar(context.Background())
	if err != nil {
		t.Fatalf("the credential-less Gravatar probe failed: %v (egress refusal: %v)", err, errors.Is(err, errForgeEgressRefused))
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if fake.probes != 1 || exists {
		t.Fatalf("Gravatar probes = %d, exists = %v; want one probe answering 'no registered image'", fake.probes, exists)
	}
	if fake.withCred != 0 {
		t.Fatalf("%d Gravatar probe(s) carried a credential header", fake.withCred)
	}
}

// TestRefusalRowDoesNotListTheOperatorHosts: a refused hand-entered
// forge_token's delivery row — readable by any team member — names the
// refused origin and the credential's provenance, never the operator's
// host list.
func TestRefusalRowDoesNotListTheOperatorHosts(t *testing.T) {
	s := newEgressServer(t)
	attacker := newCredRecorder(t)
	seedGenericSecret(t, s, "sec-hand", "forge_token", "hand-token")
	t.Setenv("ITERION_WEBHOOK_FORGE_HOSTS", "gitlab:gitlab.other-customer.example:8443")
	cfg := featurlyConfig()
	cfg.ForgeBaseURL = attacker.url()
	deliverGitLabCommand(t, s, cfg, gitlabNoteAt(attacker.url()))
	assertNoCredential(t, attacker, "an unlisted host")
	rows, err := s.webhookDeliveries.ListByWebhook(store.WithTenant(context.Background(), cfg.TenantID), cfg.TenantID, cfg.ID, 50)
	if err != nil {
		t.Fatal(err)
	}
	var refusal string
	for _, d := range rows {
		if strings.Contains(d.Error, errForgeEgressRefused.Error()) {
			refusal = d.Error
		}
	}
	if refusal == "" {
		t.Fatalf("precondition: no delivery row carries the egress refusal (rows=%+v) — the delivery stopped before the binding", rows)
	}
	if strings.Contains(refusal, "other-customer") {
		t.Fatalf("a team-readable delivery row names the operator's host list: %q", refusal)
	}
	if !strings.Contains(refusal, attacker.url()) || !strings.Contains(refusal, "operator-listed host") {
		t.Fatalf("refusal %q does not name the refused origin and the credential's provenance", refusal)
	}
}

// TestGitLabApproveEgressRefusalRepliesGenerically: the /revi approve
// reply posted on the merge request, when the webhook's forge_token is not
// bound to the forge, is the GitHub twin's generic text — the refused
// origin and provenance stay on the audit detail.
func TestGitLabApproveEgressRefusalRepliesGenerically(t *testing.T) {
	s := newEgressServer(t)
	attacker := newCredRecorder(t)
	seedGenericSecret(t, s, "sec-hand", "forge_token", "hand-token")
	cfg := featurlyConfig()
	cfg.ForgeBaseURL = attacker.url()
	host := hostOfURL(attacker.url())
	_, refusal, err := s.resolveGitLabApproveWritePath(gitlabCtx(cfg), cfg, "review-pr", attacker.url(), host, "acme/widgets")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(refusal.detail, errForgeEgressRefused.Error()) {
		t.Fatalf("precondition: the refusal detail %q is not the egress refusal", refusal.detail)
	}
	if refusal.reply != approveForgeTokenUnboundReply {
		t.Fatalf("the merge request reply is %q, want the generic %q", refusal.reply, approveForgeTokenUnboundReply)
	}
	assertNoCredential(t, attacker, "an unlisted host")
}

// TestForgeConnectionForPRFindsABaseStoredWithItsDefaultPortOrATrailingDot:
// a connection's base is compared to the delivery host canonically.
func TestForgeConnectionForPRFindsABaseStoredWithItsDefaultPortOrATrailingDot(t *testing.T) {
	for _, base := range []string{"https://gitlab.corp.example:443", "https://gitlab.corp.example.", "https://GitLab.Corp.Example"} {
		t.Run(base, func(t *testing.T) {
			s := newEgressServer(t)
			ctx := store.WithTenant(context.Background(), "t1")
			if err := s.forgeConnections.Create(ctx, forge.Connection{
				ID: "conn-1", TenantID: "t1", Provider: forge.ProviderGitLab, Kind: forge.KindPAT,
				ForgeBaseURL: base, Status: forge.StatusActive, CreatedAt: time.Now(),
			}); err != nil {
				t.Fatal(err)
			}
			c, ok := s.forgeConnectionForPR(ctx, "t1", "", "gitlab.corp.example", "acme/widgets")
			if !ok || c.ID != "conn-1" {
				t.Fatalf("the connection stored at %s was not found for host gitlab.corp.example (ok=%v id=%q)", base, ok, c.ID)
			}
		})
	}
}

// TestMergeRefusesASecretWhoseIntegrationNamesADeletedConnection: the
// merge binds a per-repository bot's secret through forgeSecretOwner like
// every lane — an integration naming a connection the team no longer holds
// opens nothing, even for a SaaS repo URL a hand-entered secret could reach.
func TestMergeRefusesASecretWhoseIntegrationNamesADeletedConnection(t *testing.T) {
	s := newForgeTestServer(t)
	t.Setenv("ITERION_WEBHOOK_FORGE_HOSTS", "")
	seedGenericSecret(t, s, "sec-ri", "forge_github_bot", "bot-token")
	if err := s.forgeIntegrations.Create(store.WithTenant(context.Background(), "t1"), forge.RepoIntegration{
		ID: "ri-1", TenantID: "t1", ConnectionID: "conn-gone", RepoFullName: "acme/widgets",
		ManagedSecretID: "sec-ri", ProjectBot: &forge.ProjectBot{Login: "project_1_bot"}, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	tok, err := s.forgeTokenForRun(context.Background(), &store.Run{
		ID: "run-ri", TenantID: "t1", RepoURL: "https://github.com/acme/widgets.git",
		SecretOverrides: map[string]string{"forge_token": "sec-ri"},
	})
	if tok != "" {
		t.Fatalf("the secret of an integration whose connection is gone was opened (err=%v)", err)
	}
	if err == nil || !strings.Contains(err.Error(), "no longer holds") {
		t.Fatalf("err = %v, want the refusal naming the missing connection", err)
	}
}
