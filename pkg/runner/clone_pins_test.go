package runner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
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
