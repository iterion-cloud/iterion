package runtime

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// errNestedLeaf is the leaf tool's own failure, kept in the chain so a
// reader at the top of the tree can still errors.Is its way down to it.
var errNestedLeaf = errors.New("nested leaf tool failed")

// nestedLeafWords is what the leaf's tool printed: long enough that a copy
// per level of the tree outgrows any per-level allowance at once.
var nestedLeafWords = "exit status 3: LEAF-STDERR " + strings.Repeat("the leaf's own words ", 24)

// nestedSubbotDepthKey carries a nested child's level through the context
// its parent's runner hands the child's engine.
type nestedSubbotDepthKey struct{}

// nestedLevelWorkflow is level k of a subbot tree: one subbot node named
// for its level, whose source names the next level — on the main loop, or
// in the one branch of a fan_out_each whose wait_all join settles it.
func nestedLevelWorkflow(k int, fanOut bool) *ir.Workflow {
	nodeID := fmt.Sprintf("run_level_%d", k)
	wf := &ir.Workflow{
		Name:  fmt.Sprintf("level_%d", k),
		Entry: nodeID,
		Nodes: map[string]ir.Node{
			nodeID: &ir.SubbotNode{BaseNode: ir.BaseNode{ID: nodeID}, Source: fmt.Sprintf("level-%d.bot", k+1)},
			"done": &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}},
		},
		Edges:   []*ir.Edge{{From: nodeID, To: "done"}},
		Schemas: map[string]*ir.Schema{},
		Prompts: map[string]*ir.Prompt{},
		Vars:    map[string]*ir.Var{},
		Loops:   map[string]*ir.Loop{},
	}
	if fanOut {
		wf.Entry = "entry"
		wf.Nodes["entry"] = &ir.AgentNode{BaseNode: ir.BaseNode{ID: "entry"}}
		wf.Nodes["dispatch"] = &ir.RouterNode{
			BaseNode:    ir.BaseNode{ID: "dispatch"},
			RouterMode:  ir.RouterFanOutEach,
			Over:        "{{outputs.entry.items}}",
			OverRefs:    []*ir.Ref{{Kind: ir.RefOutputs, Path: []string{"entry", "items"}, Raw: "{{outputs.entry.items}}"}},
			ItemBinding: "item",
		}
		wf.Nodes["collect"] = &ir.AgentNode{BaseNode: ir.BaseNode{ID: "collect"}, AwaitMode: ir.AwaitWaitAll}
		wf.Edges = []*ir.Edge{
			{From: "entry", To: "dispatch"},
			{From: "dispatch", To: nodeID},
			{From: nodeID, To: "collect"},
			{From: "collect", To: "done"},
		}
	}
	return wf
}

// nestedLeafWorkflow is the bottom of the tree: one tool node that fails.
func nestedLeafWorkflow() *ir.Workflow {
	return &ir.Workflow{
		Name:  "leaf",
		Entry: "leaf_tool",
		Nodes: map[string]ir.Node{
			"leaf_tool": &ir.ToolNode{BaseNode: ir.BaseNode{ID: "leaf_tool"}, Command: "unused"},
			"done":      &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}},
		},
		Edges:   []*ir.Edge{{From: "leaf_tool", To: "done"}},
		Schemas: map[string]*ir.Schema{},
		Prompts: map[string]*ir.Prompt{},
		Vars:    map[string]*ir.Var{},
		Loops:   map[string]*ir.Loop{},
	}
}

// runNestedSubbotFailure runs a tree of depth subbot levels over a leaf
// whose tool fails, every child on a real engine of its own as the hosts'
// runners do, and returns the top run's record and the error its engine
// returned.
func runNestedSubbotFailure(t *testing.T, depth int, fanOut bool) (*store.Run, error) {
	t.Helper()
	return runNestedSubbotTree(t, depth, fanOut, nestedLeafWorkflow)
}

