package model

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/tool"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// The exact transport of backend and sandbox values (ADR-181 P9b): in an
// Exact run, the fixture (2^53+1, the lexeme 1.10, a nested tool input)
// crosses the tool node's stdout, claw in process and claw through the
// sandbox wire with every number its lexeme (json.Number), and a path that
// cannot carry it refuses, typed, before it runs. A legacy run reads as it
// always has: its twins pin the binary64 reading.

// exactRunContext binds ctx to run runID in the given format, as the
// engine's run context is bound, with the engine's run identity (WithRunID).
func exactRunContext(t *testing.T, runID string, format store.ValueFormat) context.Context {
	t.Helper()
	ctx, err := store.WithRunValueFormat(context.Background(), store.RunValueFormat{RunID: runID, Format: format})
	if err != nil {
		t.Fatal(err)
	}
	return WithRunID(ctx, runID)
}

func requireLexeme(t *testing.T, got any, want, where string) {
	t.Helper()
	if n, ok := got.(json.Number); !ok || string(n) != want {
		t.Fatalf("%s = %T(%v), want the lexeme %s", where, got, got, want)
	}
}

// requireExactFixture holds an output map to the fixture answer, every
// number its lexeme.
func requireExactFixture(t *testing.T, output map[string]any, where string) {
	t.Helper()
	requireLexeme(t, output["big"], exactFixtureBig, where+".big")
	requireLexeme(t, output["dec"], exactFixtureDec, where+".dec")
	tool, _ := output["tool"].(map[string]any)
	input, _ := tool["input"].(map[string]any)
	if input == nil {
		t.Fatalf("%s.tool.input = %v, want the nested object", where, output["tool"])
	}
	requireLexeme(t, input["n"], exactFixtureBig, where+".tool.input.n")
	requireLexeme(t, input["d"], exactFixtureDec, where+".tool.input.d")
}

// requireLegacyFixture holds an output map to the legacy binary64 reading.
func requireLegacyFixture(t *testing.T, output map[string]any, where string) {
	t.Helper()
	if got := output["big"]; got != float64(9007199254740992) {
		t.Fatalf("%s.big = %T(%v), want the legacy binary64 9007199254740992", where, got, got)
	}
	if got := output["dec"]; got != 1.1 {
		t.Fatalf("%s.dec = %T(%v), want the legacy binary64 1.1", where, got, got)
	}
}

// requireExactToolInput holds a tool input to the fixture's, as JSON whose
// numbers are their lexemes.
func requireExactToolInput(t *testing.T, raw []byte, where string) {
	t.Helper()
	value, err := delegate.ExactValueContract().DecodeValue(context.Background(), raw)
	if err != nil {
		t.Fatalf("%s = %s: %v", where, raw, err)
	}
	query, _ := value.(map[string]any)["query"].(map[string]any)
	if query == nil {
		t.Fatalf("%s = %s, want the nested query", where, raw)
	}
	requireLexeme(t, query["n"], exactFixtureBig, where+".query.n")
	requireLexeme(t, query["d"], exactFixtureDec, where+".query.d")
	items, _ := query["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("%s.query.items = %v", where, query["items"])
	}
	requireLexeme(t, items[0], exactFixtureBig, where+".query.items[0]")
}

// exactFixtureToolNode prints the fixture file through a shell recipe.
func exactFixtureToolNode(t *testing.T, id, answer string) (*ir.ToolNode, string) {
	t.Helper()
	dir := t.TempDir()
	fixture := filepath.Join(dir, "fixture.json")
	if err := os.WriteFile(fixture, []byte(answer), 0o600); err != nil {
		t.Fatal(err)
	}
	ran := filepath.Join(dir, "ran")
	return &ir.ToolNode{BaseNode: ir.BaseNode{ID: id}, Command: "touch '" + ran + "' && cat '" + fixture + "'"}, ran
}

