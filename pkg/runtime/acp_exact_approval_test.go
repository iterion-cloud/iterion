package runtime_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/acptest"
	"github.com/iterion-cloud/iterion/pkg/backend/acp"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/backend/permission"
	"github.com/iterion-cloud/iterion/pkg/backend/tool"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// A queued approval is claimed through its own CAS. A runner that lost
// capacity must leave it untouched. Of two admitted runners only one may
// spend the approval, even when both reached the claim with a valid answer.
func TestACPQueuedApprovalChecksGuardAndElectsOneRunner(t *testing.T) {
	t.Run("one_approval", func(t *testing.T) { checkACPApprovalResume(t, false, false) })
	t.Run("two_approvals", func(t *testing.T) { checkACPApprovalResume(t, true, false) })
}

// A tool that was allowed in the batch preceding the approval must not
// repeat if the next launcher fails before it can even submit a prompt.
func TestACPApprovedToolBeforeNextPrompt(t *testing.T) {
	checkACPApprovalResume(t, false, true)
}

func checkACPApprovalResume(t *testing.T, repeat, cutAfterApproval bool) {
	const id = "approval"
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	root := t.TempDir()
	open := func() *store.FilesystemRunStore {
		s, err := store.New(root)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	var approved, second, checks, prompts, claimed atomic.Int32
	wantTurns, wantSecond := int32(3), int32(0)
	if repeat {
		wantTurns, wantSecond = 4, 1
	}
	engine := func(options ...runtime.EngineOption) *runtime.Engine {
		t.Helper()
		wf := compileGuaranteeBot(t, `prompt p:
  Read the label and check it.
agent judge:
  backend: claw
  model: "acp/test-model"
  system: p
  user: p
  permission: ask
  allow: ["Read(check.txt)"]
  tools: [read_file]
  publish: verdict
workflow w:
  entry: judge
  budget:
    max_tokens: 1000
  worktree: none
  sandbox: none
  judge -> done
`)
		tr := tool.NewRegistry()
		if err := tr.RegisterBuiltin("read_file", "read a label", json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`),
			func(_ context.Context, raw json.RawMessage) (string, error) {
				switch string(raw) {
				case `{"path":"labels.json"}`:
					approved.Add(1)
					return "cyan", nil
				case `{"path":"second.json"}`:
					second.Add(1)
					return "green", nil
				case `{"path":"check.txt"}`:
					checks.Add(1)
					return "confirmed", nil
				default:
					return "", errors.New("unexpected read")
				}
			}); err != nil {
			t.Fatal(err)
		}
		if err := tool.RegisterClawTodo(tr); err != nil {
			t.Fatal(err)
		}
		client := acptest.Provider(t, func(req api.CreateMessageRequest) string {
			n := prompts.Add(1)
			if cutAfterApproval {
				return `{"calls":[{"name":"read_file","arguments":{"path":"check.txt"}},{"name":"read_file","arguments":{"path":"labels.json"}}]}`
			}
			if n == 1 {
				return `{"calls":[{"name":"read_file","arguments":{"path":"labels.json"}}]}`
			}
			last := req.Messages[len(req.Messages)-1].Content
			if len(last) != 1 || last[0].IsError || len(last[0].Content) != 1 {
				t.Error("missing tool result")
				return `{"text":"unexpected"}`
			}
			result := last[0].Content[0].Text
			switch {
			case repeat && n == 2 && result == "cyan":
				return `{"calls":[{"name":"read_file","arguments":{"path":"second.json"}}]}`
			case !repeat && n == 2 && result == "cyan", repeat && n == 3 && result == "green":
				// Claw requires one new tool call on resume. This one has
				// its own allow rule and must not consume the approval.
				return `{"calls":[{"name":"read_file","arguments":{"path":"check.txt"}}]}`
			case n == wantTurns && result == "confirmed":
				return `{"text":"done"}`
			}
			t.Errorf("unexpected ACP turn %d", n)
			return `{"text":"unexpected"}`
		})
		if cutAfterApproval && approved.Load() == 0 {
			provision := client.Open
			client.Open = func(ctx context.Context, limits acp.Limits) (acp.TurnLaunch, error) {
				if approved.Load() != 0 {
					return acp.TurnLaunch{}, errors.New("launcher closed after approval")
				}
				return provision(ctx, limits)
			}
		}
		reg := model.NewRegistry()
		reg.Register("acp", func(string) (api.APIClient, error) { return client, nil })
		br := delegate.NewRegistry()
		retry := model.RetryPolicy{MaxAttempts: 1, MaxAttemptsTransient: 1, BackoffBase: time.Millisecond}
		br.Register(delegate.BackendClaw, model.NewClawBackend(reg, model.EventHooks{}, retry))
		work := t.TempDir()
		exec := model.NewClawExecutor(reg, wf, model.WithToolRegistry(tr), model.WithBackendRegistry(br),
			model.WithWorkDir(work), model.WithLogger(iterlog.Nop()), model.WithRetryPolicy(retry))
		t.Cleanup(func() { _ = exec.Close() })
		defaults := []runtime.EngineOption{runtime.WithWorkDir(work), runtime.WithLogger(iterlog.Nop()),
			runtime.WithOnResumeClaimed(func() { claimed.Add(1) })}
		return runtime.New(wf, open(), exec, append(defaults, options...)...)
	}
	if err := engine().Run(ctx, id, nil); !errors.Is(err, runtime.ErrRunPaused) || approved.Load() != 0 {
		t.Fatalf("want a pause before dispatch: %v", err)
	}
	s := open()
	paused, err := s.LoadRun(ctx, id)
	if err != nil || paused.Checkpoint == nil || paused.Checkpoint.InteractionID == "" || len(paused.Checkpoint.BackendPermissionInput) == 0 {
		t.Fatalf("missing pending approval: %v", err)
	}
	if cp := paused.Checkpoint; cp.BudgetTokensUsed != 13 || cp.BudgetUnreportedCalls != 0 {
		t.Errorf("pre-approval charge %d tokens, %d unknown, want 13/0", cp.BudgetTokensUsed, cp.BudgetUnreportedCalls)
	}
	interaction := paused.Checkpoint.InteractionID
	answers := func() map[string]any {
		return map[string]any{delegate.AskUserQuestionKey: "allow", permission.ApprovalInteractionKey: interaction}
	}
	if cutAfterApproval {
		if !paused.Checkpoint.BackendModelEffect || checks.Load() != 1 {
			t.Fatal("missing protected batch prefix")
		}
		var checkedClaim atomic.Bool
		atClaim := runtime.WithOnResumeClaimed(func() {
			checkedClaim.Store(true)
			r, err := s.LoadRun(ctx, id)
			if err != nil || len(r.PendingModelEffects) != 1 || approved.Load() != 0 {
				t.Errorf("approval claim failed to reserve the effect: %v", err)
			}
		})
		if err := engine(atClaim).Resume(ctx, id, answers()); !runtime.IsAmbiguousEffect(err) {
			t.Fatalf("approval exit: %v", err)
		}
		if err := engine(runtime.WithForceResume(true)).Resume(ctx, id, nil); !runtime.IsAmbiguousEffect(err) {
			t.Fatalf("forced replay: %v", err)
		}
		if !checkedClaim.Load() || approved.Load() != 1 || prompts.Load() != 1 || checks.Load() != 1 {
			t.Fatalf("approved calls = %d, prompts = %d, prefix = %d", approved.Load(), prompts.Load(), checks.Load())
		}
		return
	}
	flip, ok, err := s.FlipToQueued(ctx, id, store.RunStatusPausedWaitingHuman, time.Now())
	if err != nil || !ok {
		t.Fatalf("queue approval: %v", err)
	}
	attempt := runtime.WithQueuedAttempt(flip.At)
	refuse := runtime.WithResumeClaimGuard(func(context.Context, *store.Run) error {
		return store.ErrCapacityPlaceLost
	})
	if err := engine(attempt, refuse).Resume(ctx, id, answers()); !errors.Is(err, store.ErrCapacityPlaceLost) {
		t.Fatalf("lost capacity did not refuse approval: %v", err)
	}
	queued, err := s.LoadRun(ctx, id)
	if err != nil || queued.Status != store.RunStatusQueued || queued.ToolApprovalClaim != nil || len(queued.SpentToolApprovals) != 0 ||
		claimed.Load() != 0 || approved.Load() != 0 || prompts.Load() != 1 {
		t.Fatalf("the refused runner changed the pending approval: %v", err)
	}
	question, err := s.LoadInteraction(ctx, id, interaction)
	if err != nil || question.AnsweredAt != nil {
		t.Fatalf("the refused runner recorded an answer: %v", err)
	}

	ready, release := make(chan struct{}, 2), make(chan struct{})
	gate := runtime.WithResumeClaimGuard(func(ctx context.Context, r *store.Run) error {
		if r.Status != store.RunStatusQueued || r.Checkpoint == nil || r.Checkpoint.InteractionID != interaction {
			return errors.New("unexpected approval revision")
		}
		ready <- struct{}{}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-release:
			return nil
		}
	})
	results := make(chan error, 2)
	for range 2 {
		e := engine(attempt, gate)
		go func() { results <- e.Resume(ctx, id, answers()) }()
		select {
		case <-ready:
		case err := <-results:
			t.Fatalf("resume did not reach the approval claim: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	close(release)
	a, b := <-results, <-results
	if a == nil || errors.Is(a, runtime.ErrRunPaused) {
		a, b = b, a
	}
	if a == nil || !strings.Contains(a.Error(), "exact tool approval resume is stale or already consumed") {
		t.Fatalf("want one winner and one stale approval: %v / %v", a, b)
	}
	first := interaction
	if repeat {
		if !errors.Is(b, runtime.ErrRunPaused) {
			t.Fatalf("expected a second approval request: %v", b)
		}
		waiting, err := s.LoadRun(ctx, id)
		if err != nil || waiting.Status != store.RunStatusPausedWaitingHuman || len(waiting.PendingModelEffects) != 0 || waiting.Checkpoint == nil ||
			waiting.Checkpoint.InteractionID == "" || waiting.Checkpoint.InteractionID == first ||
			approved.Load() != 1 || second.Load() != 0 || prompts.Load() != 2 {
			t.Fatalf("missing second approval: %v", err)
		}
		if cp := waiting.Checkpoint; cp.BudgetTokensUsed != 26 || cp.BudgetUnreportedCalls != 0 {
			t.Errorf("after first approval charge %d tokens, %d unknown, want 26/0", cp.BudgetTokensUsed, cp.BudgetUnreportedCalls)
		}
		interaction = waiting.Checkpoint.InteractionID
		b = engine().Resume(ctx, id, answers())
	}
	if b != nil {
		t.Fatalf("resume: %v", b)
	}
	done, err := s.LoadRun(ctx, id)
	if err != nil || done.Status != store.RunStatusFinished || len(done.PendingModelEffects) != 0 || done.ToolApprovalClaim != nil || done.UnresolvedToolApproval != "" ||
		len(done.SpentToolApprovals) != 1+int(wantSecond) || done.SpentToolApprovals[0] != first || done.SpentToolApprovals[wantSecond] != interaction ||
		claimed.Load() != 1+wantSecond || approved.Load() != 1 || second.Load() != wantSecond || checks.Load() != 1 || prompts.Load() != wantTurns {
		t.Fatalf("claims=%d approved=%d checks=%d prompts=%d err=%v", claimed.Load(), approved.Load(), checks.Load(), prompts.Load(), err)
	}
	if done.Checkpoint == nil {
		t.Fatal("missing approved run checkpoint")
	}
	if cp := done.Checkpoint; cp.BudgetTokensUsed != 13*int(wantTurns) || cp.BudgetUnreportedCalls != 0 {
		t.Errorf("approved run charge %d tokens, %d unknown, want %d/0", cp.BudgetTokensUsed, cp.BudgetUnreportedCalls, 13*wantTurns)
	}
	out, err := s.LoadLatestArtifact(ctx, id, "judge")
	if err != nil || out.Data["text"] != "done" {
		t.Fatalf("missing answer after approval: %v", err)
	}
}
