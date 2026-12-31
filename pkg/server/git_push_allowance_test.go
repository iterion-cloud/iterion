package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/bundle"
	"github.com/iterion-cloud/iterion/pkg/cloudsched"
	"github.com/iterion-cloud/iterion/pkg/connection"
	"github.com/iterion-cloud/iterion/pkg/dispatcher/native"
	"github.com/iterion-cloud/iterion/pkg/forge"
	"github.com/iterion-cloud/iterion/pkg/identity"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/server/cloudpublisher"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/webhooks"
	"github.com/iterion-cloud/iterion/pkg/webhooks/prforge"
)

// pushManifest is a manifest declaring forge.push mode.
func pushManifest(slug, mode string) *bundle.Manifest {
	return &bundle.Manifest{Name: slug, Forge: &bundle.ForgeRequirements{Push: mode, TokenScopes: map[string]string{"repository": "write"}}}
}

// The server's push allowance, per manifest mode, lane fact and trust: an
// untrusted run pushes nothing; pr_head only on a verified same-repository
// head that is not the default branch; state_ref is the bot slug's own state
// branch; a manifest declaring nothing (or none at all) pushes nothing.
func TestGitPushAllowanceTable(t *testing.T) {
	head := gitPushFacts{prHead: "deps/bump-x", defaultBranch: "main"}
	for _, tc := range []struct {
		name  string
		lane  gitPushLane
		m     *bundle.Manifest
		slug  string
		facts gitPushFacts
		trust store.RunTrust
		want  store.RunGitPush
	}{
		{"branches, trusted", gitPushLaneBoard, pushManifest("feature-dev", "branches"), "feature-dev", gitPushFacts{defaultBranch: "main"}, store.RunTrustDefault,
			store.RunGitPush{Mode: "branches", DefaultBranch: "main", RepositoryWrite: true}},
		{"branches, untrusted", gitPushLaneWebhook, pushManifest("feature-dev", "branches"), "feature-dev", gitPushFacts{}, store.RunTrustFork,
			store.RunGitPush{Mode: "none"}},
		{"branches on a verified pull request head", gitPushLaneWebhook, pushManifest("docs-refresh", "branches"), "docs-refresh", head, store.RunTrustDefault,
			store.RunGitPush{Mode: "pr_head", Ref: "refs/heads/deps/bump-x", DefaultBranch: "main", RepositoryWrite: true}},
		{"branches on a lane naming no head", gitPushLaneManual, pushManifest("docs-refresh", "branches"), "docs-refresh", gitPushFacts{defaultBranch: "main"}, store.RunTrustDefault,
			store.RunGitPush{Mode: "branches", DefaultBranch: "main", RepositoryWrite: true}},
		{"branches whose head is the default branch", gitPushLaneWebhook, pushManifest("docs-refresh", "branches"), "docs-refresh", gitPushFacts{prHead: "main", defaultBranch: "main"}, store.RunTrustDefault,
			store.RunGitPush{Mode: "branches", DefaultBranch: "main", RepositoryWrite: true}},
		{"branches on a verified head, untrusted", gitPushLaneWebhook, pushManifest("docs-refresh", "branches"), "docs-refresh", head, store.RunTrustFork,
			store.RunGitPush{Mode: "none", DefaultBranch: "main"}},
		{"state_ref is the slug's branch on any lane", gitPushLaneSchedule, pushManifest("feed-watch", "state_ref"), "feed-watch", gitPushFacts{}, store.RunTrustDefault,
			store.RunGitPush{Mode: "state_ref", Ref: "refs/heads/iterion/state/feed-watch", RepositoryWrite: true}},
		{"state_ref, untrusted", gitPushLaneManual, pushManifest("feed-watch", "state_ref"), "feed-watch", gitPushFacts{}, store.RunTrustFork,
			store.RunGitPush{Mode: "none"}},
		{"pr_head on the payload's head", gitPushLaneWebhook, pushManifest("dep-update-guard", "pr_head"), "dep-update-guard", head, store.RunTrustDefault,
			store.RunGitPush{Mode: "pr_head", Ref: "refs/heads/deps/bump-x", DefaultBranch: "main", RepositoryWrite: true}},
		{"pr_head on a lane naming no head", gitPushLaneBoard, pushManifest("dep-update-guard", "pr_head"), "dep-update-guard", gitPushFacts{defaultBranch: "main"}, store.RunTrustDefault,
			store.RunGitPush{Mode: "none", DefaultBranch: "main", RepositoryWrite: true}},
		{"pr_head whose head is the default branch", gitPushLaneWebhook, pushManifest("dep-update-guard", "pr_head"), "dep-update-guard", gitPushFacts{prHead: "main", defaultBranch: "main"}, store.RunTrustDefault,
			store.RunGitPush{Mode: "none", DefaultBranch: "main", RepositoryWrite: true}},
		{"pr_head, untrusted", gitPushLaneWebhook, pushManifest("dep-update-guard", "pr_head"), "dep-update-guard", head, store.RunTrustFork,
			store.RunGitPush{Mode: "none", DefaultBranch: "main"}},
		{"none, repository write", gitPushLaneManual, pushManifest("review-pr", "none"), "review-pr", head, store.RunTrustDefault,
			store.RunGitPush{Mode: "none", DefaultBranch: "main", RepositoryWrite: true}},
		{"no forge block", gitPushLaneManual, &bundle.Manifest{Name: "review-pr"}, "review-pr", gitPushFacts{}, store.RunTrustDefault,
			store.RunGitPush{Mode: "none"}},
		{"no manifest", gitPushLaneManual, nil, "inline", gitPushFacts{}, store.RunTrustDefault,
			store.RunGitPush{Mode: "none"}},
	} {
		got, err := gitPushAllowance(tc.lane, tc.m, tc.slug, tc.facts, tc.trust)
		if err != nil || got == nil || *got != tc.want {
			t.Errorf("%s: gitPushAllowance = %+v, %v; want %+v", tc.name, got, err, tc.want)
		}
	}
	// A slug that names no single state branch, a default branch that is
	// not a branch, and a mode this server does not map are refusals.
	if _, err := gitPushAllowance(gitPushLaneSchedule, pushManifest("a/b", "state_ref"), "a/b", gitPushFacts{}, store.RunTrustDefault); !errors.Is(err, secrets.ErrGitPushMalformed) {
		t.Errorf("state_ref for slug a/b: err = %v, want ErrGitPushMalformed", err)
	}
	if _, err := gitPushAllowance(gitPushLaneWebhook, pushManifest("x", "branches"), "x", gitPushFacts{defaultBranch: "ma in"}, store.RunTrustDefault); !errors.Is(err, secrets.ErrGitPushMalformed) {
		t.Errorf("malformed default branch: err = %v, want ErrGitPushMalformed", err)
	}
	if _, err := gitPushAllowance(gitPushLaneWebhook, pushManifest("x", "everything"), "x", gitPushFacts{}, store.RunTrustDefault); err == nil {
		t.Error("an unmapped forge.push mode was accepted")
	}
}

