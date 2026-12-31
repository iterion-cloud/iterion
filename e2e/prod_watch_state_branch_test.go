package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/gittest"
)

// TestProdWatch_TheStateLivesOnItsOwnBranch: with state_commit=true a tick's
// state lands on refs/heads/iterion/state/prod-watch — the one ref the run's
// git gateway lets the bot push — and the workspace's branch, HEAD and index
// stay as they were; the next tick, on a workspace that never held the state
// (a fresh runner), reads it back from that branch in plan, before anything
// reads the state dir, and commits on top of it.
func TestProdWatch_TheStateLivesOnItsOwnBranch(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	wf := compileFixture(t, "prod-watch/main.bot")
	h := newPWHarness(t)
	bare := filepath.Join(t.TempDir(), "remote.git")
	gittest.Run(t, filepath.Dir(bare), "init", "--bare", "-q", "-b", "main", bare)
	gittest.Run(t, h.ws, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(h.ws, "README.md"), []byte("ops\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, h.ws, "add", "README.md")
	gittest.Run(t, h.ws, "commit", "-q", "-m", "init")
	gittest.Run(t, h.ws, "remote", "add", "origin", bare)
	gittest.Run(t, h.ws, "push", "-q", "-u", "origin", "main")
	mainAt := strings.TrimSpace(gittest.Run(t, h.ws, "rev-parse", "HEAD"))

	tick := func(ws, scratch string, gen int, alert string) {
		t.Helper()
		st := filepath.Join(scratch, "state_next.json")
		al := filepath.Join(scratch, "alertlog_delta.jsonl")
		tk := filepath.Join(scratch, "tick.json")
		for path, body := range map[string]string{
			st: `{"version":1,"generation":` + strconv.Itoa(gen+1) + `,"cursors":{"loki":{}},"incidents":{},"health":{}}`,
			al: alert + "\n", tk: `{"at":"x"}`} {
			if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		out, stderr, err := runPyEnv(t, ws, pwSub(t, pwTool(t, wf, "commit_state").Script, map[string]any{
			"state_next_file": st, "alertlog_file": al, "tick_file": tk, "generation": gen, "state_commit": true,
			"workspace": ws, "state_dir": ".prod-watch", "ledger": pwLedgerOff()}, nil, nil), gittest.Env())
		if err != nil || out["committed"] != true {
			t.Fatalf("tick at generation %d must commit: %v %s %v", gen, out, stderr, err)
		}
	}

	tick(h.ws, h.scratch, 0, `{"at":"x","fp":"first"}`)
	if ref := strings.TrimSpace(gittest.Run(t, bare, "for-each-ref", pwStateRef)); ref == "" {
		t.Fatalf("the state must land on %s; the remote holds: %s", pwStateRef, gittest.Run(t, bare, "for-each-ref"))
	}
	tree := gittest.Run(t, bare, "ls-tree", "-r", "--name-only", pwStateRef)
	if !strings.Contains(tree, ".prod-watch/state.json") || !strings.Contains(tree, ".prod-watch/alertlog.jsonl") {
		t.Fatalf("the state must land on %s: %q", pwStateRef, tree)
	}
	if remoteMain := strings.TrimSpace(gittest.Run(t, bare, "rev-parse", "main")); remoteMain != mainAt {
		t.Fatalf("the remote's main moved (%s -> %s): the state belongs on %s", mainAt, remoteMain, pwStateRef)
	}
	if head := strings.TrimSpace(gittest.Run(t, h.ws, "rev-parse", "HEAD")); head != mainAt {
		t.Fatalf("the workspace's HEAD moved (%s -> %s)", mainAt, head)
	}
	if tracked := gittest.Run(t, h.ws, "ls-files"); strings.TrimSpace(tracked) != "README.md" {
		t.Fatalf("the workspace's index must hold its own files only: %q", tracked)
	}

	// A fresh runner: a workspace that shares the origin and never held the
	// state. plan brings the branch's state into its state dir.
	h2 := newPWHarness(t)
	gittest.Run(t, h2.ws, "init", "-q", "-b", "main")
	gittest.Run(t, h2.ws, "remote", "add", "origin", bare)
	if _, err := os.Stat(filepath.Join(h2.ws, ".prod-watch", "state.json")); err == nil {
		t.Fatalf("setup: the fresh workspace must hold no state")
	}
	vars := map[string]any{"workspace_dir": h2.ws, "config_path": "prod-watch.json", "mode": "watch", "state_dir": ".prod-watch",
		"max_window_minutes": 60, "fetch_timeout_secs": 20, "ingest_lag_seconds": 0, "max_lines": 5000, "state_commit": true}
	if _, stderr, err := runPyEnv(t, h2.ws, pwSub(t, pwTool(t, wf, "plan").Script, nil, vars,
		map[string]string{"grafana_token": h2.tokenFile}), gittest.Env()); err != nil {
		t.Fatalf("plan on the fresh workspace: %v %s", err, stderr)
	}
	b, err := os.ReadFile(filepath.Join(h2.ws, ".prod-watch", "state.json"))
	if err != nil || !strings.Contains(string(b), `"generation":1`) {
		t.Fatalf("plan must load the first tick's state from %s: %q %v", pwStateRef, b, err)
	}
	// The second tick commits on top of the first: its generation check
	// reads the loaded state, and the alert log carries both ticks.
	tick(h2.ws, h2.scratch, 1, `{"at":"y","fp":"second"}`)
	if log := gittest.Run(t, bare, "log", "--oneline", pwStateRef); strings.Count(log, "chore(prod-watch)") != 2 {
		t.Fatalf("the second tick must extend the state branch: %s", log)
	}
	alertlog := gittest.Run(t, bare, "show", pwStateRef+":.prod-watch/alertlog.jsonl")
	if !strings.Contains(alertlog, "first") || !strings.Contains(alertlog, "second") {
		t.Fatalf("the state branch's alert log must carry both ticks: %q", alertlog)
	}
}

// TestProdWatch_AConcurrentTickIsRebasedIn: two runners loaded the same state
// commit; the watch tick of one pushed first, so the session tick of the other
// is answered as behind. Its commit is rebased onto the branch and pushed —
// never refused, never pushed over the other's — and the workspace's state
// dir then holds what the other tick wrote.
func TestProdWatch_AConcurrentTickIsRebasedIn(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	wf := compileFixture(t, "prod-watch/main.bot")
	h := newPWHarness(t)
	bare := filepath.Join(t.TempDir(), "remote.git")
	gittest.Run(t, filepath.Dir(bare), "init", "--bare", "-q", "-b", "main", bare)
	gittest.Run(t, h.ws, "init", "-q", "-b", "main")
	gittest.Run(t, h.ws, "remote", "add", "origin", bare)

	commit := func(ws, scratch, sdir, session string, gen int) (map[string]any, string, error) {
		t.Helper()
		st := filepath.Join(scratch, "state_next.json")
		al := filepath.Join(scratch, "alertlog_delta.jsonl")
		tk := filepath.Join(scratch, "tick.json")
		sn := ""
		files := map[string]string{
			st: `{"version":1,"generation":` + strconv.Itoa(gen+1) + `,"cursors":{"loki":{}},"incidents":{},"health":{}}`,
			al: "", tk: `{"at":"x"}`}
		if session != "" {
			sn = filepath.Join(scratch, "session_next.json")
			files[sn] = session
		}
		for path, body := range files {
			if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return runPyEnv(t, ws, pwSub(t, pwTool(t, wf, "commit_state").Script, map[string]any{
			"state_next_file": st, "alertlog_file": al, "tick_file": tk, "session_next_file": sn, "generation": gen,
			"state_commit": true, "workspace": ws, "state_dir": sdir, "ledger": pwLedgerOff()}, nil, nil), gittest.Env())
	}
	if out, stderr, err := commit(h.ws, h.scratch, ".prod-watch", "", 0); err != nil || out["committed"] != true {
		t.Fatalf("setup: the first tick must commit: %v %s %v", out, stderr, err)
	}

	// The second runner loads the branch as it is now.
	h2 := newPWHarness(t)
	gittest.Run(t, h2.ws, "init", "-q", "-b", "main")
	gittest.Run(t, h2.ws, "remote", "add", "origin", bare)
	vars := map[string]any{"workspace_dir": h2.ws, "config_path": "prod-watch.json", "mode": "watch", "state_dir": ".prod-watch",
		"max_window_minutes": 60, "fetch_timeout_secs": 20, "ingest_lag_seconds": 0, "max_lines": 5000, "state_commit": true}
	if _, stderr, err := runPyEnv(t, h2.ws, pwSub(t, pwTool(t, wf, "plan").Script, nil, vars,
		map[string]string{"grafana_token": h2.tokenFile}), gittest.Env()); err != nil {
		t.Fatalf("setup: plan on the second workspace: %v %s", err, stderr)
	}

	// The first runner's next watch tick lands first...
	if out, stderr, err := commit(h.ws, h.scratch, ".prod-watch", "", 1); err != nil || out["committed"] != true {
		t.Fatalf("setup: the first runner's second tick must commit: %v %s %v", out, stderr, err)
	}
	// ...and the second runner's session tick, built on the older commit,
	// is rebased in.
	out, stderr, err := commit(h2.ws, h2.scratch, filepath.Join(".prod-watch", "session"), `{"started_at":null}`, 0)
	if err != nil || out["committed"] != true {
		t.Fatalf("a tick behind the branch must be rebased and pushed: %v %s %v", out, stderr, err)
	}
	if log := gittest.Run(t, bare, "log", "--oneline", pwStateRef); strings.Count(log, "chore(prod-watch)") != 3 {
		t.Fatalf("the branch must carry the three ticks: %s", log)
	}
	if got := gittest.Run(t, bare, "show", pwStateRef+":.prod-watch/state.json"); !strings.Contains(got, `"generation":2`) {
		t.Fatalf("the rebase must keep the other runner's watch state: %s", got)
	}
	if !strings.Contains(gittest.Run(t, bare, "ls-tree", "-r", "--name-only", pwStateRef), ".prod-watch/session/session.json") {
		t.Fatalf("the session tick's files must be on the branch")
	}
	if b, err := os.ReadFile(filepath.Join(h2.ws, ".prod-watch", "state.json")); err != nil || !strings.Contains(string(b), `"generation":2`) {
		t.Fatalf("after the rebase the workspace holds what the other tick wrote: %q %v", b, err)
	}
}
