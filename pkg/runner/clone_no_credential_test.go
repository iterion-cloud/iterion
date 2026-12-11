package runner

import (
	"bytes"
	"context"
	"encoding/base64"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/gittest"
	gitlib "github.com/iterion-cloud/iterion/pkg/git"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// noStoreForge is a private https forge (gittest.NewTLSForge) accepting
// cloneCredTestToken, seeded with one commit on main, with git pointed at
// its certificate and cut off from the operator's own config.
func noStoreForge(t *testing.T) *gittest.Forge {
	t.Helper()
	forge := gittest.NewTLSForge(t, cloneCredTestToken)
	forge.Seed()
	home := t.TempDir()
	writeTestFile(t, filepath.Join(home, ".gitconfig"), "")
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(home, ".gitconfig"))
	t.Setenv("GIT_SSL_CAINFO", forge.CAFile())
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	t.Setenv("no_proxy", "127.0.0.1,localhost")
	t.Setenv("GIT_CONFIG_PARAMETERS", "")
	t.Setenv("GIT_CONFIG_COUNT", "0")
	return forge
}

// tokenSpellings are the forms a forge token takes on disk when something
// stores it: the raw value, and the Basic credential git sends.
func tokenSpellings(token string) []string {
	return []string{token, base64.StdEncoding.EncodeToString([]byte("oauth2:" + token))}
}

// assertNoTokenBytes walks dir and fails on any regular file holding the
// token in any spelling: a byte scan, not a list of the paths a store used
// to live at.
func assertNoTokenBytes(t *testing.T, dir, token string) {
	t.Helper()
	scanned := 0
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.Type().IsRegular() {
			return nil
		}
		b, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		scanned++
		for _, s := range tokenSpellings(token) {
			if bytes.Contains(b, []byte(s)) {
				t.Errorf("%s holds the forge token (as %q…)", path, s[:min(6, len(s))])
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("scan %s: %v", dir, err)
	}
	if scanned == 0 {
		t.Fatalf("the scan of %s read no file: it proves nothing", dir)
	}
}

// A prepared clone holds no credential: no credential store, no
// credential.helper, the token in no byte of the clone and nowhere in its
// git config. The clone is what a sandbox receives (a bind mount, or the
// tar copy of a kubernetes pod), so whatever it holds, the agent holds.
// The forge is private, so a clone that succeeded did authenticate — from
// git's environment, which dies with the process.
func TestAPreparedCloneHoldsNoCredential(t *testing.T) {
	forge := noStoreForge(t)
	r, _ := forgeRunner(t)
	msg := &queue.RunMessage{RunID: "run-no-store", RepoURL: forge.URL(), RepoSHA: "main"}
	dir, _, err := r.prepareRepoWorkspace(cloneCredCtx(t, "forge_token", msg.RepoURL), msg)
	if err != nil {
		t.Fatalf("prepareRepoWorkspace on the private forge: %v\nthe forge saw:\n%s", err, strings.Join(forge.Requests(), "\n"))
	}
	if _, err := os.Stat(filepath.Join(dir, ".git", gitlib.CredentialStoreFile)); !os.IsNotExist(err) {
		t.Errorf("the clone carries .git/%s (stat: %v): the credential store is back", gitlib.CredentialStoreFile, err)
	}
	cfg := gittest.Run(t, dir, "config", "--list", "--show-origin")
	if strings.Contains(strings.ToLower(cfg), "credential") {
		t.Errorf("the clone's git config wires a credential:\n%s", cfg)
	}
	for _, s := range tokenSpellings(cloneCredTestToken) {
		if strings.Contains(cfg, s) {
			t.Errorf("the clone's git config holds the forge token:\n%s", cfg)
		}
	}
	assertNoTokenBytes(t, dir, cloneCredTestToken)
}

// The bank, the parked attempt ref and the LFS upload run on the host, from
// a clone that holds no credential: each presents the run's LIVE clone
// credential (hostGitToken) through git's environment. The token rotated
// after the clone and the forge now accepts only the rotated one, so a push
// with the launch-time token — or with none — is refused.
func TestTheHostSidePushesPresentTheLiveCloneCredential(t *testing.T) {
	forge := noStoreForge(t)
	r, _ := forgeRunner(t)
	msg := &queue.RunMessage{RunID: "run-bank-live", TenantID: "team-a", RepoURL: forge.URL(), RepoSHA: "main"}
	ctx := cloneCredCtx(t, "forge_token", msg.RepoURL)
	dir, _, err := r.prepareRepoWorkspace(ctx, msg)
	if err != nil {
		t.Fatalf("prepareRepoWorkspace: %v", err)
	}
	if err := r.cfg.Store.SaveRun(context.Background(), &store.Run{ID: msg.RunID, TenantID: msg.TenantID}); err != nil {
		t.Fatalf("seed run: %v", err)
	}
	base := gittest.Run(t, dir, "rev-parse", "HEAD")
	lfsFixture(t, dir)
	head := gittest.Run(t, dir, "rev-parse", "HEAD")

	// A git-lfs stand-in that records the forge header its upload would
	// present, then succeeds.
	shimDir := t.TempDir()
	lfsEnv := filepath.Join(shimDir, "push.env")
	shim := "#!/bin/sh\nif [ \"$1\" = push ]; then env > '" + lfsEnv + "'; fi\nexit 0\n"
	if err := os.WriteFile(filepath.Join(shimDir, "git-lfs"), []byte(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", shimDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	const rotated = "ghs_rotated_installation_token"
	holder := newGitTokenHolder(cloneCredTestToken)
	runCtx := withHostGitToken(ctx, holder)
	holder.set(rotated)
	forge.Accept(rotated)

	r.bankRepoWorkspace(runCtx, msg, dir, base, runtime.WorkspaceIntegrity{}, "finished")

	if got := forge.Ref("refs/heads/iterion/run-" + msg.RunID); got != head {
		run := loadRun(t, r, msg.RunID)
		t.Fatalf("the bank landed %q on the forge, want %s (FinalBranchError %q)", got, head, run.FinalBranchError)
	}
	env, err := os.ReadFile(lfsEnv)
	if err != nil {
		t.Fatalf("the LFS upload never ran: %v", err)
	}
	want := "AUTHORIZATION: " + gitlib.BasicAuthorization(rotated)
	if !strings.Contains(string(env), want) {
		t.Errorf("the LFS upload does not present the rotated token as the forge header; its git config env:\n%s", gitConfigEnv(string(env)))
	}

	// The parked attempt ref reads the token from the run's context, not
	// from the park's own fresh one.
	r.bankAttemptRef(runCtx, msg, dir, base, runtime.WorkspaceIntegrity{}, "interrupted")
	if got := forge.Ref("refs/heads/iterion/run-" + msg.RunID + "-parked-" + shortSHA(head)); got != head {
		t.Fatalf("the parked attempt ref landed %q on the forge, want %s", got, head)
	}
}

// gitConfigEnv keeps the GIT_CONFIG_* lines of an env dump, the ones a
// failure message needs.
func gitConfigEnv(env string) string {
	var keep []string
	for _, line := range strings.Split(env, "\n") {
		if strings.HasPrefix(line, "GIT_CONFIG_") {
			keep = append(keep, line)
		}
	}
	return strings.Join(keep, "\n")
}
