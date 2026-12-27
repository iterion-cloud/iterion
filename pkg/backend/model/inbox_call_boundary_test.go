package model

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// TestInboxNotAcknowledgedBeforeCarryingCallCompletes keeps a delivered row
// pending when the request that contains it fails before a model response.
func TestInboxNotAcknowledgedBeforeCarryingCallCompletes(t *testing.T) {
	t.Parallel()
	const runID, msgText = "failed-carry", "P12-FAILED-CARRY-TEXT"
	ctx := t.Context()
	s, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AppendQueuedMessage(ctx, runID, store.QueuedUserMessage{ID: "m1", Text: msgText, NodeID: "ask", QueuedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	client := newMockClient(toolUseEvents("tu_1", "probe", `{}`, 10, 5))
	hook := &storeInboxHook{store: s, runID: runID, activeNode: "ask", versioner: asInboxVersioner(s), drainWindow: DefaultInboxFinalDrainWindow}
	_, err = GenerateTextDirect(ctx, client, GenerationOptions{
		Model:    "claude-sonnet-4-6",
		MaxSteps: 3,
		Tools: []GenerationTool{{Name: "probe", InputSchema: json.RawMessage(`{"type":"object"}`), Execute: func(context.Context, json.RawMessage) (string, error) {
			return "step complete", nil
		}}},
		Inbox:    hook,
		Messages: []api.Message{{Role: "user", Content: []api.ContentBlock{{Type: "text", Text: "go"}}}},
	})
	if err == nil || !strings.Contains(err.Error(), "no more scripts") {
		t.Fatalf("second model call must fail before returning a response: %v", err)
	}
	requests := client.getCalls()
	if len(requests) != 2 || !strings.Contains(lastUserMessageText(requests[1].Messages), msgText) {
		t.Fatalf("injected message missing from failed second request: calls=%d", len(requests))
	}
	rows, err := s.ListQueuedMessages(ctx, runID)
	if err != nil || len(rows) != 1 {
		t.Fatalf("row count=%d err=%v", len(rows), err)
	}
	if rows[0].Status != store.QueuedMessageStatusDelivered {
		t.Fatalf("failed carrying call marked row %s, want delivered", rows[0].Status)
	}
	events, err := s.LoadEvents(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event.Type == store.EventUserMessageConsumed {
			t.Fatal("failed carrying call emitted user_message_consumed")
		}
	}
}
