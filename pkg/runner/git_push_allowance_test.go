package runner

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// sealRawBundle seals b's JSON under the run's per-run key without the
// seal's own checks: what a server that skipped them would have written.
func sealRawBundle(t *testing.T, b secrets.RunBundle) (*Runner, *queue.RunMessage) {
	t.Helper()
	dek, err := secrets.NewRunBundleDEK()
	if err != nil {
		t.Fatal(err)
	}
	dekSealer, err := secrets.NewAESGCMSealer(dek)
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := dekSealer.Seal(body, secrets.RunBundleAAD(cloneBundleTenant, "", cloneBundleRunID))
	if err != nil {
		t.Fatal(err)
	}
	runs := secrets.NewMemoryRunSecretsStore()
	if err := runs.Put(store.WithTenant(context.Background(), cloneBundleTenant), secrets.RunSecretsRecord{
		ID: "ref-push", TenantID: cloneBundleTenant, RunID: cloneBundleRunID, KeyID: secrets.DEKKeyID, SealedBundle: sealed,
		CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	r, _ := forgeRunner(t)
	r.cfg.Logger = iterlog.Nop()
	r.cfg.RunSecrets = runs
	return r, &queue.RunMessage{RunID: cloneBundleRunID, TenantID: cloneBundleTenant, SecretsRef: "ref-push", BundleDEK: dek}
}

// The runner reads the sealed push allowance into the run's credentials
// as the server decided it, and refuses a bundle whose allowance it would
// not map: never a silent narrowing or widening.
func TestTheRunnerReadsTheSealedGitPushAndRefusesAMalformedOne(t *testing.T) {
	cc := &secrets.CloneCredential{Name: "forge_token", Token: "tok", Origins: []string{"https://github.com"}}
	want := secrets.GitPushAllowance{Mode: secrets.GitPushStateRef, Ref: "refs/heads/iterion/state/feed-watch"}
	r, msg := sealRawBundle(t, secrets.RunBundle{CloneCredential: cc, GitPush: &want})
	ctx := injectClone(t, r, msg)
	creds, ok := secrets.CredentialsFromContext(ctx)
	if !ok {
		t.Fatal("injectCredentials stamped no credentials")
	}
	if got := creds.PushAllowance(); got != want {
		t.Fatalf("Credentials push allowance = %+v, want the sealed %+v", got, want)
	}

	r, msg = sealRawBundle(t, secrets.RunBundle{CloneCredential: cc, GitPush: &secrets.GitPushAllowance{Mode: secrets.GitPushPRHead, Ref: "refs/tags/v1"}})
	_, cleanup, err := r.injectCredentials(context.Background(), msg)
	if cleanup != nil {
		t.Cleanup(cleanup)
	}
	if !errors.Is(err, secrets.ErrGitPushMalformed) {
		t.Fatalf("injectCredentials of a malformed allowance = %v, want ErrGitPushMalformed", err)
	}
}
