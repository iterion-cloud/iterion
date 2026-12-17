package git

import (
	"context"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
)

var fullCommitSHA = regexp.MustCompile(`^[0-9a-f]{40}$`)

// ShallowClone clones url into dest with shallow history. A branch or tag ref
// keeps the normal `clone --branch` path. A full lowercase commit SHA instead
// uses fetch + detached checkout because `git clone --branch` does not accept
// commit objects. dest must not already exist (git clone requires an absent
// target). Network access and authentication are git's responsibility: the
// host's configured credential helpers and SSH keys apply, exactly as for a
// manual `git clone`.
//
// url is gated by ValidateCloneSource: only https:// and ssh git URLs are
// accepted, so dangerous transports (ext::, file://, …) are rejected before
// git runs. The `--` sentinel below is kept as additional flag-injection
// defense in depth — it is NOT a transport check.
func ShallowClone(ctx context.Context, url, ref, dest string) error {
	if err := ValidateCloneSource(url); err != nil {
		return err
	}
	return shallowClone(ctx, NormalizeSource(url), ref, dest)
}

// ShallowCloneWithoutLinks is ShallowClone for a tree read on behalf of a
// party who does not own this host — a submission inspected server-side. A
// symbolic link in the repository is checked out as a plain file holding the
// link's text (core.symlinks=false, git's own mode where links are
// unavailable), so no read of the clone can follow one to a file of the host.
// The setting is written into the clone's config before any checkout, so the
// commit-pin path's later checkout honours it too.
//
// It also refuses git's local transport (protocol.file.allow=never): an
// scp-like source that names an existing path of this host is a local clone
// to git, and ValidateCloneSource cannot see that from the string alone.
//
// env is appended to the environment of every git invocation of the clone:
// a caller's connect-time guard (pkg/secure/gitproxy.CloneUntrusted) routes
// the clone through its proxy and isolates it from this host's git config
// there. This function judges no host itself.
func ShallowCloneWithoutLinks(ctx context.Context, url, ref, dest string, env ...string) error {
	if err := ValidateCloneSource(url); err != nil {
		return err
	}
	return shallowCloneEnv(ctx, env, NormalizeSource(url), ref, dest, untrustedCloneConfig()...)
}

// linkFreeCloneConfig checks a link out as a plain file holding its text.
var linkFreeCloneConfig = []string{"--config", "core.symlinks=false"}

// remoteOnlyCloneConfig refuses git's local transport, file:// and paths.
var remoteOnlyCloneConfig = []string{"--config", "protocol.file.allow=never"}

// untrustedCloneConfig is the clone config of ShallowCloneWithoutLinks.
func untrustedCloneConfig() []string {
	return append(append([]string{}, linkFreeCloneConfig...), remoteOnlyCloneConfig...)
}

// shallowClone runs the clone of an already validated url.
func shallowClone(ctx context.Context, url, ref, dest string, cloneConfig ...string) error {
	return shallowCloneEnv(ctx, nil, url, ref, dest, cloneConfig...)
}

// shallowCloneEnv is shallowClone with env appended to the environment of
// every git invocation of the clone.
func shallowCloneEnv(ctx context.Context, env []string, url, ref, dest string, cloneConfig ...string) error {
	if fullCommitSHA.MatchString(ref) {
		return shallowCloneCommit(ctx, env, url, ref, dest, cloneConfig...)
	}
	return shallowCloneNamedRef(ctx, env, url, ref, dest, cloneConfig...)
}

func shallowCloneNamedRef(ctx context.Context, env []string, url, ref, dest string, cloneConfig ...string) error {
	args := namedRefCloneArgs(url, ref, dest, cloneConfig...)
	if err := runCloneGit(ctx, env, args...); err != nil {
		return fmt.Errorf("git clone %s: %w", url, err)
	}
	return nil
}

func namedRefCloneArgs(url, ref, dest string, cloneConfig ...string) []string {
	args := append(append([]string{"clone"}, cloneConfig...), "--depth", "1", "--single-branch")
	if ref != "" {
		args = append(args, "--branch", ref)
	}
	return append(args, "--", url, dest)
}

// shallowCloneCommit first obtains the normal shallow remote envelope without
// checking out its default branch. It then requests exactly the reachable
// object pin, detaches at it and proves that HEAD is byte-for-byte the pin.
// Git hosts that disallow fetching reachable SHA wants report the fetch error;
// silently falling back to a default branch would violate the lock contract.
func shallowCloneCommit(ctx context.Context, env []string, url, ref, dest string, cloneConfig ...string) error {
	if !fullCommitSHA.MatchString(ref) {
		return fmt.Errorf("commit ref must be a lowercase 40-character SHA")
	}
	if err := runCloneGit(ctx, env, commitCloneArgs(url, dest, cloneConfig...)...); err != nil {
		return fmt.Errorf("git clone %s: %w", url, err)
	}
	if err := runCloneGit(ctx, env, "-C", dest, "fetch", "--depth", "1", "origin", ref); err != nil {
		return fmt.Errorf("git fetch exact commit %s from %s: %w", ref, url, err)
	}
	if err := runCloneGit(ctx, env, "-C", dest, "checkout", "--detach", "--quiet", ref); err != nil {
		return fmt.Errorf("git checkout exact commit %s: %w", ref, err)
	}
	head, err := cloneGitOutput(ctx, env, "-C", dest, "rev-parse", "HEAD")
	if err != nil {
		return fmt.Errorf("git verify exact commit %s: %w", ref, err)
	}
	if strings.TrimSpace(head) != ref {
		return fmt.Errorf("git checkout resolved %s, want requested commit %s", strings.TrimSpace(head), ref)
	}
	return nil
}

func commitCloneArgs(url, dest string, cloneConfig ...string) []string {
	return append(append([]string{"clone"}, cloneConfig...), "--depth", "1", "--single-branch", "--no-checkout", "--", url, dest)
}

func runCloneGit(ctx context.Context, env []string, args ...string) error {
	_, err := cloneGitOutput(ctx, env, args...)
	return err
}

// cloneGitOutput runs git with env appended to its environment; a later
// entry of a key wins over an inherited one.
func cloneGitOutput(ctx context.Context, env []string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", NoRunHooks(args...)...)
	cmd.Env = append(gitEnv(), env...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	var stdout strings.Builder
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w (stderr: %s)", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}

// LinkedEntries lists the paths under dir (repository-relative, forward
// slashes; "" or "." for the whole tree) that the index of the repository
// at root records as symbolic links (mode 120000), in index order. It
// reads the index, not the checkout: a clone made with core.symlinks=false
// checks a link out as a plain file, and only the index still says it is a
// link. git runs off this host's git config (NoHostConfigEnv).
func LinkedEntries(ctx context.Context, root, dir string) ([]string, error) {
	args := []string{"-C", root, "ls-files", "--stage", "-z"}
	if d := strings.Trim(dir, "/"); d != "" && d != "." {
		args = append(args, "--", ":(literal)"+d)
	}
	out, err := cloneGitOutput(ctx, NoHostConfigEnv(), args...)
	if err != nil {
		return nil, err
	}
	var links []string
	for _, rec := range strings.Split(out, "\x00") {
		tab := strings.IndexByte(rec, '\t')
		if tab < 0 {
			continue
		}
		if mode, _, _ := strings.Cut(rec[:tab], " "); mode == "120000" {
			links = append(links, rec[tab+1:])
		}
	}
	return links, nil
}
