package runview

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/iterion-cloud/iterion/internal/subbottest"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/store"
)

const reviewParentChildSource = `schema checked:
  ok: bool
compute check:
  output: checked
  expr:
    ok: "true"
workflow probe:
  worktree: none
  sandbox: none
  entry: check
  check -> done
`

func TestSubbotChildScreensLegacyRowsOnly(t *testing.T) {
	subbottest.ChildScreensLegacyRowsOnly(t, runviewSubbotWithLogger)
}

func reviewParentAdapter(t *testing.T) (store.RunStore, runtime.SubbotRunner, string) {
	t.Helper()
	return runviewSubbotWithLogger(t, iterlog.Nop())
}

func runviewSubbotWithLogger(t *testing.T, logger *iterlog.Logger) (store.RunStore, runtime.SubbotRunner, string) {
	t.Helper()
	dir := t.TempDir()
	t.Chdir(t.TempDir())
	if err := os.WriteFile(filepath.Join(dir, "child.bot"), []byte(reviewParentChildSource), 0600); err != nil {
		t.Fatal(err)
	}
	st, err := store.New(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	svc, e := NewService(st.Root(), WithStore(st), WithLogger(iterlog.Nop()), WithWorkDir(dir), WithSandboxDefault("none"), WithRecoveryPassive())
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { stopService(t, svc) })
	run := svc.subbotRunnerFor(filepath.Join(dir, "parent.bot"), logger)
	return st, run, dir
}

// runviewSubbotLauncher is the runview service's sub-bot runner over a
// fresh store (reviewParentAdapter).
var runviewSubbotLauncher = subbottest.Launcher{Adapter: reviewParentAdapter, LineageRefused: ErrSubbotLineageRefused}

// TestSubbotOriginalParentBinding witnesses subbottest.OriginalParentBinding
// on the child the runview service births.
func TestSubbotOriginalParentBinding(t *testing.T) {
	subbottest.OriginalParentBinding(t, runviewSubbotLauncher)
}
func TestSubbotReattachesExactExistingChild(t *testing.T) {
	st, run, dir := reviewParentAdapter(t)
	parent, e := store.CreateRunWithValueFormat(t.Context(), st, store.RunCreateSpec{ID: "parent", WorkflowName: "parent", Format: 2})
	if e != nil {
		t.Fatal(e)
	}
	ctx, e := store.BindRunValueFormat(t.Context(), parent)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = st.CreateRun(t.Context(), "existing-child", "child", nil); e != nil {
		t.Fatal(e)
	}
	if _, e = st.AppendEvent(t.Context(), "existing-child", store.Event{Type: store.EventNodeFinished, NodeID: "done", Data: map[string]any{"output": map[string]any{"ok": true}}}); e != nil {
		t.Fatal(e)
	}
	if e = st.UpdateRunStatus(t.Context(), "existing-child", store.RunStatusFinished, ""); e != nil {
		t.Fatal(e)
	}
	if e = st.SetSubbotChild(ctx, "parent", "child", "existing-child"); e != nil {
		t.Fatal(e)
	}
	out, e := run(ctx, runtime.SubbotRequest{Source: "child.bot", ParentRunID: "parent", NodeID: "child", ReattachKey: "child", WorkDir: dir})
	ids, le := st.ListRuns(t.Context())
	if le != nil {
		t.Fatal(le)
	}
	if e != nil || out["ok"] != true || len(ids) != 2 {
		t.Fatalf("EXACT_REATTACH_FALSE_REFUSAL err=%v out=%v rows=%v", e, out, ids)
	}
}
