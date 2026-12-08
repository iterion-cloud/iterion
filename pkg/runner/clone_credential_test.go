package runner

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	iterlog "github.com/SocialGouv/iterion/pkg/log"
	"github.com/SocialGouv/iterion/pkg/queue"
	"github.com/SocialGouv/iterion/pkg/secrets"
	"github.com/SocialGouv/iterion/pkg/store"
)

const cloneCredTestToken = "ghs_live_installation_token"

func cloneCredCtx(name string) context.Context {
	return secrets.WithCredentials(context.Background(), secrets.Credentials{
		Generic: map[string]string{name: cloneCredTestToken},
	})
}

// The precedence IS the behaviour of the one list every reader shares: the
// clone's token pick, the host-side pushes, the rotation's store ref and the
// host lock all agree on which secret a run clones with only because they
// read the same order. A run carrying several of the names
// clones with the highest one that holds a VALUE — a blank value is no
// credential, so the next name is the clone's secret.
func TestTheCloneCredentialIsTheHighestNameTheRunCarriesAValueFor(t *testing.T) {
	ctxOf := func(values map[string]string) context.Context {
		return secrets.WithCredentials(context.Background(), secrets.Credentials{Generic: values})
	}
	cases := []struct {
		name   string
		values map[string]string
		want   string
	}{
		{"forge_token outranks gitlab_token and github_token", map[string]string{
			"forge_token": "tok-forge", "gitlab_token": "tok-gitlab", "github_token": "tok-github",
		}, "forge_token"},
		{"gitlab_token outranks github_token", map[string]string{
			"gitlab_token": "tok-gitlab", "github_token": "tok-github",
		}, "gitlab_token"},
		{"a blank forge_token is no credential: gitlab_token clones", map[string]string{
			"forge_token": "  ", "gitlab_token": "tok-gitlab", "github_token": "tok-github",
		}, "gitlab_token"},
		{"github_token alone", map[string]string{"github_token": "tok-github"}, "github_token"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			name, token := cloneCredentialToken(ctxOf(tc.values))
			if name != tc.want {
				t.Fatalf("clone credential = %q, want %q", name, tc.want)
			}
			if token != tc.values[tc.want] {
				t.Errorf("clone token = %q, want %s's value %q", token, tc.want, tc.values[tc.want])
			}
		})
	}
	if name, token := cloneCredentialToken(ctxOf(map[string]string{"forge_token": "", "other": "x"})); name != "" || token != "" {
		t.Errorf("a run with only blank or foreign names has no clone credential, got %q/%q", name, token)
	}
}

// The rotation must refresh the secret the clone AUTHENTICATED with. Two
// independent walks over the name precedence — the clone's over the values,
// the refresher's over the store refs — answered differently the moment a
// run carried a snapshot-only forge_token beside a ref'd gitlab_token: the
// rotation then handed the run's git, every five minutes, a token it had
// never cloned with.
func TestTheCloneCredentialRotationFollowsTheSecretTheCloneUsed(t *testing.T) {
	sealer, err := secrets.NewAESGCMSealerFromBase64("MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=")
	if err != nil {
		t.Fatal(err)
	}
	r := &Runner{cfg: Config{
		Logger:         iterlog.Nop(),
		Sealer:         sealer,
		GenericSecrets: secrets.NewMemoryGenericSecretStore(),
	}}
	withCreds := func(values, refs map[string]string) context.Context {
		return secrets.WithCredentials(store.WithTenant(context.Background(), "team-1"), secrets.Credentials{
			Generic: values, GenericRefs: refs,
		})
	}

	// The clone used gitlab_token's value: its id is the one to refresh,
	// not forge_token's, which this run holds a ref for but never cloned
	// with.
	ctx := withCreds(
		map[string]string{"gitlab_token": "cloned-with-this"},
		map[string]string{"forge_token": "id-forge", "gitlab_token": "id-gitlab"},
	)
	if got := r.gitCredentialSecretRef(ctx); got != "id-gitlab" {
		t.Errorf("rotation ref = %q, want id-gitlab (the secret the clone authenticated with)", got)
	}

	// The clone's secret is snapshot-only: nothing to refresh. Refreshing
	// the OTHER secret's record would overwrite the clone's credential with
	// a different secret's value.
	ctx = withCreds(
		map[string]string{"forge_token": "cloned-with-this"},
		map[string]string{"gitlab_token": "id-gitlab"},
	)
	if got := r.gitCredentialSecretRef(ctx); got != "" {
		t.Errorf("rotation ref = %q, want \"\" — the clone's own secret carries no store ref", got)
	}

	// No token at all: nothing to rotate.
	if got := r.gitCredentialSecretRef(withCreds(nil, map[string]string{"forge_token": "id-forge"})); got != "" {
		t.Errorf("rotation ref = %q, want \"\" for a run with no clone credential", got)
	}
}

