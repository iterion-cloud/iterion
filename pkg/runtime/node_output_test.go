package runtime

import (
	"encoding/json"
	"math"
	"strconv"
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
			tokens, cost, err := extractUsage(tt.output)
			if err != nil {
				t.Fatalf("extractUsage: %v", err)
			}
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
			tokens, cost, err := extractUsage(tc.output)
			if err != nil {
				t.Fatalf("extractUsage: %v", err)
			}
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
		{"exact overflow lexeme clamps at the bound", map[string]any{cost.UnreportedCallsKey: json.Number("1e309")}, 1 << 30},
		{"exact far overflow lexeme clamps at the bound", map[string]any{cost.UnreportedCallsKey: json.Number("1e400")}, 1 << 30},
		{"exact negative overflow lexeme floors at zero", map[string]any{cost.UnreportedCallsKey: json.Number("-1e400")}, 0},
		{"exact underflow lexeme floors at zero", map[string]any{cost.UnreportedCallsKey: json.Number("1e-400")}, 0},
		{"legacy float64 overflow clamps at the bound", map[string]any{cost.UnreportedCallsKey: math.Inf(1)}, 1 << 30},
		{"legacy float64 negative overflow floors at zero", map[string]any{cost.UnreportedCallsKey: math.Inf(-1)}, 0},
		{"exact non-number lexeme reads as absent", map[string]any{cost.UnreportedCallsKey: json.Number("many")}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spend, err := extractSpend(tc.output)
			if err != nil {
				t.Fatalf("extractSpend: %v", err)
			}
			if got := spend.unreportedCalls; got != tc.want {
				t.Errorf("extractSpend(...).unreportedCalls = %d, want %d", got, tc.want)
			}
		})
	}
}

// The shared numeric readers read a legacy run's Go-native number and an
// Exact run's json.Number lexeme the same way: as the number a legacy decode
// of the same value gives, fractional token counts truncating.
func TestNumericFloat_ReadsLegacyAndExactNumbers(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value any
		want  float64
		ok    bool
	}{
		{"legacy float64", float64(1.25), 1.25, true},
		{"legacy int", 3, 3, true},
		{"legacy int64", int64(4), 4, true},
		{"exact decimal lexeme", json.Number("1.2500"), 1.25, true},
		{"exact integral lexeme", json.Number("3"), 3, true},
		{"exact exponent lexeme", json.Number("1e3"), 1000, true},
		{"exact non-number lexeme", json.Number("many"), 0, false},
		{"string is not a number", "1.25", 0, false},
		{"overflowing lexeme is refused", json.Number("1e309"), 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := NumericFloat(tc.value)
			if got != tc.want || ok != tc.ok {
				t.Errorf("NumericFloat(%#v) = (%v, %v), want (%v, %v)", tc.value, got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestNumericInt_ReadsLegacyAndExactNumbers(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value any
		want  int
		ok    bool
	}{
		{"legacy int", 1200, 1200, true},
		{"legacy int64", int64(1201), 1201, true},
		{"legacy float64 truncates", float64(1200.9), 1200, true},
		{"legacy negative float64 truncates", float64(-1200.9), -1200, true},
		{"exact integer lexeme", json.Number("1200"), 1200, true},
		{"exact decimal lexeme truncates", json.Number("1200.9"), 1200, true},
		{"exact exponent lexeme", json.Number("1e3"), 1000, true},
		{"exact negative decimal lexeme", json.Number("-1200.9"), -1200, true},
		{"exact non-number lexeme", json.Number("many"), 0, false},
		{"overflowing lexeme is refused", json.Number("1e309"), 0, false},
		{"lexeme past the int range is refused", json.Number("1e300"), 0, false},
		{"lexeme just past the int range is refused", json.Number("9223372036854775808"), 0, false},
		{"negative lexeme past the int range is refused", json.Number("-1e300"), 0, false},
		{"negative lexeme just past the int range is refused", json.Number("-9223372036854775809"), 0, false},
		{"string is not a number", "1200", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := NumericInt(tc.value)
			if got != tc.want || ok != tc.ok {
				t.Errorf("NumericInt(%#v) = (%v, %v), want (%v, %v)", tc.value, got, ok, tc.want, tc.ok)
			}
		})
	}
}

// An integer lexeme past 2^53 is where the Int64 read and a float64 read part
// ways: float64 returns 2^53 for 2^53+1 and 2^63 for MaxInt64, a value outside
// int's range, where Int64 returns both lexemes' digits.
func TestNumericInt_IntegerLexemeKeepsItsDigits(t *testing.T) {
	if strconv.IntSize != 64 {
		t.Skip("pins lexemes only a 64-bit int holds")
	}
	for _, tc := range []struct {
		lexeme string
		want   int64
	}{
		{"9007199254740993", 9007199254740993},
		{"9223372036854775807", math.MaxInt64},
		// The largest float64 below 2^63 is inside int's range.
		{"9.223372036854775e18", 9223372036854774784},
	} {
		t.Run(tc.lexeme, func(t *testing.T) {
			got, ok := NumericInt(json.Number(tc.lexeme))
			if !ok || int64(got) != tc.want {
				t.Errorf("NumericInt(json.Number(%q)) = (%d, %v), want (%d, true)", tc.lexeme, got, ok, tc.want)
			}
		})
	}
}
