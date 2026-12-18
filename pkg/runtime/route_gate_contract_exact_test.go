//go:build iterion_exact

package runtime

import (
	"slices"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
)

// The tests of this file hold the process-wide exact-births grant: none calls
// t.Parallel (storetest.GrantExactBirths).

// An Exact run's route gate decides under the run's contract: its vars read
// n's text as the json.Number 9007199254740993, the engine pushes them with
// the exact contract (pushExecutorVars), and its dispatch, its admission and
// the walk over its executor's view all take `past` — 9007199254740993 >
// 9007199254740992 — and drop `at_most`. Pushed without the contract, the
// legacy mode cannot compare the json.Number: dispatch reads both gates as
// inactive, and the walk keeps both.
func TestAnExactRunsRouteGateDecidesUnderItsContract(t *testing.T) {
	run, exec := runRouteGate(t, exactCountingStore(t), "route-gate-exact")
	requireBornExact(t, run)
	dispatch, walk, ran := exec.routesAt("pick")
	if !ran {
		t.Fatal("fixture: pick never ran")
	}
	if !slices.Equal(dispatch, []string{delegate.BackendCodex}) {
		t.Errorf("the Exact run's dispatch chain leaves claude_code for %v, want [codex]: 9007199254740993 > 9007199254740992 under the exact contract", dispatch)
	}
	if !slices.Equal(walk, []string{"past"}) {
		t.Errorf("the walk over the Exact run's view keeps %v, want [past]: the view carries the contract its vars were read under", walk)
	}
}

// An Exact run of the same bot is SERVED by the route its gate keeps: the
// engine pushes n = 9007199254740993 with the exact contract
// (pushExecutorVars), the node's claude_code route refuses the Exact task
// typed, and the dispatch walks the chain its gates build in the run's mode —
// `past` (codex) serves the node, `at_most` (claw) never does.
func TestAnExactRunIsServedByTheRouteItsGateKeepsUnderItsContract(t *testing.T) {
	run, atMost, past := runRouteGateServed(t, exactCountingStore(t), "route-gate-served-exact")
	requireBornExact(t, run)
	if atMost.Calls() != 0 || past.Calls() != 1 {
		t.Errorf("an Exact run's node was handed to `at_most` (claw) %d time(s) and to `past` (codex) %d time(s), want 0 and 1: 9007199254740993 > 9007199254740992 under the exact contract", atMost.Calls(), past.Calls())
	}
}
