package pluginsource

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	gitlib "github.com/iterion-cloud/iterion/pkg/git"
	"github.com/iterion-cloud/iterion/pkg/internal/proc"
	"github.com/iterion-cloud/iterion/pkg/secure/gitproxy"
	"github.com/iterion-cloud/iterion/pkg/secure/httpdial"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// FetchTimeout bounds a single git operation. A plugin fetch sits on the
// launch path, so a hung remote must fail fast and loudly rather than stall a
// run submission indefinitely.
const FetchTimeout = 90 * time.Second

// Fetcher materialises a PluginSource's repository into a local cache
// directory and returns the checkout path.
//
// Caching is keyed by (git_url, ref) and, once resolved, the tree is left in
// place: with a PINNED ref the content is immutable, so the second launch and
// every one after it cost nothing. That is the whole reason the design prefers
// pinning over a moving branch — it collapses "resolve at launch" into a
// no-network operation without introducing a staleness window.
type Fetcher struct {
	// CacheDir roots the checkouts. Ephemeral by design: it is a cache, never
	// the authority — the durable record is the PluginSource in the store, so
	// a cold pod simply re-derives.
	CacheDir string
	// CredentialFor resolves a source's read credential. It returns the
	// secret VALUE, which the fetcher passes to git without logging it.
	// Nil (or a nil return) means "public repository".
	CredentialFor func(ctx context.Context, s PluginSource) (string, error)
	// AllowFileTransport lets a fetch read a repository of this host (a path
	// or file://). Tests and local fixtures only: false in production, where
	// a source is a team's and git's local transport is refused outright —
	// an scp-like URL naming an existing path is a local clone to git.
	AllowFileTransport bool

	// beforePublish runs after the checkout is staged and before it is moved
	// onto the cache path. The seam a test uses to let a peer win the publish
	// race on demand, instead of wagering on a `-count` stress run. Nil in
	// production.
	beforePublish func(staging, dest string)

	// beforeRetire runs inside publish, immediately before it moves whatever is
	// at `dest` aside — which for an immutable ref is only ever after its own
	// rename has already lost. The seam a test uses to fill that gap the way a
	// peer would: the interleaving that decides whether a complete tree can
	// still be renamed aside. Nil in production.
	beforeRetire func(dest string)

	// resolver answers the lookup of a remote's host before the public-host
	// guard judges it. Nil is the system resolver; a test answers a name no
	// DNS carries.
	resolver httpdial.HostResolver

	mu       sync.Mutex
	keyGates map[string]chan struct{}
}

