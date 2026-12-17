package runner

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/gittest"
	gitlib "github.com/iterion-cloud/iterion/pkg/git"
)

// A clone whose .git is not a directory names its repository somewhere
// else: the runner's git refuses to run there rather than follow it.
func TestClonePins_RefuseAGitThatIsNotADirectory(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, ".git"), "gitdir: "+t.TempDir()+"\n")
	if _, err := clonePins(nil, dir, "https://forge.example/o/r.git"); err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Fatalf("clonePins = %v, want a refusal of a .git that is not a directory", err)
	}
	if err := os.Remove(filepath.Join(dir, ".git")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(dir, ".git")); err != nil {
		t.Fatal(err)
	}
	if _, err := clonePins(nil, dir, "https://forge.example/o/r.git"); err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Fatalf("clonePins = %v, want a refusal of a .git that is a link", err)
	}
}

// An operator's own GIT_ALLOW_PROTOCOL narrows what the pin allows and
// never widens it.
func TestClonePins_AnOperatorsAllowListOnlyNarrows(t *testing.T) {
	env, err := clonePins([]string{"GIT_ALLOW_PROTOCOL=https:ssh"}, "", "https://forge.example/o/r.git")
	if err != nil {
		t.Fatal(err)
	}
	if got := lastEnv(env, "GIT_ALLOW_PROTOCOL"); got != "https" {
		t.Fatalf("GIT_ALLOW_PROTOCOL = %q, want https", got)
	}
	if _, err := clonePins([]string{"GIT_ALLOW_PROTOCOL=ssh"}, "", "https://forge.example/o/r.git"); err == nil {
		t.Fatal("clonePins accepted an operator list that allows none of the remote's transports")
	}
}

// The environment the runner's git runs under in a clone answers an object id
// with that object: a replace ref the run wrote — in a clone whose
// configuration asks for replace refs — does not apply even to a command
// that carries none of gitlib.NoRunHooks' config.
func TestClonePins_NoReplaceRefAnswersForTheClone(t *testing.T) {
	dir := t.TempDir()
	gittest.Run(t, dir, "init", "-q")
	writeTestFile(t, filepath.Join(dir, "notes.txt"), "the run's change\n")
	gittest.Run(t, dir, "add", "notes.txt")
	gittest.Run(t, dir, "commit", "-q", "-m", "change")
	real := strings.TrimSpace(gittest.Run(t, dir, "rev-parse", "HEAD"))
	writeTestFile(t, filepath.Join(dir, "notes.txt"), "a different change\n")
	gittest.Run(t, dir, "add", "notes.txt")
	tree := strings.TrimSpace(gittest.Run(t, dir, "write-tree"))
	other := strings.TrimSpace(gittest.Run(t, dir, "commit-tree", "-m", "change", tree))
	gittest.Run(t, dir, "reset", "-q", "--hard", real)
	gittest.Run(t, dir, "replace", "-f", real, other)
	gittest.Run(t, dir, "config", "core.useReplaceRefs", "true")

	built, _, err := newGitCmd(t.Context(), dir, "", "", nil, "show", real+":notes.txt")
	if err != nil {
		t.Fatal(err)
	}
	read := func(env []string) string {
		t.Helper()
		cmd := exec.Command("git", gitlib.NoAutoMaintenance("show", real+":notes.txt")...)
		cmd.Dir = dir
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git show: %v\n%s", err, out)
		}
		return string(out)
	}
	if got := read(os.Environ()); got != "a different change\n" {
		t.Fatalf("control: plain git reads %q — the replace ref is not in force, the test proves nothing", got)
	}
	if got := read(built.Env); got != "the run's change\n" {
		t.Fatalf("under the runner's environment git reads %q for %s, want the commit's own content", got, real)
	}
}
