package runtime

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/iterion-cloud/iterion/internal/enginefixture"
	"github.com/iterion-cloud/iterion/pkg/backend/cost"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/backend/tool"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/internal/acptest"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// The async question is posted once. A distinct await_answers pause must
// resume the original tool use with the answer to that exact question.
func TestACPAsyncAskAwaitResume(t *testing.T) {
	const runID = "acp-async"
	ctx := t.Context()
	root := t.TempDir()
	s, err := store.New(root)
	if err != nil {
		t.Fatal(err)
	}
	var turns, posted atomic.Int32
	run := func(answers map[string]any, pending string) error {
		t.Helper()
		wf := enginefixture.CompileBotText(t, `agent ask:
  backend: claw
  model: "acp/claude-sonnet-4-6"
  interaction: async
  tools: [read_file]
  tool_max_steps: 5
  user: "Choose a colour."
  publish: verdict

workflow w:
  worktree: none
  sandbox: none
  entry: ask
  budget:
    max_tokens: 1000
  ask -> done
`)
		ws := t.TempDir()
		rs, err := store.New(root)
		if err != nil {
			t.Fatal(err)
		}
		tr := tool.NewRegistry()
		if err := tool.RegisterClawBuiltins(tr, ws); err != nil {
			t.Fatal(err)
		}
		if pending != "" {
			if err := os.WriteFile(filepath.Join(ws, "ultramarine"), []byte("available"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if err := tool.RegisterAskUser(tr, nil); err != nil {
			t.Fatal(err)
		}
		if err := tool.RegisterAsyncAsk(tr); err != nil {
			t.Fatal(err)
		}
		if err := tool.RegisterClawTodo(tr); err != nil {
			t.Fatal(err)
		}
		binder := &model.StoreAsyncAskBinder{Store: rs, OnPosted: func(string, string) { posted.Add(1) }}
		client := acptest.Provider(t, func(req api.CreateMessageRequest) string {
			turns.Add(1)
			var blocks []api.ContentBlock
			for _, m := range req.Messages {
				for _, b := range m.Content {
					if b.Type == "tool_use" || b.Type == "tool_result" {
						blocks = append(blocks, b)
					}
				}
			}
			pair := func(i int, name string) bool {
				call, result := blocks[i], blocks[i+1]
				return call.Type == "tool_use" && call.Name == name && call.ID != "" && result.Type == "tool_result" && result.ToolUseID == call.ID && !result.IsError && len(result.Content) == 1
			}
			switch {
			case pending == "" && len(blocks) == 0:
				return `{"calls":[{"name":"ask_user_async","arguments":{"question":"Which colour?"}}]}`
			case pending == "" && len(blocks) == 2 && pair(0, delegate.AskUserAsyncToolName) && blocks[1].Content[0].Text == delegate.AsyncQuestionPostedText:
				return `{"calls":[{"name":"await_answers","arguments":{}}]}`
			case pending != "" && len(blocks) >= 4 && pair(0, delegate.AskUserAsyncToolName) && pair(2, delegate.AwaitAnswersToolName) && blocks[2].ID == pending && blocks[0].ID != pending:
				answer := blocks[3].Content[0].Text
				if strings.Count(answer, "Which colour?") != 1 || strings.Count(answer, "ultramarine") != 1 {
					t.Error("await_answers must receive one matching question and answer")
				}
				// Claw requires an initial tool even when resuming. Verify
				// the operator's choice in the new workspace.
				if len(blocks) == 4 {
					return `{"calls":[{"name":"read_file","arguments":{"path":"ultramarine"}}]}`
				}
				if len(blocks) != 6 || !pair(4, "read_file") || blocks[4].Input["path"] != "ultramarine" || blocks[5].Content[0].Text != "available" {
					t.Error("the resumed turn did not verify the selected colour")
				}
				return `{"text":"selected ultramarine"}`
			default:
				t.Errorf("unexpected async tool transcript, blocks=%d", len(blocks))
				return `{"text":"unexpected"}`
			}
		})
		client.Model = "claude-sonnet-4-6" // Exercise the static price table using the same scripted peer.
		reg := model.NewRegistry()
		reg.Register("acp", func(string) (api.APIClient, error) { return client, nil })
		br := delegate.NewRegistry()
		br.Register(delegate.BackendClaw, model.NewClawBackend(reg, model.EventHooks{}, model.RetryPolicy{MaxAttempts: 1}))
		exec := model.NewClawExecutor(reg, wf, model.WithBackendRegistry(br), model.WithWorkDir(ws), model.WithToolRegistry(tr), model.WithExecutorAsyncAsk(binder), model.WithLogger(iterlog.Nop()))
		defer func() { _ = exec.Close() }()
		engine := New(wf, rs, exec, WithWorkDir(ws), WithSandboxOverride("none"), WithLogger(iterlog.Nop()))
		if answers == nil {
			return engine.Run(ctx, runID, nil)
		}
		return engine.Resume(ctx, runID, answers)
	}
	if err := run(nil, ""); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("expected await pause, got %v", err)
	}
	paused, err := s.LoadRun(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	cp := paused.Checkpoint
	if paused.Status != store.RunStatusPausedWaitingHuman || cp == nil || cp.BackendPendingToolUseID == "" || len(cp.BackendConversation) == 0 || turns.Load() != 2 || posted.Load() != 1 {
		t.Fatalf("missing await pause, turns=%d posted=%d", turns.Load(), posted.Load())
	}
	// Each independent request bills ten input and three output tokens.
	// The resumed process has no cumulative reading for the paused calls.
	checkSpend := func(cp *store.Checkpoint, calls int) {
		t.Helper()
		wantUSD := float64(calls) * cost.EstimateUSD("claude-sonnet-4-6", 10, 3)
		if wantUSD <= 0 || cp.BudgetTokensUsed != 13*calls || cp.BudgetUnreportedCalls != 0 || math.Abs(cp.BudgetCostUSD-wantUSD) > 1e-12 {
			t.Errorf("%d calls cost %d tokens, %g USD, %d unknown, want %d/%g/0", calls, cp.BudgetTokensUsed, cp.BudgetCostUSD, cp.BudgetUnreportedCalls, 13*calls, wantUSD)
		}
	}
	checkSpend(cp, 2)
	refs := delegate.ParseAwaitPending(cp.InteractionQuestions[delegate.AwaitPendingInteractionsKey])
	if len(refs) != 1 || refs[0].InteractionID == "" || refs[0].InteractionID == cp.InteractionID || refs[0].Question != "Which colour?" {
		t.Fatal("await must reference the one posted question")
	}
	id := refs[0].InteractionID
	if err := run(map[string]any{"unrelated": "red"}, cp.BackendPendingToolUseID); err == nil || !strings.Contains(err.Error(), "still unanswered") || !strings.Contains(err.Error(), id) || turns.Load() != 2 || posted.Load() != 1 {
		t.Fatal("an unrelated answer must not resume the decision or post another question")
	}
	if err := run(map[string]any{id: "ultramarine"}, cp.BackendPendingToolUseID); err != nil {
		t.Fatal(err)
	}
	q, err := s.LoadInteraction(ctx, runID, id)
	if err != nil || q.Kind != store.InteractionKindAsync || q.AnsweredAt == nil || q.Questions[delegate.AskUserQuestionKey] != "Which colour?" || q.Answers[delegate.AskUserQuestionKey] != "ultramarine" {
		t.Fatalf("posted question or its answer was lost: %v", err)
	}
	await, err := s.LoadInteraction(ctx, runID, cp.InteractionID)
	if err != nil || await.Kind != store.InteractionKindAwait || await.AnsweredAt == nil {
		t.Fatalf("the original await interaction was not resolved: %v", err)
	}
	ids, err := s.ListInteractions(ctx, runID)
	if err != nil || len(ids) != 2 || posted.Load() != 1 || turns.Load() != 4 {
		t.Fatalf("expected just the post and the await, interactions=%d posted=%d turns=%d err=%v", len(ids), posted.Load(), turns.Load(), err)
	}
	done, err := s.LoadRun(ctx, runID)
	if err != nil || done.Checkpoint == nil {
		t.Fatalf("missing final checkpoint: %v", err)
	}
	checkSpend(done.Checkpoint, 4)
	out, err := s.LoadLatestArtifact(ctx, runID, "ask")
	if err != nil || out.Data["text"] != "selected ultramarine" {
		t.Fatalf("missing resumed output: %v", err)
	}
}
