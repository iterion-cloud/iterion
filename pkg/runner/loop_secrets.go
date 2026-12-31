package runner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/sandbox"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// materializeFileSecretsNoSandbox writes the workflow's `as: file` secrets to
// 0600 files at their mount paths in the runner pod when the run has no
// sandbox (a sandboxed run mounts them into the container instead). Returns
// the written files keyed by secret name (for the mid-run refresher) and a
// cleanup that removes them; both nil when nothing was written.
//
// repoRoot is the run's repository root as the engine will resolve it
// (runtime.EngineRepoRoot over the run workspace): the sandbox gate's
// mode=auto devcontainer lookup must read the same directory the
// engine's will. botSourceTier is the wire-carried launch fact (queue
// v28): the probe must judge the workflow the run executes under, i.e.
// AFTER the #1959 floor neutralized a non-operator source's opt-out —
// probing the declared mode would materialize the secrets on the pod for
// a run the floor in fact executes inside a container.
func (r *Runner) materializeFileSecretsNoSandbox(ctx context.Context, wf *ir.Workflow, repoRoot, botSourceTier string) (map[string]string, func(), error) {
	effective, _ := runtime.ApplySandboxFloor(wf, botSourceTier, r.cfg.SandboxOverride)
	if effective == nil || len(effective.Secrets) == 0 ||
		runtime.RunWillBeSandboxed(effective, r.cfg.SandboxOverride, r.cfg.SandboxDefault, repoRoot, r.cfg.SandboxDrivers) {
		// No secrets, or the run will execute inside a sandbox (which mounts
		// file secrets into the container). The RESOLVED, driver-aware
		// decision — not wf.Sandbox, and not the resolved mode alone — is
		// what matters:
		//   - under ITERION_SANDBOX_OVERRIDE=none a bot's sandbox block is
		//     neutralized and the run executes in this pod, so its file
		//     secrets must be materialized here, whatever the static
		//     declaration says;
		//   - a `sandbox: auto` run on a host with no container runtime
		//     degrades to unsandboxed at engine start (sandbox_skipped), and
		//     its secrets must be materialized here too — the mode alone
		//     still resolves active on that host, and gating on it left the
		//     agent opening an empty mount path (#1564).
		return nil, nil, nil
	}
	creds, _ := secrets.CredentialsFromContext(ctx)
	written := map[string]string{}
	paths := func() []string {
		out := make([]string, 0, len(written))
		for _, p := range written {
			out = append(out, p)
		}
		return out
	}
	for name, s := range wf.Secrets {
		if !s.IsFile() {
			continue
		}
		val := creds.GenericSecret(name)
		if val == "" {
			continue // optional / unresolved → skip; the agent just won't find it
		}
		mp := secrets.ResolveFileMountPath(name, s.MountPath)
		// Confine writes to the secrets mount dir. The default mount path is
		// always under it; a DSL-supplied mount_path is tenant-controlled and
		// this runner pod is NOT sandboxed, so without this guard a crafted
		// mount_path (e.g. /root/.ssh/authorized_keys, /etc/cron.d/x) would
		// write the secret value to an arbitrary host path. The helper also
		// rejects path traversal and non-clean paths.
		if _, ok := secrets.RelativeToSecretFilesMountDir(mp); !ok {
			if r.cfg.Logger != nil {
				r.cfg.Logger.Warn("runner: refusing out-of-tree mount_path %q for file secret %q (must be under %s)", mp, name, secrets.SecretFilesMountDir)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(mp), 0o700); err != nil {
			return written, removeFilesFunc(paths()), err
		}
		if err := os.WriteFile(mp, []byte(val), 0o600); err != nil {
			return written, removeFilesFunc(paths()), err
		}
		written[name] = mp
	}
	if len(written) == 0 {
		return nil, nil, nil
	}
	return written, removeFilesFunc(paths()), nil
}

// fileSecretRefreshInterval paces the mid-run re-read of materialised file
// secrets from the generic-secret store. Well under the 10-minute cadence of
// the server-side refresh worker, so a rotated credential reaches the file
// within minutes of the store update.
const fileSecretRefreshInterval = 5 * time.Minute

// refreshFileSecretsLoop re-reads each materialised file secret's store
// record on a fixed cadence and rewrites the file when the value changed.
// Tools re-read the file per invocation (`cat /run/iterion/secrets/<name>`),
// so a rotation propagates to every subsequent forge push/comment without
// touching the process environment. Failures are logged and retried next
// tick — the file keeps its last good value; nothing is ever truncated.
//
// guard is the run's late-bound live secret guard: each rotated value is
// registered on it (#2756) so the new token never lands verbatim in the
// run's log or events — the launch-time value is all the guard knew.
//
// judge decides which re-read value may reach the file (refreshJudge): a
// refused one leaves the file as it is.
func (r *Runner) refreshFileSecretsLoop(ctx context.Context, tenantID string, refs, files map[string]string, guard *runSecretGuard, judge *refreshJudge) {
	tick := time.NewTicker(fileSecretRefreshInterval)
	defer tick.Stop()
	last := map[string]string{}
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		r.refreshFileSecretsOnce(ctx, tenantID, refs, files, last, guard, judge)
	}
}

