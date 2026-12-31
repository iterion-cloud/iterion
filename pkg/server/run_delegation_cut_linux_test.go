//go:build linux

package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/iterion-cloud/iterion/internal/gittest"
	"github.com/iterion-cloud/iterion/internal/hometest"
	"github.com/iterion-cloud/iterion/pkg/server/projects"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// procSelfMem opens as a regular file and fails its first read with EIO:
// a transient I/O error on a read, deterministic.
const procSelfMem = "/proc/self/mem"

func requireProcSelfMemEIO(t *testing.T) {
	t.Helper()
	if _, err := os.ReadFile(procSelfMem); !errors.Is(err, syscall.EIO) {
		t.Fatalf("precondition: reading %s = %v, want EIO", procSelfMem, err)
	}
}

// includingWorker is a delegated worker whose system prompt includes
// NAME, read beside it.
const includingWorker = `vars:
  failure_context: string = ""
  delegation_instructions: string = ""

schema empty:
  ok: bool

prompt sys:
  Repair the run.
  {{include "NAME"}}

agent start:
  model: "test-model"
  input: empty
  output: empty
  system: sys
  user: sys

workflow repair:
  worktree: auto
  entry: start
  start -> done
`

// A delegated launch whose worker does not compile answers 422 with the
// worker's files named relative to the worker, never by the server's
// absolute path (#4282): the body crosses to the client verbatim. The OS
// error stays in the text.
func TestDelegatedLaunchCutsTheWorkersCompileRefusal(t *testing.T) {
	for _, row := range []struct {
		name string
		// request is the launch body's program: the worker file, or its
		// source inline (materialised under the server's store).
		request func(worker string) map[string]any
	}{
		{"the worker named by its path", func(string) map[string]any { return map[string]any{"file_path": "pkgs/w/worker.bot"} }},
		{"the worker's source inline", func(worker string) map[string]any { return map[string]any{"source": worker} }},
	} {
		t.Run(row.name, func(t *testing.T) {
			srv, hs := newTestServer(t)
			seedRun(t, srv, "src", "broken", store.RunStatusFailed)
			dir := filepath.Join(srv.cfg.WorkDir, "pkgs", "w")
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			worker := strings.Replace(includingWorker, "NAME", "gone.md", 1)
			if err := os.WriteFile(filepath.Join(dir, "worker.bot"), []byte(worker), 0o644); err != nil {
				t.Fatal(err)
			}
			request := row.request(worker)
			request["source_run_id"], request["instructions"] = "src", "repair it"
			body, err := json.Marshal(request)
			if err != nil {
				t.Fatal(err)
			}
			got := gatePost(t, hs.URL+"/api/runs", string(body))
			if got.status != http.StatusUnprocessableEntity || !strings.Contains(got.body, "delegated launch:") {
				t.Fatalf("the launch = %d %s, want the delegated launch's 422", got.status, got.body)
			}
			if strings.Contains(got.body, srv.cfg.WorkDir) {
				t.Errorf("the 422 names the server's absolute path %s: %s", srv.cfg.WorkDir, got.body)
			}
			if want := `stat gone.md: no such file or directory`; !strings.Contains(got.body, want) {
				t.Errorf("the 422 does not read %q: %s", want, got.body)
			}
		})
	}
}

