package runview

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/iterion-cloud/iterion/internal/envtrust"
	gitlib "github.com/iterion-cloud/iterion/pkg/git"
	"github.com/iterion-cloud/iterion/pkg/internal/proc"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/secure/gitproxy"
	"github.com/iterion-cloud/iterion/pkg/secure/httpdial"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// This file gives repo-targeted runs a merge path. Their runner workspace is
// wiped when the run returns, so unlike local runs there is no checkout for
// the merge pipeline to operate in — the storage branch only exists on the
// forge. The service materialises a dedicated server-side clone, runs the
// exact same merge pipeline a local run gets, then pushes the advanced
// target branch back to the forge.

// ForgeTokenResolver supplies the forge credential for a repo-targeted
// run's server-side merge clone and push. Installed by the server (which
// can reach the forge secret store) via WithForgeTokenResolver; nil on
// local studios, where merges happen in the user's own checkout.
type ForgeTokenResolver func(ctx context.Context, r *store.Run) (string, error)

// mergeAllowPrivateEnv is the operator's escape hatch for a forge on a
// private network: "1" lifts the strict merge's address check to
// non-strict, which still admits the forge's host alone and still resolves
// it at connect time. It is the runner's hatch for its clone of the same
// repository, so the two open together. Honoured only when inherited from
// the operator's environment.
const mergeAllowPrivateEnv = "ITERION_RUNNER_CLONE_ALLOW_PRIVATE"

// mergeRemote is how a merge's network git commands reach the run's forge:
// the URL git is handed and the environment that guards every connect.
type mergeRemote struct {
	url  string
	env  []string
	stop func()
}

// openMergeRemote prepares the network git commands of a repo-targeted
// merge (clone, fetch, push). Their environment keeps git off this host's
// own git config and credentials (gitproxy.HostIsolation): the forge
// credential the merge supplies (runMergeGit's token) is the only one git
// is handed. An http(s) forge is reached only through a proxy that admits
// its host alone and judges its address at connect time (gitproxy.Start):
// a redirect or a packfile URI the forge names reaches no other host, and a
// DNS answer that changes after the check meets the guard again. Under
// WithStrictMergeEgress the forge must be an https URL at a public address
// (non-strict under the operator's mergeAllowPrivateEnv hatch); otherwise
// the address check is non-strict and a URL of another transport runs
// unproxied. The caller calls stop when its commands are done.
func (s *Service) openMergeRemote(ctx context.Context, repoURL string) (*mergeRemote, error) {
	raw := strings.TrimSpace(repoURL)
	scheme := ""
	if i := strings.Index(raw, "://"); i >= 0 {
		scheme = strings.ToLower(raw[:i])
	}
	if s.strictMergeEgress && scheme != "https" {
		return nil, fmt.Errorf("runview: the merge reaches a run's forge over https only, and %q is not an https:// URL", repoURL)
	}
	isolation, cleanup, err := gitproxy.HostIsolation()
	if err != nil {
		return nil, fmt.Errorf("runview: merge clone: %w", err)
	}
	if scheme != "https" && scheme != "http" {
		return &mergeRemote{url: repoURL, env: isolation, stop: cleanup}, nil
	}
	u, host, err := gitproxy.ParseHTTP(raw)
	if err != nil {
		cleanup()
		return nil, fmt.Errorf("runview: merge clone: %w", err)
	}
	strict := s.strictMergeEgress && strings.TrimSpace(envtrust.Inherited(mergeAllowPrivateEnv)) != "1"
	if _, err := gitproxy.Resolve(ctx, s.mergeResolver, host, strict); err != nil {
		cleanup()
		if errors.Is(err, httpdial.ErrNotPublic) {
			return nil, fmt.Errorf("runview: forge host %q is not a public destination: %w (a forge on a private network? the operator sets %s=1)", host, httpdial.ErrNotPublic, mergeAllowPrivateEnv)
		}
		return nil, fmt.Errorf("runview: forge host refused: %w", err)
	}
	endpoint, stopProxy, err := gitproxy.Start(host, gitproxy.Options{Strict: strict, Resolver: s.mergeResolver})
	if err != nil {
		cleanup()
		return nil, fmt.Errorf("runview: merge clone: %w", err)
	}
	return &mergeRemote{
		url: u.String(),
		env: append(isolation, gitproxy.Env(endpoint)...),
		stop: func() {
			stopProxy()
			cleanup()
		},
	}, nil
}

