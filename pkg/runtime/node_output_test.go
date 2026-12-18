package runtime

import (
	"encoding/json"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/backend/cost"
)

// `cost.Annotate` writes `_cost_usd` only when a price was resolved, and its
// doc is explicit that a zero there means "no cost data", never "free" — so a
// zero out of extractUsage is "unknown", and SharedBudget.RecordUsage is what
// keeps it out of the enforced axis.
func TestExtractUsage_ZeroCostMeansUnknown(t *testing.T) {
	tests := []struct {
		name       string
		output     map[string]any
		wantTokens int
		wantCost   float64
	}{
		{
			name:       "priced call",
			output:     map[string]any{"_tokens": 1200, "_model": "claude-opus-5", "_cost_usd": 0.42},
			wantTokens: 1200, wantCost: 0.42,
		},
		{
			name:       "tokens but no price for the model",
			output:     map[string]any{"_tokens": 1200, "_model": "gpt-5.6-sol"},
			wantTokens: 1200, wantCost: 0,
		},
		{
			name:       "explicit zero is still unknown, not free",
			output:     map[string]any{"_tokens": 1200, "_cost_usd": 0.0},
			wantTokens: 1200, wantCost: 0,
		},
		{
			name:       "node that made no LLM call",
			output:     map[string]any{"status": "ok"},
			wantTokens: 0, wantCost: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tokens, cost := extractUsage(tt.output)
			if tokens != tt.wantTokens {
				t.Errorf("tokens = %d, want %d", tokens, tt.wantTokens)
			}
			if cost != tt.wantCost {
				t.Errorf("cost = %v, want %v", cost, tt.wantCost)
			}
		})
	}
}

// An Exact run's output holds the spend it decoded as json.Number lexemes —
// a sandboxed node's result, a tool node's stdout, a resumed checkpoint —
// and that spend is the run's all the same: read as the float64 a legacy run
// holds is read, never as zero.
func TestExtractUsage_ReadsAnExactRunsDecodedSpend(t *testing.T) {
	for _, tc := range []struct {
		name       string
		output     map[string]any
		wantTokens int
		wantCost   float64
	}{
		{"integral lexemes", map[string]any{"_tokens": json.Number("1200"), "_cost_usd": json.Number("0.42")}, 1200, 0.42},
		{"a fractional token count truncates as a float64 does", map[string]any{"_tokens": json.Number("1200.9")}, 1200, 0},
		{"an integral cost", map[string]any{"_cost_usd": json.Number("3")}, 0, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tokens, cost := extractUsage(tc.output)
			if tokens != tc.wantTokens || cost != tc.wantCost {
				t.Errorf("extractUsage = (%d, %v), want (%d, %v)", tokens, cost, tc.wantTokens, tc.wantCost)
			}
		})
	}
}

// An Exact run's decoded output holds `_usage_unreported_calls` as a
// json.Number lexeme, where a legacy run's holds an int or float64: the
// count is the run's all the same, so its usage_unreported advisory and the
// budget's lower-bound marker see the calls whose usage went unreported.
func TestExtractSpend_ReadsAnExactRunsUnreportedCalls(t *testing.T) {
	for _, tc := range []struct {
		name   string
		output map[string]any
		want   int
	}{
		{"legacy int", map[string]any{cost.UnreportedCallsKey: 2}, 2},
		{"legacy float64", map[string]any{cost.UnreportedCallsKey: float64(2)}, 2},
		{"exact integer lexeme", map[string]any{cost.UnreportedCallsKey: json.Number("2")}, 2},
		{"exact decimal lexeme truncates as the float64 does", map[string]any{cost.UnreportedCallsKey: json.Number("2.9")}, 2},
		{"exact exponent lexeme", map[string]any{cost.UnreportedCallsKey: json.Number("1e3")}, 1000},
		{"exact zero is no unreported call", map[string]any{cost.UnreportedCallsKey: json.Number("0")}, 0},
		{"exact negative floors at zero", map[string]any{cost.UnreportedCallsKey: json.Number("-3")}, 0},
		{"exact value past the bound clamps as the float64 does", map[string]any{cost.UnreportedCallsKey: json.Number("1e30")}, 1 << 30},
		{"exact non-number lexeme reads as absent", map[string]any{cost.UnreportedCallsKey: json.Number("many")}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := extractSpend(tc.output).unreportedCalls; got != tc.want {
				t.Errorf("extractSpend(...).unreportedCalls = %d, want %d", got, tc.want)
			}
		})
	}
}
