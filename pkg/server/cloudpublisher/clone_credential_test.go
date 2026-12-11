package cloudpublisher

import (
	"context"
	"crypto/rand"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// fixedCloneBinder is a binder that binds every clone credential to origins.
func fixedCloneBinder(origins ...string) CloneCredentialBinder {
	return func(context.Context, CloneCredentialRequest) ([]string, error) {
		return append([]string(nil), origins...), nil
	}
}

// cloneLaunchFixture is a publisher that resolves a team forge_token for a
// repo-targeted launch and records every message it publishes.
type cloneLaunchFixture struct {
	p          *Publisher
	runSecrets *secrets.MemoryRunSecretsStore
	secretID   string
	mu         sync.Mutex
	published  []*queue.RunMessage
	requests   []CloneCredentialRequest
}

const cloneFixtureToken = "hand-entered-forge-token"

func newCloneLaunchFixture(t *testing.T) *cloneLaunchFixture {
	t.Helper()
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	sealer, err := secrets.NewKeyRingSealer(map[string][]byte{"default": key}, "default")
	if err != nil {
		t.Fatal(err)
	}
	gen := secrets.NewMemoryGenericSecretStore()
	f := &cloneLaunchFixture{runSecrets: secrets.NewMemoryRunSecretsStore(), secretID: secrets.NewGenericSecretID()}
	sealed, err := secrets.SealGenericSecret(sealer, f.secretID, []byte(cloneFixtureToken))
	if err != nil {
		t.Fatal(err)
	}
	if err := gen.Create(context.Background(), secrets.GenericSecret{
		ID: f.secretID, ScopeTeamID: "team", Name: "forge_token", SealedSecret: sealed, CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	f.p = &Publisher{
		store: st, genericSecrets: gen, botBindings: secrets.NewMemoryBotSecretBindingStore(),
		runSecrets: f.runSecrets, sealer: sealer,
		publishRun: func(_ context.Context, msg *queue.RunMessage) error {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.published = append(f.published, msg)
			return nil
		},
	}
	admitRunForgeSecrets(f.p)
	return f
}

// recordingBinder binds to origins and records each request.
func (f *cloneLaunchFixture) recordingBinder(origins ...string) CloneCredentialBinder {
	return func(_ context.Context, req CloneCredentialRequest) ([]string, error) {
		f.mu.Lock()
		f.requests = append(f.requests, req)
		f.mu.Unlock()
		return append([]string(nil), origins...), nil
	}
}

func (f *cloneLaunchFixture) launch(t *testing.T, repoURL, provider string) error {
	t.Helper()
	// The workflow declares no secret: the server resolves the clone
	// credential itself for a repo-targeted run.
	wf := &ir.Workflow{Name: "review"}
	_, err := f.p.SubmitLaunch(store.WithIdentity(context.Background(), "team", "webhook:user"), "run-clone", runview.LaunchSpec{
		FilePath: "review.bot", Source: "workflow review:\n  start -> done\n",
		RepoURL: repoURL, RepoRef: "main", BotID: "review-pr", CloneForgeProvider: provider,
	}, wf, &runview.CompiledSource{Hash: "hash"})
	return err
}

func (f *cloneLaunchFixture) publishedCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.published)
}

// A repo-targeted launch whose repository URL is on no origin its forge
// credential is bound to is refused before anything is sealed or published:
// the runner never receives the token for that host.
func TestALaunchOutsideTheCloneCredentialOriginsIsRefusedAndPublishesNothing(t *testing.T) {
	f := newCloneLaunchFixture(t)
	f.p.SetCloneCredentialBinder(f.recordingBinder("https://github.com", "https://api.github.com"))
	err := f.launch(t, "https://evil.example/acme/widgets.git", "github")
	if !errors.Is(err, ErrCloneOutsideCredentialOrigins) {
		t.Fatalf("SubmitLaunch = %v, want ErrCloneOutsideCredentialOrigins", err)
	}
	if n := f.publishedCount(); n != 0 {
		t.Fatalf("a refused launch published %d message(s)", n)
	}
	if strings.Contains(err.Error(), "github.com") {
		t.Fatalf("the refusal lists the credential's origins (%v): a hand-entered secret's are the operator's host list", err)
	}
}

// A launch with a forge credential and no binder installed is refused: the
// publisher never seals a forge credential nobody bound.
func TestALaunchWithoutACloneCredentialBinderIsRefused(t *testing.T) {
	f := newCloneLaunchFixture(t)
	err := f.launch(t, "https://github.com/acme/widgets.git", "github")
	if err == nil || !strings.Contains(err.Error(), "no clone credential binder") {
		t.Fatalf("SubmitLaunch = %v, want the missing-binder refusal", err)
	}
	if n := f.publishedCount(); n != 0 {
		t.Fatalf("a refused launch published %d message(s)", n)
	}
}

// The witness: on its bound origin the launch publishes, and the sealed
// bundle carries the clone credential in its own field — the token, the
// origins the binder answered and the record it came from — while the
// binder was asked about the resolved secret's record and the lane's forge.
func TestALaunchOnTheBoundOriginSealsTheCloneCredential(t *testing.T) {
	f := newCloneLaunchFixture(t)
	origins := []string{"https://github.com", "https://api.github.com"}
	f.p.SetCloneCredentialBinder(f.recordingBinder(origins...))
	if err := f.launch(t, "https://github.com/acme/widgets.git", "github"); err != nil {
		t.Fatalf("SubmitLaunch on the bound origin: %v", err)
	}
	if n := f.publishedCount(); n != 1 {
		t.Fatalf("published %d message(s), want 1", n)
	}
	msg := f.published[0]
	rec, err := f.runSecrets.Get(store.WithTenant(context.Background(), "team"), msg.SecretsRef)
	if err != nil {
		t.Fatal(err)
	}
	bundle, err := secrets.OpenRunBundle(mustDEKSealer(t, msg.BundleDEK), rec.TenantID, msg.RunnerPool, msg.RunID, rec.KeyID, rec.SealedBundle)
	if err != nil {
		t.Fatal(err)
	}
	cc := bundle.CloneCredential
	if cc == nil {
		t.Fatal("the bundle carries no clone credential")
	}
	if cc.Name != "forge_token" || cc.Token != cloneFixtureToken || cc.Ref != f.secretID || !slices.Equal(cc.Origins, origins) {
		t.Fatalf("clone credential = name %q ref %q origins %v (token match %v), want forge_token from %s bound to %v",
			cc.Name, cc.Ref, cc.Origins, cc.Token == cloneFixtureToken, f.secretID, origins)
	}
	if len(f.requests) != 1 || f.requests[0].SecretID != f.secretID || f.requests[0].ForgeProvider != "github" || f.requests[0].TenantID != "team" {
		t.Fatalf("binder requests = %+v, want one for secret %s on team's github lane", f.requests, f.secretID)
	}
}
