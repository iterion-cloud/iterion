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

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
)

const cloneCredTestToken = "ghs_live_installation_token"

// cloneCredCtx is a run whose sealed bundle carries the clone credential
// name, bound to repoURL's origin: the only carrier git authenticates with.
func cloneCredCtx(t *testing.T, name, repoURL string) context.Context {
	t.Helper()
	origin, err := secrets.CanonicalOrigin(repoURL)
	if err != nil {
		t.Fatalf("the origin of %s: %v", repoURL, err)
	}
	return secrets.WithCredentials(context.Background(), secrets.Credentials{
		Clone: &secrets.CloneCredential{Name: name, Token: cloneCredTestToken, Origins: []string{origin}},
	})
}

// Git authenticates with the bundle's clone credential only: generic
// secrets under any clone credential name — the shape an older publisher
// sealed — are never a git credential, alone or beside a clone credential.
func TestTheRunnerNeverReadsAGenericSecretForGitAuth(t *testing.T) {
	generic := map[string]string{"forge_token": "tok-forge", "gitlab_token": "tok-gitlab", "github_token": "tok-github"}
	ctx := secrets.WithCredentials(context.Background(), secrets.Credentials{Generic: generic})
	if name, token := cloneCredentialToken(ctx); name != "" || token != "" {
		t.Fatalf("clone credential = %q (token set %v) from generic secrets alone, want none", name, token != "")
	}
	if tok := hostGitToken(ctx); tok != "" {
		t.Fatal("the host-side git token was read from a generic secret")
	}
	if h := hostGitTokenHolder(ctx); h != nil {
		t.Fatal("a host-side token holder was seeded from a generic secret")
	}
	if err := refuseCloneOutsideCredentialHosts(ctx, "https://anywhere.example/o/r.git"); err != nil {
		t.Fatalf("a run with no clone credential has nothing to lock: %v", err)
	}
	ctx = secrets.WithCredentials(context.Background(), secrets.Credentials{
		Generic: generic,
		Clone:   &secrets.CloneCredential{Name: "gitlab_token", Token: "tok-clone", Origins: []string{"https://gitlab.example"}},
	})
	if name, token := cloneCredentialToken(ctx); name != "gitlab_token" || token != "tok-clone" {
		t.Fatalf("clone credential = %q (clone token %v), want the bundle's gitlab_token clone credential", name, token == "tok-clone")
	}
}

// The rotation refreshes the clone credential's own record
// (CloneCredential.Ref), never a generic secret's ref under a clone
// credential name.
func TestTheCloneCredentialRotationFollowsTheCloneCredentialRecord(t *testing.T) {
	sealer, err := secrets.NewAESGCMSealerFromBase64("MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=")
	if err != nil {
		t.Fatal(err)
	}
	r := &Runner{cfg: Config{
		Logger:         iterlog.Nop(),
		Sealer:         sealer,
		GenericSecrets: secrets.NewMemoryGenericSecretStore(),
	}}
	withCreds := func(clone *secrets.CloneCredential) context.Context {
		return secrets.WithCredentials(store.WithTenant(context.Background(), "team-1"), secrets.Credentials{
			Generic:     map[string]string{"forge_token": "generic"},
			GenericRefs: map[string]string{"forge_token": "id-generic"},
			Clone:       clone,
		})
	}
	if got := r.gitCredentialSecretRef(withCreds(&secrets.CloneCredential{Name: "forge_token", Token: "cloned-with-this", Origins: []string{"https://git.example"}, Ref: "id-clone"})); got != "id-clone" {
		t.Errorf("rotation ref = %q, want id-clone (the clone credential's record)", got)
	}
	if got := r.gitCredentialSecretRef(withCreds(&secrets.CloneCredential{Name: "forge_token", Token: "cloned-with-this", Origins: []string{"https://git.example"}})); got != "" {
		t.Errorf("rotation ref = %q, want \"\" — the clone credential carries no record", got)
	}
	if got := r.gitCredentialSecretRef(withCreds(nil)); got != "" {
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
		_, _, err := r.prepareRepoWorkspace(cloneCredCtxLocked("https://gitlab.real.example"), msg)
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
		// No credential: a clone credential is presented over http(s) only,
		// and this case is about the cleanup after a failed preparation.
		_, _, err := r.prepareRepoWorkspace(context.Background(), msg)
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
