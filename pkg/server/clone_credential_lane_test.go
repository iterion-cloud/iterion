package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/bundle"
	"github.com/iterion-cloud/iterion/pkg/forge"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/server/cloudpublisher"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/trigger"
	"github.com/iterion-cloud/iterion/pkg/webhooks"
	"github.com/iterion-cloud/iterion/pkg/webhooks/prforge"
)

// cloneProbeBot is a review-pr that declares no secret, as every
// repo-targeted catalog bot: the server resolves its clone credential itself.
const cloneProbeBot = "workflow review_pr:\n  worktree: none\n  entry: done\n"

const cloneLaneToken = "hand-entered-github-pat"

// clonePublisher is the real cloud publisher behind the server's run
// service, with the server's clone credential binder installed as
// production installs it, recording what it publishes.
type clonePublisher struct {
	runSecrets *secrets.MemoryRunSecretsStore
	mu         sync.Mutex
	published  []*queue.RunMessage
}

func (p *clonePublisher) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.published)
}

// bundle opens the only published message's sealed bundle as the runner
// does.
func (p *clonePublisher) bundle(t *testing.T) secrets.RunBundle {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.published) != 1 {
		t.Fatalf("published %d message(s), want 1", len(p.published))
	}
	msg := p.published[0]
	rec, err := p.runSecrets.Get(store.WithTenant(context.Background(), msg.TenantID), msg.SecretsRef)
	if err != nil {
		t.Fatalf("read the sealed bundle: %v", err)
	}
	dek, err := secrets.NewAESGCMSealer(msg.BundleDEK)
	if err != nil {
		t.Fatal(err)
	}
	b, err := secrets.OpenRunBundle(dek, msg.TenantID, msg.RunnerPool, msg.RunID, rec.KeyID, rec.SealedBundle)
	if err != nil {
		t.Fatalf("open the sealed bundle: %v", err)
	}
	return b
}

// newCloneLaneServer is the egress test server whose run service publishes
// through a real cloud publisher, with review-pr declaring no secret and a
// hand-entered (no connection manages it) forge_token in team t1, which the
// server resolves as the run's clone credential.
func newCloneLaneServer(t *testing.T) (*Server, *clonePublisher) {
	t.Helper()
	s := newEgressServer(t)
	if err := os.WriteFile(filepath.Join(s.cfg.WorkDir, "bots", "review-pr.bot"), []byte(cloneProbeBot), 0o644); err != nil {
		t.Fatal(err)
	}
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
	s.webhookLaunchBot = nil
	s.runs = newTestRunviewService(t, "", runview.WithStore(rs), runview.WithLaunchPublisher(pub))
	return s, cp
}

// ghOpenPRCloning is the GitHub PR-open delivery whose repository.clone_url
// names cloneURL; every other URL stays on github.com.
func ghOpenPRCloning(t *testing.T, cloneURL string) string {
	t.Helper()
	body := strings.Replace(ghOpenPR, `"clone_url": "https://github.com/acme/widgets.git"`, `"clone_url": "`+cloneURL+`"`, 1)
	if cloneURL != "https://github.com/acme/widgets.git" && body == ghOpenPR {
		t.Fatal("precondition: the fixture's clone_url was not rewritten")
	}
	return body
}

