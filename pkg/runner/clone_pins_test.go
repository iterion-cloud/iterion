package runner

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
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

	built, _, cleanup, err := newGitCmd(t.Context(), dir, "", "", nil, "show", real+":notes.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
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

// envConfigValue is the value git reads for key from the entries env carries
// through GIT_CONFIG_COUNT / KEY / VALUE: the last one wins.
func envConfigValue(t *testing.T, env []string, key string) (string, bool) {
	t.Helper()
	count := 0
	vars := map[string]string{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		vars[k] = v
	}
	if c := vars["GIT_CONFIG_COUNT"]; c != "" {
		var err error
		if count, err = strconv.Atoi(c); err != nil {
			t.Fatal(err)
		}
	}
	value, found := "", false
	for i := range count {
		if vars["GIT_CONFIG_KEY_"+strconv.Itoa(i)] == key {
			value, found = vars["GIT_CONFIG_VALUE_"+strconv.Itoa(i)], true
		}
	}
	return value, found
}

// The pins the runner's environment does not set itself: no askpass, an ssh
// command that is plain ssh only when ssh is an allowed transport, git-lfs's
// local agent only for a remote an operator's rewrite turns into a local
// path, and the keys that would otherwise name a program reset.
func TestClonePins_NameNoProgramOfTheClonesConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name, remote string
		env          []string
		askpass      string
		ssh          string
		agent        string
	}{
		{name: "https", remote: "https://forge.example/o/r.git", ssh: "false"},
		{name: "ssh", remote: "ssh://git@forge.example/o/r.git", ssh: "ssh -F none -o UserKnownHostsFile=/dev/null"},
		{name: "rewritten to a local path", remote: "https://forge.example/o/r.git",
			env: []string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=url./srv/o/r.git.insteadOf", "GIT_CONFIG_VALUE_0=https://forge.example/o/r.git"},
			ssh: "false", agent: "lfs-standalone-file"},
		{name: "an unrelated rewrite to a local path", remote: "https://forge.example/o/r.git",
			env: []string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=url./srv/other.git.insteadOf", "GIT_CONFIG_VALUE_0=https://elsewhere.example/other.git"},
			ssh: "false"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, err := clonePins(tc.env, "", tc.remote)
			if err != nil {
				t.Fatal(err)
			}
			if !hasEnv(env, "GIT_ASKPASS") || lastEnv(env, "GIT_ASKPASS") != tc.askpass {
				t.Errorf("GIT_ASKPASS = %q (set %v), want %q", lastEnv(env, "GIT_ASKPASS"), hasEnv(env, "GIT_ASKPASS"), tc.askpass)
			}
			if got := lastEnv(env, "GIT_SSH_COMMAND"); got != tc.ssh {
				t.Errorf("GIT_SSH_COMMAND = %q, want %q", got, tc.ssh)
			}
			for key, want := range map[string]string{
				"credential.helper":           "",
				"lfs.standalonetransferagent": tc.agent,
				"core.alternateRefsCommand":   "",
				"core.alternateRefsPrefixes":  "",
				"push.gpgSign":                "false",
			} {
				if got, ok := envConfigValue(t, env, key); !ok || got != want {
					t.Errorf("%s = %q (set %v), want %q", key, got, ok, want)
				}
			}
		})
	}
}

// What the runner's own environment sets is the operator's and is kept:
// git reads GIT_ASKPASS, GIT_SSH_COMMAND and GIT_SSH before the keys a
// configuration sets.
func TestClonePins_KeepTheOperatorsPrograms(t *testing.T) {
	env, err := clonePins([]string{"GIT_ASKPASS=/opt/operator/askpass", "GIT_SSH=/opt/operator/ssh"}, "", "https://forge.example/o/r.git")
	if err != nil {
		t.Fatal(err)
	}
	if got := lastEnv(env, "GIT_ASKPASS"); got != "/opt/operator/askpass" {
		t.Errorf("GIT_ASKPASS = %q, want the operator's", got)
	}
	if hasEnv(env, "GIT_SSH_COMMAND") {
		t.Errorf("GIT_SSH_COMMAND = %q set over the operator's GIT_SSH", lastEnv(env, "GIT_SSH_COMMAND"))
	}
}

// The remote programs are the operator's to override: the runner's own
// environment names a custom upload-pack or receive-pack path, and the
// runner's argv carries it instead of git's default names. Unset (or empty),
// the defaults stand.
func TestOwnRemotePrograms_TheOperatorsOverride(t *testing.T) {
	t.Setenv("ITERION_RUNNER_GIT_UPLOAD_PACK", "/opt/forge/git-upload-pack")
	t.Setenv("ITERION_RUNNER_GIT_RECEIVE_PACK", "/opt/forge/git-receive-pack")
	if got := strings.Join(ownRemotePrograms([]string{"fetch", "origin"}), " "); got != "fetch --upload-pack=/opt/forge/git-upload-pack origin" {
		t.Errorf("fetch with the operator's upload-pack = %q", got)
	}
	if got := strings.Join(ownRemotePrograms([]string{"push", "origin", "a:b"}), " "); got != "push --receive-pack=/opt/forge/git-receive-pack origin a:b" {
		t.Errorf("push with the operator's receive-pack = %q", got)
	}
	t.Setenv("ITERION_RUNNER_GIT_UPLOAD_PACK", "")
	t.Setenv("ITERION_RUNNER_GIT_RECEIVE_PACK", "")
	if got := strings.Join(ownRemotePrograms([]string{"push", "origin", "a:b"}), " "); got != "push --receive-pack=git-receive-pack origin a:b" {
		t.Errorf("push with the variables empty = %q", got)
	}
}

// The remote side of a fetch, ls-remote or clone is git-upload-pack, and of a
// push git-receive-pack, named on the command line right after the
// subcommand, whatever global options precede it.
func TestOwnRemotePrograms_NameGitsOwnRemoteSide(t *testing.T) {
	for _, tc := range []struct{ in, want []string }{
		{[]string{"push", "origin", "a:b"}, []string{"push", "--receive-pack=git-receive-pack", "origin", "a:b"}},
		{[]string{"-c", "http.followRedirects=false", "fetch", "origin"}, []string{"-c", "http.followRedirects=false", "fetch", "--upload-pack=git-upload-pack", "origin"}},
		{[]string{"ls-remote", "origin", "refs/heads/x"}, []string{"ls-remote", "--upload-pack=git-upload-pack", "origin", "refs/heads/x"}},
		{[]string{"-c", "k=v", "clone", "--quiet", "--", "u", "d"}, []string{"-c", "k=v", "clone", "--upload-pack=git-upload-pack", "--quiet", "--", "u", "d"}},
		{[]string{"rev-parse", "HEAD"}, []string{"rev-parse", "HEAD"}},
		{[]string{"-c", "lfs.allowincompletepush=false", "lfs", "push", "origin", "x"}, []string{"-c", "lfs.allowincompletepush=false", "lfs", "push", "origin", "x"}},
	} {
		if got := ownRemotePrograms(tc.in); strings.Join(got, " ") != strings.Join(tc.want, " ") {
			t.Errorf("ownRemotePrograms(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
