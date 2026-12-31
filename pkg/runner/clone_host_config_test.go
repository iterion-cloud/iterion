package runner

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	gitlib "github.com/iterion-cloud/iterion/pkg/git"
	"github.com/iterion-cloud/iterion/pkg/queue"
)

// hostProbe writes a git config that defines a `probe` filter (smudge and
// clean: a script leaving marker behind when it runs) and names a template
// directory holding info/iterion-host-template, and returns its path with
// the marker's and the template directory's.
func hostProbe(t *testing.T) (cfg, marker, tmpl string) {
	t.Helper()
	scratch := t.TempDir()
	marker = filepath.Join(scratch, "probe-ran")
	script := filepath.Join(scratch, "probe.sh")
	writeTestFile(t, script, "#!/bin/sh\ntouch "+marker+"\ncat\n")
	if err := os.Chmod(script, 0o755); err != nil {
		t.Fatal(err)
	}
	tmpl = filepath.Join(scratch, "template")
	if err := os.MkdirAll(filepath.Join(tmpl, "info"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(tmpl, "info", "iterion-host-template"), "from the host's template\n")
	cfg = filepath.Join(scratch, "gitconfig")
	writeTestFile(t, cfg, "[filter \"probe\"]\n\tsmudge = "+script+"\n\tclean = "+script+"\n[init]\n\ttemplateDir = "+tmpl+"\n")
	return cfg, marker, tmpl
}

// unsetEnv unsets k for the rest of the test and restores it after.
func unsetEnv(t *testing.T, k string) {
	t.Helper()
	t.Setenv(k, "")
	if err := os.Unsetenv(k); err != nil {
		t.Fatal(err)
	}
}

// plainGit runs git the way a process inheriting the test's environment
// does, with no isolation of its own: the control the runner's git is
// compared against.
func plainGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", gitlib.NoAutoMaintenance(args...)...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, out)
	}
}

// The runner's git reads no git config file of its host and copies no host
// template into the run's repository, by each road a host hands git one:
// the runner user's home (~/.gitconfig and the XDG config), a global or a
// system config file its environment names, a template directory its
// environment names. A filter that config defines, which the repository's
// .gitattributes selects, runs neither on the clone nor on the engine's
// later commands in the clone, and the template leaves nothing in .git; a
// plain clone under the same environment does both (the control of each
// road). The operator's config carried in the runner's environment (the
// insteadOf the clone reaches its origin through) still applies, and the
// bank's push still presents the run's token and lands.
func TestTheRunnersGitReadsNoHostConfigFile(t *testing.T) {
	r, _ := forgeRunner(t)
	repoURL, origin, seed, logPath := recordingGitForge(t)
	writeTestFile(t, filepath.Join(seed, ".gitattributes"), "f filter=probe\n")
	writeTestFile(t, filepath.Join(seed, "f"), "one\n")
	gitOut(t, seed, "add", ".")
	gitOut(t, seed, "commit", "--quiet", "-m", "probe")
	gitOut(t, seed, "push", "--quiet", "origin", "HEAD:main")

	roads := []struct {
		name string
		// set puts the probe's config or template where this road reads
		// it; template reports whether the road copies a template, filter
		// whether it defines the filter.
		set              func(t *testing.T, cfg, tmpl string)
		template, filter bool
	}{
		{"home", func(t *testing.T, cfg, _ string) {
			home := t.TempDir()
			raw, err := os.ReadFile(cfg)
			if err != nil {
				t.Fatal(err)
			}
			writeTestFile(t, filepath.Join(home, ".gitconfig"), string(raw))
			if err := os.MkdirAll(filepath.Join(home, ".config", "git"), 0o755); err != nil {
				t.Fatal(err)
			}
			writeTestFile(t, filepath.Join(home, ".config", "git", "config"), string(raw))
			t.Setenv("HOME", home)
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
		}, true, true},
		{"global-file", func(t *testing.T, cfg, _ string) { t.Setenv("GIT_CONFIG_GLOBAL", cfg) }, true, true},
		{"system-file", func(t *testing.T, cfg, _ string) { t.Setenv("GIT_CONFIG_SYSTEM", cfg) }, true, true},
		{"template-dir", func(t *testing.T, _, tmpl string) { t.Setenv("GIT_TEMPLATE_DIR", tmpl) }, true, false},
	}
	for i, road := range roads {
		t.Run(road.name, func(t *testing.T) {
			for _, k := range []string{"GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM", "GIT_CONFIG_NOSYSTEM", "GIT_TEMPLATE_DIR", "XDG_CONFIG_HOME"} {
				unsetEnv(t, k)
			}
			t.Setenv("HOME", t.TempDir())
			cfg, marker, tmpl := hostProbe(t)
			road.set(t, cfg, tmpl)

			control := filepath.Join(t.TempDir(), "control")
			plainGit(t, t.TempDir(), "clone", "--quiet", "file://"+origin, control)
			if _, err := os.Stat(marker); road.filter && err != nil {
				t.Fatalf("control: a plain clone did not run the host-defined filter (%v): the probe proves nothing", err)
			}
			if _, err := os.Stat(filepath.Join(control, ".git", "info", "iterion-host-template")); road.template && err != nil {
				t.Fatalf("control: a plain clone did not copy the host template (%v): the probe proves nothing", err)
			}
			_ = os.Remove(marker)

			msg := &queue.RunMessage{RunID: "run-no-host-config-" + strconv.Itoa(i), RepoURL: repoURL, RepoSHA: "main"}
			ctx := cloneCredCtx(t, "forge_token", msg.RepoURL)
			dir, _, err := r.prepareRepoWorkspace(ctx, msg)
			if err != nil {
				t.Fatalf("prepareRepoWorkspace (the operator's insteadOf must still reach the origin): %v", err)
			}
			if _, err := os.Stat(marker); err == nil {
				t.Fatal("the runner's clone ran the filter the host's config defines")
			}
			if _, err := os.Stat(filepath.Join(dir, ".git", "info", "iterion-host-template")); err == nil {
				t.Fatal("the runner's clone copied the host's template into the run's repository")
			}
			// With no template, git creates no .git/info/exclude: the
			// runner's own exclusion of its per-run scratch still lands.
			if exclude, err := os.ReadFile(filepath.Join(dir, ".git", "info", "exclude")); err != nil || !strings.Contains(string(exclude), ".claude/") {
				t.Errorf("the clone's .git/info/exclude does not exclude the run's scratch (.claude/): %q, %v", exclude, err)
			}

			// The engine's own commands in the clone (pkg/git, pkg/runtime)
			// on the runner's behalf: a modified tracked file makes
			// `git status` clean it.
			writeTestFile(t, filepath.Join(dir, "f"), "two\n")
			if _, err := gitlib.Status(dir); err != nil {
				t.Fatalf("Status in the run's clone: %v", err)
			}
			if _, err := os.Stat(marker); err == nil {
				t.Fatal("git status in the run's clone ran the filter the host's config defines")
			}

			gitOut(t, dir, "checkout", "--quiet", "--", "f")
			gitOut(t, dir, "commit", "--quiet", "--allow-empty", "-m", "run work")
			head := gitOut(t, dir, "rev-parse", "HEAD")
			live := "ghs_live_token_of_the_bank_" + strconv.Itoa(i)
			branch := "iterion/run/" + msg.RunID
			if _, _, err := r.pushBankWithRetry(ctx, msg, dir, live, branch, head, "finished"); err != nil {
				t.Fatalf("bank push: %v", err)
			}
			if got := gitOut(t, origin, "rev-parse", "refs/heads/"+branch); got != head {
				t.Errorf("the origin's %s = %q, want the run's head %q", branch, got, head)
			}
			raw, err := os.ReadFile(logPath)
			if err != nil {
				t.Fatalf("read the recording git's log: %v", err)
			}
			header := "AUTHORIZATION: Basic " + base64.StdEncoding.EncodeToString([]byte("oauth2:"+live))
			pushed := false
			for _, line := range strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n") {
				argv, envValues, _ := strings.Cut(line, "\t")
				if strings.Contains(" "+argv+" ", " push ") && strings.Contains(envValues, header) {
					pushed = true
				}
			}
			if !pushed {
				t.Errorf("no bank push presented the run's token in its environment; invocations:\n%s", raw)
			}
		})
	}
}

