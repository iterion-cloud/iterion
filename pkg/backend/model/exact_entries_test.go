package model

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"sort"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// The entries the runtime calls beside Execute (ADR-181 P9b): a review
// gate's companion, an interaction model's answers and an output-correction
// round read their answer under the run's value contract, as Execute does.
// Each witness runs the entry the way the runtime calls it — the run's bound
// context, no contract on it — over the real claw generation on a scripted
// model, in an Exact run and in a legacy run.

// walkerRunContext is the context shape the runtime hands a review gate's
// companion and an interaction model: its walker context, not a node's
// execContext, so no engine identity (WithRunID) and no template snapshot
// name the run; the run's format is bound, and so is the data binding the
// store binds beside it.
func walkerRunContext(t *testing.T, runID string, format store.ValueFormat) context.Context {
	t.Helper()
	ctx, err := store.WithRunValueFormat(context.Background(), store.RunValueFormat{RunID: runID, Format: format})
	if err != nil {
		t.Fatal(err)
	}
	binding, err := store.CaptureRunDataBinding(store.RunDataHeader{RunID: runID, Format: format, Protocol: store.IncarnationRunData, BirthID: "birth-" + runID})
	if err != nil {
		t.Fatal(err)
	}
	if ctx, err = store.WithRunDataBinding(ctx, binding); err != nil {
		t.Fatal(err)
	}
	return ctx
}

// fixtureEntryWorkflow declares the fixture's fields as a node schema.
func fixtureEntryWorkflow() *ir.Workflow {
	return &ir.Workflow{
		Prompts: map[string]*ir.Prompt{},
		Schemas: map[string]*ir.Schema{"fixture": {Name: "fixture", Fields: []*ir.SchemaField{
			{Name: "big", Type: ir.FieldTypeInt}, {Name: "dec", Type: ir.FieldTypeJSON}, {Name: "tool", Type: ir.FieldTypeJSON},
		}}},
	}
}

// fixtureAnsweringExecutor is an executor whose model answers the fixture
// through the structured-output tool.
func fixtureAnsweringExecutor() *ClawExecutor {
	reg := NewRegistry()
	sc := &scriptedClient{scripts: [][]api.StreamEvent{toolUseEvents("tu_1", "structured_output", exactFixtureAnswer, 10, 5)}}
	reg.Register("test", func(string) (api.APIClient, error) { return sc, nil })
	return newTestClawExecutor(reg, fixtureEntryWorkflow())
}

func TestTheReviewCompanionReadsAnExactRunsAnswerExactly(t *testing.T) {
	t.Parallel()
	node := &ir.HumanNode{BaseNode: ir.BaseNode{ID: "review"}, Model: "test/test-model", SchemaFields: ir.SchemaFields{OutputSchema: "fixture"}}

	out, err := fixtureAnsweringExecutor().ExecuteReviewCompanion(walkerRunContext(t, "run-exact", store.ExactValueFormat), node, "sys", "go")
	if err != nil {
		t.Fatal(err)
	}
	requireExactFixture(t, out, "an Exact run's review companion")

	out, err = fixtureAnsweringExecutor().ExecuteReviewCompanion(walkerRunContext(t, "run-legacy", store.LegacyValueFormat), node, "sys", "go")
	if err != nil {
		t.Fatal(err)
	}
	requireLegacyFixture(t, out, "a legacy run's review companion")
}

func TestTheInteractionModelReadsAnExactRunsAnswersExactly(t *testing.T) {
	t.Parallel()
	asked := &ErrNeedsInteraction{NodeID: "ask", Questions: map[string]any{"big": "the id?", "dec": "the rate?", "tool": "the call?"}}
	fields := ir.InteractionFields{Interaction: ir.InteractionLLM, InteractionModel: "test/test-model"}

	answers, _, _, err := fixtureAnsweringExecutor().ExecuteHumanLLMForInteraction(walkerRunContext(t, "run-exact", store.ExactValueFormat), "ask", asked, fields)
	if err != nil {
		t.Fatal(err)
	}
	requireExactFixture(t, answers, "an Exact run's interaction answers")

	answers, _, _, err = fixtureAnsweringExecutor().ExecuteHumanLLMForInteraction(walkerRunContext(t, "run-legacy", store.LegacyValueFormat), "ask", asked, fields)
	if err != nil {
		t.Fatal(err)
	}
	requireLegacyFixture(t, answers, "a legacy run's interaction answers")
}