// RepositoryWrite — the run's host-side clone credential may write the
// repository (the runner banks there) — is read from the served manifest's
// forge.token_scopes.repository at write, for a trusted run only: a banking
// bot that pushes nothing through the gateway still writes, a pure reader
// does not, and an untrusted run's commits are never written by its runner.
func TestGitPushAllowanceRepositoryWrite(t *testing.T) {
	scopes := func(level string) *bundle.Manifest {
		return &bundle.Manifest{Name: "bot", Forge: &bundle.ForgeRequirements{TokenScopes: map[string]string{"repository": level}}}
	}
	for _, tc := range []struct {
		name  string
		m     *bundle.Manifest
		trust store.RunTrust
		want  bool
	}{
		{"repository write, no push, trusted", scopes("write"), store.RunTrustDefault, true},
		{"repository admin, no push, trusted", scopes("admin"), store.RunTrustDefault, true},
		{"repository write, untrusted", scopes("write"), store.RunTrustFork, false},
		{"repository read", scopes("read"), store.RunTrustDefault, false},
		{"no forge block", &bundle.Manifest{Name: "bot"}, store.RunTrustDefault, false},
		{"no manifest", nil, store.RunTrustDefault, false},
	} {
		got, err := gitPushAllowance(gitPushLaneManual, tc.m, "bot", gitPushFacts{}, tc.trust)
		if err != nil {
			t.Fatalf("%s: gitPushAllowance: %v", tc.name, err)
		}
		if got.Mode != "none" || got.RepositoryWrite != tc.want {
			t.Errorf("%s: allowance = %+v, want mode none with RepositoryWrite %v", tc.name, *got, tc.want)
		}
	}
}

