package model

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/errtrack"
	"github.com/iterion-cloud/iterion/pkg/internal/acptest"
)

// A single model step can run a tool, pause for input and leave more
// calls undispatched. Only the completed prefix and the pending question
// belong in the conversation a fresh backend resumes.
func TestACPPartialToolBatchPause(t *testing.T) {
	t.Parallel()
	var probes, skipped, checks, prompts atomic.Int32
	countTool := func(name, result string, count *atomic.Int32) delegate.ToolDef {
		return delegate.ToolDef{
			Name: name, InputSchema: json.RawMessage(`{"type":"object"}`),
			Execute: func(context.Context, json.RawMessage) (string, error) {
				count.Add(1)
				return result, nil
			},
		}
	}
	task := delegate.Task{
		NodeID: "judge", Model: "acp/test-model", UserPrompt: "Review.",
		HasTools: true, ToolMaxSteps: 2, ToolDefs: []delegate.ToolDef{
			countTool("probe", "observed", &probes), askUserToolDef(),
			countTool("skipped", "unexpected", &skipped), countTool("verify", "verified", &checks),
		},
	}
	execute := func(task delegate.Task) delegate.Result {
		client := acptest.Provider(t, func(req api.CreateMessageRequest) string {
			switch prompts.Add(1) {
			case 1:
				return `{"calls":[{"name":"probe","arguments":{}},{"name":"ask_user","arguments":{"question":"go on?"}},{"name":"skipped","arguments":{}}]}`
			case 2:
				checkPartialPauseHistory(t, req.Messages, task.ResumePendingToolUseID, true)
				return `{"calls":[{"name":"verify","arguments":{}}]}`
			default:
				return `{"text":"done"}`
			}
		})
		reg := NewRegistry()
		reg.Register("acp", func(string) (api.APIClient, error) { return client, nil })
		backend := NewClawBackend(reg, EventHooks{}, RetryPolicy{MaxAttempts: 1, MaxAttemptsTransient: 1, BackoffBase: time.Millisecond})
		got, err := backend.Execute(withRuntimeContext(t.Context(), "run", newNodeSessionStore()), task)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	first := execute(task)
	if first.Output["_needs_interaction"] != true || first.PendingToolUseID == "" || first.ToolTurns != 1 || first.Tokens != 13 ||
		probes.Load() != 1 || skipped.Load() != 0 || checks.Load() != 0 {
		t.Fatalf("pause: turns=%d tokens=%d probes=%d skipped=%d checks=%d", first.ToolTurns, first.Tokens, probes.Load(), skipped.Load(), checks.Load())
	}
	var saved []api.Message
	if err := json.Unmarshal(first.PendingConversation, &saved); err != nil {
		t.Fatal(err)
	}
	checkPartialPauseHistory(t, saved, first.PendingToolUseID, false)
	if got := completedToolRounds(saved); got != 1 {
		t.Errorf("saved %d completed tool rounds, want 1", got)
	}
	task.ResumeConversation, task.ResumePendingToolUseID, task.ResumeAnswer = first.PendingConversation, first.PendingToolUseID, "continue-now"
	second := execute(task)
	if second.Output["text"] != "done" || second.ToolTurns != 1 || second.Tokens != 26 || prompts.Load() != 3 ||
		probes.Load() != 1 || skipped.Load() != 0 || checks.Load() != 1 {
		t.Fatalf("resume: turns=%d tokens=%d prompts=%d probes=%d skipped=%d checks=%d", second.ToolTurns, second.Tokens, prompts.Load(), probes.Load(), skipped.Load(), checks.Load())
	}
}

func checkPartialPauseHistory(t *testing.T, messages []api.Message, pending string, answered bool) {
	t.Helper()
	var blocks []api.ContentBlock
	for _, msg := range messages {
		for _, b := range msg.Content {
			if b.Type == "tool_use" || b.Type == "tool_result" {
				blocks = append(blocks, b)
			}
		}
	}
	matches := func(b api.ContentBlock, id, text string) bool {
		return b.Type == "tool_result" && b.ToolUseID == id && !b.IsError && len(b.Content) == 1 && b.Content[0].Text == text
	}
	if len(blocks) < 3 || blocks[0].Name != "probe" || blocks[0].ID == "" || blocks[0].ID == pending ||
		!matches(blocks[1], blocks[0].ID, "observed") || blocks[2].Name != "ask_user" || blocks[2].ID != pending ||
		blocks[2].Input["question"] != "go on?" || (!answered && len(blocks) != 3) ||
		(answered && (len(blocks) != 4 || !matches(blocks[3], pending, "continue-now"))) {
		t.Errorf("unexpected partial batch history: %d tool blocks, answered=%t", len(blocks), answered)
	}
}

func TestACPAmbiguousToolDoesNotPause(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, reply string
		wantProbes  int32
	}{
		{"alone", `{"calls":[{"name":"action","arguments":{}}]}`, 0},
		{"after probe", `{"calls":[{"name":"probe","arguments":{}},{"name":"action","arguments":{}}]}`, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var prompts, probes, actions atomic.Int32
			ask := &delegate.ErrAskUser{Question: "go on?"}
			client := acptest.Provider(t, func(api.CreateMessageRequest) string {
				prompts.Add(1)
				return tc.reply
			})
			reg := NewRegistry()
			reg.Register("acp", func(string) (api.APIClient, error) { return client, nil })
			backend := NewClawBackend(reg, EventHooks{}, RetryPolicy{MaxAttempts: 2, MaxAttemptsTransient: 2, BackoffBase: time.Millisecond})
			got, err := backend.Execute(t.Context(), delegate.Task{
				NodeID: "judge", Model: "acp/test-model", UserPrompt: "Review.",
				HasTools: true, ToolMaxSteps: 2, ToolDefs: []delegate.ToolDef{{
					Name: "probe", InputSchema: json.RawMessage(`{"type":"object"}`),
					Execute: func(context.Context, json.RawMessage) (string, error) {
						probes.Add(1)
						return "observed", nil
					},
				}, {
					Name: "action", InputSchema: json.RawMessage(`{"type":"object"}`),
					Execute: func(context.Context, json.RawMessage) (string, error) {
						actions.Add(1)
						return "", errors.Join(errtrack.ErrAmbiguousEffect, ask)
					},
				}},
			})
			if !errtrack.IsAmbiguousEffect(err) || !errors.Is(err, ask) || len(ask.Conversation) != 0 ||
				got.Output["_needs_interaction"] == true || len(got.PendingConversation) != 0 || got.ToolTurns != 1 || got.Tokens != 13 ||
				prompts.Load() != 1 || actions.Load() != 1 || probes.Load() != tc.wantProbes {
				t.Fatalf("prompts=%d probes=%d actions=%d turns=%d tokens=%d paused=%t err=%v",
					prompts.Load(), probes.Load(), actions.Load(), got.ToolTurns, got.Tokens, len(ask.Conversation) != 0, err)
			}
		})
	}
}