// standInForge stands in for the forge a repo-targeted run clones from, on
// both transports the runner clones over. https reaches a loopback listener
// that counts the connections it is offered and closes each one, so a clone
// that reaches it fails fast, after being counted. ssh reaches a stand-in
// ssh program (GIT_SSH_COMMAND) that records each invocation and serves the test's
// own repository through `git upload-pack`, so an ssh clone succeeds.
type standInForge struct {
	ln     net.Listener
	dials  atomic.Int64
	sshLog string
}

func newStandInForge(t *testing.T) *standInForge {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	tmp := t.TempDir()
	origin := filepath.Join(tmp, "origin.git")
	gitOut(t, tmp, "init", "--quiet", "--bare", "--initial-branch=main", origin)
	seed := filepath.Join(tmp, "seed")
	gitOut(t, tmp, "clone", "--quiet", origin, seed)
	gitOut(t, seed, "config", "user.email", "t@test.invalid")
	gitOut(t, seed, "config", "user.name", "t")
	gitOut(t, seed, "commit", "--quiet", "--allow-empty", "-m", "baseline")
	gitOut(t, seed, "push", "--quiet", "origin", "HEAD:main")

	f := &standInForge{sshLog: filepath.Join(tmp, "ssh.log")}
	ssh := filepath.Join(tmp, "ssh")
	script := fmt.Sprintf("#!/bin/sh\necho \"$*\" >> %s\nexec git upload-pack %s\n", strconv.Quote(f.sshLog), strconv.Quote(origin))
	if err := os.WriteFile(ssh, []byte(script), 0o700); err != nil {
		t.Fatalf("write the stand-in ssh: %v", err)
	}
	// GIT_SSH_COMMAND outranks GIT_SSH, so the stand-in takes that one; the
	// variant keeps git from probing the program with `-G`.
	t.Setenv("GIT_SSH_COMMAND", "'"+ssh+"'")
	t.Setenv("GIT_SSH_VARIANT", "ssh")

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen for the stand-in forge: %v", err)
	}
	f.ln = ln
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			f.dials.Add(1)
			_ = c.Close()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		<-done
	})
	return f
}

// url is the forge's clone URL over transport ("https" or "ssh").
func (f *standInForge) url(transport string) string {
	if transport == "ssh" {
		return fmt.Sprintf("ssh://git@%s/o/r.git", f.ln.Addr())
	}
	return fmt.Sprintf("https://%s/o/r.git", f.ln.Addr())
}

// attempts is every clone or fetch the forge saw, on either transport.
func (f *standInForge) attempts(t *testing.T) int64 {
	t.Helper()
	n := f.dials.Load()
	b, err := os.ReadFile(f.sshLog)
	if err != nil && !os.IsNotExist(err) {
		t.Fatalf("read the stand-in ssh log: %v", err)
	}
	return n + int64(strings.Count(string(b), "\n"))
}

