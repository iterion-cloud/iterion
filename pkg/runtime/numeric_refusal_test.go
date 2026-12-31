package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/enginefixture"
	"github.com/iterion-cloud/iterion/pkg/dsl/expr"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
)

// The refusals of an Exact run's numeric contract fail the crossing that
// would decide on them: never an edge whose `when` reads false, a loop priced
// unscaled, or a foreach read as empty.

// refusalEdgeBot branches on its source's output `n`: the `when` edge first,
// the `else` beside it.
const refusalEdgeBot = `schema num:
  n: json

agent above:
  model: "m"
  input: num
  output: num

agent below:
  model: "m"
  input: num
  output: num

compute start:
  output: num
  expr:
    n: "1"

workflow w:
  worktree: none
  sandbox: none
  entry: start
  start -> above when "%s"
  start -> below else
  above -> done
  below -> done
`

// refusalLoopBot re-enters its probe while a `when` holds.
const refusalLoopBot = `schema num:
  n: json

compute probe:
  output: num
  expr:
    n: "1"

workflow w:
  worktree: none
  sandbox: none
  entry: probe
  probe -> probe when "%s" as again(5)
  probe -> done
`

// legacyOutput is a node output holding field's number as a legacy run
// holds it: decoded through encoding/json, a float64.
func legacyOutput(t *testing.T, field string, n json.Number) map[string]any {
	t.Helper()
	f, err := n.Float64()
	if err != nil {
		t.Fatal(err)
	}
	return map[string]any{field: f}
}

// selectUnder evaluates fromNodeID's edges with output under the contract.
func selectUnder(t *testing.T, e *Engine, exact bool, fromNodeID string, output map[string]any, prepare func(*runState)) (string, error) {
	t.Helper()
	rs := e.newRunState("r", nil)
	rs.ctx = context.Background()
	rs.values = valueContract{exact: exact}
	if prepare != nil {
		prepare(rs)
	}
	edge, err := e.evaluateEdgesWithLoopsRS(fromNodeID, "main", output, rs)
	if edge == nil {
		return "", err
	}
	return edge.To, err
}

// requireExpressionRefusal fails unless err is the selection's
// EXPRESSION_FAILED carrying target in its chain.
func requireExpressionRefusal(t *testing.T, what string, err, target error) {
	t.Helper()
	var re *RuntimeError
	if !errors.As(err, &re) || re.Code != ErrCodeExpressionFailed || !errors.Is(err, target) {
		t.Fatalf("%s: selection error = %v, want an %s RuntimeError carrying %v", what, err, ErrCodeExpressionFailed, target)
	}
}

// TestExactWhenRefusalFailsTheSelection: a `when` whose arithmetic the exact
// contract refuses — an operand binary64 does not hold (0.8), a result it
// does not hold (2^53-1 + 0.5) — fails the selection, typed, and never
// hands the crossing to the `else` beside it. A legacy run computes the
// expression as it always has, and an exact one computes what stays exact.
func TestExactWhenRefusalFailsTheSelection(t *testing.T) {
	for _, tc := range []struct {
		when   string
		n      json.Number
		legacy string
	}{
		{"n * 0.8 > 5", "10", "above"},
		{"n + 0.5 > 9007199254740991.5", "9007199254740991", "below"},
	} {
		e := New(enginefixture.CompileBotText(t, fmt.Sprintf(refusalEdgeBot, tc.when)), nil, nil, WithLogger(iterlog.Nop()))
		if to, err := selectUnder(t, e, false, "start", legacyOutput(t, "n", tc.n), nil); err != nil || to != tc.legacy {
			t.Fatalf("legacy %q with n=%s took %q, %v; want %q", tc.when, tc.n, to, err, tc.legacy)
		}
		to, err := selectUnder(t, e, true, "start", map[string]any{"n": tc.n}, nil)
		if to != "" {
			t.Fatalf("exact %q with n=%s took %q (%v), want the selection refused", tc.when, tc.n, to, err)
		}
		requireExpressionRefusal(t, "exact "+tc.when, err, expr.ErrInexactArithmetic)
	}
	for _, when := range []string{"n * 4 > 25", "n * 0.5 > 4"} {
		e := New(enginefixture.CompileBotText(t, fmt.Sprintf(refusalEdgeBot, when)), nil, nil, WithLogger(iterlog.Nop()))
		if to, err := selectUnder(t, e, true, "start", map[string]any{"n": json.Number("10")}, nil); err != nil || to != "above" {
			t.Fatalf("exact %q with n=10 took %q, %v; want above", when, to, err)
		}
	}
}

