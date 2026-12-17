package runner

import (
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/runtime"
)

// bankCloneFixture prepares a run's clone from the recording forge and
// commits the run's work in it, the way the bank finds it after a run.
func bankCloneFixture(t *testing.T, name string) (r *Runner, msg *queue.RunMessage, ctxDir, base, origin string) {
	t.Helper()
	t.Setenv("ITERION_RUNNER_BANK_RETRY_DELAY", "0")
	r, _ = forgeRunner(t)
	repoURL, origin, _, _ := recordingGitForge(t)
	msg = &queue.RunMessage{RunID: "run-bank-config-" + name, TenantID: "team-a", RepoURL: repoURL, RepoSHA: "main"}
	dir, _, err := r.prepareRepoWorkspace(cloneCredCtx(t, "forge_token", msg.RepoURL), msg)
	if err != nil {
		t.Fatalf("prepareRepoWorkspace: %v", err)
	}
	base = gitOut(t, dir, "rev-parse", "HEAD")
	gitOut(t, dir, "commit", "--quiet", "--allow-empty", "-m", "the run's work")
	return r, msg, dir, base, origin
}

// markerProgram writes an executable that records it ran by creating ran
// next to it, and returns its path and the path of that record.
func markerProgram(t *testing.T, name string) (program, ran string) {
	t.Helper()
	dir := t.TempDir()
	ran = filepath.Join(dir, "ran")
	program = filepath.Join(dir, name)
	writeTestFile(t, program, "#!/bin/sh\n: > '"+ran+"'\nexit 1\n")
	if err := os.Chmod(program, 0o700); err != nil {
		t.Fatal(err)
	}
	return program, ran
}

// storageRefs lists the refs of a bare repository other than main.
func storageRefs(t *testing.T, bare string) []string {
	t.Helper()
	var out []string
	for _, ref := range strings.Fields(gitOut(t, bare, "for-each-ref", "--format=%(refname)")) {
		if ref != "refs/heads/main" {
			out = append(out, ref)
		}
	}
	return out
}

// The bank's git reads the clone's own repository: a .git/commondir in the
// clone, naming a directory whose configuration points origin elsewhere,
// is not followed, and the run's work lands on the forge.
func TestBank_ReadsTheClonesOwnRepositoryNotACommonDir(t *testing.T) {
	r, msg, dir, base, origin := bankCloneFixture(t, "commondir")
	decoy := filepath.Join(t.TempDir(), "decoy.git")
	gitOut(t, filepath.Dir(decoy), "init", "--quiet", "--bare", decoy)
	head := gitOut(t, dir, "rev-parse", "HEAD")
	g := filepath.Join(dir, ".git")
	for rel, body := range map[string]string{
		"elsewhere/config":                  "[core]\n\trepositoryformatversion = 0\n\tbare = false\n[remote \"origin\"]\n\turl = " + decoy + "\n",
		"elsewhere/objects/info/alternates": "../../objects\n",
		"elsewhere/refs/heads/main":         head + "\n",
		"commondir":                         "elsewhere\n",
	} {
		p := filepath.Join(g, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, p, body)
	}

	r.bankRepoWorkspace(cloneCredCtx(t, "forge_token", msg.RepoURL), msg, dir, base, runtime.WorkspaceIntegrity{}, "finished")

	if refs := storageRefs(t, decoy); len(refs) != 0 {
		t.Fatalf("the bank pushed to the repository a .git/commondir named: %v", refs)
	}
	if refs := storageRefs(t, origin); len(refs) == 0 {
		t.Fatal("the run's work did not reach the forge")
	}
}

// The bank's git uses no transport the clone's configuration names: an
// origin rewritten to a transport helper, which the configuration also
// allows, is not run.
func TestBank_RunsNoTransportTheClonesConfigurationNames(t *testing.T) {
	r, msg, dir, base, _ := bankCloneFixture(t, "transport")
	helper, ran := markerProgram(t, "git-remote-marker")
	t.Setenv("PATH", filepath.Dir(helper)+string(os.PathListSeparator)+os.Getenv("PATH"))
	gitOut(t, dir, "config", "protocol.marker.allow", "always")
	gitOut(t, dir, "config", "remote.origin.url", "marker::anything")

	r.bankRepoWorkspace(cloneCredCtx(t, "forge_token", msg.RepoURL), msg, dir, base, runtime.WorkspaceIntegrity{}, "finished")

	if _, err := os.Stat(ran); err == nil {
		t.Fatal("the bank's git ran the transport helper the clone's configuration names")
	}
}

// The bank's git runs no credential helper the clone's configuration names,
// even when the remote it reaches asks for credentials.
func TestBank_RunsNoCredentialHelperTheClonesConfigurationNames(t *testing.T) {
	r, msg, dir, base, _ := bankCloneFixture(t, "credential")
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("WWW-Authenticate", `Basic realm="r"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(srv.Close)
	ca := filepath.Join(t.TempDir(), "ca.pem")
	writeTestFile(t, ca, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})))
	t.Setenv("GIT_SSL_CAINFO", ca)
	helper, ran := markerProgram(t, "helper")
	gitOut(t, dir, "config", "remote.origin.url", srv.URL+"/o/r.git")
	gitOut(t, dir, "config", "credential.helper", helper)

	r.bankRepoWorkspace(cloneCredCtx(t, "forge_token", msg.RepoURL), msg, dir, base, runtime.WorkspaceIntegrity{}, "finished")

	if _, err := os.Stat(ran); err == nil {
		t.Fatal("the bank's git ran the credential helper the clone's configuration names")
	}
}
