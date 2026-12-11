package e2e

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/gittest"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
)

// feedWatchStateRef is the one ref a feed-watch run may push (manifest
// forge.push: state_ref).
const feedWatchStateRef = "refs/heads/iterion/state/feed-watch"

// fwStateClone clones bare into a fresh workspace carrying the feed-watch
// config and a git identity, and returns it.
func fwStateClone(t *testing.T, bare, name string) string {
	t.Helper()
	ws := filepath.Join(t.TempDir(), name)
	gittest.Run(t, filepath.Dir(ws), "clone", "-q", bare, ws)
	gittest.Run(t, ws, "config", "user.email", "vigie@example.test")
	gittest.Run(t, ws, "config", "user.name", "Vigie Test")
	return ws
}

// fwCollect runs dedup_queue with state_commit=true over the given entries.
func fwCollect(t *testing.T, wf *ir.Workflow, ws string, entries []map[string]any) map[string]any {
	t.Helper()
	path := filepath.Join(t.TempDir(), "entries.json")
	b, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	out, stderr, err := runPy(t, ws, subScript(t, feedWatchTool(t, wf, "dedup_queue").Script, map[string]any{
		"entries_file": path, "errors": []any{},
		"workspace": ws, "state_dir": ".feed-watch", "state_commit": true,
	}, ""))
	if err != nil {
		t.Fatalf("dedup_queue failed: %v\nstderr: %s", err, stderr)
	}
	return out
}

func fwEntry(cat, id string) map[string]any {
	return map[string]any{"category": cat, "id": id, "url": "https://example.test/" + id, "title": "item " + id, "ts": 1}
}

// TestFeedWatch_StateLivesOnItsOwnBranch pins the state_ref contract: with
// state_commit=true the state is pushed to refs/heads/iterion/state/feed-watch
// and nowhere else (the workspace's branch, HEAD and index stay as they
// were), a digest on a fresh clone reads the queue from that branch, and a
// collect that started from an older branch tip is rebased onto a concurrent
// one instead of reverting it.
func TestFeedWatch_StateLivesOnItsOwnBranch(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not on PATH")
	}
	wf := compileFixture(t, "feed-watch/main.bot")
	root := t.TempDir()
	bare := filepath.Join(root, "origin.git")
	gittest.Run(t, root, "init", "-q", "--bare", "-b", "main", bare)
	seed := fwStateClone(t, bare, "seed")
	if err := os.WriteFile(filepath.Join(seed, "feed-watch.json"), []byte(`{"categories": {"demo": {"feeds": []}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, seed, "add", "feed-watch.json")
	gittest.Run(t, seed, "commit", "-q", "-m", "config")
	gittest.Run(t, seed, "push", "-q", "origin", "main")
	mainBefore := strings.TrimSpace(gittest.Run(t, bare, "rev-parse", "refs/heads/main"))

	ws := fwStateClone(t, bare, "ws")
	headBefore := strings.TrimSpace(gittest.Run(t, ws, "rev-parse", "HEAD"))
	if out := fwCollect(t, wf, ws, []map[string]any{fwEntry("demo", "a1")}); out["committed"] != true {
		t.Fatalf("the first collect must commit the state: %v", out)
	}
	tree, err := gittest.Try(bare, "ls-tree", "-r", "--name-only", feedWatchStateRef)
	if err != nil {
		t.Fatalf("the state must land on %s, which origin does not hold: %v", feedWatchStateRef, err)
	}
	if !strings.Contains(tree, ".feed-watch/demo/pending.jsonl") || !strings.Contains(tree, ".feed-watch/demo/seen.json") {
		t.Fatalf("the state must land on %s, got tree:\n%s", feedWatchStateRef, tree)
	}
	if strings.Contains(tree, ".lock") || strings.Contains(tree, ".state-base") || strings.Contains(tree, "feed-watch.json") {
		t.Fatalf("only the state dir's state may reach %s, got tree:\n%s", feedWatchStateRef, tree)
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

	// A digest on a fresh clone (an ephemeral runner) reads the queue the
	// collect pushed: the clone's checkout holds no state at all.
	fresh := fwStateClone(t, bare, "fresh")
	plan := runPlan(t, wf, fresh, "digest", "demo")
	pending, stderr, err := runPy(t, fresh, subScript(t, feedWatchTool(t, wf, "load_pending").Script, map[string]any{
		"category": "demo", "editorial": plan["editorial"], "digest_title": plan["digest_title"],
		"sinks": plan["sinks"], "workspace": fresh, "state_dir": ".feed-watch", "max_items": 150,
		"silence_alert_days": 0, "state_commit": true,
	}, ""))
	if err != nil {
		t.Fatalf("load_pending failed: %v\nstderr: %s", err, stderr)
	}
	if pending["items_count"] != float64(1) {
		t.Fatalf("a digest on a fresh clone must read the queue from %s: %v", feedWatchStateRef, pending)
	}

	// Another runner collects while this digest is under way: the digest's
	// commit is made on the tip it loaded, its push is behind and is rebased
	// in, so neither the new items nor the cleared queue are lost.
	other := fwStateClone(t, bare, "other")
	if out := fwCollect(t, wf, other, []map[string]any{fwEntry("other", "b1")}); out["committed"] != true {
		t.Fatalf("the concurrent collect must commit: %v", out)
	}
	done, stderr, err := runPy(t, fresh, subScript(t, feedWatchTool(t, wf, "commit_state").Script, map[string]any{
		"category": "demo", "snapshot_ids": pending["snapshot_ids"], "message_markdown": "**digest**",
		"headline": "Demo headline", "state_commit": true, "workspace": fresh, "state_dir": ".feed-watch",
	}, ""))
	if err != nil {
		t.Fatalf("commit_state failed: %v\nstderr: %s", err, stderr)
	}
	if done["committed"] != true || done["cleared"] != float64(1) {
		t.Fatalf("the digest behind the branch must clear its snapshot and be rebased and pushed: %v", done)
	}
	tree = gittest.Run(t, bare, "ls-tree", "-r", "--name-only", feedWatchStateRef)
	if !strings.Contains(tree, ".feed-watch/other/pending.jsonl") {
		t.Fatalf("the concurrent collect's queue was reverted by the later push, tree:\n%s", tree)
	}
	if !strings.Contains(tree, ".feed-watch/demo/digests.jsonl") {
		t.Fatalf("the digest's archive must reach the branch, tree:\n%s", tree)
	}
	if queue := gittest.Run(t, bare, "show", feedWatchStateRef+":.feed-watch/demo/pending.jsonl"); strings.Contains(queue, `"a1"`) {
		t.Fatalf("the digested item must be cleared on the branch, queue:\n%s", queue)
	}
	if _, err := os.Stat(filepath.Join(fresh, ".feed-watch", "other", "pending.jsonl")); err != nil {
		t.Fatalf("after the rebase the workspace must hold what the other collect wrote: %v", err)
	}
}