// mergeGitTimeout bounds each git invocation of the merge clone. Clones and
// pushes travel over the forge network; a hung remote must not pin the HTTP
// handler forever.
const mergeGitTimeout = 120 * time.Second

// repoTargetedMergeRoot is where the server-side merge clone for runID
// lives. Stable across calls on purpose: conflict resolution spans several
// HTTP round-trips and each one must see the same tree. With a
// filesystem store the clone sits under the store; the cloud service has
// no local store dir, so it falls back to a per-run private temp dir — the
// clone is re-creatable from the forge at any time, so losing it to a pod
// restart only costs a re-clone. The temp fallback is os.MkdirTemp —
// 0700, unpredictable, never a pre-existing path — cached per run for the
// service's lifetime so the clone materialises once and the later merge
// attempts reuse it. The fixed `$TMPDIR/iterion-merges/<runID>` it
// replaced was ADOPTABLE: a local attacker pre-planting the path (a
// hostile `.git` among other shapes) had the run merge inside their clone.
func (s *Service) repoTargetedMergeRoot(runID string) string {
	if runID == "" {
		return ""
	}
	var dir string
	if s.storeDir == "" {
		dir = s.tempMergeRoot(runID)
	} else {
		dir = filepath.Join(s.storeDir, "merges", runID)
	}
	isolateMergeRoot(dir)
	return dir
}

// isolateMergeRoot registers a merge clone's root with
// runtime.IsolateFromHostConfig: the merge pipeline's git commands in the
// clone (merge, commit, status, add, reset) read the clone's own config and
// none of this host's, so the team's .gitattributes can select no merge
// driver, filter or other program this host's config defines. Every path to
// the clone comes through repoTargetedMergeRoot or knownMergeRoot, which
// register it, so a process that restarts re-registers it on first use.
func isolateMergeRoot(dir string) {
	if dir != "" {
		runtime.IsolateFromHostConfig(dir)
	}
}

// tempMergeRoot is the per-run temp fallback of repoTargetedMergeRoot: one
// os.MkdirTemp per run, cached for the service's lifetime. MkdirTemp
// refuses a pre-existing path by construction, so the adoption the fixed
// name allowed is gone; the unpredictable name is what keeps the
// pre-plant from reaching the path at all.
func (s *Service) tempMergeRoot(runID string) string {
	mergeTempSweep.Do(sweepOrphanMergeTemps)
	s.mergeTempsMu.Lock()
	defer s.mergeTempsMu.Unlock()
	if dir, ok := s.mergeTemps[runID]; ok {
		return dir
	}
	dir, err := os.MkdirTemp("", "iterion-merge-")
	if err != nil {
		return ""
	}
	if s.mergeTemps == nil {
		s.mergeTemps = map[string]string{}
	}
	s.mergeTemps[runID] = dir
	return dir
}

// mergeTempSweep fires the orphan sweep once per process, at the first
// temp merge root this process creates: any iterion-merge-* directory
// already in the temp dir predates this process, belongs to no run it
// knows (the mapping is the in-memory cache), and is a repo-sized clone
// nothing else will remove. The storeDir roots are operator-owned and
// never swept.
var mergeTempSweep sync.Once

func sweepOrphanMergeTemps() {
	entries, err := os.ReadDir(os.TempDir())
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() && strings.HasPrefix(e.Name(), "iterion-merge-") {
			_ = os.RemoveAll(filepath.Join(os.TempDir(), e.Name()))
		}
	}
}

