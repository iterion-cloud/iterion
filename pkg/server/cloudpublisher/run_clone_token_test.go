package cloudpublisher

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/SocialGouv/iterion/pkg/dsl/ir"
	"github.com/SocialGouv/iterion/pkg/runview"
	"github.com/SocialGouv/iterion/pkg/secrets"
	"github.com/SocialGouv/iterion/pkg/store"
)

// sealedCloneCredential opens the one published message's bundle and returns
// its clone credential.
func (f *cloneLaunchFixture) sealedCloneCredential(t *testing.T) *secrets.CloneCredential {
	t.Helper()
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
	if bundle.CloneCredential == nil {
		t.Fatal("the bundle carries no clone credential")
	}
	return bundle.CloneCredential
}

// A credential whose forge mints per-run tokens is sealed as the run's own
// token — its value, its record and its expiry — never the stored
// connection-wide value; and the minter is asked for this run, this secret
// and this repository.
func TestALaunchWithAPerRunMinterSealsTheMintedTokenNotTheStoredOne(t *testing.T) {
	f := newCloneLaunchFixture(t)
	f.p.SetCloneCredentialBinder(fixedCloneBinder("https://github.com"))
	exp := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	var asked []RunCloneTokenRequest
	f.p.SetRunCloneTokenMinter(func(_ context.Context, req RunCloneTokenRequest) (RunCloneTokenGrant, bool, error) {
		asked = append(asked, req)
		return RunCloneTokenGrant{Token: "ghs_per_run", ExpiresAt: exp, Ref: "rec-per-run"}, true, nil
	})
	if err := f.launch(t, "https://github.com/acme/widgets.git", "github"); err != nil {
		t.Fatalf("SubmitLaunch: %v", err)
	}
	cc := f.sealedCloneCredential(t)
	if cc.Token != "ghs_per_run" || cc.Ref != "rec-per-run" || !cc.ExpiresAt.Equal(exp) {
		t.Fatalf("clone credential = ref %q expires %v (per-run token %v, stored token %v), want the per-run grant",
			cc.Ref, cc.ExpiresAt, cc.Token == "ghs_per_run", cc.Token == cloneFixtureToken)
	}
	if len(asked) != 1 || asked[0].RunID != "run-clone" || asked[0].SecretID != f.secretID || asked[0].TenantID != "team" ||
		asked[0].RepoURL != "https://github.com/acme/widgets.git" || asked[0].SecretName != "forge_token" {
		t.Fatalf("minter requests = %+v", asked)
	}
}

// A per-run mint that fails refuses the launch: the run never falls back to
// the connection-wide token, and nothing is published.
func TestALaunchWhosePerRunMintFailsIsRefusedAndPublishesNothing(t *testing.T) {
	f := newCloneLaunchFixture(t)
	f.p.SetCloneCredentialBinder(fixedCloneBinder("https://github.com"))
	boom := errors.New("installation token mint refused")
	f.p.SetRunCloneTokenMinter(func(context.Context, RunCloneTokenRequest) (RunCloneTokenGrant, bool, error) {
		return RunCloneTokenGrant{}, false, boom
	})
	err := f.launch(t, "https://github.com/acme/widgets.git", "github")
	if !errors.Is(err, boom) {
		t.Fatalf("SubmitLaunch = %v, want the mint's refusal", err)
	}
	if n := f.publishedCount(); n != 0 {
		t.Fatalf("a launch whose per-run mint failed published %d message(s)", n)
	}
}

// A credential whose forge mints nothing per run keeps the stored value.
func TestALaunchWhoseCredentialMintsNothingKeepsTheStoredValue(t *testing.T) {
	f := newCloneLaunchFixture(t)
	f.p.SetCloneCredentialBinder(fixedCloneBinder("https://github.com"))
	f.p.SetRunCloneTokenMinter(func(context.Context, RunCloneTokenRequest) (RunCloneTokenGrant, bool, error) {
		return RunCloneTokenGrant{Token: "must-not-be-used", Ref: "nope"}, false, nil
	})
	if err := f.launch(t, "https://github.com/acme/widgets.git", "github"); err != nil {
		t.Fatalf("SubmitLaunch: %v", err)
	}
	cc := f.sealedCloneCredential(t)
	if cc.Token != cloneFixtureToken || cc.Ref != f.secretID {
		t.Fatalf("clone credential ref %q (stored token %v), want the stored secret %s", cc.Ref, cc.Token == cloneFixtureToken, f.secretID)
	}
}

// The minter is asked with the run's stored RepositoryWrite — the launch
// chokepoint's reading of the served manifest — at launch and again at
// resume, so a banking bot's per-run token can write; a run whose stored
// allowance says nothing asks for none.
func TestTheMinterReceivesTheStoredRepositoryWrite(t *testing.T) {
	for _, want := range []bool{true, false} {
		f := newCloneLaunchFixture(t)
		f.p.SetCloneCredentialBinder(f.recordingBinder("https://gitlab.com"))
		var asked []RunCloneTokenRequest
		f.p.SetRunCloneTokenMinter(func(_ context.Context, req RunCloneTokenRequest) (RunCloneTokenGrant, bool, error) {
			asked = append(asked, req)
			return RunCloneTokenGrant{}, false, nil
		})
		if err := f.launchPushing(t, &store.RunGitPush{Mode: "none", RepositoryWrite: want}); err != nil {
			t.Fatalf("SubmitLaunch: %v", err)
		}
		ctx := store.WithIdentity(context.Background(), "team", "webhook:user")
		if err := f.p.store.UpdateRunStatus(ctx, "run-push", store.RunStatusFailedResumable, "needs retry"); err != nil {
			t.Fatal(err)
		}
		wf := &ir.Workflow{Name: "guard", Secrets: map[string]*ir.Secret{"forge_token": {}}}
		if err := f.p.SubmitResume(context.Background(), runview.ResumeSpec{
			RunID: "run-push", Source: "workflow guard:\n  start -> done\n", Answers: map[string]any{"ok": true},
		}, wf, &runview.CompiledSource{Hash: "hash"}); err != nil {
			t.Fatalf("SubmitResume: %v", err)
		}
		if len(asked) != 2 {
			t.Fatalf("minter asked %d time(s), want launch + resume", len(asked))
		}
		for i, req := range asked {
			if req.RepositoryWrite != want {
				t.Errorf("request %d RepositoryWrite = %v, want the stored %v", i, req.RepositoryWrite, want)
			}
		}
	}
}
