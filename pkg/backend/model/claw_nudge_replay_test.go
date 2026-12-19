package model

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
)

// The nudge has already executed a tool before its next request fails.
// A retry must see the completed round exactly once. Losing that prefix
// would both force the same action again and refund its step budget.
func TestClawBackend_NudgeRetryKeepsCompletedToolRound(t *testing.T) {
	t.Parallel()
	var effects atomic.Int32
	client := &funcClient{fn: func(n int, req api.CreateMessageRequest) ([]api.StreamEvent, error) {
		switch n {
		case 1:
			return textEvents("I will review it.", 10, 3), nil
		case 2:
			return toolUseEvents("first", "probe", `{}`, 10, 3), nil
		case 3:
			return nil, &api.APIError{Provider: "test", StatusCode: 502, Message: "bad gateway", Retryable: true}
		case 4:
			seen := 0
			for _, msg := range req.Messages {
				for _, b := range msg.Content {
					if b.Type == "tool_result" && b.ToolUseID == "first" && !b.IsError &&
						len(b.Content) == 1 && b.Content[0].Text == "observed" {
						seen++
					}
				}
			}
			if seen != 1 || (req.ToolChoice != nil && req.ToolChoice.Type == "any") {
				t.Errorf("retry saw %d completed probes, tool choice %v", seen, req.ToolChoice)
				return toolUseEvents("duplicate", "probe", `{}`, 10, 3), nil
			}
		}
		return textEvents(`{"answer":"done"}`, 10, 3), nil
	}}
	reg := NewRegistry()
	reg.Register("test", func(string) (api.APIClient, error) { return client, nil })
	backend := NewClawBackend(reg, EventHooks{}, RetryPolicy{MaxAttempts: 2, MaxAttemptsTransient: 2, BackoffBase: time.Millisecond})
	sessions := newNodeSessionStore()
	ctx := withRuntimeContext(t.Context(), "run", sessions)
	got, err := backend.Execute(ctx, delegate.Task{
		NodeID: "judge", Model: "test/test-model", UserPrompt: "Review.",
		OutputSchema: json.RawMessage(`{"type":"object","properties":{"answer":{"type":"string"}}}`),
		HasTools:     true, ToolMaxSteps: 3, ToolDefs: []delegate.ToolDef{{
			Name: "probe", InputSchema: json.RawMessage(`{"type":"object"}`),
			Execute: func(context.Context, json.RawMessage) (string, error) {
				effects.Add(1)
				return "observed", nil
			},
		}},
	})
	if err != nil || got.Output["answer"] != "done" || client.count() != 4 || effects.Load() != 1 || got.ToolTurns != 1 || got.Tokens != 39 {
		t.Fatalf("requests=%d effects=%d turns=%d tokens=%d error=%v", client.count(), effects.Load(), got.ToolTurns, got.Tokens, err)
	}
}