// The runner's git takes nothing from the runner user's home: a .netrc
// there names credentials curl would hand an http(s) host git reaches
// (measured: a plain `git ls-remote` presents them after the host's 401),
// and the runner's git presents none of them. A plain git with the same
// home does (the control).
func TestTheRunnersGitTakesNoCredentialFromTheHostHome(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		mu.Lock()
		seen = append(seen, req.Header.Get("Authorization"))
		mu.Unlock()
		w.Header().Set("WWW-Authenticate", `Basic realm="forge"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	t.Setenv("no_proxy", "127.0.0.1,localhost")
	home := t.TempDir()
	writeTestFile(t, filepath.Join(home, ".netrc"), "machine 127.0.0.1\nlogin hostuser\npassword hostpass\n")
	if err := os.Chmod(filepath.Join(home, ".netrc"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_TERMINAL_PROMPT", "0")
	netrcAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("hostuser:hostpass"))
	presented := func() bool {
		mu.Lock()
		defer mu.Unlock()
		for _, a := range seen {
			if a == netrcAuth {
				return true
			}
		}
		return false
	}
	remote := srv.URL + "/o/r.git"

	ctl := exec.Command("git", gitlib.NoAutoMaintenance("ls-remote", remote)...)
	_ = ctl.Run()
	if !presented() {
		t.Fatalf("control: a plain git did not present the home's .netrc credentials (saw %q): the probe proves nothing", seen)
	}
	mu.Lock()
	seen = nil
	mu.Unlock()

	cmd, _, cleanup, err := newGitCmd(context.Background(), "", "", "", nil, "ls-remote", remote)
	if err != nil {
		t.Fatalf("newGitCmd: %v", err)
	}
	defer cleanup()
	_ = cmd.Run()
	mu.Lock()
	requests := len(seen)
	mu.Unlock()
	if requests == 0 {
		t.Fatal("the runner's git reached no request to the host: the assertion below would be vacuous")
	}
	if presented() {
		t.Fatal("the runner's git presented the credentials of the runner user's .netrc")
	}
}