// hasRepoTargetedMergeRoot reports whether a materialised merge clone
// already exists for runID.
func (s *Service) hasRepoTargetedMergeRoot(runID string) bool {
	dir := s.knownMergeRoot(runID)
	if dir == "" {
		return false
	}
	st, err := os.Stat(filepath.Join(dir, ".git"))
	return err == nil && st.IsDir()
}

// knownMergeRoot is the merge root a PREVIOUS call may have materialised,
// without creating one: the read paths (the existence probe, the removal)
// must not conjure a directory as a side effect.
func (s *Service) knownMergeRoot(runID string) string {
	if runID == "" {
		return ""
	}
	if s.storeDir != "" {
		dir := filepath.Join(s.storeDir, "merges", runID)
		isolateMergeRoot(dir)
		return dir
	}
	s.mergeTempsMu.Lock()
	defer s.mergeTempsMu.Unlock()
	dir := s.mergeTemps[runID]
	isolateMergeRoot(dir)
	return dir
}

// removeRepoTargetedMergeRoot removes runID's merge clone. The root keeps
// its isolation from the host's git config (runtime.IsolateFromHostConfig):
// a merge of the same run may already hold the root, and clones into it
// after this removal.
func (s *Service) removeRepoTargetedMergeRoot(runID string) {
	if dir := s.knownMergeRoot(runID); dir != "" {
		_ = os.RemoveAll(dir)
	}
}

// runMergeGit executes one git command for the merge clone, with the
// forge credential injected for repoURL's origin and the token redacted
// from any error output. env, appended after the inherited environment, is
// a network command's guard (openMergeRemote); nil for a command that stays
// in the clone.
//
// NoAutoMaintenance keeps the command's lifetime whole: fetch, merge and
// commit each end by DETACHING a `git maintenance run --auto` that keeps
// writing under `.git/objects`, and this clone is removed the moment the
// merge lands (removeRepoTargetedMergeRoot) — a partially removed tree that
// still has a `.git` reads as a materialised clone to the next request.
func runMergeGit(ctx context.Context, dir, repoURL, token string, env []string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, mergeGitTimeout)
	defer cancel()
	cmd, err := newMergeGitCmd(ctx, dir, repoURL, token, env, args...)
	if err != nil {
		return "", err
	}
	out, err := cmd.CombinedOutput()
	text := string(out)
	if token != "" {
		text = strings.ReplaceAll(text, token, "***")
	}
	if err != nil {
		return text, fmt.Errorf("git %s: %w\n%s", strings.Join(args, " "), err, strings.TrimSpace(text))
	}
	return text, nil
}

// newMergeGitCmd builds the merge clone's git subprocess without running it.
//
// The forge token rides the environment as a per-invocation extraHeader
// bound to repoURL's origin (gitlib.AuthEnv), so no other host — an LFS
// storage host, a foreign lfs.url — receives it; never argv — argv is
// world-readable through /proc/<pid>/cmdline — and never the remote URL:
// this clone can outlive the request (conflict resolution), so no
// credential may rest in its .git/config.
func newMergeGitCmd(ctx context.Context, dir, repoURL, token string, extra []string, args ...string) (*exec.Cmd, error) {
	cmd := exec.CommandContext(ctx, "git", gitlib.NoAutoMaintenance(gitlib.NoRunHooks(args...)...)...)
	// fetch/push fork git-remote-https, which inherits the pipes
	// CombinedOutput reads: killing only git leaves the helper holding them
	// and mergeGitTimeout would bound nothing. Same reason the runner's own
	// git wrapper does this.
	proc.TerminateGroupOnCancel(cmd)
	if dir != "" {
		cmd.Dir = dir
	}
	// SanitizeEnv drops GIT_DIR / GIT_COMMON_DIR / GIT_INDEX_FILE so this
	// clone's cmd.Dir is the repository, not an inherited redirection.
	base := append(append(gitlib.SanitizeEnv(os.Environ()), "GIT_TERMINAL_PROMPT=0"), extra...)
	env, err := gitlib.AuthEnv(base, repoURL, token)
	if err != nil {
		return nil, fmt.Errorf("runview: merge clone git %s: %w", strings.Join(args, " "), err)
	}
	cmd.Env = env
	return cmd, nil
}

