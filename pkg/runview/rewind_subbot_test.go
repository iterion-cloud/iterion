package runview

import (
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/store"
)

const rewindFanParent = `schema items_out:
  items: json

tool make_items:
  command: "printf '{\"items\":[1,2]}'"
  output: items_out

router dispatch:
  mode: fan_out_each
  over: "{{outputs.make_items.items}}"
  as: item

subbot run_child:
  source: "child.bot"

compute collect:
  await: wait_all
  expr:
    done: "true"

workflow parent:
  worktree: none
  sandbox: none
  entry: make_items
  budget:
    max_parallel_branches: 1
  make_items -> dispatch
  dispatch -> run_child
  run_child -> collect
  collect -> done
`

// The branches share one slot. Refuse by execution order, independent of
// which item acquires the slot first. Both children succeed on replay.
const rewindFanChild = `tool work:
  script: |
    printf x >> "$REWIND_CALLS"
    if [ "$(wc -c < "$REWIND_CALLS")" -eq %d ]; then
      printf '{"_tokens":-5000}'
    else
      printf '{"ok":true}'
    fi

workflow child:
  worktree: none
  sandbox: none
  entry: work
  budget:
    max_tokens: 1000
  work -> done
`

// Without a finished sibling, only the binding on the parent proves that
// run_child was reached. Preview and rewind must both promote it (#4746).
func TestRewind_FanOutSubbotWithoutOwnOutput(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv("ITERION_ORPHAN_RECONCILE_INTERVAL", "0")
	for _, tc := range []struct {
		name     string
		refuseAt int
		loop     bool
	}{
		{"refused child first", 1, false},
		{"sibling finishes first", 2, false},
		{"refused first inside a loop", 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			source := rewindFanParent
			if tc.loop {
				// The back edge makes run_child an ancestor of dispatch.
				source = strings.Replace(source, `done: "true"`, `done: "false"`, 1)
				source = strings.Replace(source, "collect -> done", "collect -> dispatch as retry(3) when done\n  collect -> done else", 1)
			}
			writeFile(t, dir, "parent.bot", source)
			writeFile(t, dir, "child.bot", fmt.Sprintf(rewindFanChild, tc.refuseAt))
			// A rewind can restore the workspace, so count calls outside it.
			calls := filepath.Join(t.TempDir(), "calls")
			svc, err := NewService(filepath.Join(dir, "store"), WithLogger(iterlog.Nop()), WithWorkDir(dir),
				WithSandboxDefault("none"), WithRunEnv([]string{"REWIND_CALLS=" + calls}))
			if err != nil {
				t.Fatal(err)
			}
			defer stopService(t, svc)
			path := filepath.Join(dir, "parent.bot")
			res, err := svc.Launch(ctx, LaunchSpec{FilePath: path})
			if err != nil {
				t.Fatal(err)
			}
			awaitRunCompletion(t, res.Done, "parent after spend refusal")
			load := func(id string) *store.Run {
				t.Helper()
				run, err := svc.store.LoadRun(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				return run
			}
			parent := load(res.RunID)
			if parent.Status != store.RunStatusFailedResumable || parent.FailureCode != store.FailureSpendRefused {
				t.Fatalf("parent ended %s (%s)", parent.Status, parent.FailureCode)
			}
			children, err := svc.store.ListChildRuns(ctx, res.RunID)
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("before rewind: parent runs=1, child runs=%d", len(children))
			var refused string
			for _, id := range children {
				if load(id).FailureCode == store.FailureSpendRefused {
					refused = id
				}
			}
			if refused == "" || len(children) != tc.refuseAt {
				t.Fatalf("expected refusal on child %d, got %q among %v", tc.refuseAt, refused, children)
			}

			if tc.loop {
				// A stale binding would let replay silently reuse this result.
				child, err := svc.Resume(ctx, ResumeSpec{RunID: refused, FilePath: load(refused).FilePath})
				if err != nil {
					t.Fatal(err)
				}
				awaitRunCompletion(t, child.Done, "child resumed independently")
				if got := load(refused); got.Status != store.RunStatusFinished {
					t.Fatalf("child ended %s (%s)", got.Status, got.FailureCode)
				}
			}

			spec := RewindSpec{RunID: res.RunID, NodeID: "run_child"}
			pivot, err := svc.ResolveRewindPivot(ctx, spec)
			if err != nil {
				t.Errorf("ResolveRewindPivot: %v", err)
			} else if pivot.NodeID != "dispatch" || pivot.PromotedFrom != spec.NodeID {
				t.Errorf("preview: got %q from %q, want dispatch from run_child", pivot.NodeID, pivot.PromotedFrom)
			}
			result, err := svc.Rewind(ctx, spec)
			if err != nil {
				t.Fatalf("Rewind: %v", err)
			}
			if result.NodeID != "dispatch" || result.PromotedFrom != spec.NodeID {
				t.Fatalf("rewind: got %q from %q, want dispatch from run_child", result.NodeID, result.PromotedFrom)
			}
			if !slices.Equal(result.OrphanedChildRuns, []string{refused}) {
				t.Errorf("orphaned %v, want only the refused child %s", result.OrphanedChildRuns, refused)
			}
			if got := load(res.RunID).SubbotChildren; len(got) != 0 {
				t.Errorf("bindings survived rewind: %v", got)
			}
			replay, err := svc.Resume(ctx, ResumeSpec{RunID: res.RunID, FilePath: path})
			if err != nil {
				t.Fatal(err)
			}
			awaitRunCompletion(t, replay.Done, "parent after rewind")
			if got := load(res.RunID); got.Status != store.RunStatusFinished {
				t.Fatalf("replayed parent ended %s (%s)", got.Status, got.FailureCode)
			}
			after, err := svc.store.ListChildRuns(ctx, res.RunID)
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("after replay: parent runs=1, child runs=%d", len(after))
			if len(after) != len(children)+2 {
				t.Errorf("got %d new children, want both branches replayed", len(after)-len(children))
			}
		})
	}
}

