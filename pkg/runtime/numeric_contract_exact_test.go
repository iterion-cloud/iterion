//go:build iterion_exact

package runtime

import (
	"encoding/json"
	"testing"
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
