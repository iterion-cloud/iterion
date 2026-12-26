package git

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// gitOutputEnv runs git in dir under env and returns its trimmed stdout.
func gitOutputEnv(t *testing.T, dir string, env []string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("git", NoAutoMaintenance(args...)...)
	cmd.Dir = dir
	cmd.Env = env
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

// The Git LFS filter configuration handed to a git command that reads no
// host config file is the one `git lfs install` writes, entry for entry.
func TestLFSFilterConfig_IsWhatGitLFSInstallWrites(t *testing.T) {
	if _, err := exec.LookPath("git-lfs"); err != nil {
		t.Skip("git-lfs not on PATH")
	}
	home := t.TempDir()
	env := append(gitTestEnv(), "HOME="+home, "XDG_CONFIG_HOME="+filepath.Join(home, ".config"))
	// `git lfs install` writes the global config: the file under HOME, not
	// the null device gitTestEnv names.
	env = slices.DeleteFunc(env, func(kv string) bool { return strings.HasPrefix(kv, "GIT_CONFIG_GLOBAL=") })
	if out, err := gitOutputEnv(t, home, env, "lfs", "install", "--skip-repo"); err != nil {
		t.Fatalf("git lfs install: %v: %s", err, out)
	}
	listed, err := gitOutputEnv(t, home, env, "config", "--file", filepath.Join(home, ".gitconfig"), "--list")
	if err != nil {
		t.Fatalf("read the config git lfs install wrote: %v", err)
	}
	var wrote []string
	for _, line := range strings.Split(listed, "\n") {
		if line != "" {
			wrote = append(wrote, line)
		}
	}
	var handed []string
	for _, e := range LFSFilterConfig() {
		handed = append(handed, e.Key+"="+e.Value)
	}
	slices.Sort(wrote)
	slices.Sort(handed)
	if !slices.Equal(wrote, handed) {
		t.Fatalf("LFSFilterConfig = %q, git lfs install writes %q", handed, wrote)
	}
}

// probeFilterRepo builds, under parent, a repository whose .gitattributes
// selects a `probe` filter its own config does not define, with one
// tracked file modified since its commit, and a global config file that
// defines the probe's clean program: a script leaving marker behind when
// it runs. It points GIT_CONFIG_GLOBAL at that file.
func probeFilterRepo(t *testing.T, parent string) (repo, marker string) {
	t.Helper()
	repo = filepath.Join(parent, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	mustRun(t, repo, "init", "-q")
	mustRun(t, repo, "config", "user.email", "t@example.invalid")
	mustRun(t, repo, "config", "user.name", "t")
	if err := os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte("f filter=probe\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "f"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustRun(t, repo, "add", ".")
	mustRun(t, repo, "commit", "-qm", "base")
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

// A repository under a root registered with IsolateRoot reads no host
// config file through this package's readers: a filter the host's global
// config defines, which the repository's .gitattributes selects, does not
// run on `git status` there; outside a registered root it does (the
// control, through the same reader).
func TestStatus_UnderAnIsolatedRootRunsNoHostDefinedFilter(t *testing.T) {
	outside, marker := probeFilterRepo(t, t.TempDir())
	if _, err := Status(outside); err != nil {
		t.Fatalf("Status outside a registered root: %v", err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("control: the host-defined filter did not run outside a registered root (%v): the probe proves nothing", err)
	}

	root := t.TempDir()
	IsolateRoot(root, HostIsolation{Env: NoHostConfigFilesEnv()})
	inside, marker := probeFilterRepo(t, root)
	if _, err := Status(inside); err != nil {
		t.Fatalf("Status under a registered root: %v", err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("git status under a registered root ran the filter the host's global config defines")
	}
}

// HostIsolationEnv appends the isolation of the deepest registered root a
// directory lies under, its config numbered after the entries in force,
// and leaves the environment of a directory under no root as it was.
func TestHostIsolationEnv_TheDeepestRegisteredRootDecides(t *testing.T) {
	outer := t.TempDir()
	inner := filepath.Join(outer, "inner")
	IsolateRoot(outer, HostIsolation{Env: []string{"ITERION_ROOT=outer"}})
	IsolateRoot(inner, HostIsolation{Env: []string{"ITERION_ROOT=inner"}, Config: []ConfigEntry{{"iterion.k", "v"}}})
	base := []string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=a.b", "GIT_CONFIG_VALUE_0=c"}

	got, err := HostIsolationEnv(filepath.Join(inner, "repo", "sub"), base)
	if err != nil {
		t.Fatal(err)
	}
	want := append(slices.Clone(base), "ITERION_ROOT=inner", "GIT_CONFIG_KEY_1=iterion.k", "GIT_CONFIG_VALUE_1=v", "GIT_CONFIG_COUNT=2")
	if !slices.Equal(got, want) {
		t.Errorf("under the inner root: %q, want %q", got, want)
	}
	if got, _ := HostIsolationEnv(filepath.Join(outer, "other"), base); !slices.Equal(got, append(slices.Clone(base), "ITERION_ROOT=outer")) {
		t.Errorf("under the outer root: %q", got)
	}
	if got, _ := HostIsolationEnv(t.TempDir(), base); !slices.Equal(got, base) {
		t.Errorf("under no root: %q, want it unchanged", got)
	}
}