// readFreshSecret re-reads and unseals a generic-secret record by id
// under the tenant scope. Bounded, tenant-scoped; never logs the value.
// Shared by the no-sandbox (refreshFileSecretsOnce) and sandboxed
// (refreshSandboxFileSecretsOnce) mid-run refresh paths.
func (r *Runner) readFreshSecret(ctx context.Context, tenantID, id string) ([]byte, error) {
	rctx, cancel := context.WithTimeout(store.WithTenant(ctx, tenantID), 15*time.Second)
	defer cancel()
	rec, err := r.cfg.GenericSecrets.Get(rctx, id)
	if err != nil {
		return nil, err
	}
	return secrets.UseGenericSecret(rctx, r.credentialUses(), r.cfg.Sealer, rec)
}

// refreshFileSecretsOnce is one tick of refreshFileSecretsLoop: re-read every
// ref'd file secret and atomically rewrite the ones whose store value moved.
// The fresh value is registered on the run's guard BEFORE the write, so even
// a torn next step cannot leave it unknown to redaction. A value judge
// refuses is not written; last records it as judged, so the refusal is
// said once per value, not on every tick.
func (r *Runner) refreshFileSecretsOnce(ctx context.Context, tenantID string, refs, files, last map[string]string, guard *runSecretGuard, judge *refreshJudge) {
	for name, path := range files {
		id := refs[name]
		if id == "" {
			continue // snapshot-only secret (no store ref) — nothing to refresh
		}
		val, err := r.readFreshSecret(ctx, tenantID, id)
		if err != nil {
			r.cfg.Logger.Warn("runner: refresh file secret %q (ref %s): %v", name, id, err)
			continue
		}
		if len(val) == 0 || string(val) == last[name] {
			continue
		}
		if r.refused(ctx, judge, refreshStageFile, name, val) {
			last[name] = string(val)
			continue
		}
		guard.registerRotated(name, string(val))
		// Atomic replace so a concurrent `cat` never sees a torn write.
		tmp := path + ".tmp"
		if err := os.WriteFile(tmp, val, 0o600); err != nil {
			r.cfg.Logger.Warn("runner: refresh file secret %q: write: %v", name, err)
			continue
		}
		if err := os.Rename(tmp, path); err != nil {
			_ = os.Remove(tmp)
			r.cfg.Logger.Warn("runner: refresh file secret %q: rename: %v", name, err)
			continue
		}
		last[name] = string(val)
		r.cfg.Logger.Info("runner: refreshed file secret %q from store (rotation picked up)", name)
	}
}

// refreshGitCredentialsLoop keeps the run's clone credential live for the
// whole run. It is the counterpart of refreshFileSecretsLoop for the token git
// itself uses: a GitHub App installation token lives 1h, an app-building run
// takes several, and the push happens at the END — so without this the last
// and most valuable action of the run is the one that fails.
//
// The token lives in memory only, in two holders: host is the one every
// host-side git command reads (hostGitToken — the bank, the LFS upload, the
// workspace checkpoint), gateway the one the run's git gateway presents
// upstream on the agent's behalf (nil when the run has none). Nothing is
// written to the clone or into the sandbox: the agent's git reaches the forge
// through the gateway, never with the token.
//
// Best-effort by design: a transient store error just leaves the previous
// (still possibly valid) credential in place until the next tick.
//
// guard is the run's live secret guard, registered with each rotated token
// (#2756): a token git echoes into an error must not cross the run's sinks
// verbatim.
//
// judge decides which re-read token may reach the holders (refreshJudge),
// judging it under the clone credential's name: a refused one leaves the
// credential the run holds.
func (r *Runner) refreshGitCredentialsLoop(ctx context.Context, tenantID, secretID string, guard *runSecretGuard, host, gateway *gitTokenHolder, judge *refreshJudge, name string) {
	tick := time.NewTicker(fileSecretRefreshInterval)
	defer tick.Stop()
	last := ""
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		r.refreshGitCredentialsOnce(ctx, tenantID, secretID, &last, guard, host, gateway, judge, name)
	}
}

// refreshGitCredentialsOnce is one tick of refreshGitCredentialsLoop. A token
// judge refuses reaches no holder; `last` records it as judged, so the
// refusal is said once per token.
func (r *Runner) refreshGitCredentialsOnce(ctx context.Context, tenantID, secretID string, last *string, guard *runSecretGuard, host, gateway *gitTokenHolder, judge *refreshJudge, name string) {
	val, err := r.readFreshSecret(ctx, tenantID, secretID)
	if err != nil {
		r.cfg.Logger.Warn("runner: refresh git credential (ref %s): %v", secretID, err)
		return
	}
	if len(val) == 0 || string(val) == *last {
		return
	}
	if r.refused(ctx, judge, refreshStageGitCredential, name, val) {
		*last = string(val)
		return
	}
	guard.registerRotated(model.CloneCredentialGuardName, string(val))
	host.set(string(val))
	gateway.set(string(val))
	*last = string(val)
	r.cfg.Logger.Info("runner: refreshed the clone's git credential from store (rotation picked up)")
}

