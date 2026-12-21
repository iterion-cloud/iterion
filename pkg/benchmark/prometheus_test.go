package benchmark

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/store"
)

func scrape(t *testing.T, exp *PrometheusExporter) string {
	t.Helper()
	srv := httptest.NewServer(exp.Handler())
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/metrics")
	if err != nil {
		t.Fatalf("scrape: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return string(body)
}

func TestExporter_LLMRequestRetryToolCounters(t *testing.T) {
	exp := NewPrometheusExporter("run-abc", nil)
	hooks := exp.EventHooks()

	hooks.OnLLMRequest("agent_a", model.LLMRequestInfo{Model: "anthropic/claude-sonnet-4-6"})
	hooks.OnLLMRequest("agent_a", model.LLMRequestInfo{Model: "anthropic/claude-sonnet-4-6"})
	hooks.OnLLMRetry("agent_a", model.RetryInfo{Attempt: 1})
	hooks.OnToolCall("agent_a", model.LLMToolCallInfo{ToolName: "bash"})
	hooks.OnToolCall("agent_a", model.LLMToolCallInfo{ToolName: "bash"})
	hooks.OnToolCall("agent_a", model.LLMToolCallInfo{ToolName: "read_file"})

	body := scrape(t, exp)
	wants := []string{
		`iterion_llm_request_total{model="anthropic/claude-sonnet-4-6",node_id="agent_a"} 2`,
		`iterion_llm_retry_total{model="",node_id="agent_a"} 1`,
		`iterion_tool_call_total{node_id="agent_a",tool="bash"} 2`,
		`iterion_tool_call_total{node_id="agent_a",tool="read_file"} 1`,
	}
	for _, w := range wants {
		if !strings.Contains(body, w) {
			t.Errorf("metrics missing line %q\n--full--\n%s", w, body)
		}
	}
}

func TestExporter_NodeFinishedTokensAndCost(t *testing.T) {
	exp := NewPrometheusExporter("run-xyz", nil)
	hooks := exp.EventHooks()

	hooks.OnNodeFinished("plan", map[string]any{
		"_tokens":   1234,
		"_model":    "anthropic/claude-sonnet-4-6",
		"_cost_usd": 0.0012,
	})

	body := scrape(t, exp)
	wants := []string{
		`iterion_node_tokens_total{model="anthropic/claude-sonnet-4-6",node_id="plan",run_id="run-xyz"} 1234`,
		`iterion_node_cost_usd_total{node_id="plan",run_id="run-xyz"} 0.0012`,
	}
	for _, w := range wants {
		if !strings.Contains(body, w) {
			t.Errorf("metrics missing line %q\n--full--\n%s", w, body)
		}
	}
}

// OnNodeFinished reads _tokens and _cost_usd the way the legacy float64
// decode reads them, also when an Exact run's decoded event keeps them as
// json.Number lexemes (ADR-181).
func TestExporter_NodeFinishedReadsExactDecodedUsage(t *testing.T) {
	for _, tc := range []struct {
		name         string
		tokens, cost any
	}{
		{"legacy int tokens and float64 cost", 1234, float64(0.0012)},
		{"exact json.Number lexemes", json.Number("1234"), json.Number("0.0012")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exp := NewPrometheusExporter("run-xyz", nil)
			hooks := exp.EventHooks()
			hooks.OnNodeFinished("plan", map[string]any{
				"_tokens":   tc.tokens,
				"_model":    "anthropic/claude-sonnet-4-6",
				"_cost_usd": tc.cost,
			})
			body := scrape(t, exp)
			wants := []string{
				`iterion_node_tokens_total{model="anthropic/claude-sonnet-4-6",node_id="plan",run_id="run-xyz"} 1234`,
				`iterion_node_cost_usd_total{node_id="plan",run_id="run-xyz"} 0.0012`,
			}
			for _, w := range wants {
				if !strings.Contains(body, w) {
					t.Errorf("metrics missing line %q\n--full--\n%s", w, body)
				}
			}
		})
	}
}

func TestNumericField_ReadsLegacyAndExactNumbers(t *testing.T) {
	for _, tc := range []struct {
		name string
		m    map[string]any
		want float64
		ok   bool
	}{
		{"legacy int", map[string]any{"v": 1234}, 1234, true},
		{"legacy float64", map[string]any{"v": float64(0.5)}, 0.5, true},
		{"legacy float32", map[string]any{"v": float32(0.5)}, 0.5, true},
		{"legacy int64", map[string]any{"v": int64(7)}, 7, true},
		{"legacy duration", map[string]any{"v": time.Second}, float64(time.Second), true},
		{"exact integer lexeme", map[string]any{"v": json.Number("1234")}, 1234, true},
		{"exact decimal lexeme", map[string]any{"v": json.Number("0.5")}, 0.5, true},
		{"exact exponent lexeme", map[string]any{"v": json.Number("1e3")}, 1000, true},
		{"exact unreadable lexeme", map[string]any{"v": json.Number("many")}, 0, false},
		{"overflowing lexeme is refused", map[string]any{"v": json.Number("1e309")}, 0, false},
		{"missing key", map[string]any{}, 0, false},
		{"nil map", nil, 0, false},
		{"string is not a number", map[string]any{"v": "1"}, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := numericField(tc.m, "v")
			if got != tc.want || ok != tc.ok {
				t.Errorf("numericField = (%v, %v), want (%v, %v)", got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestExporter_LLMResponseDurationHistogram(t *testing.T) {
	exp := NewPrometheusExporter("run-1", nil)
	hooks := exp.EventHooks()

	hooks.OnLLMResponse("agent_b", model.LLMResponseInfo{Latency: 250 * time.Millisecond})
	hooks.OnLLMResponse("agent_b", model.LLMResponseInfo{Latency: 1100 * time.Millisecond})

	body := scrape(t, exp)
	if !strings.Contains(body, `iterion_node_duration_ms_count{node_id="agent_b"} 2`) {
		t.Errorf("expected histogram count=2 for agent_b, body:\n%s", body)
	}
	// 250ms falls in the 500ms bucket; 1100ms in the 2500ms bucket.
	if !strings.Contains(body, `iterion_node_duration_ms_bucket{node_id="agent_b",le="500"} 1`) {
		t.Errorf("expected le=500 bucket=1, body:\n%s", body)
	}
}

func TestExporter_BranchGaugeFollowsBranchEvents(t *testing.T) {
	exp := NewPrometheusExporter("run-1", nil)
	observe := exp.EventObserver()

	observe(store.Event{Type: store.EventBranchStarted, BranchID: "b1"})
	observe(store.Event{Type: store.EventBranchStarted, BranchID: "b2"})

	body := scrape(t, exp)
	if !strings.Contains(body, `iterion_parallel_branches 2`) {
		t.Errorf("expected gauge=2 after two branch_started, body:\n%s", body)
	}

	observe(store.Event{Type: store.EventBranchFinished, BranchID: "b1"})
	body = scrape(t, exp)
	if !strings.Contains(body, `iterion_parallel_branches 1`) {
		t.Errorf("expected gauge=1 after one branch_finished, body:\n%s", body)
	}

	// Defensive: extra branch_finished should clamp to 0, not go negative.
	observe(store.Event{Type: store.EventBranchFinished, BranchID: "b2"})
	observe(store.Event{Type: store.EventBranchFinished, BranchID: "b3"})
	body = scrape(t, exp)
	if !strings.Contains(body, `iterion_parallel_branches 0`) {
		t.Errorf("expected gauge clamped to 0 on negative, body:\n%s", body)
	}
}

func TestChainHooksComposeEventHooks(t *testing.T) {
	calls := map[string]int{}
	a := model.EventHooks{
		OnLLMRequest: func(string, model.LLMRequestInfo) { calls["a"]++ },
	}
	b := model.EventHooks{
		OnLLMRequest:   func(string, model.LLMRequestInfo) { calls["b"]++ },
		OnNodeFinished: func(string, map[string]any) { calls["b_node"]++ },
	}
	merged := model.ChainHooks(a, b)
	merged.OnLLMRequest("n", model.LLMRequestInfo{})
	if merged.OnNodeFinished == nil {
		t.Fatal("expected OnNodeFinished to be inherited from b")
	}
	merged.OnNodeFinished("n", nil)
	if calls["a"] != 1 || calls["b"] != 1 || calls["b_node"] != 1 {
		t.Errorf("unexpected call counts: %+v", calls)
	}
}