func TestExactRunKeepsTheFixtureThroughAToolNodesStdout(t *testing.T) {
	t.Parallel()
	exec := newTestClawExecutor(NewRegistry(), &ir.Workflow{Prompts: map[string]*ir.Prompt{}, Schemas: map[string]*ir.Schema{}})

	node, _ := exactFixtureToolNode(t, "emit", exactFixtureAnswer)
	out, err := exec.Execute(exactRunContext(t, "run-exact", store.ExactValueFormat), node, map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	requireExactFixture(t, out, "the trunk's tool node")

	// A fan-out branch carries the run's identity in its template snapshot
	// only (the engine's execContext is trunk-only): the same contract.
	branch, err := store.WithRunValueFormat(context.Background(), store.RunValueFormat{RunID: "run-exact", Format: store.ExactValueFormat})
	if err != nil {
		t.Fatal(err)
	}
	branch = WithTemplateData(branch, &TemplateData{RunID: "run-exact"})
	out, err = exec.Execute(branch, node, map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	requireExactFixture(t, out, "a branch's tool node")

	out, err = exec.Execute(context.Background(), node, map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	requireLegacyFixture(t, out, "a legacy run's tool node")
	out, err = exec.Execute(exactRunContext(t, "run-legacy", store.LegacyValueFormat), node, map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	requireLegacyFixture(t, out, "a bound legacy run's tool node")
}

// An object the exact reading cannot hold is refused, typed, never wrapped
// as its text; text that is no JSON object keeps the wrapper it always had,
// JSON of another kind included, even one the exact reading could not hold.
func TestExactRunRefusesAToolNodesStdoutItCannotHold(t *testing.T) {
	t.Parallel()
	exec := newTestClawExecutor(NewRegistry(), &ir.Workflow{Prompts: map[string]*ir.Prompt{}, Schemas: map[string]*ir.Schema{}})
	ctx := exactRunContext(t, "run-exact", store.ExactValueFormat)

	node, _ := exactFixtureToolNode(t, "dup", `{"n":1,"n":2}`)
	if _, err := exec.Execute(ctx, node, map[string]any{}); !errors.Is(err, delegate.ErrExactValueRefused) {
		t.Fatalf("a repeated key read with %v, want delegate.ErrExactValueRefused", err)
	}
	legacy, err := exec.Execute(context.Background(), node, map[string]any{})
	if err != nil || legacy["n"] != float64(2) {
		t.Fatalf("the legacy reading of a repeated key moved: %v %v", legacy, err)
	}

	text, _ := exactFixtureToolNode(t, "text", "not an object")
	out, err := exec.Execute(ctx, text, map[string]any{})
	if err != nil || out["result"] != "not an object" {
		t.Fatalf("text read as %v (%v), want the result wrapper", out, err)
	}

	const list = `[{"n":1,"n":2}]`
	array, _ := exactFixtureToolNode(t, "list", list)
	for name, run := range map[string]context.Context{"an Exact run": ctx, "a legacy run": context.Background()} {
		out, err := exec.Execute(run, array, map[string]any{})
		if err != nil || out["result"] != list {
			t.Fatalf("%s read a list with a repeated key as %v (%v), want the result wrapper of its text", name, out, err)
		}
	}
}

// A context bound to another run than the node's is refused before the
// node runs: the contract is never guessed.
func TestAContextBoundToAnotherRunIsRefusedBeforeTheNodeRuns(t *testing.T) {
	t.Parallel()
	exec := newTestClawExecutor(NewRegistry(), &ir.Workflow{Prompts: map[string]*ir.Prompt{}, Schemas: map[string]*ir.Schema{}})
	ctx, err := store.WithRunValueFormat(context.Background(), store.RunValueFormat{RunID: "run-a", Format: store.ExactValueFormat})
	if err != nil {
		t.Fatal(err)
	}
	node, ran := exactFixtureToolNode(t, "emit", exactFixtureAnswer)
	if _, err := exec.Execute(WithRunID(ctx, "run-b"), node, map[string]any{}); !errors.Is(err, store.ErrValueFormatChanged) {
		t.Fatalf("a node of run-b under run-a's binding ran with %v, want store.ErrValueFormatChanged", err)
	}
	if _, err := os.Stat(ran); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the refused node's command ran (%v)", err)
	}
}

// A node context that names no run — no engine identity, no template
// snapshot — reads the contract from the data binding it carries, which the
// store binds beside an Exact run's format; without one it binds a
// historical run at most, and reads legacy, as a legacy run's node always
// has.
func TestANodeThatNamesNoRunReadsItsContractFromTheDataBinding(t *testing.T) {
	t.Parallel()
	exec := newTestClawExecutor(NewRegistry(), &ir.Workflow{Prompts: map[string]*ir.Prompt{}, Schemas: map[string]*ir.Schema{}})
	node, _ := exactFixtureToolNode(t, "emit", exactFixtureAnswer)

	exact, err := store.WithRunValueFormat(context.Background(), store.RunValueFormat{RunID: "run-exact", Format: store.ExactValueFormat})
	if err != nil {
		t.Fatal(err)
	}
	binding, err := store.CaptureRunDataBinding(store.RunDataHeader{RunID: "run-exact", Format: store.ExactValueFormat, Protocol: store.IncarnationRunData, BirthID: "birth-1"})
	if err != nil {
		t.Fatal(err)
	}
	if exact, err = store.WithRunDataBinding(exact, binding); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Execute(exact, node, map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	requireExactFixture(t, out, "an unnamed Exact run's tool node")

	legacy, err := store.WithRunValueFormat(context.Background(), store.RunValueFormat{RunID: "run-legacy", Format: store.LegacyValueFormat})
	if err != nil {
		t.Fatal(err)
	}
	out, err = exec.Execute(legacy, node, map[string]any{})
	if err != nil {
		t.Fatalf("an unnamed legacy run's node was refused: %v", err)
	}
	requireLegacyFixture(t, out, "an unnamed legacy run's tool node")
}

// exactProbeHooks records the tool inputs the backend's events carry.
type exactProbeHooks struct {
	mu     sync.Mutex
	inputs [][]byte
}

func (h *exactProbeHooks) hooks() EventHooks {
	return EventHooks{OnToolStarted: func(_ string, info LLMToolStartedInfo) {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.inputs = append(h.inputs, append([]byte(nil), info.Input...))
	}}
}

func (h *exactProbeHooks) only(t *testing.T) []byte {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.inputs) != 1 {
		t.Fatalf("the backend reported %d tool_started events, want the probe's one", len(h.inputs))
	}
	return h.inputs[0]
}

func TestExactRunKeepsTheFixtureThroughClawInProcess(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		values delegate.ValueContract
	}{{"exact", delegate.ExactValueContract()}, {"legacy", delegate.ValueContract{}}} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			reg := NewRegistry()
			sc := &scriptedClient{scripts: exactFixtureTurns()}
			reg.Register("test", func(string) (api.APIClient, error) { return sc, nil })
			var probe exactProbeHooks
			b := NewClawBackend(reg, probe.hooks(), RetryPolicy{MaxAttempts: 1})
			res, err := b.Execute(context.Background(), delegate.Task{
				NodeID: "n", Model: "test/test-model", UserPrompt: "go",
				OutputSchema: json.RawMessage(exactFixtureSchema), HasTools: true,
				ToolDefs: []delegate.ToolDef{exactProbeTool(filepath.Join(dir, exactDoubleProbeInput))},
				Values:   tc.values,
			})
			if err != nil {
				t.Fatal(err)
			}
			received, err := os.ReadFile(filepath.Join(dir, exactDoubleProbeInput))
			if err != nil {
				t.Fatal(err)
			}
			if string(received) != exactFixtureToolInput {
				t.Fatalf("the probe received %s, want the model's input %s byte for byte", received, exactFixtureToolInput)
			}
			requireExactToolInput(t, probe.only(t), "the tool_started event's input")
			if !tc.values.Exact() {
				requireLegacyFixture(t, res.Output, "claw's legacy answer")
				return
			}
			requireExactFixture(t, res.Output, "claw's answer")
			if !res.Values.Exact() {
				t.Fatalf("claw's result names the %s contract, want exact", res.Values)
			}
		})
	}
}

