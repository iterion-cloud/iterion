package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/iterion-cloud/iterion/internal/acptest"
	"github.com/iterion-cloud/iterion/internal/enginefixture"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/backend/tool"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/store"
)

type acpAnswerFaultStore struct{ *store.FilesystemRunStore }

func (acpAnswerFaultStore) WriteInteraction(context.Context, *store.Interaction) error {
	return errHandoffAnswerWrite
}

type acpLostPauseReply struct {
	*store.FilesystemRunStore
	cancel context.CancelCauseFunc
}

func (s acpLostPauseReply) PauseRun(ctx context.Context, id string, cp *store.Checkpoint) error {
	if err := s.FilesystemRunStore.PauseRun(ctx, id, cp); err != nil {
		return err
	}
	s.cancel(ErrRunInterrupted)
	return context.Canceled
}

// A quota claim preserves the paused conversation until its successor lands.
// An error recording the answer happens before the resumed executor can run.
func TestACPQuotaHandoffRecoversAnswerWrite(t *testing.T) {
	testACPAnswerRecovery(t, false)
}

// A drain between a durable pause and its reply must leave the interaction
// and conversation intact for the next owner.
func TestACPInterruptedAfterPauseCommit(t *testing.T) {
	testACPAnswerRecovery(t, true)
}

func testACPAnswerRecovery(t *testing.T, lostReply bool) {
	const id = "acp-ask-quota"
	ctx := t.Context()
	s, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	wf := enginefixture.CompileBotText(t, `agent ask:
  backend: claw
  model: "acp/test-model"
  interaction: human
  tools: [read_file]
  user: "Choose a colour."

workflow w:
  worktree: none
  sandbox: none
  entry: ask
  ask -> done
`)
	var calls, reads atomic.Int32
	engine := func(bank store.RunStore, options ...EngineOption) *Engine {
		t.Helper()
		client := acptest.Provider(t, func(req api.CreateMessageRequest) string {
			r, err := s.LoadRun(ctx, id)
			if err != nil || len(r.PendingModelEffects) != 1 {
				t.Errorf("missing reservation before prompt: %v", err)
			}
			n := calls.Add(1)
			if n == 1 {
				return `{"calls":[{"name":"ask_user","arguments":{"question":"Which colour?"}}]}`
			}
			last := req.Messages[len(req.Messages)-1].Content
			if len(last) != 1 || last[0].Type != "tool_result" || len(last[0].Content) != 1 {
				t.Error("missing tool result")
				return `{"text":"unexpected"}`
			}
			switch {
			case n == 2 && last[0].Content[0].Text == "cyan":
				return `{"calls":[{"name":"read_file","arguments":{"path":"cyan"}}]}`
			case n != 3 || last[0].Content[0].Text != "available":
				t.Errorf("unexpected conversation at prompt %d", n)
			}
			return `{"text":"selected cyan"}`
		})
		reg := model.NewRegistry()
		reg.Register("acp", func(string) (api.APIClient, error) { return client, nil })
		backends := delegate.NewRegistry()
		backends.Register(delegate.BackendClaw, model.NewClawBackend(reg, model.EventHooks{}, model.RetryPolicy{MaxAttempts: 1}))
		tr := tool.NewRegistry()
		schema := json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`)
		if err := tr.RegisterBuiltin("read_file", "check a colour", schema, func(context.Context, json.RawMessage) (string, error) {
			reads.Add(1)
			return "available", nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := tool.RegisterAskUser(tr, nil); err != nil {
			t.Fatal(err)
		}
		if err := tool.RegisterClawTodo(tr); err != nil {
			t.Fatal(err)
		}
		ws := t.TempDir()
		exec := model.NewClawExecutor(reg, wf, model.WithToolRegistry(tr), model.WithBackendRegistry(backends), model.WithWorkDir(ws))
		t.Cleanup(func() { _ = exec.Close() })
		return New(wf, bank, exec, append(options, WithWorkDir(ws))...)
	}
	if lostReply {
		runCtx, cancel := context.WithCancelCause(ctx)
		defer cancel(nil)
		if err := engine(acpLostPauseReply{s, cancel}).Run(runCtx, id, nil); !IsAmbiguousEffect(err) || !errors.Is(err, context.Canceled) {
			t.Fatalf("lost pause reply: %v", err)
		}
	} else if err := engine(s).Run(ctx, id, nil); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("initial pause: %v", err)
	}
	before, err := s.LoadRun(ctx, id)
	if err != nil || calls.Load() != 1 || before.Status != store.RunStatusPausedWaitingHuman || len(before.PendingModelEffects) != 0 || before.Checkpoint == nil || !before.Checkpoint.BackendModelEffect || before.Checkpoint.InteractionID == "" {
		t.Fatalf("missing guarded pause: %v", err)
	}
	answers := map[string]any{delegate.AskUserQuestionKey: "cyan"}
	quota := WithResumeCodemodeQuota(store.CodemodeScratchLimits{Entries: 7})
	// Exercise both the initial quota claim and a reclaim without a new quota.
	failAnswer := func(options ...EngineOption) {
		t.Helper()
		if err := engine(acpAnswerFaultStore{s}, options...).Resume(ctx, id, answers); !errors.Is(err, errHandoffAnswerWrite) {
			t.Fatalf("expected answer write failure: %v", err)
		}
		parked, err := s.LoadRun(ctx, id)
		if err != nil || parked.Status != store.RunStatusFailedResumable || parked.ResumePauseHandoff == nil ||
			parked.ResumePauseHandoff.InteractionID != before.Checkpoint.InteractionID || calls.Load() != 1 || reads.Load() != 0 {
			t.Fatalf("original handoff was not parked, calls=%d reads=%d: %v", calls.Load(), reads.Load(), err)
		}
		if len(parked.PendingModelEffects) != 0 {
			t.Error("answer write failure left a reservation without dispatching a prompt")
		}
	}
	if !lostReply {
		failAnswer(quota)
		failAnswer()
	}
	if err := engine(s).Resume(ctx, id, answers); err != nil {
		t.Fatalf("retry: %v", err)
	}
	done, err := s.LoadRun(ctx, id)
	if err != nil || done.Status != store.RunStatusFinished || done.ResumePauseHandoff != nil || len(done.PendingModelEffects) != 0 ||
		(!lostReply && (done.CodemodeBoundsOverride == nil || done.CodemodeBoundsOverride.StoreEntries != 7)) || calls.Load() != 3 || reads.Load() != 1 {
		t.Fatalf("expected one successful continuation with original quota, calls=%d reads=%d: %v", calls.Load(), reads.Load(), err)
	}
}