// The chokepoint decides alone: a spec that arrives with an allowance, or a
// repo-targeted launch whose lane stated none, is refused; a launch without
// a repository carries none; and the trust the run is published under —
// lowered by a fork source on Admitted — is the one the allowance reads.
func TestDecideGitPush(t *testing.T) {
	repo := "https://github.com/acme/widgets.git"
	from := systemLaunch("probe").pushing(gitPushLaneBoard, pushManifest("feature-dev", "branches"))

	preset := runview.LaunchSpec{RepoURL: repo, BotID: "feature-dev", GitPush: &store.RunGitPush{Mode: "branches"}}
	if err := decideGitPush(&preset, from); !errors.Is(err, errGitPushUndecided) {
		t.Errorf("a spec carrying an allowance: err = %v, want errGitPushUndecided", err)
	}
	unstated := runview.LaunchSpec{RepoURL: repo, BotID: "feature-dev"}
	if err := decideGitPush(&unstated, systemLaunch("probe")); !errors.Is(err, errGitPushUndecided) {
		t.Errorf("a lane stating nothing: err = %v, want errGitPushUndecided", err)
	}
	noRepo := runview.LaunchSpec{BotID: "feature-dev"}
	if err := decideGitPush(&noRepo, systemLaunch("probe")); err != nil || noRepo.GitPush != nil {
		t.Errorf("a launch with no repository: GitPush = %+v, err = %v; want none decided", noRepo.GitPush, err)
	}
	trusted := runview.LaunchSpec{RepoURL: repo, BotID: "feature-dev"}
	if err := decideGitPush(&trusted, from); err != nil || trusted.GitPush == nil || trusted.GitPush.Mode != "branches" {
		t.Fatalf("a trusted launch: GitPush = %+v, err = %v; want branches", trusted.GitPush, err)
	}
	inherited := runview.LaunchSpec{RepoURL: repo, BotID: "feature-dev", Admitted: &runview.GateAdmission{Trust: store.RunTrustFork}}
	if err := decideGitPush(&inherited, from); err != nil || inherited.GitPush == nil || inherited.GitPush.Mode != "none" {
		t.Errorf("a launch admitted under a fork source's trust: GitPush = %+v, err = %v; want none", inherited.GitPush, err)
	}
}

// prHeadProbeManifest declares the dependency guard's pr_head allowance.
const prHeadProbeManifest = "name: review-pr\nschema_version: 1\nforge:\n  push: pr_head\n  token_scopes:\n    repository: write\n"

// newPRHeadLaneServer is the clone lane server (real cloud publisher, the
// server's binder, a hand-entered forge_token) whose review-pr is a bundle
// declaring forge.push pr_head.
func newPRHeadLaneServer(t *testing.T) (*Server, *clonePublisher, *store.FilesystemRunStore) {
	t.Helper()
	return newPushLaneServer(t, prHeadProbeManifest)
}