// Multi-select routes run branches just like fan_out_all. An outer loop
// must preserve ancestor outputs without retaining their branch bindings.
func TestRewind_BoundSubbotRouterModes(t *testing.T) {
	const workflow = `router dispatch:
  mode: %s

subbot run_child:
  source: "child.bot"

subbot sibling:
  source: "other.bot"

compute collect:
  await: wait_all
  expr:
    again: "false"

workflow wf:
  entry: dispatch
  dispatch -> run_child
  dispatch -> sibling
  run_child -> collect
  sibling -> collect
  collect -> dispatch as retry(3) when again
  collect -> done else
`
	const llm = "llm\n  model: \"test-model\""
	for _, tc := range []struct {
		name, mode, pivot string
	}{
		{"all", "fan_out_all", "dispatch"},
		{"multi", llm + "\n  multi: true", "dispatch"},
		{"single", llm, "run_child"},
		{"direct", llm + "\n  multi: true", "run_child"},
		{"direct_before_checkpoint", "fan_out_all", "run_child"},
		{"intermediate_await", llm + "\n  multi: true", "dispatch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			cp := &store.Checkpoint{NodeID: "dispatch", Outputs: outputsOf("collect")}
			src := fmt.Sprintf(workflow, tc.mode)
			switch tc.name {
			case "direct", "direct_before_checkpoint":
				// The condition took the trunk straight to run_child.
				src = "router choose:\n  mode: condition\n\n" + src
				src = strings.Replace(src, "entry: dispatch", "entry: choose\n  choose -> dispatch when false\n  choose -> run_child else", 1)
			case "intermediate_await":
				// Both routes were selected. The sibling's collector won,
				// so the branch continued past the other await.
				src = "compute mid:\n  await: wait_all\n  expr:\n    ok: \"true\"\n\n" + src
				src = strings.Replace(src, "dispatch -> run_child\n  dispatch -> sibling", "dispatch -> sibling\n  dispatch -> mid\n  mid -> run_child", 1)
				cp.Parallel = &store.ParallelCheckpoint{RouterNodeID: "dispatch", Branches: map[string]*store.BranchCheckpoint{
					"branch_dispatch_mid":     {StartNodeID: "mid", CurrentNodeID: "run_child"},
					"branch_dispatch_sibling": {StartNodeID: "sibling"},
				}}
			}
			svc, st, id := seedRun(t, src, cp, store.RunStatusFailedResumable)
			defer stopService(t, svc)
			run, err := st.LoadRun(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			run.SubbotChildren = map[string]string{
				"run_child@retry=1#branch_dispatch_run_child": "child",
				"sibling@retry=1#branch_dispatch_sibling":     "other",
			}
			if cp.Parallel != nil {
				delete(run.SubbotChildren, "run_child@retry=1#branch_dispatch_run_child")
				run.SubbotChildren["run_child@retry=1#branch_dispatch_mid"] = "child"
			}
			want := []string{"child", "other"}
			if tc.pivot == "run_child" {
				run.Checkpoint.NodeID = tc.pivot
				if tc.name == "direct_before_checkpoint" {
					// The engine stopped after binding the child, before
					// it could advance the checkpoint from the condition.
					run.Checkpoint.NodeID = "choose"
				}
				run.SubbotChildren = map[string]string{"run_child@retry=1": "child"}
				want = []string{"child"}
			}
			if err := st.SaveRun(ctx, run); err != nil {
				t.Fatal(err)
			}
			spec := RewindSpec{RunID: id, NodeID: "run_child"}
			p, err := svc.ResolveRewindPivot(ctx, spec)
			if err != nil || p.NodeID != tc.pivot {
				t.Errorf("preview = %+v, %v, want %s", p, err, tc.pivot)
			}
			got, err := svc.Rewind(ctx, spec)
			if err != nil {
				t.Fatal(err)
			}
			if got.NodeID != tc.pivot || !slices.Equal(got.OrphanedChildRuns, want) {
				t.Errorf("anchor %q, orphans %v, want %q and %v", got.NodeID, got.OrphanedChildRuns, tc.pivot, want)
			}
			after, err := st.LoadRun(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if after.Checkpoint.Outputs["collect"] == nil {
				t.Error("lost the collector output retained for the loop")
			}
		})
	}
}

// Bindings carry Mongo-safe node IDs and optional loop and branch suffixes.
// They are evidence only for the matching subbot, never for a prefix or
// for either of two nodes that map to the same spelling.
func TestRewindReachedNodesFromChildBindings(t *testing.T) {
	wf := &ir.Workflow{Nodes: map[string]ir.Node{
		"dispatch":   &ir.RouterNode{RouterMode: ir.RouterFanOutAll},
		"run":        &ir.SubbotNode{},
		"run_child":  &ir.SubbotNode{},
		"group.call": &ir.SubbotNode{},
		"empty":      &ir.SubbotNode{},
		"task":       &ir.ToolNode{},
		"other.call": &ir.SubbotNode{},
		"other_call": &ir.SubbotNode{},
		"plain":      &ir.SubbotNode{},
	}}
	run := &store.Run{
		Checkpoint: &store.Checkpoint{NodeID: "dispatch", Parallel: &store.ParallelCheckpoint{
			RouterNodeID: "dispatch",
			Branches:     map[string]*store.BranchCheckpoint{"first": {}, "item": {}},
		}},
		SubbotChildren: map[string]string{
			"run_child#first":        "a",
			"run_child@loop=0":       "older",
			"group_call@loop=1#item": "b",
			"empty":                  "",
			"task":                   "old",
			"other_call":             "ambiguous",
			"plain":                  "c",
		},
	}
	got, owners := rewindReachedNodes(run, wf)
	// A direct call may already have been bound after a join while the
	// previous parallel checkpoint is still on disk. A matching branch
	// takes precedence over an older direct call of the same node.
	wantOwners := map[string]string{"run_child": "dispatch", "group.call": "dispatch", "plain": ""}
	if !maps.Equal(owners, wantOwners) {
		t.Errorf("owners %v, want %v", owners, wantOwners)
	}
	want := map[string]bool{"dispatch": true, "run_child": true, "group.call": true, "plain": true}
	if !maps.Equal(got, want) {
		t.Errorf("reached %v, want %v", got, want)
	}
}