// runNestedSubbotTree runs a tree of depth subbot levels over the leaf
// workflow leaf builds.
func runNestedSubbotTree(t *testing.T, depth int, fanOut bool, leaf func() *ir.Workflow) (*store.Run, error) {
	t.Helper()
	s := tmpStore(t)
	exec := newStubExecutor()
	exec.on("leaf_tool", func(map[string]any) (map[string]any, error) {
		return nil, fmt.Errorf("%w: %s", errNestedLeaf, nestedLeafWords)
	})
	exec.on("entry", func(map[string]any) (map[string]any, error) {
		return map[string]any{"items": []any{map[string]any{"id": "T-1"}}}, nil
	})
	var runner SubbotRunner
	runner = func(ctx context.Context, req SubbotRequest) (map[string]any, error) {
		level, _ := ctx.Value(nestedSubbotDepthKey{}).(int)
		level++
		wf := leaf()
		if level < depth {
			wf = nestedLevelWorkflow(level+1, fanOut)
		}
		childID := fmt.Sprintf("child-%d", level)
		inv, err := prepareResourceInvocation(context.WithValue(ctx, nestedSubbotDepthKey{}, level), s, childID, req.ParentRunID)
		if err != nil {
			return nil, fmt.Errorf("test runner: prepare level %d's child: %w", level, err)
		}
		child := New(wf, s, exec, WithParentRunID(req.ParentRunID), WithSubbotRunner(runner))
		return nil, child.RunPrepared(inv.Context, childID, nil, inv)
	}
	err := New(nestedLevelWorkflow(1, fanOut), s, exec, WithSubbotRunner(runner)).Run(context.Background(), "top-run", nil)
	if err == nil {
		t.Fatalf("depth %d: the top run finished, want the leaf's failure", depth)
	}
	run, lerr := s.LoadRun(context.Background(), "top-run")
	if lerr != nil {
		t.Fatalf("depth %d: load the top run: %v", depth, lerr)
	}
	return run, err
}

// nestedPerLevelAllowance bounds, in bytes, what one subbot level adds to
// the text of the failure it passes up: its code, node and source (and a
// fan-out's join and branch), never a second copy of what its child said,
// which alone is longer than the allowance.
const nestedPerLevelAllowance = 256

// A nested subbot failure carries the leaf's words once at the top of the
// tree, whatever its depth, on the main loop and in a fan-out branch: every
// level adds its own code, node and source to what its child said, and the
// text grows by a bounded step per level instead of doubling. The run's
// record and the error the engine returns both name every level's node and
// source, and the main loop's chain still reaches the leaf's own error.
func TestNestedSubbotFailureCarriesTheLeafWordsOnce(t *testing.T) {
	for _, fanOut := range []bool{false, true} {
		t.Run(map[bool]string{false: "main loop", true: "fan-out branch"}[fanOut], func(t *testing.T) {
			assertNestedSubbotFailureText(t, fanOut)
		})
	}
}

func assertNestedSubbotFailureText(t *testing.T, fanOut bool) {
	t.Helper()
	if len(nestedLeafWords) <= nestedPerLevelAllowance {
		t.Fatalf("precondition: the leaf's words (%d bytes) must outgrow the per-level allowance (%d), or a copy per level passes it", len(nestedLeafWords), nestedPerLevelAllowance)
	}
	const maxDepth = 5
	records := make([]string, maxDepth+1)
	errs := make([]error, maxDepth+1)
	recordLens := make([]int, maxDepth+1)
	errLens := make([]int, maxDepth+1)
	for depth := 1; depth <= maxDepth; depth++ {
		run, err := runNestedSubbotFailure(t, depth, fanOut)
		records[depth], errs[depth] = run.Error, err
		recordLens[depth], errLens[depth] = len(run.Error), len(err.Error())
	}
	t.Logf("run record bytes by depth: %v; returned error bytes by depth: %v", recordLens[1:], errLens[1:])
	for depth := 1; depth <= maxDepth; depth++ {
		texts := map[string]string{"run record": records[depth], "returned error": errs[depth].Error()}
		for what, text := range texts {
			if n := strings.Count(text, "LEAF-STDERR"); n != 1 {
				t.Fatalf("depth %d: the %s carries the leaf's words %d times (%d bytes), want once: %.400q", depth, what, n, len(text), text)
			}
			for k := 1; k <= depth; k++ {
				for _, want := range []string{fmt.Sprintf("%q", fmt.Sprintf("run_level_%d", k)), fmt.Sprintf("%q", fmt.Sprintf("level-%d.bot", k+1))} {
					if !strings.Contains(text, want) {
						t.Fatalf("depth %d: the %s does not name level %d's %s: %.400q", depth, what, k, want, text)
					}
				}
			}
		}
		// A wait_all join settles on its branches' common code and wraps no
		// typed branch failure (classifiesBranchErr): only the main loop's
		// chain reaches the leaf.
		if !fanOut && !errors.Is(errs[depth], errNestedLeaf) {
			t.Fatalf("depth %d: the returned error's chain lost the leaf's error: %v", depth, errs[depth])
		}
	}
	for depth := 2; depth <= maxDepth; depth++ {
		if step := recordLens[depth] - recordLens[depth-1]; step > nestedPerLevelAllowance {
			t.Fatalf("depth %d: the run record grew by %d bytes over depth %d, want at most %d per level (bytes by depth: %v)", depth, step, depth-1, nestedPerLevelAllowance, recordLens[1:])
		}
		if step := errLens[depth] - errLens[depth-1]; step > nestedPerLevelAllowance {
			t.Fatalf("depth %d: the returned error grew by %d bytes over depth %d, want at most %d per level (bytes by depth: %v)", depth, step, depth-1, nestedPerLevelAllowance, errLens[1:])
		}
	}
}