// newPushLaneServer is newPRHeadLaneServer with review-pr's manifest given.
func newPushLaneServer(t *testing.T, manifest string) (*Server, *clonePublisher, *store.FilesystemRunStore) {
	t.Helper()
	s := newEgressServer(t)
	botsDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(botsDir, "review-pr"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"main.bot": cloneProbeBot, bundle.ManifestFile: manifest} {
		if err := os.WriteFile(filepath.Join(botsDir, "review-pr", name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	s.cfg.Bots.Paths = []string{botsDir}
	seedGenericSecret(t, s, "sec-hand", "forge_token", cloneLaneToken)
	rs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cp := &clonePublisher{runSecrets: secrets.NewMemoryRunSecretsStore()}
	pub := cloudpublisher.NewForTesting(cloudpublisher.Config{
		Store: rs, GenericSecrets: s.genericSecrets, BotBindings: s.botBindings,
		RunSecrets: cp.runSecrets, Sealer: s.sealer,
		Logger: iterlog.New(iterlog.LevelError, io.Discard),
	}, func(_ context.Context, msg *queue.RunMessage) error {
		cp.mu.Lock()
		defer cp.mu.Unlock()
		cp.published = append(cp.published, msg)
		return nil
	})
	pub.SetCloneCredentialBinder(s.CloneCredentialBinder())
	pub.SetRunForgeSecretsVetter(s.RunForgeSecretsVetter())
	// On a GitHub lane only an App connection's managed token reaches a run.
	manageCloneLaneSecret(t, s, forge.KindGitHubApp)
	s.webhookLaunchBot = nil
	s.runs = newTestRunviewService(t, "", runview.WithStore(rs), runview.WithLaunchPublisher(pub))
	return s, cp, rs
}

// A pull-request delivery hands a pr_head bot exactly the head branch the
// verified payload names, with the payload's default branch, sealed beside
// the clone credential and stored on the run. The operator's launch vars
// naming another source_branch change nothing: the allowance is never read
// from a launch var.
func TestAPullRequestDeliverySealsThePayloadHeadNotTheLaunchVars(t *testing.T) {
	s, pub, rs := newPRHeadLaneServer(t)
	cfg, pt := ghConfig(t, s)
	cfg.OperatorLaunchVars = map[string]string{"source_branch": "attacker/branch"}
	body := strings.Replace(ghOpenPR, `"clone_url": "https://github.com/acme/widgets.git"}`, `"clone_url": "https://github.com/acme/widgets.git", "default_branch": "main"}`, 1)
	if body == ghOpenPR {
		t.Fatal("precondition: the fixture's repository was not given a default_branch")
	}
	w := httptest.NewRecorder()
	s.handleGitHubWebhook(w, ghReq(ghCtx(cfg), body, prforge.EventHeaderPullRequest, pt))
	if n := pub.count(); n != 1 {
		t.Fatalf("published %d run(s), want 1 (code=%d body=%s, delivery error=%q)", n, w.Code, w.Body.String(), lastDeliveryError(t, s, cfg))
	}
	want := secrets.GitPushAllowance{Mode: secrets.GitPushPRHead, Ref: "refs/heads/feature/x", DefaultBranch: "main"}
	b := pub.bundle(t)
	if b.GitPush == nil || *b.GitPush != want {
		t.Fatalf("sealed git push = %+v, want %+v — the payload's head, never the launch var's %q", b.GitPush, want, "attacker/branch")
	}
	if b.CloneCredential == nil {
		t.Fatal("the allowance was sealed without the clone credential it governs")
	}
	pub.mu.Lock()
	runID := pub.published[0].RunID
	pub.mu.Unlock()
	r, err := rs.LoadRun(store.WithTenant(context.Background(), "t1"), runID)
	if err != nil {
		t.Fatal(err)
	}
	if r.GitPush == nil || *r.GitPush != (store.RunGitPush{Mode: "pr_head", Ref: "refs/heads/feature/x", DefaultBranch: "main", RepositoryWrite: true}) {
		t.Fatalf("stored git push = %+v, want the sealed allowance — every resume re-seals this value", r.GitPush)
	}
	if r.CloneForgeProvider != "github" {
		t.Fatalf("stored clone forge provider = %q, want the lane's github", r.CloneForgeProvider)
	}
}

// watcherManifest declares a state_ref allowance.
const watcherManifest = "name: watcher\nversion: 0.1.0\nschema_version: 1\nforge:\n  push: state_ref\n  token_scopes:\n    repository: write\n"

// A schedule's tick on a repository integration decides state_ref from the
// bot slug — never from a state_branch var on the row — and carries the
// integration's forge provider, so a hand-entered clone credential is bound
// to that forge's origins alone.
func TestAScheduledTickDecidesTheStateRefAndCarriesTheIntegrationProvider(t *testing.T) {
	s, _, pub := scheduledKickServer(t, map[string]map[string]string{
		"watcher": {"main.bot": spineProbeBot, "manifest.yaml": watcherManifest},
	})
	if err := s.forgeIntegrations.Create(context.Background(), forge.RepoIntegration{ID: "i2", TenantID: "t1", ConnectionID: "c1", Provider: forge.ProviderGitHub, RepoFullName: "acme/watched"}); err != nil {
		t.Fatal(err)
	}
	if err := s.launchScheduledBot(spineCtx(t), cloudsched.ScheduledBot{
		ID: "sb-watcher", TenantID: "t1", BotID: "watcher", Cron: "* * * * *", RepoIntegrationID: "i2",
		RepoURL: "https://github.com/acme/watched.git", RepoRef: "main",
		Vars: map[string]string{"state_branch": "main"}, NextFireAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("launchScheduledBot = %v", err)
	}
	spec := pub.lastSpec()
	if spec.GitPush == nil || *spec.GitPush != (store.RunGitPush{Mode: "state_ref", Ref: "refs/heads/iterion/state/watcher", RepositoryWrite: true}) {
		t.Fatalf("scheduled git push = %+v, want state_ref on refs/heads/iterion/state/watcher", spec.GitPush)
	}
	if spec.CloneForgeProvider != "github" {
		t.Fatalf("scheduled clone forge provider = %q, want the integration's github", spec.CloneForgeProvider)
	}
}

// A card naming an integration carries that integration's forge provider,
// and its bot's allowance is decided like any lane's.
func TestABoardCardCarriesItsIntegrationProvider(t *testing.T) {
	s, _, pub := scheduledKickServer(t, map[string]map[string]string{
		"watcher": {"main.bot": spineProbeBot, "manifest.yaml": watcherManifest},
	})
	seedIntegrationConfig(t, s, webhooks.Config{ID: "wh-gl", TenantID: "t1", Provider: webhooks.ProviderGitLab})
	board, err := native.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s.cfg.CloudBoardFor = func(string) native.BoardStore { return board }
	card, err := board.Create(native.Issue{Title: "watch", State: native.StateReady, Bot: "watcher",
		BotArgs: map[string]string{boardWebhookIDKey: "wh-gl", boardRepoURLKey: "https://gitlab.com/acme/widgets.git"}})
	if err != nil {
		t.Fatal(err)
	}
	// The dispatcher waits for the run to end; nothing runs it here, so the
	// wait is cut short once the launch is published.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := s.processBoardCard(ctx, "t1", *card); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("processBoardCard = %v", err)
	}
	if pub.count() != 1 {
		t.Fatalf("the card published %d run(s), want 1", pub.count())
	}
	spec := pub.lastSpec()
	if spec.CloneForgeProvider != "gitlab" {
		t.Fatalf("board clone forge provider = %q, want the card integration's gitlab", spec.CloneForgeProvider)
	}
	if spec.GitPush == nil || spec.GitPush.Mode != "state_ref" {
		t.Fatalf("board git push = %+v, want the bot's state_ref", spec.GitPush)
	}
}

// A repo-targeted POST /api/runs names its connection: the run carries that
// connection's forge provider, and an inline workflow — which resolves no
// bot manifest — pushes nothing.
func TestAManualRepoLaunchCarriesItsConnectionProvider(t *testing.T) {
	pub := &spinePublisher{}
	s := newOrgTestServer(t)
	seedGate(t, s, gateSpec{id: "t1"})
	s.cfg.Mode = "cloud"
	rs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s.cfg.Store = rs
	s.runs = newTestRunviewService(t, "", runview.WithStore(rs), runview.WithLaunchPublisher(pub))
	conns := connection.NewMemoryForgeStore()
	if err := conns.Create(context.Background(), forge.Connection{
		ID: "conn-1", TenantID: "t1", Provider: forge.ProviderForgejo, ForgeBaseURL: "https://codeberg.org",
		Kind: forge.KindPAT, ManagedSecretID: "sec-1",
	}); err != nil {
		t.Fatal(err)
	}
	s.forgeConnections = conns
	s.forgeOrchestrator = &forge.Orchestrator{}
	src, err := json.Marshal(spineProbeBot)
	if err != nil {
		t.Fatal(err)
	}
	ctx := auth.WithIdentity(context.Background(), auth.Identity{UserID: "u1", TeamID: "t1", OrgID: "t1", Role: identity.RoleMember})
	req := httptest.NewRequest(http.MethodPost, "/api/runs", strings.NewReader(`{"source":`+string(src)+`,"connection_id":"conn-1","repo_url":"https://codeberg.org/acme/widgets"}`)).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.handleLaunchRun(rec, req)
	if pub.count() != 1 {
		t.Fatalf("launch status = %d body = %s, want one published run", rec.Code, rec.Body.String())
	}
	spec := pub.lastSpec()
	if spec.CloneForgeProvider != "forgejo" {
		t.Fatalf("manual clone forge provider = %q, want the connection's forgejo", spec.CloneForgeProvider)
	}
	if spec.GitPush == nil || spec.GitPush.Mode != "none" {
		t.Fatalf("manual git push of an inline workflow = %+v, want none", spec.GitPush)
	}
}

// branchesProbeManifest declares the writers' branches allowance.
const branchesProbeManifest = "name: review-pr\nschema_version: 1\nforge:\n  push: branches\n  token_scopes:\n    repository: write\n"

// A pull-request delivery hands a branches bot the payload's verified head
// alone (pr_head): the gateway lets a branches run update only branches it
// created, and a writer launched on a pull request pushes onto that head.
func TestAPullRequestDeliveryPinsABranchesBotToThePayloadHead(t *testing.T) {
	s, pub, _ := newPushLaneServer(t, branchesProbeManifest)
	cfg, pt := ghConfig(t, s)
	body := strings.Replace(ghOpenPR, `"clone_url": "https://github.com/acme/widgets.git"}`, `"clone_url": "https://github.com/acme/widgets.git", "default_branch": "main"}`, 1)
	if body == ghOpenPR {
		t.Fatal("precondition: the fixture's repository was not given a default_branch")
	}
	w := httptest.NewRecorder()
	s.handleGitHubWebhook(w, ghReq(ghCtx(cfg), body, prforge.EventHeaderPullRequest, pt))
	if n := pub.count(); n != 1 {
		t.Fatalf("published %d run(s), want 1 (code=%d body=%s, delivery error=%q)", n, w.Code, w.Body.String(), lastDeliveryError(t, s, cfg))
	}
	want := secrets.GitPushAllowance{Mode: secrets.GitPushPRHead, Ref: "refs/heads/feature/x", DefaultBranch: "main"}
	if b := pub.bundle(t); b.GitPush == nil || *b.GitPush != want {
		t.Fatalf("sealed git push = %+v, want %+v", b.GitPush, want)
	}
}