// TestExactWhenRefusalFailsALoopCrossing: a loop back-edge whose `when` the
// exact contract refuses does not exit its loop by the bare edge beside it.
func TestExactWhenRefusalFailsALoopCrossing(t *testing.T) {
	e := New(enginefixture.CompileBotText(t, fmt.Sprintf(refusalLoopBot, "n * 0.8 > 5")), nil, nil, WithLogger(iterlog.Nop()))
	if to, err := selectUnder(t, e, false, "probe", legacyOutput(t, "n", "10"), nil); err != nil || to != "probe" {
		t.Fatalf("legacy loop crossing took %q, %v; want probe", to, err)
	}
	to, err := selectUnder(t, e, true, "probe", map[string]any{"n": json.Number("10")}, nil)
	if to != "" {
		t.Fatalf("exact loop crossing took %q (%v), want it refused", to, err)
	}
	requireExpressionRefusal(t, "exact loop `when`", err, expr.ErrInexactArithmetic)
}

// TestExactSizedByRefusalFailsTheCrossingItPrices: a loop's work signal the
// exact contract refuses fails the crossing the guard prices with it, where
// it would otherwise price that crossing unscaled.
func TestExactSizedByRefusalFailsTheCrossingItPrices(t *testing.T) {
	wf := enginefixture.CompileBotText(t, strings.ReplaceAll(reaskProbeBot, "%SIZED_BY%", ` sized_by "outputs.probe.pending * 0.8"`))
	e := New(wf, nil, nil, WithLogger(iterlog.Nop()))
	marked := func(output map[string]any) func(*runState) {
		return func(rs *runState) {
			rs.budget = newSharedBudget(wf.Budget, e.logger)
			rs.outputs["probe"] = output
			e.markLoopBudget(rs, "reask")
			rs.budget.RecordUsage(spendOf(2_000, 0))
		}
	}
	legacy := legacyOutput(t, "pending", "10")
	if to, err := selectUnder(t, e, false, "probe", legacy, marked(legacy)); err != nil || to != "probe" {
		t.Fatalf("legacy crossing took %q, %v; want probe", to, err)
	}
	exact := map[string]any{"pending": json.Number("10")}
	to, err := selectUnder(t, e, true, "probe", exact, marked(exact))
	if to != "" {
		t.Fatalf("exact crossing took %q (%v), want it refused", to, err)
	}
	requireExpressionRefusal(t, "exact sized_by", err, expr.ErrInexactArithmetic)
}

// TestExactForeachRefusalFailsTheBackEdge: a foreach collection whose JSON
// text the exact contract refuses fails the back-edge's crossing, typed,
// where reading it as empty would exit the foreach after one pass.
func TestExactForeachRefusalFailsTheBackEdge(t *testing.T) {
	e := New(foreachWorkflow(), nil, nil, WithLogger(iterlog.Nop()))
	items := func(rs *runState) {
		rs.outputs["entry"] = map[string]any{"items": `[{"id":"a","id":"b"},{"id":"c"}]`}
	}
	if to, err := selectUnder(t, e, false, "proc", map[string]any{}, items); err != nil || to != "proc" {
		t.Fatalf("legacy foreach crossing took %q, %v; want proc, the next element", to, err)
	}
	to, err := selectUnder(t, e, true, "proc", map[string]any{}, items)
	if to != "" {
		t.Fatalf("exact foreach crossing took %q (%v), want it refused", to, err)
	}
	requireExpressionRefusal(t, "exact foreach", err, ErrExactValueRefused)
}

// TestExactComputeRefusalFailsTheNode: a compute expression whose arithmetic
// the exact contract refuses fails its node with EXPRESSION_FAILED; a legacy
// run computes it through binary64, and an exact one computes what stays
// exact, as the decimal lexeme of its result.
func TestExactComputeRefusalFailsTheNode(t *testing.T) {
	const bot = `vars:
  x: json

schema num:
  n: json

compute start:
  output: num
  expr:
    n: "%s"

workflow w:
  worktree: none
  sandbox: none
  entry: start
  start -> done
`
	compute := func(src string, exact bool, x any) (map[string]any, error) {
		wf := enginefixture.CompileBotText(t, fmt.Sprintf(bot, src))
		e := New(wf, nil, nil, WithLogger(iterlog.Nop()))
		rs := e.newRunState("r", nil)
		rs.ctx = context.Background()
		rs.values = valueContract{exact: exact}
		rs.vars = map[string]any{"x": x}
		return e.computeOutput(rs.ctx, rs, "start", wf.Nodes["start"].(*ir.ComputeNode), rs.scope())
	}
	if out, err := compute("vars.x * 0.8", false, float64(10)); err != nil || out["n"] != float64(8) {
		t.Fatalf("legacy compute = %v, %v; want 8", out, err)
	}
	_, err := compute("vars.x * 0.8", true, json.Number("10"))
	var re *RuntimeError
	if !errors.As(err, &re) || re.Code != ErrCodeExpressionFailed || !strings.Contains(err.Error(), expr.ErrInexactArithmetic.Error()) {
		t.Fatalf("exact compute = %v, want EXPRESSION_FAILED on the inexact arithmetic", err)
	}
	if out, err := compute("vars.x * 0.5", true, json.Number("10")); err != nil || out["n"] != json.Number("5") {
		t.Fatalf("exact compute = %#v, %v; want the lexeme 5", out, err)
	}
}
