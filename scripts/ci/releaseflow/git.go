package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"

	gitlib "github.com/iterion-cloud/iterion/pkg/git"
)

// repo is the local checkout: immutable facts (commits, trees, diffs) are
// read from it, every mutable fact (refs, releases, runs) from the API.
type repo struct {
	dir string
	env []string // nil: the process environment (redirection variables dropped)
	// auth is an http.extraheader value for origin's fetches: the checkout
	// persists no credential (persist-credentials: false), so the token
	// reaches git only through this program's own fetches.
	authURL, auth string
}

func (r repo) cmd(args ...string) *exec.Cmd {
	// Every git call of this program is built here: no repository hook
	// runs (a release's checkout is the tree it releases), and the
	// environment carries no variable that redirects git to another
	// repository. log.showSignature, which an operator may set, would print
	// signatures into the output this program parses.
	cmd := exec.Command("git", gitlib.NoRunHooks(append([]string{"-c", "maintenance.auto=false", "-c", "gc.auto=0", "-c", "log.showSignature=false"}, args...)...)...) // #nosec G204 -- fixed git subcommands, operands validated by callers
	cmd.Dir = r.dir
	env := r.env
	if env == nil {
		env = os.Environ()
	}
	cmd.Env = gitlib.SanitizeEnv(env)
	if r.auth != "" {
		// Through the environment, never the command line, which any
		// process of the runner can read.
		cmd.Env = append(slices.Clone(cmd.Env), "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_COUNT=1",
			"GIT_CONFIG_KEY_0=http."+r.authURL+"/.extraheader", "GIT_CONFIG_VALUE_0="+r.auth)
	}
	return cmd
}

// run returns git's stdout, or an error carrying its stderr.
func (r repo) run(args ...string) (string, error) {
	return r.runCmd(r.cmd(args...), args)
}

// identityEnv are the variables that would sign or date a commit or a tag
// under another identity than the operator's git configuration.
var identityEnv = []string{
	"GIT_AUTHOR_NAME", "GIT_AUTHOR_EMAIL", "GIT_AUTHOR_DATE",
	"GIT_COMMITTER_NAME", "GIT_COMMITTER_EMAIL", "GIT_COMMITTER_DATE",
}

// runAs is run with stdin, and with identity in place of whatever identity
// variables the environment carries.
func (r repo) runAs(identity []string, stdin string, args ...string) (string, error) {
	cmd := r.cmd(args...)
	cmd.Env = append(slices.DeleteFunc(slices.Clone(cmd.Env), func(kv string) bool {
		k, _, _ := strings.Cut(kv, "=")
		return slices.Contains(identityEnv, k)
	}), identity...)
	cmd.Stdin = strings.NewReader(stdin)
	return r.runCmd(cmd, args)
}

func (r repo) runCmd(cmd *exec.Cmd, args []string) (string, error) {
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}

func (r repo) line(args ...string) (string, error) {
	out, err := r.run(args...)
	return strings.TrimSpace(out), err
}

// show returns a file's bytes at a commit.
func (r repo) show(sha, path string) ([]byte, error) {
	out, err := r.run("show", sha+":"+path)
	return []byte(out), err
}

// ensureCommit makes sha's commit available locally, fetching it from origin
// when the checkout predates it.
func (r repo) ensureCommit(sha string) error {
	if _, err := r.run("cat-file", "-e", sha+"^{commit}"); err == nil {
		return nil
	}
	if _, err := r.run("fetch", "--quiet", "--no-tags", "origin", sha); err != nil {
		return fmt.Errorf("commit %s is not in the checkout and cannot be fetched: %w", sha, err)
	}
	_, err := r.run("cat-file", "-e", sha+"^{commit}")
	return err
}

// lsTree lists the paths directly under dir at a commit.
func (r repo) lsTree(sha, dir string) ([]string, error) {
	out, err := r.run("ls-tree", "--name-only", "-z", sha, dir+"/")
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, p := range strings.Split(out, "\x00") {
		if p != "" {
			paths = append(paths, p)
		}
	}
	return paths, nil
}

