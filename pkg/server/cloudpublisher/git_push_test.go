package cloudpublisher

import (
	"context"
	"errors"
	"testing"

	"github.com/SocialGouv/iterion/pkg/dsl/ir"
	"github.com/SocialGouv/iterion/pkg/runview"
	"github.com/SocialGouv/iterion/pkg/secrets"
	"github.com/SocialGouv/iterion/pkg/store"
)

// openPublished opens the n-th published message's sealed bundle.
func (f *cloneLaunchFixture) openPublished(t *testing.T, n int) secrets.RunBundle {
	t.Helper()
	f.mu.Lock()
	msg := f.published[n]
	f.mu.Unlock()
	rec, err := f.runSecrets.Get(store.WithTenant(context.Background(), "team"), msg.SecretsRef)
	if err != nil {
		t.Fatal(err)
	}
	b, err := secrets.OpenRunBundle(mustDEKSealer(t, msg.BundleDEK), rec.TenantID, msg.RunnerPool, msg.RunID, rec.KeyID, rec.SealedBundle)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func (f *cloneLaunchFixture) launchPushing(t *testing.T, gp *store.RunGitPush) error {
	t.Helper()
	wf := &ir.Workflow{Name: "guard", Secrets: map[string]*ir.Secret{"forge_token": {}}}
	_, err := f.p.SubmitLaunch(store.WithIdentity(context.Background(), "team", "webhook:user"), "run-push", runview.LaunchSpec{
		FilePath: "guard.bot", Source: "workflow guard:\n  start -> done\n",
		RepoURL: "https://gitlab.com/acme/widgets.git", RepoRef: "deps/bump", BotID: "dep-update-guard",
		CloneForgeProvider: "gitlab", GitPush: gp,
	}, wf, &runview.CompiledSource{Hash: "hash"})
	return err
}

// The launch stores the server's allowance and the lane provider on the run
// and seals the allowance beside the clone credential; the resume re-seals
// the STORED allowance and binds the clone credential under the STORED
// provider — never a re-derivation, and never every provider's origins.
func TestTheResumeResealsTheStoredGitPushAndRebindsUnderTheStoredProvider(t *testing.T) {
	f := newCloneLaunchFixture(t)
	f.p.SetCloneCredentialBinder(f.recordingBinder("https://gitlab.com"))
	gp := &store.RunGitPush{Mode: "pr_head", Ref: "refs/heads/deps/bump", DefaultBranch: "main"}
	if err := f.launchPushing(t, gp); err != nil {
		t.Fatalf("SubmitLaunch: %v", err)
	}
	want := secrets.GitPushAllowance{Mode: secrets.GitPushPRHead, Ref: "refs/heads/deps/bump", DefaultBranch: "main"}
	if b := f.openPublished(t, 0); b.GitPush == nil || *b.GitPush != want {
		t.Fatalf("launch bundle git push = %+v, want %+v", b.GitPush, want)
	}
	ctx := store.WithIdentity(context.Background(), "team", "webhook:user")
	r, err := f.p.store.LoadRun(ctx, "run-push")
	if err != nil {
		t.Fatal(err)
	}
	if r.GitPush == nil || *r.GitPush != *gp || r.CloneForgeProvider != "gitlab" {
		t.Fatalf("stored run git push = %+v provider %q, want %+v on gitlab", r.GitPush, r.CloneForgeProvider, *gp)
	}
	if err := f.p.store.UpdateRunStatus(ctx, "run-push", store.RunStatusFailedResumable, "needs retry"); err != nil {
		t.Fatal(err)
	}
	wf := &ir.Workflow{Name: "guard", Secrets: map[string]*ir.Secret{"forge_token": {}}}
	if err := f.p.SubmitResume(context.Background(), runview.ResumeSpec{
		RunID: "run-push", Source: "workflow guard:\n  start -> done\n", Answers: map[string]any{"ok": true},
	}, wf, &runview.CompiledSource{Hash: "hash"}); err != nil {
		t.Fatalf("SubmitResume: %v", err)
	}
	if n := f.publishedCount(); n != 2 {
		t.Fatalf("published %d message(s), want launch + resume", n)
	}
	if b := f.openPublished(t, 1); b.GitPush == nil || *b.GitPush != want {
		t.Fatalf("resume bundle git push = %+v, want the stored %+v", b.GitPush, want)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.requests) != 2 || f.requests[1].ForgeProvider != "gitlab" {
		t.Fatalf("binder requests = %+v, want the resume bound under the stored provider gitlab", f.requests)
	}
}

// A launch carrying an allowance the seal would refuse is refused before
// anything is published.
func TestALaunchWithAMalformedGitPushIsRefused(t *testing.T) {
	f := newCloneLaunchFixture(t)
	f.p.SetCloneCredentialBinder(f.recordingBinder("https://gitlab.com"))
	err := f.launchPushing(t, &store.RunGitPush{Mode: "pr_head", Ref: "refs/tags/v1"})
	if !errors.Is(err, secrets.ErrGitPushMalformed) {
		t.Fatalf("SubmitLaunch = %v, want ErrGitPushMalformed", err)
	}
	if n := f.publishedCount(); n != 0 {
		t.Fatalf("a refused launch published %d message(s)", n)
	}
}
