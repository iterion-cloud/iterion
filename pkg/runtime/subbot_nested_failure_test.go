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
	exec.on("leaf_undecided", func(map[string]any) (map[string]any, error) {
		return nil, fmt.Errorf("model: tool node %q: %w", "leaf_undecided", nestedUndecidedErr{})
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
// ends by quoting it, is its text, or quotes an error (Quotes) whose chain
// carries the cause and whose text prints it as a quote: a cause that the
// message names only by coincidence (a node id, the end of a word, a quoted
// error that prints its words inside its own or does not carry it), quotes
// before its end with no quoted error named, or whose text is empty is still
// printed after the node. A cause that carries the quoted error and prints it
// as a quote keeps only its own words in the tail, a line of an errors.Join
// staying its own line; one that holds the quoted words inside its own,
// prints them without carrying the error, or carries an error the message
// does not quote — absent from it, or glued inside a longer word of it by a
// digit, a dot, an underscore, a hyphen or a combining mark — is printed
// whole; and a tail the quote's line opens or ends carries no break of its
// own.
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
		{"quoted error carries the cause and prints it before its node",
			&RuntimeError{Code: ErrCodeExecutionFailed, NodeID: "join", Message: `join: 1 branch(es) failed: node "b": [FAIL_NODE] fail (node: f): boom (node: b)`,
				Quotes: fmt.Errorf("node %q: %w", "b", &RuntimeError{Code: store.FailureFailNode, NodeID: "b", Message: "fail (node: f): boom", Cause: boom}), Cause: boom},
			`[EXECUTION_FAILED] join: 1 branch(es) failed: node "b": [FAIL_NODE] fail (node: f): boom (node: b) (node: join)`},
		{"quoted error carries the cause and prints it first",
			&RuntimeError{Code: ErrCodeExecutionFailed, NodeID: "join", Message: "join: 1 branch(es) failed: boom: cost (12/10)",
				Quotes: fmt.Errorf("%w: cost (12/10)", boom), Cause: boom},
			`[EXECUTION_FAILED] join: 1 branch(es) failed: boom: cost (12/10) (node: join)`},
		{"quoted error carries the cause but prints its text only inside a word",
			&RuntimeError{Code: ErrCodeExecutionFailed, NodeID: "join", Message: "join: 1 branch(es) failed: read failed: unexpected EOF",
				Quotes: quotedOnlyError{text: "read failed: unexpected EOF", cause: errEOFLike}, Cause: errEOFLike},
			`[EXECUTION_FAILED] join: 1 branch(es) failed: read failed: unexpected EOF (node: join): EOF`},
		{"quoted error prints the cause's text but its chain does not carry it",
			&RuntimeError{Code: ErrCodeExecutionFailed, NodeID: "join", Message: "join: 1 branch(es) failed: b: boom (node: b)",
				Quotes: errors.New("b: boom (node: b)"), Cause: boom},
			`[EXECUTION_FAILED] join: 1 branch(es) failed: b: boom (node: b) (node: join): boom`},
		{"message does not quote the error it names",
			&RuntimeError{Code: ErrCodeExecutionFailed, NodeID: "join", Message: "join: a branch failed",
				Quotes: fmt.Errorf("b: %w", boom), Cause: boom},
			`[EXECUTION_FAILED] join: a branch failed (node: join): boom`},
		{"quoted error prints the cause at its end, the message goes on after it",
			&RuntimeError{Code: ErrCodeExecutionFailed, NodeID: "join", Message: "join stopped by [b: boom] before the merge",
				Quotes: fmt.Errorf("b: %w", boom), Cause: boom},
			`[EXECUTION_FAILED] join stopped by [b: boom] before the merge (node: join)`},
		{"quoted error prints the cause inside a word, then as a quote",
			&RuntimeError{Code: ErrCodeExecutionFailed, NodeID: "join", Message: "join stopped by [fooboom: boom (node: b)] before the merge",
				Quotes: fmt.Errorf("fooboom: %w (node: b)", boom), Cause: boom},
			`[EXECUTION_FAILED] join stopped by [fooboom: boom (node: b)] before the merge (node: join)`},
		{"quoted join prints the cause before its line break",
			&RuntimeError{Code: ErrCodeExecutionFailed, NodeID: "join", Message: "join stopped by [a: boom\nother] before the merge",
				Quotes: errors.Join(fmt.Errorf("a: %w", boom), errors.New("other")), Cause: boom},
			"[EXECUTION_FAILED] join stopped by [a: boom\nother] before the merge (node: join)"},
		{"quoted join prints the cause after its line break",
			&RuntimeError{Code: ErrCodeExecutionFailed, NodeID: "join", Message: "join stopped by [other\nboom: a] before the merge",
				Quotes: errors.Join(errors.New("other"), fmt.Errorf("%w: a", boom)), Cause: boom},
			"[EXECUTION_FAILED] join stopped by [other\nboom: a] before the merge (node: join)"},
		{"quoted error carries a cause whose text is empty",
			&RuntimeError{Code: ErrCodeExecutionFailed, NodeID: "join", Message: "join stopped by [b: ] before the merge",
				Quotes: fmt.Errorf("b: %w", errEmpty), Cause: errEmpty},
			`[EXECUTION_FAILED] join stopped by [b: ] before the merge (node: join): `},
		{"cause carries the quoted error and prints it at its end",
			&RuntimeError{Code: ErrCodeToolFailedPermanent, NodeID: "t", Message: `node "t" execution failed: boom`,
				Quotes: boom, Cause: fmt.Errorf("the same failure 3 times in a row: %w", boom)},
			`[TOOL_FAILED_PERMANENT] node "t" execution failed: boom (node: t): the same failure 3 times in a row`},
		{"cause carries the quoted error and prints it first",
			&RuntimeError{Code: ErrCodeExecutionFailed, NodeID: "n", Message: `node "n" execution failed: boom`,
				Quotes: boom, Cause: fmt.Errorf("%w: and then some", boom)},
			`[EXECUTION_FAILED] node "n" execution failed: boom (node: n): and then some`},
		{"cause carries the quoted error and prints it between its own words",
			&RuntimeError{Code: ErrCodeExecutionFailed, NodeID: "n", Message: `node "n" execution failed: boom`,
				Quotes: boom, Cause: fmt.Errorf("before: %w: after", boom)},
			`[EXECUTION_FAILED] node "n" execution failed: boom (node: n): before: after`},
		{"cause carries the quoted error and prints it before its node",
			&RuntimeError{Code: ErrCodeExecutionFailed, NodeID: "join", Message: `join failed: boom`,
				Quotes: boom, Cause: fmt.Errorf("branch: %w (node: b)", boom)},
			`[EXECUTION_FAILED] join failed: boom (node: join): branch (node: b)`},
		{"cause carries the quoted error and adds no words",
			&RuntimeError{Code: ErrCodeExecutionFailed, NodeID: "n", Message: `stopped by [boom] before the merge`,
				Quotes: boom, Cause: fmt.Errorf("%w", boom)},
			`[EXECUTION_FAILED] stopped by [boom] before the merge (node: n)`},
		{"cause joins the quoted error after another",
			&RuntimeError{Code: ErrCodeExecutionFailed, NodeID: "n", Message: `node "n" execution failed: boom`,
				Quotes: boom, Cause: errors.Join(errors.New("other"), boom)},
			`[EXECUTION_FAILED] node "n" execution failed: boom (node: n): other`},
		{"cause joins the quoted error before another",
			&RuntimeError{Code: ErrCodeExecutionFailed, NodeID: "n", Message: `node "n" execution failed: boom`,
				Quotes: boom, Cause: errors.Join(boom, errors.New("other"))},
			`[EXECUTION_FAILED] node "n" execution failed: boom (node: n): other`},
		{"cause carries the quoted error but prints its words only inside a word",
			&RuntimeError{Code: ErrCodeExecutionFailed, NodeID: "n", Message: `node "n" execution failed: EOF`,
				Quotes: errEOFLike, Cause: quotedOnlyError{text: "read failed: unexpected EOF", cause: errEOFLike}},
			`[EXECUTION_FAILED] node "n" execution failed: EOF (node: n): read failed: unexpected EOF`},
		{"cause prints the quoted error's text but does not carry it",
			&RuntimeError{Code: ErrCodeExecutionFailed, NodeID: "n", Message: `node "n" execution failed: boom`,
				Quotes: boom, Cause: errors.New("the same failure 3 times in a row: boom")},
			`[EXECUTION_FAILED] node "n" execution failed: boom (node: n): the same failure 3 times in a row: boom`},
		{"cause carries an error the message does not quote",
			&RuntimeError{Code: ErrCodeExecutionFailed, NodeID: "n", Message: `node "n" execution failed`,
				Quotes: boom, Cause: fmt.Errorf("the same failure 3 times in a row: %w", boom)},
			`[EXECUTION_FAILED] node "n" execution failed (node: n): the same failure 3 times in a row: boom`},
		{"cause carries a quoted error whose text is empty",
			&RuntimeError{Code: ErrCodeExecutionFailed, NodeID: "n", Message: `node "n" execution failed: `,
				Quotes: errEmpty, Cause: fmt.Errorf("w: %w", errEmpty)},
			`[EXECUTION_FAILED] node "n" execution failed:  (node: n): w: `},
		{"cause carries an error the message holds only inside a longer word",
			&RuntimeError{Code: ErrCodeExecutionFailed, NodeID: "n", Message: `node "n" execution failed: exit 10`,
				Quotes: errExit1, Cause: fmt.Errorf("verdict: %w", errExit1)},
			`[EXECUTION_FAILED] node "n" execution failed: exit 10 (node: n): verdict: exit 1`},
		{"cause carries an error the message holds only at the end of a longer word",
			&RuntimeError{Code: ErrCodeExecutionFailed, NodeID: "n", Message: `node "n" execution failed: kaboom`,
				Quotes: boom, Cause: fmt.Errorf("verdict: %w", boom)},
			`[EXECUTION_FAILED] node "n" execution failed: kaboom (node: n): verdict: boom`},
		{"cause carries an error the message holds inside a word, then prints",
			&RuntimeError{Code: ErrCodeExecutionFailed, NodeID: "n", Message: `exit 10, then [exit 1]`,
				Quotes: errExit1, Cause: fmt.Errorf("verdict: %w", errExit1)},
			`[EXECUTION_FAILED] exit 10, then [exit 1] (node: n): verdict`},
		{"quoted error carries the cause, the message holds it only inside a longer word",
			&RuntimeError{Code: ErrCodeExecutionFailed, NodeID: "n", Message: `failed: exit: 10`,
				Quotes: fmt.Errorf("exit: %w", errOne), Cause: errOne},
			`[EXECUTION_FAILED] failed: exit: 10 (node: n): 1`},
		{"cause carries the quoted error and prints it first, then its node",
			&RuntimeError{Code: ErrCodeExecutionFailed, NodeID: "n", Message: `m: boom`,
				Quotes: boom, Cause: fmt.Errorf("%w (node: x)", boom)},
			`[EXECUTION_FAILED] m: boom (node: n): (node: x)`},
		{"cause carries the quoted error after a bare separator",
			&RuntimeError{Code: ErrCodeExecutionFailed, NodeID: "n", Message: `m: boom`,
				Quotes: boom, Cause: fmt.Errorf(": %w: S", boom)},
			`[EXECUTION_FAILED] m: boom (node: n): S`},
		{"cause joins the quoted error, its own words following it, after another",
			&RuntimeError{Code: ErrCodeExecutionFailed, NodeID: "n", Message: `node "n" execution failed: boom`,
				Quotes: boom, Cause: errors.Join(errors.New("A"), fmt.Errorf("%w: B", boom))},
			"[EXECUTION_FAILED] node \"n\" execution failed: boom (node: n): A\nB"},
		{"cause joins the quoted error, its node following it, after another",
			&RuntimeError{Code: ErrCodeExecutionFailed, NodeID: "n", Message: `node "n" execution failed: boom`,
				Quotes: boom, Cause: errors.Join(errors.New("A"), fmt.Errorf("%w (node: b)", boom))},
			"[EXECUTION_FAILED] node \"n\" execution failed: boom (node: n): A\n(node: b)"},
		// A quote glued to a digit, a letter, a dot, an underscore, a hyphen or
		// a combining mark is inside a longer word: the message does not print
		// it, and the cause is printed whole.
		{"cause carries an error the message holds only before a decimal",
			&RuntimeError{Code: ErrCodeExecutionFailed, NodeID: "n", Message: `node "n" execution failed: exit 1.5`,
				Quotes: errExit1, Cause: fmt.Errorf("verdict: %w", errExit1)},
			`[EXECUTION_FAILED] node "n" execution failed: exit 1.5 (node: n): verdict: exit 1`},
		{"cause carries an error the message holds only before an underscore",
			&RuntimeError{Code: ErrCodeExecutionFailed, NodeID: "n", Message: `node "n" execution failed: exit 1_000`,
				Quotes: errExit1, Cause: fmt.Errorf("verdict: %w", errExit1)},
			`[EXECUTION_FAILED] node "n" execution failed: exit 1_000 (node: n): verdict: exit 1`},
		{"cause carries an error the message holds only inside a hyphenated word",
			&RuntimeError{Code: ErrCodeExecutionFailed, NodeID: "n", Message: `node "n" execution failed: boom-box`,
				Quotes: boom, Cause: fmt.Errorf("verdict: %w", boom)},
			`[EXECUTION_FAILED] node "n" execution failed: boom-box (node: n): verdict: boom`},
		{"cause carries an error the message holds only before a combining mark",
			&RuntimeError{Code: ErrCodeExecutionFailed, NodeID: "n", Message: "node \"n\" execution failed: boom\u0301",
				Quotes: boom, Cause: fmt.Errorf("verdict: %w", boom)},
			"[EXECUTION_FAILED] node \"n\" execution failed: boom\u0301 (node: n): verdict: boom"},
		{"message ends with the quote's closing dot: the cause is printed again, not lost",
			&RuntimeError{Code: ErrCodeToolFailedPermanent, NodeID: "t", Message: "node \"t\" execution failed: boom.",
				Quotes: boom, Cause: fmt.Errorf("the same failure 3 times in a row: %w", boom)},
			"[TOOL_FAILED_PERMANENT] node \"t\" execution failed: boom. (node: t): the same failure 3 times in a row: boom"},
		// A line of an errors.Join that held only the quote, or an empty one,
		// leaves no line break of its own in the tail.
		{"cause joins another before the quoted error, on a line of its own",
			&RuntimeError{Code: ErrCodeExecutionFailed, NodeID: "n", Message: `node "n" execution failed: boom`,
				Quotes: boom, Cause: errors.Join(errors.New("A"), fmt.Errorf(": %w", boom))},
			`[EXECUTION_FAILED] node "n" execution failed: boom (node: n): A`},
		{"cause joins the quoted error, an empty line, then another",
			&RuntimeError{Code: ErrCodeExecutionFailed, NodeID: "n", Message: `node "n" execution failed: boom`,
				Quotes: boom, Cause: errors.Join(boom, errors.New(""), errors.New("C"))},
			`[EXECUTION_FAILED] node "n" execution failed: boom (node: n): C`},
		{"cause joins the quoted error, two empty lines, then another",
			&RuntimeError{Code: ErrCodeExecutionFailed, NodeID: "n", Message: `node "n" execution failed: boom`,
				Quotes: boom, Cause: errors.Join(boom, errors.New(""), errors.New(""), errors.New("C"))},
			`[EXECUTION_FAILED] node "n" execution failed: boom (node: n): C`},
		{"cause joins another, an empty line, then the quoted error",
			&RuntimeError{Code: ErrCodeExecutionFailed, NodeID: "n", Message: `node "n" execution failed: boom`,
				Quotes: boom, Cause: errors.Join(errors.New("A"), errors.New(""), boom)},
			`[EXECUTION_FAILED] node "n" execution failed: boom (node: n): A`},
		{"cause joins an empty line, the quoted error, then another",
			&RuntimeError{Code: ErrCodeExecutionFailed, NodeID: "n", Message: `node "n" execution failed: boom`,
				Quotes: boom, Cause: errors.Join(errors.New(""), boom, errors.New("C"))},
			`[EXECUTION_FAILED] node "n" execution failed: boom (node: n): C`},
		{"cause joins another, an empty line, then the quoted error on a line of its own",
			&RuntimeError{Code: ErrCodeExecutionFailed, NodeID: "n", Message: `node "n" execution failed: boom`,
				Quotes: boom, Cause: errors.Join(errors.New("A"), errors.New(""), fmt.Errorf(": %w", boom))},
			`[EXECUTION_FAILED] node "n" execution failed: boom (node: n): A`},
		{"cause joins the quoted error, an empty line, then an indented line",
			&RuntimeError{Code: ErrCodeExecutionFailed, NodeID: "n", Message: `node "n" execution failed: boom`,
				Quotes: boom, Cause: errors.Join(boom, errors.New(""), errors.New(" x"))},
			`[EXECUTION_FAILED] node "n" execution failed: boom (node: n): x`},
		{"cause joins the quoted error, an empty line, then a line of two indents: one space goes with the breaks",
			&RuntimeError{Code: ErrCodeExecutionFailed, NodeID: "n", Message: `node "n" execution failed: boom`,
				Quotes: boom, Cause: errors.Join(boom, errors.New(""), errors.New("  x"))},
			`[EXECUTION_FAILED] node "n" execution failed: boom (node: n):  x`},
	}
	for _, tc := range cases {
		if got := tc.err.Error(); got != tc.want {
			t.Errorf("%s: Error() = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// errEOFLike is a cause whose text is a word other error texts end with.
var errEOFLike = errors.New("EOF")

// errExit1 is an error whose text a longer word begins with (`exit 10`).
var errExit1 = errors.New("exit 1")

// errOne is a cause whose text a longer number begins with (`10`).
var errOne = errors.New("1")

// errEmpty is a cause whose text is empty: every quoted text names it.
var errEmpty = errors.New("")

// quotedOnlyError wraps cause without printing it as a quote: its text names
// the cause's words only inside its own.
type quotedOnlyError struct {
	text  string
	cause error
}

func (e quotedOnlyError) Error() string { return e.text }
func (e quotedOnlyError) Unwrap() error { return e.cause }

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

// nestedFramingDepths are the depths a nested fan-out tree is run at: every
// level to four, and a deeper one whose text would carry a copy per level
// eight times over.
var nestedFramingDepths = []int{1, 2, 3, 4, 8}

// assertNestedTextGrowsByFraming fails when a text grew by more than the
// per-level framing from one depth of nestedFramingDepths to the next.
func assertNestedTextGrowsByFraming(t *testing.T, what string, lens map[int]int) {
	t.Helper()
	for i := 1; i < len(nestedFramingDepths); i++ {
		prev, depth := nestedFramingDepths[i-1], nestedFramingDepths[i]
		if step, limit := lens[depth]-lens[prev], (depth-prev)*nestedPerLevelAllowance; step > limit {
			t.Fatalf("depth %d: the %s grew by %d bytes over depth %d, want at most %d (%d per level; bytes by depth: %v)", depth, what, step, prev, limit, nestedPerLevelAllowance, lens)
		}
	}
}

// A nested subbot tree over a fail node states the sentinel's text once, on
// the main loop and in a fan-out branch alike: every wait_all join keeps the
// sentinel as its cause for the reader that asks the chain, and its message
// already quotes the branch's error that prints it, so the join does not print
// it again. The record and the returned error grow by a level's framing per
// level, never by a copy of the sentinel.
func TestNestedSubbotFailNodeSentinelIsStatedOnce(t *testing.T) {
	sentinel := ErrDeliberateFailure.Error()
	for _, fanOut := range []bool{false, true} {
		t.Run(map[bool]string{false: "main loop", true: "fan-out branch"}[fanOut], func(t *testing.T) {
			recordLens, errLens := map[int]int{}, map[int]int{}
			for _, depth := range nestedFramingDepths {
				run, err := runNestedSubbotTree(t, depth, fanOut, nestedFailNodeLeafWorkflow)
				if !errors.Is(err, ErrDeliberateFailure) {
					t.Fatalf("depth %d: the returned error's chain lost the fail node's sentinel: %v", depth, err)
				}
				for what, text := range map[string]string{"run record": run.Error, "returned error": err.Error()} {
					if n := strings.Count(text, sentinel); n != 1 {
						t.Fatalf("depth %d: the %s carries the sentinel %d times (%d bytes), want once: %q", depth, what, n, len(text), text)
					}
				}
				recordLens[depth], errLens[depth] = len(run.Error), len(err.Error())
			}
			t.Logf("bytes by depth: run record %v, returned error %v", recordLens, errLens)
			assertNestedTextGrowsByFraming(t, "run record", recordLens)
			assertNestedTextGrowsByFraming(t, "returned error", errLens)
		})
	}
}

// errNestedUndecided is the sentinel an undecided leaf's failure wraps.
var errNestedUndecided = errors.New("nested leaf effect undecided")

// nestedUndecidedErr is a leaf failure whose remote effect is undecided.
type nestedUndecidedErr struct{}

func (nestedUndecidedErr) Error() string {
	return "UNDECIDED-WORDS the leaf's command may still be running: " + errNestedUndecided.Error()
}
func (nestedUndecidedErr) AmbiguousEffect() bool { return true }
func (nestedUndecidedErr) Unwrap() error         { return errNestedUndecided }

// nestedUndecidedLeafWorkflow is the bottom of a tree whose leaf ends with
// its effect undecided.
func nestedUndecidedLeafWorkflow() *ir.Workflow {
	wf := nestedLeafWorkflow()
	wf.Entry = "leaf_undecided"
	wf.Nodes = map[string]ir.Node{
		"leaf_undecided": &ir.ToolNode{BaseNode: ir.BaseNode{ID: "leaf_undecided"}, Command: "unused"},
		"done":           &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}},
	}
	wf.Edges = []*ir.Edge{{From: "leaf_undecided", To: "done"}}
	return wf
}

// A fan-out stopped by an undecided branch records that branch's own words,
// once, at every level of a nested tree: the stop quotes the branch's error
// and wraps it, so the record says what the branch left undecided, the run is
// recorded as an undecided effect, and the chain reaches the leaf's sentinel.
func TestNestedFanOutUndecidedStopCarriesTheBranchWordsOnce(t *testing.T) {
	recordLens, errLens := map[int]int{}, map[int]int{}
	for _, depth := range nestedFramingDepths {
		run, err := runNestedSubbotTree(t, depth, true, nestedUndecidedLeafWorkflow)
		if run.FailureCode != ErrCodeAmbiguousEffect {
			t.Fatalf("depth %d: the run is recorded %s / %q, want %q", depth, run.Status, run.FailureCode, ErrCodeAmbiguousEffect)
		}
		if !errors.Is(err, errNestedUndecided) || !IsAmbiguousEffect(err) {
			t.Fatalf("depth %d: the returned error's chain lost the undecided leaf (errors.Is %v, ambiguous %v): %v", depth, errors.Is(err, errNestedUndecided), IsAmbiguousEffect(err), err)
		}
		for what, text := range map[string]string{"run record": run.Error, "returned error": err.Error()} {
			for _, words := range []string{"UNDECIDED-WORDS", errNestedUndecided.Error()} {
				if n := strings.Count(text, words); n != 1 {
					t.Fatalf("depth %d: the %s carries the undecided branch's %q %d times, want once: %q", depth, what, words, n, text)
				}
			}
		}
		recordLens[depth], errLens[depth] = len(run.Error), len(err.Error())
	}
	t.Logf("bytes by depth: run record %v, returned error %v", recordLens, errLens)
	assertNestedTextGrowsByFraming(t, "run record", recordLens)
	assertNestedTextGrowsByFraming(t, "returned error", errLens)
}

// convergeAwaiting runs a convergence of the given await mode over results
// and returns its error.
func convergeAwaiting(t *testing.T, mode ir.AwaitMode, results []*branchResult) error {
	t.Helper()
	wf := &ir.Workflow{Nodes: map[string]ir.Node{"join": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "join"}, AwaitMode: mode}}}
	eng := New(wf, tmpStore(t), newStubExecutor())
	rs := eng.newRunState("join-cause-once", nil)
	rs.ctx = context.Background()
	_, err := eng.processConvergence(rs, "join", results, nil, nil)
	if err == nil {
		t.Fatalf("a %s convergence over failed branches did not fail", mode)
	}
	return err
}