// releaseCandidates lists, at a commit, the paths a release cut may realign:
// every bots/<name>/manifest.yaml and examples/<name>/manifest.yaml file (a
// blob: a gitlink there is no file a cut writes, its checkout an empty
// directory floorsalign cannot read), and every Go file pinFile admits
// (non-test, under pkg/, outside testdata/ and vendor/) that carries the
// word "Since" (a superset of the files declaring a syntax-floor pin, which
// the shape then parses).
func (r repo) releaseCandidates(sha string) ([]string, error) {
	out, err := r.run("ls-tree", "-r", "-z", sha, "--", "bots", "examples")
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, entry := range strings.Split(out, "\x00") {
		// "<mode> <type> <object>\t<path>"
		meta, p, ok := strings.Cut(entry, "\t")
		if fields := strings.Fields(meta); ok && len(fields) == 3 && fields[1] == "blob" && shippedManifest.MatchString(p) {
			paths = append(paths, p)
		}
	}
	var stdout, stderr bytes.Buffer
	cmd := r.cmd("grep", "-l", "-z", "--fixed-strings", "-e", pinSuffix, sha, "--", "pkg/*.go")
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		// git grep answers 1, with nothing on stdout, when no file matches.
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 1 || stdout.Len() > 0 {
			return nil, fmt.Errorf("git grep %s: %w: %s", pinSuffix, err, strings.TrimSpace(stderr.String()))
		}
	}
	for _, p := range strings.Split(stdout.String(), "\x00") {
		if rel, ok := strings.CutPrefix(p, sha+":"); ok && pinFile(rel) {
			paths = append(paths, rel)
		}
	}
	return paths, nil
}

// changedPaths lists the paths a commit changes against its parent.
func (r repo) changedPaths(parent, sha string) ([]string, error) {
	out, err := r.run("diff", "--name-only", "--no-renames", "-z", parent, sha)
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, p := range strings.Split(out, "\x00") {
		if p != "" {
			paths = append(paths, p)
		}
	}
	return paths, nil
}

// rawChange is one path a commit changes against another, with its modes.
type rawChange struct {
	Path             string
	Status           byte // M, A, D, T…
	OldMode, NewMode string
}

// rawChanges lists the paths b changes against a, `git diff --raw`.
func (r repo) rawChanges(a, b string) ([]rawChange, error) {
	out, err := r.run("diff", "--raw", "--no-renames", "--ignore-submodules=none", "-z", a, b, "--")
	if err != nil {
		return nil, err
	}
	fields := strings.Split(out, "\x00")
	var changes []rawChange
	for i := 0; i+1 < len(fields); i += 2 {
		meta, path := fields[i], fields[i+1]
		if meta == "" {
			break
		}
		// :oldmode newmode oldsha newsha status
		parts := strings.Fields(strings.TrimPrefix(meta, ":"))
		if len(parts) != 5 || len(parts[4]) == 0 {
			return nil, fmt.Errorf("git diff --raw: unreadable entry %q for %q", meta, path)
		}
		changes = append(changes, rawChange{Path: path, Status: parts[4][0], OldMode: parts[0], NewMode: parts[1]})
	}
	return changes, nil
}

// isAncestor answers `git merge-base --is-ancestor a b`: exit 0 yes, exit 1
// no, anything else — a commit missing from a shallow clone, a broken
// repository — an error, never a no.
func (r repo) isAncestor(a, b string) (bool, error) {
	var stderr bytes.Buffer
	cmd := r.cmd("merge-base", "--is-ancestor", a, b)
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err == nil {
		return true, nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() == 1 {
		return false, nil
	}
	return false, fmt.Errorf("git merge-base --is-ancestor %s %s: %w: %s", a, b, err, strings.TrimSpace(stderr.String()))
}
