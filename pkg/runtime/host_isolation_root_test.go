package runtime

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/iterion-cloud/iterion/internal/gittest"
	gitlib "github.com/iterion-cloud/iterion/pkg/git"
)

// filterProbeRepo builds, under parent, a repository with its own commit
// identity whose .gitattributes selects a `probe` filter its config does
// not define, with one tracked file modified since its commit, and points
// GIT_CONFIG_GLOBAL at a config that defines the probe's clean program: a
// script leaving marker behind when it runs.
func filterProbeRepo(t *testing.T, parent string) (repo, marker string) {
	t.Helper()
	repo = filepath.Join(parent, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, repo, "init", "-q")
	gittest.Run(t, repo, "config", "user.email", "run@example.invalid")
	gittest.Run(t, repo, "config", "user.name", "run")
	if err := os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte("f filter=probe\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "f"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, repo, "add", ".")
	gittest.Run(t, repo, "commit", "-qm", "base")
	if err := os.WriteFile(filepath.Join(repo, "f"), []byte("two\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	scratch := t.TempDir()
	marker = filepath.Join(scratch, "probe-ran")
	script := filepath.Join(scratch, "probe.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\ntouch "+marker+"\ncat\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	global := filepath.Join(scratch, "gitconfig")
	if err := os.WriteFile(global, []byte("[filter \"probe\"]\n\tclean = "+script+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	return repo, marker
}

// The engine's git commands in a repository under a root registered the way
// the runner registers its clones (no host config file, gitlib.IsolateRoot)
// run no program the host's global config defines, even one the
// repository's .gitattributes selects; outside a registered root the same
// command runs it (the control). The commit that follows takes its
// identity from the repository's own config, the one the runner seeds.
func TestGitCmd_UnderARegisteredRootRunsNoHostDefinedFilter(t *testing.T) {
	// The identity comes from the repository's config, nowhere else.
	for _, k := range []string{"GIT_AUTHOR_NAME", "GIT_AUTHOR_EMAIL", "GIT_COMMITTER_NAME", "GIT_COMMITTER_EMAIL"} {
		t.Setenv(k, "")
		if err := os.Unsetenv(k); err != nil {
			t.Fatal(err)
		}
	}

	outside, marker := filterProbeRepo(t, t.TempDir())
	if err := runGitInDir(outside, "add", "f"); err != nil {
		t.Fatalf("git add outside a registered root: %v", err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("control: the host-defined filter did not run outside a registered root (%v): the probe proves nothing", err)
	}

	root := t.TempDir()
	gitlib.IsolateRoot(root, gitlib.HostIsolation{Env: gitlib.NoHostConfigFilesEnv()})
	inside, marker := filterProbeRepo(t, root)
	if err := runGitInDir(inside, "add", "f"); err != nil {
		t.Fatalf("git add under a registered root: %v", err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("git add under a registered root ran the filter the host's global config defines")
	}
	if out, err := gitCommitMessage(inside, "leftover"); err != nil {
		t.Fatalf("commit under a registered root, identity from the repository's config: %v: %s", err, out)
	}
	if who := gittest.Run(t, inside, "log", "-1", "--format=%an <%ae>"); who != "run <run@example.invalid>" {
		t.Errorf("the commit's author = %q, want the repository's identity", who)
	}
}