// A RuntimeError leaves its cause out of the tail only when its message
// ends by quoting it or is its text: a cause that the message names only by
// coincidence (a node id, the end of a word), quotes before its end, or
// whose text is empty is still printed after the node.
func TestRuntimeErrorPrintsACauseItsMessageDoesNotEndBy(t *testing.T) {
	boom := errors.New("boom")
	cases := []struct {
		name string
		err  *RuntimeError
		want string
	}{
		{"message ends by quoting the cause",
			&RuntimeError{Code: ErrCodeExecutionFailed, NodeID: "n", Message: `node "n" execution failed: boom`, Cause: boom},
			`[EXECUTION_FAILED] node "n" execution failed: boom (node: n)`},
		{"message is the cause's text",
			&RuntimeError{Code: ErrCodeExecutionFailed, NodeID: "n", Message: "boom", Cause: boom},
			`[EXECUTION_FAILED] boom (node: n)`},
		{"cause text is the node id inside the message",
			&RuntimeError{Code: ErrCodeExecutionFailed, NodeID: "timeout", Message: `node "timeout" execution failed: boom`, Cause: errors.New("timeout")},
			`[EXECUTION_FAILED] node "timeout" execution failed: boom (node: timeout): timeout`},
		{"cause text ends the message inside a word",
			&RuntimeError{Code: ErrCodeExecutionFailed, NodeID: "n", Message: "read failed: unexpected EOF", Cause: errors.New("EOF")},
			`[EXECUTION_FAILED] read failed: unexpected EOF (node: n): EOF`},
		{"cause text quoted after a colon in the middle of the message",
			&RuntimeError{Code: ErrCodeExecutionFailed, NodeID: "join", Message: `branch failed: boom (node: b)`, Cause: boom},
			`[EXECUTION_FAILED] branch failed: boom (node: b) (node: join): boom`},
		{"empty cause text",
			&RuntimeError{Code: ErrCodeExecutionFailed, NodeID: "n", Message: "m", Cause: errors.New("")},
			`[EXECUTION_FAILED] m (node: n): `},
	}
	for _, tc := range cases {
		if got := tc.err.Error(); got != tc.want {
			t.Errorf("%s: Error() = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// nestedFailNodeLeafWorkflow is the bottom of a tree whose leaf refuses
// deliberately: a fail node, whose run ends on ErrDeliberateFailure.
func nestedFailNodeLeafWorkflow() *ir.Workflow {
	return &ir.Workflow{
		Name:    "leaf",
		Entry:   "leaf_fail",
		Nodes:   map[string]ir.Node{"leaf_fail": &ir.FailNode{BaseNode: ir.BaseNode{ID: "leaf_fail"}}},
		Edges:   []*ir.Edge{},
		Schemas: map[string]*ir.Schema{},
		Prompts: map[string]*ir.Prompt{},
		Vars:    map[string]*ir.Var{},
		Loops:   map[string]*ir.Loop{},
	}
}

// A nested subbot tree over a fail node never doubles the sentinel's text
// per level. On the main loop the record and the returned error carry it
// once. In a fan-out every wait_all join re-attaches the sentinel as its
// cause after a message that ends with its branch's node, so each level's
// join prints it once more: the record, which keeps the top join's message,
// carries it at most once per level, the returned error, which also prints
// the top join's cause, once more. The growth is linear in the depth.
func TestNestedSubbotFailNodeSentinelNeverDoublesPerLevel(t *testing.T) {
	sentinel := ErrDeliberateFailure.Error()
	for _, fanOut := range []bool{false, true} {
		t.Run(map[bool]string{false: "main loop", true: "fan-out branch"}[fanOut], func(t *testing.T) {
			const maxDepth = 4
			var recordCopies, errCopies []int
			for depth := 1; depth <= maxDepth; depth++ {
				run, err := runNestedSubbotTree(t, depth, fanOut, nestedFailNodeLeafWorkflow)
				if !errors.Is(err, ErrDeliberateFailure) {
					t.Fatalf("depth %d: the returned error's chain lost the fail node's sentinel: %v", depth, err)
				}
				recordCopies = append(recordCopies, strings.Count(run.Error, sentinel))
				errCopies = append(errCopies, strings.Count(err.Error(), sentinel))
			}
			t.Logf("sentinel copies by depth: run record %v, returned error %v", recordCopies, errCopies)
			for i, copies := range [][]int{recordCopies, errCopies} {
				what := []string{"run record", "returned error"}[i]
				for d, n := range copies {
					depth := d + 1
					limit := 1
					if fanOut {
						limit = depth + i
					}
					if n < 1 || n > limit {
						t.Fatalf("depth %d: the %s carries the sentinel %d times, want 1..%d (copies by depth: %v)", depth, what, n, limit, copies)
					}
				}
			}
		})
	}
}
