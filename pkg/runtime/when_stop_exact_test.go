//go:build iterion_exact

package runtime

import (
	"context"
	"testing"

	"github.com/iterion-cloud/iterion/internal/enginefixture"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// The tests of this file hold the process-wide exact-births grant: none calls
// t.Parallel (storetest.GrantExactBirths).

const whenStopForeachBot = `schema plan:
  items: string
agent plan:
  model: "m"
  output: plan
agent proc:
  model: "m"
agent exit:
  model: "m"
workflow w:
  worktree: none
  sandbox: none
  entry: plan
  plan -> proc
  proc -> proc as foreach scan(item in "{{outputs.plan.items}}")
  proc -> exit
  exit -> done
`

// TestWhenStopAtAForeachCollectionIsTheStop: an Exact run decodes a foreach
// collection given as JSON text at each attempted crossing, under the run's
// context. A stop at the body's completion lands in that decoding: it is the
// stop, recorded with its own outcome at the body — never EXPRESSION_FAILED,
// the code of a collection the exact contract refuses.
func TestWhenStopAtAForeachCollectionIsTheStop(t *testing.T) {
	for _, stop := range runStops {
		t.Run(stop.name, func(t *testing.T) {
			wf := enginefixture.CompileBotText(t, whenStopForeachBot)
			s := exactCountingStore(t)
			runs := &nodeRuns{}
			x := countedStub(runs, map[string]map[string]any{"plan": {"items": `["a", "b", "c"]`}}, "plan", "proc", "exit")
			ctx, fire := stop.start(context.Background())
			opts := append(numericContractOptions(t), WithOnNodeFinished(stopOnceAt("proc", fire)))
			err := New(wf, s, x, opts...).Run(ctx, "foreach", nil)
			r := requireStopAt(t, s, "foreach", stop, "proc", err)
			requireBornExact(t, r)
			if runs.of("proc") != 1 || runs.of("exit") != 0 {
				t.Fatalf("after the stop: proc ran %d, exit ran %d; want proc once, exit never", runs.of("proc"), runs.of("exit"))
			}
			if r.Checkpoint.LoopCounters[foreachCounterKey("scan")] != 0 {
				t.Fatalf("the stopped crossing advanced the foreach: %v", r.Checkpoint.LoopCounters)
			}
			bound, _, err := store.ObserveRun(context.Background(), s, "foreach")
			if err != nil {
				t.Fatal(err)
			}
			if err := New(wf, s, x, numericContractOptions(t)...).Resume(bound, "foreach", nil); err != nil {
				t.Fatal(err)
			}
			if runs.of("proc") != 3 || runs.of("exit") != 1 {
				t.Fatalf("resume: proc=%d exit=%d, want one call per item and one exit", runs.of("proc"), runs.of("exit"))
			}
		})
	}
}