// ensureRepoTargetedMergeRoot materialises (or reuses) the merge clone for
// a repo-targeted run: a checkout of the merge target branch with the
// run's storage branch fetched under its own local name, so the regular
// merge pipeline finds both exactly where a local repo would have them.
// mergeInto picks the target branch; empty falls back to the launch ref
// (r.RepoSHA), which the publisher persisted at launch.
func (s *Service) ensureRepoTargetedMergeRoot(ctx context.Context, r *store.Run, token, mergeInto string) (string, error) {
	dir := s.repoTargetedMergeRoot(r.ID)
	if dir == "" {
		return "", fmt.Errorf("runview: no directory to host the merge clone for run %s", r.ID)
	}
	if s.hasRepoTargetedMergeRoot(r.ID) {
		return dir, nil
	}
	target := strings.TrimSpace(mergeInto)
	if target == "" {
		target = strings.TrimSpace(r.RepoSHA)
	}
	if target == "" {
		return "", fmt.Errorf("run %q records no launch ref and no merge target was given — pass one explicitly (runs merge --into <branch>)", r.ID)
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return "", fmt.Errorf("prepare merge clone dir: %w", err)
	}
	remote, err := s.openMergeRemote(ctx, r.RepoURL)
	if err != nil {
		return "", err
	}
	defer remote.stop()
	// Same SSRF hardening as the runner's clone: a redirect off the
	// validated forge host must not be followed. core.symlinks=false is
	// written into the clone's config before its checkout: a symbolic link
	// of the team's tree is checked out as a plain file holding the link's
	// text, so no read or write of the clone follows one off it. The index
	// keeps the link's mode (120000), and a commit of the merge records it
	// as a link.
	if _, err := runMergeGit(ctx, "", remote.url, token, remote.env,
		"-c", "http.followRedirects=false",
		"clone", "--config", "core.symlinks=false", "--no-tags", "--quiet", "--branch", target, "--", remote.url, dir); err != nil {
		_ = os.RemoveAll(dir)
		return "", fmt.Errorf("clone %s at %q for the merge: %w", r.RepoURL, target, err)
	}
	// git recreates the target at umask perms when it materialises into
	// the cached path a previous attempt emptied — the clone stays the
	// private directory MkdirTemp made it.
	if err := os.Chmod(dir, 0o700); err != nil {
		return "", fmt.Errorf("privatise the merge clone: %w", err)
	}
	if _, err := runMergeGit(ctx, dir, remote.url, token, remote.env,
		"-c", "http.followRedirects=false",
		"fetch", "--no-tags", "--quiet", "origin",
		"+refs/heads/"+r.FinalBranch+":refs/heads/"+r.FinalBranch); err != nil {
		_ = os.RemoveAll(dir)
		return "", fmt.Errorf("fetch storage branch %s: %w", r.FinalBranch, err)
	}
	// The clone has no gitconfig; the merge/squash commit needs an
	// identity. Neutral bot identity, local to this clone.
	if _, err := runMergeGit(ctx, dir, "", "", nil, "config", "user.name", "iterion-merge[bot]"); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	if _, err := runMergeGit(ctx, dir, "", "", nil, "config", "user.email", "iterion-merge@bot.iterion.invalid"); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	return dir, nil
}

// pushRepoTargetedMerge publishes the advanced target branch back to the
// forge. No force: the target moved under us means someone else pushed
// since the clone, and their work must win a manual look, not a rewrite.
func (s *Service) pushRepoTargetedMerge(ctx context.Context, root, repoURL, token, target string) error {
	if target == "" {
		return fmt.Errorf("push: empty merge target")
	}
	remote, err := s.openMergeRemote(ctx, repoURL)
	if err != nil {
		return err
	}
	defer remote.stop()
	if _, err := runMergeGit(ctx, root, remote.url, token, remote.env,
		"-c", "http.followRedirects=false",
		"push", "--quiet", "origin", "refs/heads/"+target+":refs/heads/"+target); err != nil {
		return err
	}
	return nil
}
