package runner

import (
	"context"
	"encoding/json"
	"math"
	"sync/atomic"
	"testing"

	"github.com/iterion-cloud/iterion/internal/acptest"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// A first step suppresses the aggregate for the node. A later failed,
// billed decision must therefore still reach the step meter.
func TestACPFailedStepAndDelegateAgree(t *testing.T) {
	t.Parallel()
	var calls, effects atomic.Int32
	client := acptest.Provider(t, func(api.CreateMessageRequest) string {
		if calls.Add(1) == 1 {
			return `{"calls":[{"name":"probe","arguments":{}}]}`
		}
		return `{"unrecognized":"bad decision"}`
	})
	client.Model = "claude-sonnet-4-6"
	spec := "acp/" + client.Model
	reg := model.NewRegistry()
	reg.Register("acp", func(string) (api.APIClient, error) { return client, nil })
	meter := newMetricsEmitter(nil, nil, nil, t.Context())
	meter.observe(store.Event{Type: store.EventLLMRequest, NodeID: "work", Data: map[string]any{"model": spec, "wire_model": client.Model}})
	hooks := model.EventHooks{OnLLMStepFinish: func(node string, s model.LLMStepInfo) {
		meter.observe(store.Event{Type: store.EventLLMStepFinished, NodeID: node, Data: map[string]any{"input_tokens": s.InputTokens, "output_tokens": s.OutputTokens}})
	}}
	b := model.NewClawBackend(reg, hooks, model.RetryPolicy{MaxAttempts: 1, MaxAttemptsTransient: 1})
	r, err := b.Execute(t.Context(), delegate.Task{NodeID: "work", Model: spec, UserPrompt: "test", HasTools: true, ToolMaxSteps: 3,
		ToolDefs: []delegate.ToolDef{{Name: "probe", Description: "check", InputSchema: json.RawMessage(`{"type":"object","properties":{}}`), Execute: func(context.Context, json.RawMessage) (string, error) { effects.Add(1); return "ok", nil }}}})
	if err == nil || calls.Load() != 2 || effects.Load() != 1 || r.Tokens != 26 {
		t.Fatalf("failure=%T calls=%d effects=%d tokens=%d", err, calls.Load(), effects.Load(), r.Tokens)
	}
	meter.observe(store.Event{Type: store.EventDelegateError, NodeID: "work", Data: map[string]any{"backend": "claw", "route_model": spec, "tokens": r.Tokens, "cost_usd": r.CostUSD}})
	usd, in, out, agg := meter.RunTotals()
	if in != 20 || out != 6 || agg != 0 || usd <= 0 || math.Abs(r.CostUSD-usd) > 1e-12 {
		t.Fatalf("delegate tokens=%d cost=%g but metered tokens=%d cost=%g", r.Tokens, r.CostUSD, in+out+agg, usd)
	}
}
