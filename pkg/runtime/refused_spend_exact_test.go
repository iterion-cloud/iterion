//go:build iterion_exact

package runtime

import "testing"

// The tests of this file hold the process-wide exact-births grant: none calls
// t.Parallel (storetest.GrantExactBirths).

// An Exact run decodes a tool node's stdout keeping each number's lexeme
// (ADR-181): the real executor hands the budget json.Number("-5000"),
// json.Number("1e300") — and json.Number("1e400"), which a legacy run's
// float64 reading cannot even decode. Each is refused, and the run ends as a
// failing node ends it.
func TestRealExecutorExactRunEndsOnARefusedSpendLexeme(t *testing.T) {
	for _, stdout := range []string{`{"_tokens": -5000}`, `{"_tokens": 1e300}`, `{"_tokens": 1e400}`} {
		t.Run(stdout, func(t *testing.T) {
			got, err := runRealToolNode(t, exactCountingStore(t), "printf '%s' '"+stdout+"'")
			requireBornExact(t, got.run)
			requireEndedOnRefusedSpend(t, err, got)
		})
	}
}
