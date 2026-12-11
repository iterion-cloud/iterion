package cloudpublisher

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
)

const pinnedCloneToken = "pinned-connection-token"

// storePinnedSecret adds a team record no workflow name resolves by itself
// (its name is not a clone credential name): only a launch pin reaches it.
func (f *cloneLaunchFixture) storePinnedSecret(t *testing.T) string {
	t.Helper()
	id := secrets.NewGenericSecretID()
	sealed, err := secrets.SealGenericSecret(f.p.sealer, id, []byte(pinnedCloneToken))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.p.genericSecrets.Create(context.Background(), secrets.GenericSecret{
		ID: id, ScopeTeamID: "team", Name: "connection_managed", SealedSecret: sealed, CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	return id
}

// launchWith submits a launch of wf on the repository with spec's other
// fields filled.
func (f *cloneLaunchFixture) launchWith(t *testing.T, wf *ir.Workflow, mut func(*runview.LaunchSpec)) error {
	t.Helper()
	spec := runview.LaunchSpec{
		FilePath: "review.bot", Source: "workflow review:\n  start -> done\n",
		RepoURL: "https://gitlab.com/acme/widgets.git", RepoRef: "main", BotID: "review-pr", CloneForgeProvider: "gitlab",
	}
	if mut != nil {
		mut(&spec)
	}
	_, err := f.p.SubmitLaunch(store.WithIdentity(context.Background(), "team", "webhook:user"), "run-clone", spec, wf, &runview.CompiledSource{Hash: "hash"})
	return err
}

// A repo-targeted run of a workflow that declares no secret at all gets its
// clone credential from the launch's forge_token pin: the server resolves
// the clone credential names itself, never only the declared ones.
func TestARepoRunDeclaringNoSecretSealsTheCloneCredentialFromThePin(t *testing.T) {
	f := newCloneLaunchFixture(t)
	f.p.SetCloneCredentialBinder(f.recordingBinder("https://gitlab.com"))
	pinned := f.storePinnedSecret(t)
	err := f.launchWith(t, &ir.Workflow{Name: "review"}, func(s *runview.LaunchSpec) {
		s.SecretOverrides = map[string]string{"forge_token": pinned}
	})
	if err != nil {
		t.Fatalf("SubmitLaunch: %v", err)
	}
	// No LLM credential and no declared secret: the bundle is sealed for
	// the clone credential alone, or not at all.
	if n := f.publishedCount(); n != 1 || f.published[0].SecretsRef == "" {
		t.Fatal("a repo-targeted run declaring no secret sealed no clone credential: its launch published no bundle")
	}
	cc := f.openPublished(t, 0).CloneCredential
	if cc == nil {
		t.Fatal("a repo-targeted run declaring no secret sealed no clone credential")
	}
	if cc.Name != "forge_token" || cc.Token != pinnedCloneToken || cc.Ref != pinned {
		t.Fatalf("clone credential = name %q ref %q (pinned token %v), want forge_token from the pinned record %s", cc.Name, cc.Ref, cc.Token == pinnedCloneToken, pinned)
	}
}

// The clone credential travels in its own field only: after sealing, no
// generic secret map of the bundle holds any clone credential name, while
// the workflow's own declared secret is still there.
func TestTheSealedBundleCarriesNoCloneCredentialAmongItsGenericSecrets(t *testing.T) {
	f := newCloneLaunchFixture(t)
	f.p.SetCloneCredentialBinder(f.recordingBinder("https://gitlab.com"))
	apiID := secrets.NewGenericSecretID()
	sealed, err := secrets.SealGenericSecret(f.p.sealer, apiID, []byte("api-value"))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.p.genericSecrets.Create(context.Background(), secrets.GenericSecret{
		ID: apiID, ScopeTeamID: "team", Name: "api_token", SealedSecret: sealed, CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	wf := &ir.Workflow{Name: "review", Secrets: map[string]*ir.Secret{"api_token": {}}}
	if err := f.launchWith(t, wf, nil); err != nil {
		t.Fatalf("SubmitLaunch: %v", err)
	}
	b := f.openPublished(t, 0)
	if b.CloneCredential == nil || b.CloneCredential.Token != cloneFixtureToken {
		t.Fatal("the witness failed: the bundle carries no clone credential from the team's forge_token")
	}
	if b.GenericSecrets["api_token"] != "api-value" {
		t.Fatal("the witness failed: the workflow's declared api_token is not among the generic secrets")
	}
	for _, name := range secrets.CloneCredentialNames {
		if _, ok := b.GenericSecrets[name]; ok {
			t.Fatalf("GenericSecrets carries %q: a clone credential would be mounted into the run", name)
		}
		if _, ok := b.GenericSecretRefs[name]; ok {
			t.Fatalf("GenericSecretRefs carries %q", name)
		}
		if _, ok := b.GenericSecretHosts[name]; ok {
			t.Fatalf("GenericSecretHosts carries %q", name)
		}
	}
}

// A workflow declaring a clone credential name is refused at the launch's
// first judgement, before the pool, the credential walk or anything else:
// a fork-trust launch naming no fork pool, which the pool resolution would
// refuse on its own, is refused for its declaration first.
func TestAWorkflowDeclaringACloneCredentialIsRefusedAtTheLaunchChokepoint(t *testing.T) {
	for _, name := range []string{"forge_token", "gitlab_token"} {
		f := newCloneLaunchFixture(t)
		f.p.SetCloneCredentialBinder(f.recordingBinder("https://gitlab.com"))
		wf := &ir.Workflow{Name: "review", Secrets: map[string]*ir.Secret{name: {As: "file", Optional: true}}}
		err := f.launchWith(t, wf, func(s *runview.LaunchSpec) { s.Trust = store.RunTrustFork })
		if !errors.Is(err, ErrRunForgeCredentialRefused) || !errors.Is(err, secrets.ErrCloneCredentialDeclared) {
			t.Fatalf("%s: SubmitLaunch = %v, want ErrRunForgeCredentialRefused and secrets.ErrCloneCredentialDeclared", name, err)
		}
		if n := f.publishedCount(); n != 0 || len(f.requests) != 0 {
			t.Fatalf("%s: a refused launch published %d message(s) and bound %d credential(s)", name, n, len(f.requests))
		}
		if _, lerr := f.p.store.LoadRun(store.WithIdentity(context.Background(), "team", "webhook:user"), "run-clone"); lerr == nil {
			t.Fatalf("%s: a refused launch persisted its run", name)
		}
	}
}

// The credential walk refuses the same declaration on its own: a caller
// that reaches it past the launch chokepoint is still refused.
func TestTheCredentialWalkRefusesADeclaredCloneCredential(t *testing.T) {
	f := newCloneLaunchFixture(t)
	f.p.SetCloneCredentialBinder(f.recordingBinder("https://gitlab.com"))
	wf := &ir.Workflow{Name: "review", Secrets: map[string]*ir.Secret{"github_token": {As: "env"}}}
	ctx := store.WithTenant(context.Background(), "team")
	_, err := f.p.resolveAndSealCredentials(ctx, "run-walk", "", "team", "owner", "review-pr", "", wf, nil, nil, model.RouteView{Workflow: wf}, nil, store.RunTrustDefault, nil, nil, nil, boundaryDerived, cloneTarget{repoURL: "https://gitlab.com/acme/widgets.git", forgeProvider: "gitlab"})
	if !errors.Is(err, ErrRunForgeCredentialRefused) || !errors.Is(err, secrets.ErrCloneCredentialDeclared) {
		t.Fatalf("resolveAndSealCredentials = %v, want the typed refusal of the declared github_token", err)
	}
}

// A run whose stored allowance writes its repository, and for which no clone
// credential resolves, is refused at launch, typed, with the remedy. The
// same run writing nothing clones anonymously.
func TestAWriteRunWithNoCloneCredentialIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name    string
		gp      *store.RunGitPush
		refused bool
	}{
		{"branches push", &store.RunGitPush{Mode: "branches", DefaultBranch: "main"}, true},
		{"repository write", &store.RunGitPush{Mode: "none", RepositoryWrite: true}, true},
		{"read-only", &store.RunGitPush{Mode: "none"}, false},
	} {
		f := newCloneLaunchFixture(t)
		f.p.genericSecrets = secrets.NewMemoryGenericSecretStore()
		f.p.SetCloneCredentialBinder(f.recordingBinder("https://gitlab.com"))
		err := f.launchWith(t, &ir.Workflow{Name: "review"}, func(s *runview.LaunchSpec) { s.GitPush = tc.gp })
		if !tc.refused {
			if err != nil {
				t.Fatalf("%s: SubmitLaunch = %v, want an anonymous clone launched", tc.name, err)
			}
			continue
		}
		if !errors.Is(err, ErrWriteRunWithoutCloneCredential) {
			t.Fatalf("%s: SubmitLaunch = %v, want ErrWriteRunWithoutCloneCredential", tc.name, err)
		}
		if n := f.publishedCount(); n != 0 {
			t.Fatalf("%s: a refused launch published %d message(s)", tc.name, n)
		}
	}
}

// An untrusted run gets no clone credential, from the same store and pin a
// trusted run of the same fixture resolves it from (the witness arm).
func TestAnUntrustedRunGetsNoCloneCredential(t *testing.T) {
	for _, tc := range []struct {
		trust store.RunTrust
		want  bool
	}{{store.RunTrustDefault, true}, {store.RunTrustFork, false}} {
		f := newCloneLaunchFixture(t)
		f.p.SetCloneCredentialBinder(f.recordingBinder("https://gitlab.com"))
		ctx := store.WithTenant(context.Background(), "team")
		wf := &ir.Workflow{Name: "review"}
		runID := "run-" + string(tc.trust)
		creds, err := f.p.resolveAndSealCredentials(ctx, runID, "", "team", "owner", "review-pr", "", wf, nil, nil, model.RouteView{Workflow: wf}, nil, tc.trust, nil, nil, nil, boundaryDerived, cloneTarget{repoURL: "https://gitlab.com/acme/widgets.git", forgeProvider: "gitlab"})
		if err != nil {
			t.Fatalf("trust %q: resolveAndSealCredentials: %v", tc.trust, err)
		}
		b := bundleOf(t, f.p, f.runSecrets, ctx, runID, creds.secretsRef, string(creds.dek))
		if got := b.CloneCredential != nil; got != tc.want {
			t.Fatalf("trust %q: bundle carries a clone credential = %v, want %v", tc.trust, got, tc.want)
		}
		if !tc.want && len(f.requests) != 0 {
			t.Fatalf("trust %q: the clone credential was bound %d time(s)", tc.trust, len(f.requests))
		}
	}
}

// The shipped security-posture bot still declares forge_token (its rewrite
// is pending, and the catalog guard exempts it by name): its launch is
// refused at the chokepoint, so the exemption opens no path to a mounted
// forge token.
func TestTheShippedSecurityPostureLaunchIsRefused(t *testing.T) {
	wf := compileShippedBot(t, "security-posture")
	if _, declared := wf.Secrets["forge_token"]; !declared {
		t.Skip("security-posture no longer declares forge_token: this witness has nothing left to refuse")
	}
	f := newCloneLaunchFixture(t)
	f.p.SetCloneCredentialBinder(f.recordingBinder("https://github.com"))
	err := f.launchWith(t, wf, func(s *runview.LaunchSpec) {
		s.RepoURL, s.CloneForgeProvider, s.BotID = "https://github.com/acme/widgets.git", "github", "security-posture"
	})
	if !errors.Is(err, ErrRunForgeCredentialRefused) || !errors.Is(err, secrets.ErrCloneCredentialDeclared) {
		t.Fatalf("SubmitLaunch(security-posture) = %v, want the typed refusal of its declared forge_token", err)
	}
	if n := f.publishedCount(); n != 0 {
		t.Fatalf("the refused launch published %d message(s)", n)
	}
}
