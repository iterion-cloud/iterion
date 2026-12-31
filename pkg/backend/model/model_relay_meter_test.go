package model

import (
	"math"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/backend/cost"
	"github.com/iterion-cloud/iterion/pkg/backend/credroute"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/modelroute"
	"github.com/iterion-cloud/iterion/pkg/store"
)

func TestModelRelayUsesHostReceiptsForStepsAndLostReply(t *testing.T) {
	t.Parallel()
	task := delegate.Task{Model: relaySpec, NodeID: "work", Iteration: 2}
	client := &relayStub{limit: 3}
	relay := newModelRelay(task, client)
	relay.spend = credroute.Spend{Channel: credroute.ChannelPinnedKey, Slot: "anthropic", Fingerprint: "real"}
	var steps []LLMStepInfo
	var handler delegate.MultiplexerHandler
	relay.bindSteps(&handler, task, EventHooks{OnLLMStepFinish: func(node string, s LLMStepInfo) {
		if node != task.NodeID || s.Provider != relay.spend.Slot || s.Credential != relay.spend {
			t.Fatal("wrong metered step identity")
		}
		steps = append(steps, s)
	}})
	for _, n := range []int{10, 20} {
		client.bill = delegate.RelayUsage{Input: n, Output: 3, CacheRead: 1, Thinking: 2}
		if _, err := relay.request(t.Context(), nil); err != nil {
			t.Fatal(err)
		}
	}
	// One event, repeated. The other reply disconnected before its event.
	for range 2 {
		handler.OnEvent(string(store.EventLLMStepFinished), map[string]any{"step": 1, "text": "first", "input_tokens": 10, "output_tokens": 3, "cache_read_tokens": 1,
			"thinking_tokens": 2, "provider": "openai", "credential": map[string]any{"slot": "openai", "fingerprint": "forecast"}})
	}
	var out delegate.Result
	var verdict error
	relay.settle(t.Context(), &out, &verdict)
	if verdict == nil || len(steps) != 2 || steps[0].Text != "first" || steps[1].InputTokens != 20 || steps[1].Text != "" ||
		steps[1].Iteration != 2 || out.Tokens != 36 || out.Credential != relay.spend {
		t.Fatal("duplicate or missing charge on disconnect")
	}
}

func TestACPUsageAndEffortAgree(t *testing.T) {
	t.Parallel()
	for _, spec := range []string{"acp/gpt-5.4", relaySpec} {
		route := modelroute.Parse(spec)
		for _, effort := range route.ACPEfforts() {
			if applied := coerceEffortForRoute(effort, route); applied != effort || newModelRelay(delegate.Task{Model: spec, ReasoningEffort: effort}, &relayStub{}).effort != effort {
				t.Fatalf("route %s lost effort %s", spec, effort)
			}
		}
		ctx := t.Context()
		u := Usage{InputTokens: 100000, OutputTokens: 1000, CacheReadTokens: 100000}
		if spec == relaySpec {
			u.CacheWriteTokens = 20
		}
		expected := cost.EstimateUSD(route.ACPProvider()+"/"+route.Wire, 110000+u.CacheWriteTokens*5/4, 1000)
		h := storeHooks{ctx: ctx}
		sampled := h.usageSampleLocked(&usageProgressState{model: spec, in: u.InputTokens, out: u.OutputTokens, cacheRead: u.CacheReadTokens, cacheWrite: u.CacheWriteTokens})
		out := map[string]any{}
		n := annotateUsage(ctx, out, spec, u)
		if expected <= 0 || math.Abs(estimateUsageCost(ctx, spec, u)-expected) > 1e-12 ||
			math.Abs(cost.USDFromOutput(out)-expected) > 1e-12 || sampled == nil ||
			math.Abs(sampled["used"].(float64)-expected) > 0.00005 || sampled["tokens"] != n || n != 101000 {
			t.Fatal("progress, output and budget disagree on cache accounting")
		}
	}
}