// The executor's whole in-process path: the contract derived at Execute
// from the run's bound format, stamped on the task at the seam every task
// crosses, and the structured answer of the forced tool block read under it.
func TestExactRunKeepsTheFixtureThroughTheExecutorOnClaw(t *testing.T) {
	t.Parallel()
	reg := NewRegistry()
	sc := &scriptedClient{scripts: [][]api.StreamEvent{toolUseEvents("tu_1", "structured_output", exactFixtureAnswer, 10, 5)}}
	reg.Register("test", func(string) (api.APIClient, error) { return sc, nil })
	wf := &ir.Workflow{
		Prompts: map[string]*ir.Prompt{},
		Schemas: map[string]*ir.Schema{"fixture": {Name: "fixture", Fields: []*ir.SchemaField{
			{Name: "big", Type: ir.FieldTypeInt}, {Name: "dec", Type: ir.FieldTypeJSON}, {Name: "tool", Type: ir.FieldTypeJSON},
		}}},
	}
	exec := newTestClawExecutor(reg, wf)
	node := &ir.JudgeNode{
		BaseNode:     ir.BaseNode{ID: "judge"},
		LLMFields:    ir.LLMFields{Model: "test/test-model"},
		SchemaFields: ir.SchemaFields{OutputSchema: "fixture"},
	}
	out, err := exec.Execute(exactRunContext(t, "run-exact", store.ExactValueFormat), node, map[string]any{"q": "go"})
	if err != nil {
		t.Fatal(err)
	}
	requireExactFixture(t, out, "the judge's output")

	sc.calls = 0
	out, err = exec.Execute(context.Background(), node, map[string]any{"q": "go"})
	if err != nil {
		t.Fatal(err)
	}
	requireLegacyFixture(t, out, "a legacy run's judge output")
}