// On an UNPINNED GitHub webhook the forge_token a GitHub App connection
// manages is bound to its connection's origins: a payload whose clone_url
// names another origin — an attacker's host, or another forge's SaaS —
// launches nothing, and no bundle carrying the token is published. The
// witness on github.com publishes one run whose bundle carries the clone
// credential bound to github.com's origins only. (A hand-entered token on a
// GitHub lane is refused whatever its clone_url:
// TestAGitHubLaneLaunchRefusesAPersonalForgeTokenAndSealsNothing.)
func TestUnpinnedGitHubWebhookRefusesAnAppTokenForAPayloadCloneURLOffItsForge(t *testing.T) {
	for name, cloneURL := range map[string]string{
		"an attacker's host":   "https://evil.example/acme/widgets.git",
		"another forge's SaaS": "https://gitlab.com/acme/widgets.git",
	} {
		t.Run(name, func(t *testing.T) {
			s, pub := newCloneLaneServer(t)
			manageCloneLaneSecret(t, s, forge.KindGitHubApp)
			cfg, pt := ghConfig(t, s)
			w := httptest.NewRecorder()
			s.handleGitHubWebhook(w, ghReq(ghCtx(cfg), ghOpenPRCloning(t, cloneURL), prforge.EventHeaderPullRequest, pt))
			if n := pub.count(); n != 0 {
				t.Fatalf("a delivery cloning %s published %d run(s) carrying the forge token (code=%d body=%s)", cloneURL, n, w.Code, w.Body.String())
			}
			if got := lastDeliveryError(t, s, cfg); !strings.Contains(got, "repository URL") {
				t.Fatalf("delivery error = %q, want the clone credential refusal", got)
			}
		})
	}
	t.Run("witness: github.com", func(t *testing.T) {
		s, pub := newCloneLaneServer(t)
		manageCloneLaneSecret(t, s, forge.KindGitHubApp)
		cfg, pt := ghConfig(t, s)
		w := httptest.NewRecorder()
		s.handleGitHubWebhook(w, ghReq(ghCtx(cfg), ghOpenPRCloning(t, "https://github.com/acme/widgets.git"), prforge.EventHeaderPullRequest, pt))
		if n := pub.count(); n != 1 {
			t.Fatalf("a delivery cloning github.com published %d run(s), want 1 (code=%d body=%s, delivery error=%q)", n, w.Code, w.Body.String(), lastDeliveryError(t, s, cfg))
		}
		cc := pub.bundle(t).CloneCredential
		want := []string{"https://github.com", "https://api.github.com"}
		if cc == nil || cc.Name != "forge_token" || cc.Token != cloneLaneToken || cc.Ref != "sec-hand" || !slices.Equal(cc.Origins, want) {
			t.Fatalf("clone credential = %s, want forge_token from sec-hand bound to %v", describeClone(cc, cloneLaneToken), want)
		}
	})
}

// The trigger spine's direct launcher — the one connector pairs, forge
// events and custom emits launch through — hands the run the URL its event
// named. A hand-entered forge_token on a lane that names no forge is bound
// to the forges' SaaS origins and the operator's list: an event URL on
// another host launches nothing; the witness on gitlab.com launches (on
// github.com a hand-entered token is refused: no run receives a GitHub
// personal token).
func TestTriggerLaunchRefusesAHandEnteredTokenForAnEventURLOffEveryBoundOrigin(t *testing.T) {
	plan := func(repoURL string) trigger.LaunchPlan {
		return trigger.LaunchPlan{
			BotID: "review-pr", TenantID: "t1", Mode: bundle.ExecutionDirect, RepoURL: repoURL, RepoRef: "main",
			Event: trigger.Event{ID: "custom:probe:1", Source: trigger.SourceCustom, Kind: "probe", TenantID: "t1", OccurredAt: time.Now().UTC()},
		}
	}
	t.Run("an attacker's host", func(t *testing.T) {
		s, pub := newCloneLaneServer(t)
		_, err := s.triggerLauncher().Launch(spineCtx(t), plan("https://evil.example/acme/widgets.git"))
		if !errors.Is(err, cloudpublisher.ErrCloneOutsideCredentialOrigins) {
			t.Fatalf("trigger Launch = %v, want ErrCloneOutsideCredentialOrigins", err)
		}
		if n := pub.count(); n != 0 {
			t.Fatalf("a refused launch published %d run(s)", n)
		}
	})
	t.Run("witness: gitlab.com", func(t *testing.T) {
		s, pub := newCloneLaneServer(t)
		if _, err := s.triggerLauncher().Launch(spineCtx(t), plan("https://gitlab.com/acme/widgets.git")); err != nil {
			t.Fatalf("trigger Launch on gitlab.com: %v", err)
		}
		if cc := pub.bundle(t).CloneCredential; cc == nil || !slices.Contains(cc.Origins, "https://github.com") || !slices.Contains(cc.Origins, "https://gitlab.com") {
			t.Fatalf("clone credential = %s, want one bound to every forge's SaaS origin (the lane names no forge)", describeClone(cc, cloneLaneToken))
		}
	})
}