// A correction round's candidate is read under the contract the failed
// execution read its first answer under. The round's own context is the
// owner's — the run's bound context, its ownership and the handle — and
// carries no contract.
func TestACorrectionRoundReadsAnExactRunsCandidateExactly(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		format store.ValueFormat
		check  func(*testing.T, map[string]any, string)
	}{
		{"exact", store.ExactValueFormat, requireExactFixture},
		{"legacy", store.LegacyValueFormat, requireLegacyFixture},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mock := newMockClient(
				toolUseEvents("first", "structured_output", `{"verdict":true,"big":9007199254740993,"dec":1.10,"tool":{"input":{"n":9007199254740993,"d":1.10}}}`, 50, 20),
				toolUseEvents("second", "structured_output", `{"verdict":true,"reason":"yes","big":9007199254740993,"dec":1.10,"tool":{"input":{"n":9007199254740993,"d":1.10}}}`, 30, 10),
			)
			registry := NewRegistry()
			registry.Register("test", func(string) (api.APIClient, error) { return mock, nil })
			e := newTestClawExecutor(registry, verdictWorkflow())
			node := verdictJudge("")

			bound := exactRunContext(t, "producer-run", tc.format)
			owned := WithOutputCorrectionOwnership(bound, OutputCorrectionOwnership{Protocol: OutputCorrectionProtocol, Authority: store.RunExecutionAuthority{RunID: "producer-run", Epoch: "original-epoch"}})
			failure, round := requireProducerFailure(t, e, owned, node)
			tc.check(t, failure.Output(), "the failed first answer")

			out, _, err := e.CorrectOutputWithUsage(round, node, failure.Output(), failure.validation)
			if err != nil {
				t.Fatal(err)
			}
			if out["reason"] != "yes" {
				t.Fatalf("the round answered %v, want the scripted candidate", out)
			}
			tc.check(t, out, "the correction round's candidate")
		})
	}
}

// The class guard of the derivation: every exported ClawExecutor method
// that takes a context — what the runtime calls — derives the run's value
// contract first (withNodeValueContract), or is named here with what it
// reads instead. A new entry that reaches a backend or a generation is red
// here until it derives the contract.
func TestEveryExecutorEntryDerivesTheValueContract(t *testing.T) {
	t.Parallel()
	notDeriving := map[string]string{
		"Compact":                 "trims a claw session's transcript, reads no value",
		"PackSession":             "packs a session blob, reads no value",
		"UnpackSession":           "unpacks a session blob, reads no value",
		"HasSession":              "probes a session, reads no value",
		"MCPHealthCheck":          "pings MCP servers, reads no value",
		"CorrectOutput":           "CorrectOutputWithUsage's wrapper",
		"CorrectOutputWithUsage":  "a round runs under the contract its handle froze (runSchemaCorrectionRound)",
		"FinalizeCorrectedOutput": "settles a corrected output's session facts, reads no value",
	}
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	seen := map[string]bool{}
	var offenders []string
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv == nil || !fn.Name.IsExported() || !receivesClawExecutor(fn) || !takesContext(fn) {
				continue
			}
			seen[fn.Name.Name] = true
			if _, named := notDeriving[fn.Name.Name]; named {
				continue
			}
			if !callsIdent(fn.Body, "withNodeValueContract") {
				offenders = append(offenders, name+": (*ClawExecutor)."+fn.Name.Name)
			}
		}
	}
	sort.Strings(offenders)
	for _, o := range offenders {
		t.Errorf("%s takes a context and does not derive the run's value contract (withNodeValueContract)", o)
	}
	for name := range notDeriving {
		if !seen[name] {
			t.Errorf("(*ClawExecutor).%s is named as reading no value but no such entry takes a context: drop the stale line", name)
		}
	}
	if !seen["Execute"] || !seen["ExecuteReviewCompanion"] || !seen["ExecuteHumanLLMForInteraction"] {
		t.Fatalf("the walk missed an entry it must see: %v", seen)
	}
}

func receivesClawExecutor(fn *ast.FuncDecl) bool {
	star, ok := fn.Recv.List[0].Type.(*ast.StarExpr)
	if !ok {
		return false
	}
	id, ok := star.X.(*ast.Ident)
	return ok && id.Name == "ClawExecutor"
}

func takesContext(fn *ast.FuncDecl) bool {
	for _, field := range fn.Type.Params.List {
		if sel, ok := field.Type.(*ast.SelectorExpr); ok && sel.Sel.Name == "Context" {
			if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "context" {
				return true
			}
		}
	}
	return false
}

func callsIdent(body *ast.BlockStmt, name string) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok {
			if id, ok := call.Fun.(*ast.Ident); ok && id.Name == name {
				found = true
			}
		}
		return !found
	})
	return found
}
