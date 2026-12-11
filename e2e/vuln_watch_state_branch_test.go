package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/gittest"
)

// vulnWatchStateRef is the one ref a vuln-watch run may push (manifest
// forge.push: state_ref).
const vulnWatchStateRef = "refs/heads/iterion/state/vuln-watch"

// TestVulnWatch_StateLivesOnItsOwnBranch pins the state_ref contract: with
// state_commit=true commit_state pushes the state to
// refs/heads/iterion/state/vuln-watch and nowhere else (the run's branch,
// the workspace HEAD and index stay as they were), and plan on a fresh clone
// loads that state into the state dir before any poll reads it.
func TestVulnWatch_StateLivesOnItsOwnBranch(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not on PATH")
	}
	wf := compileFixture(t, "vuln-watch/main.bot")
	h := newVulnWatchHarness(t)
	root := t.TempDir()
	bare := filepath.Join(root, "origin.git")
	gittest.Run(t, root, "init", "-q", "--bare", "-b", "main", bare)
	clone := func(name string) string {
		ws := filepath.Join(root, name)
		gittest.Run(t, root, "clone", "-q", bare, ws)
		gittest.Run(t, ws, "config", "user.email", "senti@example.test")
		gittest.Run(t, ws, "config", "user.name", "Senti Test")
		return ws
	}
	seed := clone("seed")
	for _, f := range []string{"vuln-watch.json", "inventory.json"} {
		b, err := os.ReadFile(filepath.Join(h.ws, f))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(seed, f), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	gittest.Run(t, seed, "add", ".")
	gittest.Run(t, seed, "commit", "-q", "-m", "config")
	gittest.Run(t, seed, "push", "-q", "origin", "main")
	mainBefore := strings.TrimSpace(gittest.Run(t, bare, "rev-parse", "refs/heads/main"))

	ws := clone("ws")
	headBefore := strings.TrimSpace(gittest.Run(t, ws, "rev-parse", "HEAD"))
	scratch := t.TempDir()
	stateNext := filepath.Join(scratch, "state_next.json")
	if err := os.WriteFile(stateNext, []byte(`{"tick":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	alertlog := filepath.Join(scratch, "alertlog_delta.jsonl")
	if err := os.WriteFile(alertlog, []byte(`{"id":"x"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, stderr, err := runPy(t, ws, vwSub(t, vwTool(t, wf, "commit_state").Script, map[string]any{
		"state_next_file": stateNext, "alertlog_file": alertlog,
		"state_commit": true, "workspace": ws, "state_dir": ".vuln-watch",
	}, nil, nil))
	if err != nil {
		t.Fatalf("commit_state failed: %v\nstderr: %s", err, stderr)
	}
	if out["committed"] != true {
		t.Fatalf("the tick must commit its state: %v", out)
	}
	tree, err := gittest.Try(bare, "ls-tree", "-r", "--name-only", vulnWatchStateRef)
	if err != nil {
		t.Fatalf("the state must land on %s, which origin does not hold: %v", vulnWatchStateRef, err)
	}
	for _, want := range []string{".vuln-watch/state.json", ".vuln-watch/alertlog.jsonl", ".vuln-watch/.gitattributes"} {
		if !strings.Contains(tree, want) {
			t.Fatalf("%s must land on %s, got tree:\n%s", want, vulnWatchStateRef, tree)
		}
	}
	if strings.Contains(tree, ".lock") || strings.Contains(tree, ".state-base") || strings.Contains(tree, "inventory.json") {
		t.Fatalf("only the state dir's state may reach %s, got tree:\n%s", vulnWatchStateRef, tree)
	}
	if got := strings.TrimSpace(gittest.Run(t, bare, "rev-parse", "refs/heads/main")); got != mainBefore {
		t.Fatalf("main moved from %s to %s: the state must never be pushed to the run's branch", mainBefore, got)
	}
	if got := strings.TrimSpace(gittest.Run(t, ws, "rev-parse", "HEAD")); got != headBefore {
		t.Fatalf("the workspace HEAD moved from %s to %s", headBefore, got)
	}
	if staged := gittest.Run(t, ws, "diff", "--cached", "--name-only"); strings.TrimSpace(staged) != "" {
		t.Fatalf("the workspace index must stay untouched, it holds:\n%s", staged)
	}

	// A fresh clone (an ephemeral runner) holds no state; plan loads it.
	fresh := clone("fresh")
	vars := map[string]any{
		"workspace_dir": fresh, "config_path": "vuln-watch.json",
		"inventory_path": "inventory.json", "mode": "watch",
		"state_commit": true, "state_dir": ".vuln-watch", "repo": "",
	}
	plan, stderr, err := runPy(t, fresh, vwSub(t, vwTool(t, wf, "plan").Script, nil, vars, nil))
	if err != nil {
		t.Fatalf("plan failed: %v\nstderr: %s", err, stderr)
	}
	b, err := os.ReadFile(filepath.Join(fresh, ".vuln-watch", "state.json"))
	if err != nil || string(b) != `{"tick":1}` {
		t.Fatalf("plan must load the state from %s before any poll reads it (err %v, got %q)", vulnWatchStateRef, err, string(b))
	}
	// The repo var is empty: plan names the checkout's origin.
	if plan["repo"] != filepath.Base(root)+"/origin" {
		t.Fatalf("plan must read the grant's repository off origin, got %v", plan["repo"])
	}
}
