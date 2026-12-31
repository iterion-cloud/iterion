package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/acptest"
	"github.com/iterion-cloud/iterion/internal/enginefixture"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/backend/tool"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// TestP12PauseAcknowledgesCarriedInboxOnce pins the call boundary: a question
// pauses only after the model returns the tool call that carries the inbox.
func TestP12PauseAcknowledgesCarriedInboxOnce(t *testing.T) {
	const runID, msgText = "p12-pause-inbox", "P12-PAUSE-OPERATOR-TEXT"
	ctx, ws := t.Context(), t.TempDir()
	s, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	wf := enginefixture.CompileBotText(t, `agent ask:
  backend: claw
  model: "acp/test-model"
  interaction: human
  user: "P12 handoff prompt."
  tools: [probe_step]
  tool_max_steps: 5
  publish: verdict
workflow w:
  entry: ask
  worktree: none
  sandbox: none
  budget:
    max_tokens: 100000
  ask -> done
`)
	var launchRequests, resumeRequests []string
	engine := func(resume bool) *Engine {
		t.Helper()
		tr := tool.NewRegistry()
		if err := tr.RegisterBuiltin("probe_step", "probe step", json.RawMessage(`{"type":"object"}`), func(context.Context, json.RawMessage) (string, error) { return "step complete", nil }); err != nil {
			t.Fatal(err)
		}
		if err := tool.RegisterAskUser(tr, nil); err != nil {
			t.Fatal(err)
		}
		if err := tool.RegisterClawTodo(tr); err != nil {
			t.Fatal(err)
		}
		client := acptest.Provider(t, func(req api.CreateMessageRequest) string {
			raw, err := json.Marshal(req.Messages)
			if err != nil {
				t.Error(err)
			}
			if resume {
				resumeRequests = append(resumeRequests, string(raw))
				return `{"text":"handoff done"}`
			}
			launchRequests = append(launchRequests, string(raw))
			if len(launchRequests) == 1 {
				if err := s.AppendQueuedMessage(ctx, runID, store.QueuedUserMessage{ID: "m1", Text: msgText, NodeID: "ask", QueuedAt: time.Now().UTC()}); err != nil {
					t.Error(err)
				}
				return `{"calls":[{"name":"probe_step","arguments":{}}]}`
			}
			return `{"calls":[{"name":"ask_user","arguments":{"question":"Continue?"}}]}`
		})
		reg := model.NewRegistry()
		reg.Register("acp", func(string) (api.APIClient, error) { return client, nil })
		br := delegate.NewRegistry()
		br.Register(delegate.BackendClaw, model.NewClawBackend(reg, model.EventHooks{}, model.RetryPolicy{MaxAttempts: 1}, model.WithInbox(&model.StoreInboxBinder{Store: s})))
		exec := model.NewClawExecutor(reg, wf, model.WithBackendRegistry(br), model.WithToolRegistry(tr), model.WithWorkDir(ws), model.WithLogger(iterlog.Nop()))
		t.Cleanup(func() { _ = exec.Close() })
		return New(wf, s, exec, WithWorkDir(ws), WithSandboxOverride("none"), WithLogger(iterlog.Nop()))
	}
	if err := engine(false).Run(ctx, runID, nil); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("Run: %v", err)
	}
	paused, err := s.LoadRun(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := s.ListQueuedMessages(ctx, runID)
	if err != nil || len(rows) != 1 {
		t.Fatalf("pause row count=%d err=%v", len(rows), err)
	}
	if paused.Status != store.RunStatusPausedWaitingHuman || paused.Checkpoint == nil || paused.Checkpoint.BackendPendingToolUseID == "" {
		t.Fatalf("missing pause checkpoint: status=%s checkpoint_present=%t", paused.Status, paused.Checkpoint != nil)
	}
	if len(launchRequests) != 2 || strings.Count(launchRequests[0], msgText) != 0 || strings.Count(launchRequests[1], msgText) != 1 || strings.Count(string(paused.Checkpoint.BackendConversation), msgText) != 1 {
		t.Fatal("message must be carried by the completed second call and saved once")
	}
	if rows[0].Status != store.QueuedMessageStatusConsumed {
		t.Fatalf("pause row status=%s, want consumed after carrying call", rows[0].Status)
	}
	if err := engine(true).Resume(ctx, runID, map[string]any{delegate.AskUserQuestionKey: "yes"}); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	done, err := s.LoadRun(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	rows, err = s.ListQueuedMessages(ctx, runID)
	if err != nil || len(rows) != 1 {
		t.Fatalf("resume row count=%d err=%v", len(rows), err)
	}
	if done.Status != store.RunStatusFinished || rows[0].Status != store.QueuedMessageStatusConsumed || len(resumeRequests) != 1 || strings.Count(resumeRequests[0], msgText) != 1 || !strings.Contains(resumeRequests[0], "yes") {
		t.Fatalf("resume status=%s row=%s calls=%d", done.Status, rows[0].Status, len(resumeRequests))
	}
	events, err := s.LoadEvents(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	var consumed int
	for _, event := range events {
		if event.Type == store.EventUserMessageConsumed && event.Data["id"] == "m1" {
			consumed++
		}
	}
	if consumed != 1 {
		t.Fatalf("user_message_consumed events for m1=%d, want 1", consumed)
	}
}

// TestP12AsyncQuestionAcknowledgesCarriedInbox checks the async question path
// through the engine, including its answer-bound resume.
func TestP12AsyncQuestionAcknowledgesCarriedInbox(t *testing.T) {
	const runID, msgText = "p12-async-inbox", "P12-ASYNC-OPERATOR-TEXT"
	ctx, ws := t.Context(), t.TempDir()
	s, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	wf := enginefixture.CompileBotText(t, `agent ask:
  backend: claw
  model: "acp/test-model"
  interaction: async
  user: "P12 async prompt."
  tools: [probe_step]
  tool_max_steps: 5
  publish: verdict
workflow w:
  entry: ask
  worktree: none
  sandbox: none
  budget:
    max_tokens: 100000
  ask -> done
`)
	var launchRequests, resumeRequests []string
	engine := func(resume bool) *Engine {
		t.Helper()
		tr := tool.NewRegistry()
		if err := tr.RegisterBuiltin("probe_step", "probe step", json.RawMessage(`{"type":"object"}`), func(context.Context, json.RawMessage) (string, error) { return "step complete", nil }); err != nil {
			t.Fatal(err)
		}
		if err := tool.RegisterAsyncAsk(tr); err != nil {
			t.Fatal(err)
		}
		if err := tool.RegisterAskUser(tr, nil); err != nil {
			t.Fatal(err)
		}
		if err := tool.RegisterClawTodo(tr); err != nil {
			t.Fatal(err)
		}
		binder := &model.StoreAsyncAskBinder{Store: s}
		client := acptest.Provider(t, func(req api.CreateMessageRequest) string {
			raw, err := json.Marshal(req.Messages)
			if err != nil {
				t.Error(err)
			}
			if resume {
				resumeRequests = append(resumeRequests, string(raw))
				if len(resumeRequests) == 1 {
					return `{"calls":[{"name":"probe_step","arguments":{}}]}`
				}
				return `{"text":"async handoff done"}`
			}
			launchRequests = append(launchRequests, string(raw))
			if len(launchRequests) == 1 {
				if err := s.AppendQueuedMessage(ctx, runID, store.QueuedUserMessage{ID: "m1", Text: msgText, NodeID: "ask", QueuedAt: time.Now().UTC()}); err != nil {
					t.Error(err)
				}
				return `{"calls":[{"name":"ask_user_async","arguments":{"question":"Continue?"}}]}`
			}
			return `{"calls":[{"name":"await_answers","arguments":{}}]}`
		})
		reg := model.NewRegistry()
		reg.Register("acp", func(string) (api.APIClient, error) { return client, nil })
		br := delegate.NewRegistry()
		br.Register(delegate.BackendClaw, model.NewClawBackend(reg, model.EventHooks{}, model.RetryPolicy{MaxAttempts: 1}, model.WithInbox(&model.StoreInboxBinder{Store: s})))
		exec := model.NewClawExecutor(reg, wf, model.WithBackendRegistry(br), model.WithToolRegistry(tr), model.WithExecutorAsyncAsk(binder), model.WithWorkDir(ws), model.WithLogger(iterlog.Nop()))
		t.Cleanup(func() { _ = exec.Close() })
		return New(wf, s, exec, WithWorkDir(ws), WithSandboxOverride("none"), WithLogger(iterlog.Nop()))
	}
	if err := engine(false).Run(ctx, runID, nil); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("Run: %v", err)
	}
	paused, err := s.LoadRun(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := s.ListQueuedMessages(ctx, runID)
	if err != nil || len(rows) != 1 {
		t.Fatalf("pause row count=%d err=%v", len(rows), err)
	}
	if paused.Status != store.RunStatusPausedWaitingHuman || paused.Checkpoint == nil || paused.Checkpoint.BackendPendingToolUseID == "" {
		t.Fatalf("missing async pause checkpoint: status=%s checkpoint_present=%t", paused.Status, paused.Checkpoint != nil)
	}
	if len(launchRequests) != 2 || strings.Count(launchRequests[0], msgText) != 0 || strings.Count(launchRequests[1], msgText) != 1 || strings.Count(string(paused.Checkpoint.BackendConversation), msgText) != 1 {
		t.Fatal("async message must be carried by the completed second call and saved once")
	}
	if rows[0].Status != store.QueuedMessageStatusConsumed {
		t.Fatalf("async pause row status=%s, want consumed", rows[0].Status)
	}
	refs := delegate.ParseAwaitPending(paused.Checkpoint.InteractionQuestions[delegate.AwaitPendingInteractionsKey])
	if len(refs) != 1 || refs[0].InteractionID == "" {
		t.Fatalf("missing async question reference: %+v", refs)
	}
	if err := engine(true).Resume(ctx, runID, map[string]any{refs[0].InteractionID: "yes"}); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	done, err := s.LoadRun(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	rows, err = s.ListQueuedMessages(ctx, runID)
	if err != nil || len(rows) != 1 {
		t.Fatalf("resume row count=%d err=%v", len(rows), err)
	}
	if done.Status != store.RunStatusFinished || rows[0].Status != store.QueuedMessageStatusConsumed || len(resumeRequests) != 2 || strings.Count(resumeRequests[0], msgText) != 1 || strings.Count(resumeRequests[1], msgText) != 1 || !strings.Contains(resumeRequests[0], "yes") {
		t.Fatalf("async resume status=%s row=%s calls=%d", done.Status, rows[0].Status, len(resumeRequests))
	}
	events, err := s.LoadEvents(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	var consumed int
	for _, event := range events {
		if event.Type == store.EventUserMessageConsumed && event.Data["id"] == "m1" {
			consumed++
		}
	}
	if consumed != 1 {
		t.Fatalf("async user_message_consumed events for m1=%d, want 1", consumed)
	}
}

// ackRefusingStore refuses every delivered → consumed transition.
type ackRefusingStore struct {
	store.RunStore
}

func (s ackRefusingStore) UpdateQueuedMessageStatus(ctx context.Context, runID, id string, status store.QueuedMessageStatus, from ...store.QueuedMessageStatus) error {
	if status == store.QueuedMessageStatusConsumed {
		return errors.New("acknowledgement store unavailable")
	}
	return s.RunStore.UpdateQueuedMessageStatus(ctx, runID, id, status, from...)
}

// TestP12PauseSurvivesAFailedAcknowledgement keeps a question pause a pause
// when the store refuses its exit acknowledgement: the run is paused and the
// carried row stays delivered.
func TestP12PauseSurvivesAFailedAcknowledgement(t *testing.T) {
	const runID, msgText = "p12-pause-ack-down", "P12-PAUSE-ACK-DOWN-TEXT"
	ctx, ws := t.Context(), t.TempDir()
	s, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	wf := enginefixture.CompileBotText(t, `agent ask:
  backend: claw
  model: "acp/test-model"
  interaction: human
  user: "P12 pause prompt."
  tools: [probe_step]
  tool_max_steps: 5
  publish: verdict
workflow w:
  entry: ask
  worktree: none
  sandbox: none
  budget:
    max_tokens: 100000
  ask -> done
`)
	tr := tool.NewRegistry()
	if err := tr.RegisterBuiltin("probe_step", "probe step", json.RawMessage(`{"type":"object"}`), func(context.Context, json.RawMessage) (string, error) { return "step complete", nil }); err != nil {
		t.Fatal(err)
	}
	if err := tool.RegisterAskUser(tr, nil); err != nil {
		t.Fatal(err)
	}
	if err := tool.RegisterClawTodo(tr); err != nil {
		t.Fatal(err)
	}
	var requests []string
	client := acptest.Provider(t, func(req api.CreateMessageRequest) string {
		raw, err := json.Marshal(req.Messages)
		if err != nil {
			t.Error(err)
		}
		requests = append(requests, string(raw))
		if len(requests) == 1 {
			if err := s.AppendQueuedMessage(ctx, runID, store.QueuedUserMessage{ID: "m1", Text: msgText, NodeID: "ask", QueuedAt: time.Now().UTC()}); err != nil {
				t.Error(err)
			}
			return `{"calls":[{"name":"probe_step","arguments":{}}]}`
		}
		return `{"calls":[{"name":"ask_user","arguments":{"question":"Continue?"}}]}`
	})
	reg := model.NewRegistry()
	reg.Register("acp", func(string) (api.APIClient, error) { return client, nil })
	br := delegate.NewRegistry()
	br.Register(delegate.BackendClaw, model.NewClawBackend(reg, model.EventHooks{}, model.RetryPolicy{MaxAttempts: 1}, model.WithInbox(&model.StoreInboxBinder{Store: ackRefusingStore{s}})))
	exec := model.NewClawExecutor(reg, wf, model.WithBackendRegistry(br), model.WithToolRegistry(tr), model.WithWorkDir(ws), model.WithLogger(iterlog.Nop()))
	t.Cleanup(func() { _ = exec.Close() })
	engine := New(wf, s, exec, WithWorkDir(ws), WithSandboxOverride("none"), WithLogger(iterlog.Nop()))
	if err := engine.Run(ctx, runID, nil); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("Run err = %v, want the question pause", err)
	}
	if len(requests) != 2 || !strings.Contains(requests[1], msgText) {
		t.Fatalf("the completed second call must carry the message: calls=%d", len(requests))
	}
	r, err := s.LoadRun(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	if r.Status != store.RunStatusPausedWaitingHuman {
		t.Fatalf("run status = %s, want %s", r.Status, store.RunStatusPausedWaitingHuman)
	}
	rows, err := s.ListQueuedMessages(ctx, runID)
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows = %v, err = %v", rows, err)
	}
	if rows[0].Status != store.QueuedMessageStatusDelivered {
		t.Fatalf("row status = %s, want delivered after a refused acknowledgement", rows[0].Status)
	}
}
