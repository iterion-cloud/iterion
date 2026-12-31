package model

import (
	"context"
	"errors"
	"math"
	"sync/atomic"
	"testing"

	"github.com/iterion-cloud/iterion/internal/acptest"
	"github.com/iterion-cloud/iterion/pkg/backend/acp"
	"github.com/iterion-cloud/iterion/pkg/backend/cost"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/modelroute"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
)

func TestACPFailedTurnAccounting(t *testing.T) {
	t.Parallel()
	for _, spec := range []string{relaySpec, "acp/gpt-5.4"} {
		for _, mode := range []string{"cancel", "unknown", "cache", "structured"} {
			t.Run(spec+"/"+mode, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				client := acptest.Provider(t, func(api.CreateMessageRequest) string { return `{"text":"withheld"}` })
				client.Model = modelroute.Parse(spec).Wire
				var reports atomic.Int32
				open := client.Open
				client.Open = func(ctx context.Context, limits acp.Limits) (acp.TurnLaunch, error) {
					l, err := open(ctx, limits)
					report := l.Report
					l.Report = func() (acp.Receipt, error) {
						reports.Add(1)
						switch mode {
						case "cache", "structured":
							return acp.Receipt{Model: limits.Model, CacheRead: 100000}, nil
						case "unknown":
							return acp.Receipt{}, errors.New("no receipt")
						}
						return report()
					}
					if mode == "cancel" || mode == "unknown" {
						l.Release = cancel
					}
					return l, err
				}
				reg := NewRegistry()
				reg.Register("acp", func(string) (api.APIClient, error) { return client, nil })
				var steps []LLMStepInfo
				b := NewClawBackend(reg, EventHooks{OnLLMStepFinish: func(_ string, s LLMStepInfo) { steps = append(steps, s) }}, RetryPolicy{MaxAttempts: 1, MaxAttemptsTransient: 1})
				task := delegate.Task{NodeID: "work", Model: spec, UserPrompt: "test", ReasoningEffort: "high"}
				if mode == "structured" {
					task.OutputSchema = []byte(`{"type":"object","properties":{"answer":{"type":"string"}}}`)
				}
				result, err := b.Execute(ctx, task)
				if err == nil || reports.Load() != 1 || len(steps) != 1 {
					t.Fatalf("failure=%T reports=%d steps=%d", err, reports.Load(), len(steps))
				}
				if !result.WireReasoningEffortReported || result.WireReasoningEffort != "high" || result.WireReasoningEffortLast != "high" {
					t.Fatal("failed call lost its applied effort")
				}
				s := steps[0]
				if s.FinishReason != string(FinishError) || len(s.ToolCalls) != 0 || s.Text != "" || s.Thinking != "" || result.Output["text"] != nil {
					t.Fatal("failed turn exposed a decision")
				}
				if mode == "cancel" || mode == "unknown" {
					if !errors.Is(err, context.Canceled) {
						t.Fatal("lost cancellation")
					}
					if mode == "unknown" {
						if !s.UsageUnreported || result.UnreportedCalls != 1 || result.CostUSD != 0 {
							t.Fatal("lost unknown charge")
						}
					} else if s.InputTokens != 10 || s.OutputTokens != 3 || result.Tokens != 13 || result.CostUSD <= 0 || s.UsageUnreported || result.UnreportedCalls != 0 {
						t.Fatal("settled receipt lost after cancellation")
					}
					return
				}
				expected, known := cost.EstimateUsageKnownInEnv(ctx, spec, 0, 0, 100000, 0)
				human := meteredHumanFailure(ctx, spec, &ObjectResult[map[string]any]{TotalUsage: Usage{CacheReadTokens: 100000}})
				if !known || expected <= 0 || s.CacheReadTokens != 100000 || s.UsageUnreported || result.UnreportedCalls != 0 ||
					math.Abs(result.CostUSD-expected) > 1e-12 || math.Abs(cost.USDFromOutput(human)-expected) > 1e-12 || math.Abs(cost.USDFromOutput(result.Output)-expected) > 1e-12 {
					t.Fatal("cache-only charge dropped")
				}
			})
		}
	}
}

func TestNoEmptyBillForOrdinaryCacheOnlyFailure(t *testing.T) {
	t.Parallel()
	for _, u := range []Usage{{CacheReadTokens: 100000}, {CacheWriteTokens: 100000}} {
		const model = "anthropic/claude-sonnet-4-6"
		r := meteredFailure(t.Context(), delegate.Task{Model: model}, u)
		h := meteredHumanFailure(t.Context(), model, &ObjectResult[map[string]any]{TotalUsage: u})
		if r.CostUSD != 0 || r.Output != nil || h != nil {
			t.Error("empty failure acquired a bill")
		}
	}
}
