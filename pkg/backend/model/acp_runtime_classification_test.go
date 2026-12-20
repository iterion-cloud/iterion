package model_test

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"

	"github.com/iterion-cloud/iterion/internal/acptest"
	"github.com/iterion-cloud/iterion/pkg/backend/acp"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/backend/modelroute"
	"github.com/iterion-cloud/iterion/pkg/backend/permission"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/runtime"
)

// A failure after a completed tool round keeps the provider's own runtime
// classification: stopping the replay is the invocation's business, not a
// relabelling of the cause as an undecided effect.
func TestACPRuntimeClassesPostToolFailure(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		err  *api.APIError
		want runtime.ErrorCode
		deny bool
	}{
		{"usage window", &api.APIError{Provider: "zai", StatusCode: 429, Retryable: true,
			Message: "[1308][Usage limit reached for 5 hour. Your limit will reset at 2026-12-21 00:00:00]"}, runtime.ErrCodeUsageLimitBlocked, false},
		{"rate limit 429", &api.APIError{Provider: "openai", StatusCode: 429, Retryable: true, Message: "rate limit exceeded"}, runtime.ErrCodeRateLimited, false},
		{"auth 401", &api.APIError{Provider: "openai", StatusCode: 401, Retryable: false, Message: "invalid api key"}, runtime.ErrCodeAuthFailed, false},
		{"network 502", &api.APIError{Provider: "openai", StatusCode: 502, Retryable: true, Message: "bad gateway"}, runtime.ErrCodeNetworkTransient, false},
		{"denied tool then usage window", &api.APIError{Provider: "zai", StatusCode: 429, Retryable: true,
			Message: "[1308][Usage limit reached for 5 hour. Your limit will reset at 2026-12-21 00:00:00]"}, runtime.ErrCodeUsageLimitBlocked, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var effects, opens atomic.Int64
			probe := delegate.ToolDef{Name: "probe", Description: "read", InputSchema: json.RawMessage(`{"type":"object"}`),
				Execute: func(context.Context, json.RawMessage) (string, error) { effects.Add(1); return "observed", nil }}
			task := delegate.Task{NodeID: "judge", Model: "acp/gpt-5.4", UserPrompt: "go", HasTools: true,
				ToolDefs: []delegate.ToolDef{probe}, ToolMaxSteps: 2}
			if tc.deny {
				policy, err := permission.NewPolicy(permission.ModeDeny, nil, nil, nil)
				if err != nil {
					t.Fatal(err)
				}
				task.Permission = policy
			}
			ctx := model.WithNodeID(model.WithRunID(context.Background(), "run-budget"), "judge")
			p := acptest.Provider(t, func(api.CreateMessageRequest) string {
				return `{"calls":[{"name":"probe","arguments":{}}]}`
			})
			p.Model = modelroute.Parse(task.Model).Wire
			open := p.Open
			p.Open = func(ctx context.Context, l acp.Limits) (acp.TurnLaunch, error) {
				if opens.Add(1) == 2 {
					return acp.TurnLaunch{}, tc.err
				}
				return open(ctx, l)
			}
			reg := model.NewRegistry()
			reg.Register("acp", func(string) (api.APIClient, error) { return p, nil })
			b := model.NewClawBackend(reg, model.EventHooks{}, model.RetryPolicy{MaxAttempts: 1, MaxAttemptsTransient: 1})
			res, err := b.Execute(ctx, task)
			if err == nil {
				t.Fatal("expected an error")
			}
			wantEffects := int64(1)
			if tc.deny {
				wantEffects = 0
			}
			if effects.Load() != wantEffects {
				t.Fatalf("effects=%d, want %d", effects.Load(), wantEffects)
			}
			if got := runtime.ClassifyError(err); got != tc.want {
				t.Fatalf("ClassifyError = %s, want %s (err %T %v, turns=%d)", got, tc.want, err, err, res.ToolTurns)
			}
		})
	}
}