// countingBackend stands for a backend whose SDK decodes the answer into
// binary64 (claude_code): it counts the tasks it is handed.
type countingBackend struct{ calls int }

func (c *countingBackend) Execute(context.Context, delegate.Task) (delegate.Result, error) {
	c.calls++
	return delegate.Result{Output: map[string]any{"ok": true}}, nil
}

// claude_code is frozen (ADR-178): an Exact run's task is refused on it,
// typed, before the backend is handed the task.
func TestExactRunOnClaudeCodeIsRefusedBeforeItRuns(t *testing.T) {
	t.Parallel()
	exec := newTestClawExecutor(NewRegistry(), &ir.Workflow{Prompts: map[string]*ir.Prompt{}, Schemas: map[string]*ir.Schema{}})
	cc := &countingBackend{}
	exec.backendRegistry.Register(delegate.BackendClaudeCode, cc)
	node := &ir.AgentNode{
		BaseNode:  ir.BaseNode{ID: "agent"},
		LLMFields: ir.LLMFields{Model: "anthropic/claude-sonnet-4-6", Backend: delegate.BackendClaudeCode},
	}
	_, err := exec.Execute(exactRunContext(t, "run-exact", store.ExactValueFormat), node, map[string]any{"q": "go"})
	var unsupported *delegate.ErrCapabilityUnsupported
	if !errors.As(err, &unsupported) || unsupported.Capability != delegate.CapabilityExactValues || unsupported.Backend != delegate.BackendClaudeCode {
		t.Fatalf("an Exact run on claude_code answered %v, want the typed refusal of %q", err, delegate.CapabilityExactValues)
	}
	if cc.calls != 0 {
		t.Fatalf("claude_code was handed %d Exact tasks", cc.calls)
	}

	if _, err := exec.Execute(context.Background(), node, map[string]any{"q": "go"}); err != nil {
		t.Fatalf("a legacy run on claude_code: %v", err)
	}
	if cc.calls == 0 {
		t.Fatal("a legacy run's task never reached claude_code")
	}
}

// The script host carries a structured frame of an Exact run only when a
// program's binary64 numbers hold it exactly; otherwise the call is refused
// as a result the program must catch. A legacy run's frame crosses as it
// always has.
func TestExactRunRefusesAStructuredFrameTheScriptHostCannotCarry(t *testing.T) {
	t.Parallel()
	report := func(payload string) *GenerationTool {
		return &GenerationTool{Name: "mcp.report", Execute: func(ctx context.Context, _ json.RawMessage) (string, error) {
			if sink, ok := tool.RichResultSinkFrom(ctx); ok {
				sink.Observe(json.RawMessage(payload))
			}
			return "reported", nil
		}}
	}
	call := func(t *testing.T, values delegate.ValueContract, payload string) (string, bool, string) {
		t.Helper()
		ctx := delegate.WithValueContract(context.Background(), values)
		_, dctx := newToolDispatcher(ctx, map[string]*GenerationTool{"mcp.report": report(payload)}, nil, nil, nil, nil, nil)
		srv, err := newScriptToolServer(dctx, "")
		if err != nil {
			t.Fatal(err)
		}
		out, abort := srv.CallTool(programCall(1), "mcp.report", json.RawMessage("{}"))
		if abort != nil {
			t.Fatalf("unexpected abort: %v", abort)
		}
		return out.Text, out.IsError, string(out.Structured)
	}

	text, isErr, structured := call(t, delegate.ExactValueContract(), `{"n":9007199254740993}`)
	if !isErr || structured != "" || !strings.Contains(text, "9007199254740993") || !strings.Contains(text, `tool "mcp.report" ran`) {
		t.Fatalf("an Exact frame past the safe range crossed: text %q, error %t, structured %q", text, isErr, structured)
	}
	if text, isErr, _ := call(t, delegate.ExactValueContract(), `{"d":1.10}`); !isErr || !strings.Contains(text, "1.10") {
		t.Fatalf("an Exact frame holding the lexeme 1.10 crossed: %q %t", text, isErr)
	}
	if _, isErr, structured := call(t, delegate.ExactValueContract(), `{"n":42,"d":0.5,"s":"x"}`); isErr || structured != `{"n":42,"d":0.5,"s":"x"}` {
		t.Fatalf("an Exact frame a program holds exactly was refused: %t %q", isErr, structured)
	}
	if _, isErr, structured := call(t, delegate.ValueContract{}, `{"n":9007199254740993}`); isErr || structured != `{"n":9007199254740993}` {
		t.Fatalf("a legacy frame moved: %t %q", isErr, structured)
	}
}