// The binder decides a secret's origins from its provenance, read from the
// store, never from the request: a secret a connection manages reaches that
// connection's base whatever lane launched the run, a hand-entered one its
// lane provider's SaaS origin, and a bot binding's hosts only narrow — to
// nothing, a refusal.
func TestCloneCredentialBinderBindsByProvenance(t *testing.T) {
	s := newEgressServer(t)
	seedManagedConnection(t, s, "conn-ghe", forge.ProviderGitHub, "https://ghe.example", "pat", "sec-managed", "managed-token")
	seedGenericSecret(t, s, "sec-hand", "forge_token", "hand-token")
	bind := s.CloneCredentialBinder()
	ctx := context.Background()

	got, err := bind(ctx, cloudpublisher.CloneCredentialRequest{TenantID: "t1", SecretName: "forge_token", SecretID: "sec-managed", ForgeProvider: "github", RepoURL: "https://ghe.example/acme/w.git"})
	if err != nil || !slices.Equal(got, []string{"https://ghe.example"}) {
		t.Fatalf("managed secret: origins = %v, %v; want [https://ghe.example] — its connection's base, not the lane's SaaS", got, err)
	}
	got, err = bind(ctx, cloudpublisher.CloneCredentialRequest{TenantID: "t1", SecretName: "forge_token", SecretID: "sec-hand", ForgeProvider: "gitlab", RepoURL: "https://gitlab.com/acme/w.git"})
	if err != nil || !slices.Equal(got, []string{"https://gitlab.com"}) {
		t.Fatalf("hand-entered secret on a gitlab lane: origins = %v, %v; want [https://gitlab.com]", got, err)
	}
	_, err = bind(ctx, cloudpublisher.CloneCredentialRequest{TenantID: "t1", SecretName: "forge_token", SecretID: "sec-managed", BindingHosts: []string{"github.com"}, RepoURL: "https://ghe.example/acme/w.git"})
	if !errors.Is(err, errForgeEgressRefused) {
		t.Fatalf("a binding narrowing the managed secret to no origin of it: err = %v, want a refusal", err)
	}
}

// The forge_base_url a pinned webhook hands its runs is the pin's canonical
// origin and path — the same base the lane's server-side calls address —
// never the stored spelling, and a malformed pin hands none.
func TestWithForgeBaseURLStampsTheCanonicalPin(t *testing.T) {
	for pin, want := range map[string]string{
		"https://GHE.Example.:443/":         "https://ghe.example",
		"https://gitlab.corp.example/sub/":  "https://gitlab.corp.example/sub",
		"https://forge.example:8443/gitea/": "https://forge.example:8443/gitea",
	} {
		vars := withForgeBaseURL(map[string]string{}, webhooks.Config{ForgeBaseURL: pin})
		if got := vars["forge_base_url"]; got != want {
			t.Errorf("pin %q: forge_base_url = %q, want %q", pin, got, want)
		}
	}
	for _, pin := range []string{"", "https://user:pw@ghe.example", "ftp://ghe.example"} {
		if got, ok := withForgeBaseURL(map[string]string{}, webhooks.Config{ForgeBaseURL: pin})["forge_base_url"]; ok {
			t.Errorf("pin %q: forge_base_url = %q, want none", pin, got)
		}
	}
}

// describeClone renders a clone credential for a failure message without
// its token.
func describeClone(cc *secrets.CloneCredential, wantToken string) string {
	if cc == nil {
		return "<nil>"
	}
	return fmt.Sprintf("{name %q ref %q origins %v token-matches %v}", cc.Name, cc.Ref, cc.Origins, cc.Token == wantToken)
}
