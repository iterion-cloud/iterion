package git

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// replaceRepo builds a repository whose commit `real` sets notes.txt to
// "the run's change\n", and a second commit `other`, on the same parent, that
// sets it to "a different change\n". A replace ref then answers real's id with
// other's bytes: loose under refs/replace (base "") or under base, packed into
// packed-refs when packed is set. The repository's own configuration asks for
// replace refs explicitly (core.useReplaceRefs=true).
func replaceRepo(t *testing.T, base string, packed bool) (dir, real string) {
	t.Helper()
	dir = gitRepo(t)
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("the run's change\n")
	mustRun(t, dir, "add", "notes.txt")
	mustRun(t, dir, "commit", "-q", "-m", "change")
	real = strings.TrimSpace(mustOut(t, dir, nil, "rev-parse", "HEAD"))
	write("a different change\n")
	mustRun(t, dir, "add", "notes.txt")
	tree := strings.TrimSpace(mustOut(t, dir, nil, "write-tree"))
	other := strings.TrimSpace(mustOut(t, dir, nil, "commit-tree", "-p", real+"^", "-m", "change", tree))
	mustRun(t, dir, "reset", "-q", "--hard", real)
	var env []string
	if base != "" {
		env = []string{"GIT_REPLACE_REF_BASE=" + base}
	}
	mustOut(t, dir, env, "replace", "-f", real, other)
	if packed {
		mustRun(t, dir, "pack-refs", "--all")
	}
	mustRun(t, dir, "config", "core.useReplaceRefs", "true")
	return dir, real
}

// mustOut runs git in dir under the suite's hermetic environment plus env, and
// returns its output.
func mustOut(t *testing.T, dir string, env []string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", NoAutoMaintenance(args...)...)
	cmd.Dir = dir
	cmd.Env = append(gitTestEnv(), env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

// The package's readers show the object an id names: a replace ref — loose or
// packed, in a repository that asks for replace refs — does not make the
// commit's files or its diff another commit's.
func TestReaders_ShowTheObjectItsIDNames(t *testing.T) {
	for _, packed := range []bool{false, true} {
		name := map[bool]string{false: "loose", true: "packed"}[packed]
		t.Run(name, func(t *testing.T) {
			dir, real := replaceRepo(t, "", packed)
			if got := mustOut(t, dir, nil, "show", real+":notes.txt"); got != "a different change\n" {
				t.Fatalf("control: plain git reads %q for %s — the replace ref is not in force, the test proves nothing", got, real)
			}
			d, err := DiffOfCommit(dir, real, "notes.txt")
			if err != nil {
				t.Fatalf("DiffOfCommit: %v", err)
			}
			if d.After == nil || *d.After != "the run's change\n" {
				t.Fatalf("DiffOfCommit(%s).After = %q, want the commit's own content", real, deref(d.After))
			}
			files, err := ShowCommit(dir, real)
			if err != nil {
				t.Fatalf("ShowCommit: %v", err)
			}
			if len(files) != 1 || files[0].Path != "notes.txt" {
				t.Fatalf("ShowCommit(%s) = %+v, want notes.txt", real, files)
			}
		})
	}
}

// An inherited GIT_REPLACE_REF_BASE moves the namespace git reads replace refs
// from: SanitizeEnv drops it, so a git command under the sanitised
// environment reads the object its id names. The command here carries none of
// the package's own config, so the drop is the only thing it relies on.
func TestSanitizeEnv_DropsTheReplaceRefNamespace(t *testing.T) {
	dir, real := replaceRepo(t, "refs/elsewhere/", false)
	read := func(env []string) string {
		t.Helper()
		cmd := exec.Command("git", NoAutoMaintenance("show", real+":notes.txt")...)
		cmd.Dir = dir
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git show: %v\n%s", err, out)
		}
		return string(out)
	}
	inherited := append(gitTestEnv(), "GIT_REPLACE_REF_BASE=refs/elsewhere/")
	if got := read(inherited); got != "a different change\n" {
		t.Fatalf("control: under the inherited namespace git reads %q — the replace ref is not in force, the test proves nothing", got)
	}
	if got := read(SanitizeEnv(inherited)); got != "the run's change\n" {
		t.Fatalf("under SanitizeEnv git reads %q for %s, want the commit's own content", got, real)
	}
}

// deref renders an optional side of a diff for a failure message.
func deref(p *string) string {
	if p == nil {
		return "<none>"
	}
	return *p
}