// Every join stop whose message quotes a branch's subbot failure states the
// cause that failure carries once: the budget refusal's sentinel, a loop decline both branches'
// codes agree on, a fail node's sentinel under codes that disagree, and an
// undecided branch under wait_all and best_effort. The chain still reaches
// the cause.
func TestFanOutJoinStopsStateTheirCauseOnce(t *testing.T) {
	decline := &LoopDeclined{Loop: "review", Reason: "loop_out_of_fuel"}
	undecided := ambiguousBranchErr{msg: "UNDECIDED-WORDS the branch's call may have taken effect"}
	// A branch's subbot node quotes its child's failure and names itself
	// after it, so the child's cause is quoted mid-text, as in a tree.
	inBranch := func(branch string, child error) error {
		subbot := &RuntimeError{Code: ClassifyError(child), NodeID: "sub", Message: fmt.Sprintf("subbot %q (source %q): %v", "sub", "child.bot", child), Cause: child}
		return fmt.Errorf("node %q in branch %s: %w", "sub", branch, subbot)
	}
	cases := []struct {
		name    string
		mode    ir.AwaitMode
		results []*branchResult
		cause   error
	}{
		{"wait_all budget refusal", ir.AwaitWaitAll, []*branchResult{
			{branchID: "branch_fan_0", err: inBranch("branch_fan_0", &RuntimeError{Code: ErrCodeBudgetExceeded, NodeID: "work", Message: "cost_usd (12/10)", Cause: ErrBudgetExceeded})},
		}, ErrBudgetExceeded},
		{"wait_all loop decline under one code", ir.AwaitWaitAll, []*branchResult{
			{branchID: "branch_fan_0", err: inBranch("branch_fan_0", &RuntimeError{Code: ErrCodeNoOutgoingEdge, NodeID: "work", Message: "no outgoing edge from node \"work\"", Cause: decline})},
		}, decline},
		{"wait_all fail node under codes that disagree", ir.AwaitWaitAll, []*branchResult{
			{branchID: "branch_fan_0", err: inBranch("branch_fan_0", &RuntimeError{Code: store.FailureFailNode, NodeID: "stop", Message: "refused here", Cause: ErrDeliberateFailure})},
			{branchID: "branch_fan_1", err: inBranch("branch_fan_1", &RuntimeError{Code: ErrCodeExecutionFailed, NodeID: "sub", Message: "child refused", Cause: ErrDeliberateFailure})},
		}, ErrDeliberateFailure},
		{"wait_all undecided branch", ir.AwaitWaitAll, []*branchResult{
			{branchID: "branch_fan_0", err: inBranch("branch_fan_0", undecided)},
		}, undecided},
		{"best_effort undecided branch", ir.AwaitBestEffort, []*branchResult{
			{branchID: "branch_fan_0", err: inBranch("branch_fan_0", undecided)},
		}, undecided},
	}
	for _, tc := range cases {
		err := convergeAwaiting(t, tc.mode, tc.results)
		if !errors.Is(err, tc.cause) {
			t.Fatalf("%s: the join's chain lost its cause %v: %v", tc.name, tc.cause, err)
		}
		if n := strings.Count(err.Error(), tc.cause.Error()); n != 1 {
			t.Fatalf("%s: the join states its cause %q %d times, want once: %q", tc.name, tc.cause, n, err)
		}
	}
}