// The guard compile of a stored bot's delegated worker — its bundle
// materialised under the server's store — names the bundle's files
// relative to the bundle, never by the store's absolute path (#4282).
func TestCompileDelegatedWorkerCutsAStoredBundlesRefusal(t *testing.T) {
	bundleDir := filepath.Join(t.TempDir(), "store", "bundles", "worker")
	if err := os.MkdirAll(bundleDir, 0o755); err != nil {
		t.Fatal(err)
	}
	main := filepath.Join(bundleDir, "main.bot")
	if err := os.WriteFile(main, []byte(strings.Replace(includingWorker, "NAME", "gone.md", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	// The launch's own path lies elsewhere: the stored bot's source,
	// materialised beside the store, not in its bundle.
	launched := filepath.Join(t.TempDir(), "inline-sources", "0123-main.bot")
	_, err := compileDelegatedWorker(launched, "", bundleDir, "")
	if err == nil {
		t.Fatal("the fixture no longer arms the case: the worker compiled")
	}
	if strings.Contains(err.Error(), bundleDir) {
		t.Errorf("the refusal names the store's absolute path %s: %v", bundleDir, err)
	}
	if want := `include "gone.md": stat gone.md: no such file or directory`; !strings.Contains(err.Error(), want) {
		t.Errorf("the refusal does not read %q: %v", want, err)
	}
}

// A delegated launch whose source run's bundle walk fails — the manifest
// of the bundle its workflow belongs to meets EIO — answers 422 with the
// walk's files named relative to that workflow, and the assistant's repair
// context gives the same reason: neither names the server's absolute path
// (#4282). The errno words stay in both.
func TestDelegatedLaunchCutsTheSourceRunsBundleWalk(t *testing.T) {
	requireProcSelfMemEIO(t)
	// The project registry is the test process's own: a fresh process gives
	// it a path no other test of this package reads or writes.
	if os.Getenv("ITERION_DELEGATION_CUT_TEST_CHILD") == "" {
		privateConfig := t.TempDir()
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestDelegatedLaunchCutsTheSourceRunsBundleWalk$")
		cmd.Env = append(os.Environ(), hometest.ChildHomeEnv(t), "ITERION_DELEGATION_CUT_TEST_CHILD=1", "XDG_CONFIG_HOME="+privateConfig, "HOME="+privateConfig, "APPDATA="+privateConfig)
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("isolated delegation test: %v\n%s", err, output)
		}
		return
	}
	repo := gittest.SourceRepo(t)
	dir := filepath.Join(repo, "pkgs", "x")
	workflow := filepath.Join(dir, "workflows", "child.bot")
	if err := os.MkdirAll(filepath.Dir(workflow), 0o755); err != nil {
		t.Fatal(err)
	}
	for path, body := range map[string]string{
		filepath.Join(dir, "main.bot"): "workflow x:\n  entry: done\n",
		workflow:                       "workflow child:\n  entry: done\n",
	} {
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(procSelfMem, filepath.Join(dir, "manifest.yaml")); err != nil {
		t.Fatal(err)
	}
	cfg, err := projects.Load()
	if err != nil {
		t.Fatal(err)
	}
	cfg.RecentProjects = []projects.Project{{ID: "source", Dir: repo}}
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}

	srv, hs := newTestServer(t)
	seedRun(t, srv, "src", "broken", store.RunStatusFailed)
	rs := srv.runs.RunStore()
	source, err := rs.LoadRun(context.Background(), "src")
	if err != nil {
		t.Fatal(err)
	}
	source.FilePath = workflow
	if err := rs.SaveRun(context.Background(), source); err != nil {
		t.Fatal(err)
	}
	const want = "workflow bundle is unavailable: bundle: find the bundle of child.bot: bundle: probe manifest.yaml: read ../manifest.yaml: input/output error"

	body, err := json.Marshal(map[string]any{"source": delegatedWorkerSource, "source_run_id": "src", "source_run_birth": birthOf(t, rs, "src"), "instructions": "repair it"})
	if err != nil {
		t.Fatal(err)
	}
	got := gatePost(t, hs.URL+"/api/runs", string(body))
	if got.status != http.StatusUnprocessableEntity || !strings.Contains(got.body, "delegated launch:") {
		t.Fatalf("the launch = %d %s, want the delegated launch's 422", got.status, got.body)
	}
	if strings.Contains(got.body, repo) {
		t.Errorf("the 422 names the server's absolute path %s: %s", repo, got.body)
	}
	if !strings.Contains(got.body, want) {
		t.Errorf("the 422 does not read %q: %s", want, got.body)
	}

	resolved, err := loadAssistantRun(context.Background(), "src", rs)
	if err != nil {
		t.Fatal(err)
	}
	if resolved.Repair == nil || resolved.Repair.Repairable {
		t.Fatalf("repair context = %#v, want an unrepairable source", resolved.Repair)
	}
	if strings.Contains(resolved.Repair.Reason, repo) {
		t.Errorf("Repair.Reason names the server's absolute path %s: %s", repo, resolved.Repair.Reason)
	}
	if resolved.Repair.Reason != want {
		t.Errorf("Repair.Reason = %q, want %q", resolved.Repair.Reason, want)
	}
}
