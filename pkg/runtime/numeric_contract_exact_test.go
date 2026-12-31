//go:build iterion_exact

package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"testing"

	"github.com/iterion-cloud/iterion/internal/enginefixture"
	"github.com/iterion-cloud/iterion/pkg/dsl/expr"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// The tests of this file hold the process-wide exact-births grant: none calls
// t.Parallel (storetest.GrantExactBirths).

// TestExactRunKeepsEveryNumberExact is the runtime numeric contract of an
// Exact run (ADR-181 P9) on the filesystem store: numericContractBot, born
// Exact × Incarnation, reads 2^53+1 from its launch text without rounding
// it. The branch `n > 9007199254740992` takes `above`, and the lexeme
// 9007199254740993 crosses the agent's input, the loop, the child's round
// trip, the paused checkpoint the store holds, the answer and the resume
// that rebuilds the vars, to the last compute.
func TestExactRunKeepsEveryNumberExact(t *testing.T) {
	s := exactCountingStore(t)
	tr := runNumericContract(t, s, "numeric-exact", numericContractOptions(t))
	requireBornExact(t, tr.paused)
	const lexeme = json.Number("9007199254740993")
	if _, ok := tr.agentInput["below"]; ok {
		t.Fatalf("the Exact run took the edge `below`, want `above`: 9007199254740993 > 9007199254740992")
	}
	if got := tr.agentInput["above"]["n"]; got != lexeme {
		t.Fatalf("above's input n = %T(%v), want the lexeme %s", got, got, lexeme)
	}
	if got := tr.finished["spin"]["n"]; got != lexeme {
		t.Fatalf("the loop finished with n = %T(%v), want the lexeme %s", got, got, lexeme)
	}
	if got := tr.child["n"]; got != lexeme {
		t.Fatalf("the child returned n = %T(%v), want the lexeme %s", got, got, lexeme)
	}
	if got := tr.paused.Checkpoint.Outputs["child"]["n"]; got != lexeme {
		t.Fatalf("the paused checkpoint holds child.n = %T(%v), want the lexeme %s", got, got, lexeme)
	}
	want := map[string]any{"n": lexeme, "m": lexeme, "v": lexeme, "above": true}
	for k, w := range want {
		if got := tr.finished["finish"][k]; got != w {
			t.Errorf("after the resume, finish.%s = %T(%v), want %T(%v)", k, got, got, w, w)
		}
	}
}

// inexactWhenBot branches on a var's number with arithmetic an Exact run
// cannot keep exact: 0.8 is no binary64 value.
const inexactWhenBot = `vars:
  cfg: json

schema num:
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
    n: "vars.cfg.n"

workflow w:
  worktree: none
  sandbox: none
  entry: start
  start -> above when "n * 0.8 > 5" with { n: "{{outputs.start.n}}" }
  start -> below else with { n: "{{outputs.start.n}}" }
  above -> done
  below -> done
`

// runInexactWhen launches inexactWhenBot on s and returns the run's stored
// status, the agents it reached and its error.
func runInexactWhen(t *testing.T, s store.RunStore, runID string) (store.RunStatus, []string, error) {
	t.Helper()
	wf := enginefixture.CompileBotText(t, inexactWhenBot)
	exec := newStubExecutor()
	var mu sync.Mutex
	var reached []string
	for _, id := range []string{"above", "below"} {
		exec.on(id, func(in map[string]any) (map[string]any, error) {
			mu.Lock()
			defer mu.Unlock()
			reached = append(reached, id)
			return map[string]any{"n": in["n"]}, nil
		})
	}
	runErr := New(wf, s, exec, numericContractOptions(t)...).Run(context.Background(), runID, map[string]any{"cfg": `{"n": 10}`})
	_, run, err := store.ObserveRun(context.Background(), s, runID)
	if err != nil {
		t.Fatalf("read run %s: %v", runID, err)
	}
	if runID == "inexact-when-exact" {
		requireBornExact(t, run)
	}
	mu.Lock()
	defer mu.Unlock()
	return run.Status, slices.Clone(reached), runErr
}

// TestExactRunFailsOnAWhenItCannotComputeExactly: an Exact run whose `when`
// arithmetic cannot stay exact fails at that crossing with the typed refusal
// and reaches neither branch; the legacy run of the same bot computes the
// `when` through binary64 and takes `above` (10 * 0.8 > 5).
func TestExactRunFailsOnAWhenItCannotComputeExactly(t *testing.T) {
	status, reached, err := runInexactWhen(t, tmpStore(t), "inexact-when-legacy")
	if err != nil || status != store.RunStatusFinished || !slices.Equal(reached, []string{"above"}) {
		t.Fatalf("legacy run: err=%v status=%s reached=%v; want finished through above", err, status, reached)
	}
	status, reached, err = runInexactWhen(t, exactCountingStore(t), "inexact-when-exact")
	if len(reached) != 0 {
		t.Fatalf("the Exact run reached %v, want no branch: its `when` cannot be computed exactly", reached)
	}
	if !errors.Is(err, expr.ErrInexactArithmetic) || (status != store.RunStatusFailed && status != store.RunStatusFailedResumable) {
		t.Fatalf("the Exact run: err=%v status=%s; want a failure carrying expr.ErrInexactArithmetic", err, status)
	}
}