// forgeRunner is a runner that can reach the stand-in forge: the
// private-forge escape hatch lets the transport checks and the clone-guard
// proxy reach a loopback address, and the SSRF pin writes a hosts file this
// test owns. It returns the runner's work dir, which holds every workspace
// the runner prepares.
func forgeRunner(t *testing.T) (*Runner, string) {
	t.Helper()
	t.Setenv("ITERION_RUNNER_CLONE_ALLOW_PRIVATE", "1")
	t.Setenv("ITERION_SANDBOX_DEFAULT", "none")
	hosts := filepath.Join(t.TempDir(), "hosts")
	if err := os.WriteFile(hosts, []byte("127.0.0.1 localhost\n"), 0o600); err != nil {
		t.Fatalf("write the test's hosts file: %v", err)
	}
	prevHosts := runnerHostsFile
	runnerHostsFile = hosts
	t.Cleanup(func() { runnerHostsFile = prevHosts })

	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	workDir := t.TempDir()
	return &Runner{cfg: Config{Store: st, WorkDir: workDir, Logger: iterlog.Nop()}}, workDir
}

const cloneGateRunID = "run-clone-gate"

// Only an accepted workspace keeps the run's clone. A tree an earlier
// attempt left on this pod is wiped before the verdict, so a refusal does
// not leave whatever it held in place; and a preparation that fails after
// the clone removes the clone it made.
func TestAFailedPreparationLeavesNoCloneBehind(t *testing.T) {
	t.Run("a refused run wipes the tree an earlier attempt left", func(t *testing.T) {
		forge := newStandInForge(t)
		r, workDir := forgeRunner(t)
		stale := filepath.Join(workDir, "repos", cloneGateRunID)
		if err := os.MkdirAll(filepath.Join(stale, ".git"), 0o755); err != nil {
			t.Fatalf("stage the earlier attempt's tree: %v", err)
		}
		if err := os.WriteFile(filepath.Join(stale, ".git", "earlier-attempt"), []byte("left by a killed preparation\n"), 0o600); err != nil {
			t.Fatalf("stage the earlier attempt's file: %v", err)
		}
		msg := &queue.RunMessage{RunID: cloneGateRunID, RepoURL: forge.url("https"), RepoSHA: "main"}
		_, _, err := r.prepareRepoWorkspace(cloneCredCtxLocked("gitlab.real.example"), msg)
		if !errors.Is(err, ErrCloneHostOutsideCredentialLock) {
			t.Fatalf("prepareRepoWorkspace = %v, want the host-lock refusal", err)
		}
		if _, serr := os.Stat(stale); !os.IsNotExist(serr) {
			t.Errorf("the refused run left the earlier attempt's tree %s in place (stat: %v)", stale, serr)
		}
	})
	t.Run("a preparation that fails after the clone removes it", func(t *testing.T) {
		forge := newStandInForge(t)
		r, workDir := forgeRunner(t)
		// The clone and the fetch succeed over ssh; the admitted commit is
		// one the forge never served, so the preparation fails after both.
		msg := &queue.RunMessage{RunID: cloneGateRunID, RepoURL: forge.url("ssh"), RepoSHA: "main",
			RepoSHAExpected: strings.Repeat("de", 20)}
		_, _, err := r.prepareRepoWorkspace(cloneCredCtx("forge_token"), msg)
		if err == nil || !strings.Contains(err.Error(), "admitted for") {
			t.Fatalf("prepareRepoWorkspace = %v, want the fetched-commit refusal that follows the clone", err)
		}
		if n := forge.attempts(t); n < 2 {
			t.Fatalf("the stand-in forge served %d transfer(s), want the clone and the fetch: the failure is not after the clone", n)
		}
		clone := filepath.Join(workDir, "repos", cloneGateRunID)
		if _, serr := os.Stat(clone); !os.IsNotExist(serr) {
			t.Errorf("the failed preparation left its clone %s behind (stat: %v)", clone, serr)
		}
	})
}