// gitCredentialSecretRef returns the store id backing the run's clone
// credential (its CloneCredential.Ref), or "" when the run has no refreshable
// one (snapshot-only, no clone credential, or no store).
func (r *Runner) gitCredentialSecretRef(ctx context.Context) string {
	if r.cfg.GenericSecrets == nil || r.cfg.Sealer == nil {
		return ""
	}
	creds, ok := secrets.CredentialsFromContext(ctx)
	if !ok || creds.Clone == nil || strings.TrimSpace(creds.Clone.Token) == "" {
		return ""
	}
	return creds.Clone.Ref
}

// sandboxFileSecretRefs returns the file secrets of wf that carry a store
// ref in the run's credentials — the ones a mid-run refresh can rewrite.
// Nil when the store/creds/refs are absent or no file secret is
// refreshable. Shared shape with the no-sandbox refresher's refs map
// (name → generic-secret id).
func (r *Runner) sandboxFileSecretRefs(ctx context.Context, wf *ir.Workflow) map[string]string {
	if wf == nil || len(wf.Secrets) == 0 || r.cfg.GenericSecrets == nil {
		return nil
	}
	creds, ok := secrets.CredentialsFromContext(ctx)
	if !ok || len(creds.GenericRefs) == 0 {
		return nil
	}
	refs := map[string]string{}
	for name, s := range wf.Secrets {
		if !s.IsFile() {
			continue
		}
		if id := creds.GenericRefs[name]; id != "" {
			refs[name] = id
		}
	}
	if len(refs) == 0 {
		return nil
	}
	return refs
}

// refreshSandboxFileSecretsLoop re-reads each refreshable file secret's
// store record on a fixed cadence and, when the value rotated, hands it
// to the sandbox driver's SecretFileRefresher to propagate into the
// running container. Mirrors refreshFileSecretsLoop; failures are logged
// (never the value) and retried next tick. The rotated value is registered
// on the run's live guard first (#2756); judge decides which re-read value
// may reach the container (refreshJudge).
func (r *Runner) refreshSandboxFileSecretsLoop(ctx context.Context, tenantID string, refs map[string]string, refresher sandbox.SecretFileRefresher, guard *runSecretGuard, judge *refreshJudge) {
	tick := time.NewTicker(fileSecretRefreshInterval)
	defer tick.Stop()
	last := map[string]string{}
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		r.refreshSandboxFileSecretsOnce(ctx, tenantID, refs, refresher, last, guard, judge)
	}
}

// refreshSandboxFileSecretsOnce is one tick of
// refreshSandboxFileSecretsLoop: re-read every ref'd file secret and push
// the ones whose store value moved into the sandbox. A value judge refuses
// is not pushed; last records it as judged.
func (r *Runner) refreshSandboxFileSecretsOnce(ctx context.Context, tenantID string, refs map[string]string, refresher sandbox.SecretFileRefresher, last map[string]string, guard *runSecretGuard, judge *refreshJudge) {
	for name, id := range refs {
		val, err := r.readFreshSecret(ctx, tenantID, id)
		if err != nil {
			r.cfg.Logger.Warn("runner: refresh sandboxed file secret %q (ref %s): %v", name, id, err)
			continue
		}
		if len(val) == 0 || string(val) == last[name] {
			continue
		}
		if r.refused(ctx, judge, refreshStageSandboxFile, name, val) {
			last[name] = string(val)
			continue
		}
		guard.registerRotated(name, string(val))
		if err := refresher.RefreshSecretFile(ctx, name, val); err != nil {
			r.cfg.Logger.Warn("runner: refresh sandboxed file secret %q: %v", name, err)
			continue
		}
		last[name] = string(val)
		r.cfg.Logger.Info("runner: refreshed sandboxed file secret %q into the container (rotation picked up)", name)
	}
}

func removeFilesFunc(paths []string) func() {
	return func() {
		for _, p := range paths {
			_ = os.Remove(p)
		}
	}
}

// runnerUsesMu guards the lazily built default recorder of a runner whose
// Config names none. Package-level: a lock in the struct must not be copied.
var runnerUsesMu sync.Mutex

// credentialUses is the recorder the runner's own openings record through:
// Config.CredentialUses when wired, otherwise one ledger over the stores the
// runner opens credentials from, built once.
func (r *Runner) credentialUses() secrets.UseRecorder {
	if r.cfg.CredentialUses != nil {
		return r.cfg.CredentialUses
	}
	runnerUsesMu.Lock()
	defer runnerUsesMu.Unlock()
	if r.usesDefault == nil {
		r.usesDefault = secrets.NewSecretStoresUseLedger(r.cfg.Logger, r.cfg.GenericSecrets, r.cfg.ApiKeys, r.cfg.OAuthForfaits)
	}
	return r.usesDefault
}