// Fetch returns a local path containing the source's repository at its ref.
//
// The checkout is built in a temporary sibling and moved into place with a
// single rename, so `dest` only ever exists fully populated. Building in place
// would publish the directory at `git init` time — a concurrent launch would
// then be handed a tree with a .git and nothing else.
func (f *Fetcher) Fetch(ctx context.Context, s PluginSource) (string, error) {
	if f.CacheDir == "" {
		return "", fmt.Errorf("pluginsource: fetcher has no cache dir")
	}
	s = s.Normalized()
	key := cacheKey(s)
	dest := filepath.Join(f.CacheDir, key)

	unlock, err := f.lockKey(ctx, key)
	if err != nil {
		return "", fmt.Errorf("pluginsource: waiting on a concurrent fetch of %q: %w", s.Name, err)
	}
	defer unlock()

	// A pinned ref makes the checkout immutable, so an existing tree is
	// authoritative and we skip the network entirely.
	if isPublished(dest) && s.PinnedRef() {
		return dest, nil
	}
	// The host is judged before the credential is resolved: a refused host
	// is offered nothing, and git never runs against it.
	rem, err := f.guardRemote(ctx, s)
	if err != nil {
		return "", err
	}
	// Every git invocation of a network fetch connects through a proxy that
	// admits the source's host alone and judges its address at connect time
	// (gitproxy.Start): a redirect or a packfile URI the remote names never
	// reaches another host, and a DNS answer that changes after the
	// pre-check meets the guard again.
	var proxyEnv []string
	if rem.host != "" {
		endpoint, stop, err := gitproxy.Start(rem.host, gitproxy.Options{Strict: rem.strict, Resolver: f.resolver})
		if err != nil {
			return "", fmt.Errorf("pluginsource: fetch of %q: %w", s.Name, err)
		}
		defer stop()
		proxyEnv = gitproxy.Env(endpoint)
	}
	// No command of the fetch reads this host's own git config or
	// credentials: a .netrc in the server's HOME or an askpass program its
	// environment names is never offered to the source's host. The team's
	// credential, when there is one, is the only one git is handed.
	isolation, cleanup, err := gitproxy.HostIsolation()
	if err != nil {
		return "", fmt.Errorf("pluginsource: fetch of %q: %w", s.Name, err)
	}
	defer cleanup()
	gitEnv := append(isolation, proxyEnv...)
	if err := os.MkdirAll(f.CacheDir, 0o700); err != nil {
		return "", err
	}

	var cred string
	if f.CredentialFor != nil {
		c, err := f.CredentialFor(ctx, s)
		if err != nil {
			return "", fmt.Errorf("pluginsource: resolve credential for %q: %w", s.Name, err)
		}
		cred = c
	}

	staging, err := os.MkdirTemp(f.CacheDir, "."+key+".staging-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(staging) // no-op once the rename has moved it away

	if err := f.git(ctx, staging, cred, gitEnv, "init", "--quiet"); err != nil {
		return "", err
	}
	if err := f.git(ctx, staging, cred, gitEnv, "remote", "add", "--end-of-options", "origin", rem.url); err != nil {
		return "", err
	}
	// --end-of-options: the ref is the team's text, never an option of the
	// fetch (`--upload-pack=<cmd>` would name a program to run).
	if err := f.git(ctx, staging, cred, gitEnv, "fetch", "--depth", "1", "--end-of-options", "origin", s.Ref); err != nil {
		return "", err
	}
	if err := f.git(ctx, staging, cred, gitEnv, "checkout", "--force", "FETCH_HEAD"); err != nil {
		return "", err
	}
	if err := dropGitMetadata(staging); err != nil {
		return "", fmt.Errorf("pluginsource: publish checkout for %q: %w", s.Name, err)
	}
	if f.beforePublish != nil {
		f.beforePublish(staging, dest)
	}
	// Only a MOVING ref publishes over an existing tree: its content changed,
	// so the old one must go. A pinned ref resolves to the same content every
	// time, so a tree already under its key is what this fetch would put there.
	if err := f.publish(staging, dest, !s.PinnedRef()); err != nil {
		return "", fmt.Errorf("pluginsource: publish checkout for %q: %w", s.Name, err)
	}
	return dest, nil
}

// dropGitMetadata replaces the checkout's .git directory with an EMPTY .git
// file. Readers of the cache are handed the repository's files and nothing
// of this fetch: .git holds the server's clone config and a reflog stamped
// with this host's user and hostname, and a manifest or a binding can name a
// path under it, or an in-tree link can lead there. The empty file stays as
// the publish marker isPublished reads, because .git is the one name a
// repository cannot check out, so no tree a source ships can forge it. The
// path removed is the staging directory's own .git, created by this fetch.
func dropGitMetadata(staging string) error {
	meta := filepath.Join(staging, ".git")
	if err := os.RemoveAll(meta); err != nil {
		return err
	}
	return os.WriteFile(meta, nil, 0o600)
}

// isPublished reports whether dest holds a checkout a reader can be handed.
// `.git` is the marker the cache hit above reads, and publish reads the same
// one: "complete enough to serve" must mean one thing in this package, or a
// publisher and a reader can disagree about the very same directory.
func isPublished(dest string) bool {
	_, err := os.Stat(filepath.Join(dest, ".git"))
	return err == nil
}

// publish moves a finished checkout onto its cache path. The in-process gate
// does not cover a second process — nor a second Fetcher — sharing the cache
// dir, so N publishers can arrive at the same path at once.
//
// replaceExisting says whether a tree already there has to go. It is true only
// for a MOVING ref, whose content changed under the same key; then the old tree
// is renamed aside first and deleted after the swap — never before, so a failed
// rename leaves it serving.
//
// For an immutable (pinned) ref a tree already there IS the tree being
// published, so it is kept and the staging copy dropped. The key is (git_url,
// ref) — not a hash of the tree — so "immutable" is PinnedRef()'s reading of
// the ref and nothing stronger; a re-pointed tag is served stale, exactly as
// Fetch's cache hit above already serves it. Keeping a peer's tree therefore
// adds no staleness this fetch did not already have.
//
// And keeping it is not only cheaper: renaming it aside makes `dest` briefly
// ABSENT to every other publisher, and that absence is the window a peer's
// "was it already published?" read fell into — its own rename had lost, dest
// was then retired by a third publisher, and it reported ENOTEMPTY for a tree
// that was there (#854).
//
// Closing that window takes the RENAME as the test-and-set, never a read: a
// read is stale the syscall after it is taken, so deciding "nothing is there,
// I may retire" on one is exactly the bug. `rename(2)` onto a non-empty
// directory cannot land, so on a cold cache dest goes absent -> published and
// never back, and no publisher of an immutable ref reaches the retire at all.
// The retire stays reachable for the MOVING ref, and for a dest holding
// something no reader can use — which this package never produces, but an
// operator or a half-deleted cache can; the belt below re-judges what it moved
// aside rather than assume that state away.
func (f *Fetcher) publish(staging, dest string, replaceExisting bool) error {
	if !replaceExisting {
		// The rename IS the test-and-set: it lands only while dest is absent,
		// so an immutable tree is never renamed aside on the strength of a
		// read a peer invalidated one syscall later. What is there is judged
		// only AFTER this publisher has lost.
		if err := os.Rename(staging, dest); err == nil {
			return nil
		}
		if isPublished(dest) {
			return nil // a peer published it while we were staging
		}
		// dest holds something that is NOT a checkout: fall through, so a
		// half-written tree is repaired rather than served forever.
	}
	if f.beforeRetire != nil {
		f.beforeRetire(dest)
	}
	retired := ""
	if _, err := os.Stat(dest); err == nil {
		retired = dest + ".retired-" + filepath.Base(staging)
		if err := os.Rename(dest, retired); err != nil {
			if !os.IsNotExist(err) {
				return err
			}
			retired = "" // someone else retired it first
		} else if !replaceExisting && isPublished(retired) {
			// What we moved aside is a COMPLETE tree of immutable content: a
			// peer repaired dest between our lost rename and this one. It IS
			// what we were about to publish, so put it back instead of leaving
			// the path absent for the next publisher's read (#854).
			if err := os.Rename(retired, dest); err == nil {
				return nil
			}
			// The put-back lost in turn; `retired` stays set so the read below
			// still reaps our copy.
		}
	}
	if err := os.Rename(staging, dest); err != nil {
		if retired != "" {
			_ = os.Rename(retired, dest)
		}
		// Lost the race: the path holds a complete checkout of this same key,
		// which is what this fetch was going to put there. Keep it rather than
		// failing the launch — the staging copy goes with the caller's defer.
		// A dest that is ABSENT or INCOMPLETE is still an error, carrying the
		// rename's own cause.
		if isPublished(dest) {
			if retired != "" {
				_ = os.RemoveAll(retired)
			}
			return nil
		}
		return err
	}
	if retired != "" {
		_ = os.RemoveAll(retired)
	}
	return nil
}

// lockKey serialises fetches of the same (url, ref) within this process, so N
// concurrent launches on a cold pod cost one clone instead of N racing ones.
//
// Waiting honours ctx. Each attempt is bounded by FetchTimeout, so against a
// hung remote a queue of waiters would otherwise burn that timeout one after
// another, unable to give up even once the launch that wanted them is gone.
func (f *Fetcher) lockKey(ctx context.Context, key string) (func(), error) {
	f.mu.Lock()
	if f.keyGates == nil {
		f.keyGates = map[string]chan struct{}{}
	}
	gate, ok := f.keyGates[key]
	if !ok {
		gate = make(chan struct{}, 1)
		f.keyGates[key] = gate
	}
	f.mu.Unlock()
	select {
	case gate <- struct{}{}:
		return func() { <-gate }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// git runs one git command, and its return is the END of that command: nothing
// it spawned is still running. gitlib.NoAutoMaintenance is what makes that
// true — without it a fetch leaves a DETACHED `git maintenance run --auto`
// behind, writing under the checkout's `.git/objects` after this function has
// returned, past FetchTimeout, and into a cache directory the caller may
// already be deleting.
//
// The credential is injected via an askpass helper (never argv, never the URL)
// so it cannot leak into a process listing, git's own logs, or an error
// message — the same use-by-reference discipline the mounted run secrets
// follow.
//
// env is the fetch's isolation from this host (gitproxy.HostIsolation) and
// its proxy (gitproxy.Env), appended to the environment of every invocation
// of a fetch so no command of it reads this host's credentials or connects
// anywhere else. The team's credential program, appended after it, is the
// one GIT_ASKPASS git reads.
func (f *Fetcher) git(ctx context.Context, dir, cred string, env []string, args ...string) error {
	ctx, cancel := context.WithTimeout(ctx, FetchTimeout)
	defer cancel()

	// http.followRedirects=false: a redirect from the source's host would
	// carry the askpass credential's challenge answer to another origin
	// than the one the credential was checked against.
	//
	// protocol.file.allow=never: a source names a remote, never a repository
	// of this host (another team's checkout, a workspace).
	pre := []string{"-c", "http.followRedirects=false"}
	if !f.AllowFileTransport {
		pre = append(pre, "-c", "protocol.file.allow=never")
	}
	cmd := exec.CommandContext(ctx, "git", append(pre, gitlib.NoAutoMaintenance(gitlib.NoRunHooks(args...)...)...)...)
	// A network fetch forks git-remote-https, which inherits the pipes
	// CombinedOutput reads. Killing only git leaves that helper running and
	// the read blocked, so FetchTimeout would bound nothing.
	proc.TerminateGroupOnCancel(cmd)
	cmd.Dir = dir
	// SanitizeEnv first: cmd.Dir names the checkout, and an inherited GIT_DIR
	// or GIT_INDEX_FILE would silently redirect the fetch away from it.
	cmd.Env = append(gitlib.SanitizeEnv(os.Environ()),
		"GIT_TERMINAL_PROMPT=0", // never block a launch on an interactive auth prompt
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_SYSTEM=/dev/null",
	)
	cmd.Env = append(cmd.Env, env...)
	if cred != "" {
		helper, cleanup, err := askpassHelper(cred)
		if err != nil {
			return err
		}
		defer cleanup()
		cmd.Env = append(cmd.Env, "GIT_ASKPASS="+helper, "GIT_USERNAME=x-access-token")
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("pluginsource: git %s: %w: %s", strings.Join(args, " "), err, redact(string(out), cred))
	}
	return nil
}

// askpassHelper writes a 0700 script that echoes the credential, so git reads
// it over a pipe instead of receiving it as an argument.
func askpassHelper(cred string) (path string, cleanup func(), err error) {
	dir, err := os.MkdirTemp("", "iterion-ps-askpass-*")
	if err != nil {
		return "", func() {}, err
	}
	cleanup = func() { _ = os.RemoveAll(dir) }
	p := filepath.Join(dir, "askpass.sh")
	// The credential is embedded in a 0700 file readable only by this
	// process's user, for the lifetime of one git invocation.
	script := "#!/bin/sh\ncase \"$1\" in *[Uu]sername*) printf '%s' \"$GIT_USERNAME\";; *) cat <<'IterionCredEOF'\n" +
		cred + "\nIterionCredEOF\n;; esac\n"
	if err := os.WriteFile(p, []byte(script), 0o700); err != nil {
		cleanup()
		return "", func() {}, err
	}
	return p, cleanup, nil
}

// redact strips the credential from command output before it reaches an error
// or a log line.
func redact(s, cred string) string {
	if cred == "" {
		return s
	}
	return strings.ReplaceAll(s, cred, "«redacted»")
}

// cacheLayout versions what a cached tree holds. Bumped when the published
// layout changes, so a tree cached under an older layout is never served.
// v2: the tenant and the secret join the key, and the tree has no .git.
// v3: a tree is fetched only from a host the public-host guard admitted, and
// a cached tree is served without the guard running again.
// v4: every connect of the fetch went through the connect-time proxy, which
// admits the source's host alone.
const cacheLayout = "v4"

// cacheKey derives a stable, filesystem-safe directory name for a source's
// checkout. Hashing the URL keeps credentials-in-URL and path separators out
// of the cache layout; the ref is included so two pins of the same repo
// coexist. The tenant and the secret are part of the key because a pinned
// tree is served without touching the network or the credential: a tree one
// team fetched with its credential must never answer another team's source
// naming the same repository, nor the same team's source under another
// credential.
func cacheKey(s PluginSource) string {
	h := sha256.Sum256([]byte(cacheLayout + "\x00" + s.TenantID + "\x00" + s.SecretID + "\x00" + s.GitURL + "\x00" + s.Ref))
	return s.Name + "-" + hex.EncodeToString(h[:])[:16]
}
