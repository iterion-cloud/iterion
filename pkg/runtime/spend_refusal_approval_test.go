package runtime_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/backend/permission"
	"github.com/iterion-cloud/iterion/pkg/backend/tool"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// claimedApproval is what a run resumed on an exact approval claim left: the
// error the resume returned, the run, its run_paused and run_failed counts,
// and how many times the approved tool ran.
type claimedApproval struct {
	err            error
	run            *store.Run
	paused, failed int
	toolRuns       int32
}

// resumeOnAClaim runs a claw node whose first turn asks to run a tool
// (permission: ask), pauses on the approval, then resumes with the approval:
// the tool runs, and second is the provider's next turn.
func resumeOnAClaim(t *testing.T, second func() []api.StreamEvent) claimedApproval {
	t.Helper()
	wf := compileGuaranteeBot(t, `prompt p:
  Choose a label.
agent chooser:
  backend: claw
  model: "test/test-model"
  system: p
  user: p
  permission: ask
  tools: [read_file]
workflow w:
  entry: chooser
  worktree: none
  sandbox: none
  chooser -> done
`)
	var count atomic.Int32
	tr := tool.NewRegistry()
	if err := tr.RegisterBuiltin("read_file", "look up a label", json.RawMessage(`{"type":"object"}`), func(context.Context, json.RawMessage) (string, error) {
		count.Add(1)
		return "cyan", nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := tool.RegisterClawTodo(tr); err != nil {
		t.Fatal(err)
	}
	client := &recoveryClient{fn: func(n int, _ api.CreateMessageRequest) ([]api.StreamEvent, error) {
		switch n {
		case 1:
			return guaranteeEvents(api.ContentBlock{Type: "tool_use", ID: "label-lookup", Name: "read_file", Input: map[string]any{"path": "labels.json"}}), nil
		case 2:
			return second(), nil
		default:
			t.Errorf("unexpected request %d: the run went on past the refused spend", n)
			return nil, errors.New("unexpected request")
		}
	}}
	reg := model.NewRegistry()
	reg.Register("test", func(string) (api.APIClient, error) { return client, nil })
	br := delegate.NewRegistry()
	retry := model.RetryPolicy{MaxAttempts: 1, BackoffBase: time.Millisecond}
	br.Register(delegate.BackendClaw, model.NewClawBackend(reg, model.EventHooks{}, retry))
	wd := t.TempDir()
	ex := model.NewClawExecutor(reg, wf, model.WithBackendRegistry(br), model.WithToolRegistry(tr), model.WithLogger(iterlog.Nop()), model.WithWorkDir(wd), model.WithRetryPolicy(retry))
	t.Cleanup(func() { _ = ex.Close() })
	s, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	engine := func() *runtime.Engine {
		return runtime.New(wf, s, ex, runtime.WithWorkDir(wd), runtime.WithLogger(iterlog.Nop()))
	}
	ctx := t.Context()
	const id = "refused-approval"
	if err := engine().Run(ctx, id, nil); !errors.Is(err, runtime.ErrRunPaused) {
		t.Fatalf("want the first approval's pause, got %v", err)
	}
	r, err := s.LoadRun(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	var got claimedApproval
	got.err = engine().Resume(ctx, id, map[string]any{delegate.AskUserQuestionKey: "allow", "_approval_interaction_id": r.Checkpoint.InteractionID})
	if got.run, err = s.LoadRun(ctx, id); err != nil {
		t.Fatal(err)
	}
	events, err := s.LoadEvents(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range events {
		switch ev.Type {
		case store.EventRunPaused:
			got.paused++
		case store.EventRunFailed:
			got.failed++
		}
	}
	got.toolRuns = count.Load()
	return got
}

// requireEndedOnTheClaim pins how a refused spend ends a run resumed on an
// approval claim: through the claim's own failure writer, the claim released,
// one run_failed, no second question asked. The approved call ran without a
// durable continuation, so the store records AMBIGUOUS_EFFECT, which outranks
// the refusal — a resume must wait for an operator who knows whether the
// tool's effect landed — and the refusal is the record's text.
func requireEndedOnTheClaim(t *testing.T, got claimedApproval) {
	t.Helper()
	if !runtime.IsAmbiguousEffect(got.err) || !strings.Contains(got.err.Error(), "spend refused") {
		t.Fatalf("Resume = %v; want the refused spend ending the run, recorded as the approved call's undecided effect", got.err)
	}
	r := got.run
	if r.Status != store.RunStatusFailedResumable || r.FailureCode != store.FailureAmbiguousEffect || !strings.Contains(r.Error, "spend refused") {
		t.Fatalf("run %s (%s) %q; want failed_resumable, AMBIGUOUS_EFFECT, the refusal in its text", r.Status, r.FailureCode, r.Error)
	}
	if r.ToolApprovalClaim != nil || got.toolRuns != 1 {
		t.Fatalf("claim %+v, the tool ran %d time(s); want the claim released and the approved call run once", r.ToolApprovalClaim, got.toolRuns)
	}
	if got.paused != 1 || got.failed != 1 {
		t.Fatalf("%d run_paused, %d run_failed; want the first approval's pause and one failure", got.paused, got.failed)
	}
}

// The provider's next turn asks for a second approval while reporting a
// negative prompt count. The claim's usage collector refuses it — a refused
// spend, latched — and the re-pause that would park the run for the second
// approval ends it instead.
func TestAClaimedApprovalsRePauseEndsTheRunOnARefusedSpend(t *testing.T) {
	requireEndedOnTheClaim(t, resumeOnAClaim(t, func() []api.StreamEvent {
		events := guaranteeEvents(api.ContentBlock{Type: "tool_use", ID: "second-lookup", Name: "read_file", Input: map[string]any{"path": "colors.json"}})
		events[0].InputTokens = -5000
		return events
	}))
}

// convolessClawBackend serves a claw node as a permission pause: the first
// turn asks to run read_file with a durable conversation, every later turn
// asks again without one, reporting secondTokens.
type convolessClawBackend struct {
	calls        atomic.Int32
	secondTokens int
}

func (b *convolessClawBackend) CarriesExactValues() bool { return true }

func (b *convolessClawBackend) Execute(context.Context, delegate.Task) (delegate.Result, error) {
	questions := map[string]any{permission.InteractionMarkerKey: permission.Marker("read_file", map[string]any{"path": "labels.json"}, "read_file")}
	res := delegate.Result{
		Output:                 map[string]any{"_needs_interaction": true, "_interaction_questions": questions},
		SessionID:              "session-approval",
		PendingPermissionInput: json.RawMessage(`{"path":"labels.json"}`),
		PendingToolUseID:       "label-lookup",
		Tokens:                 10,
	}
	if b.calls.Add(1) == 1 {
		res.PendingConversation = json.RawMessage(`[{"role":"user","content":[{"type":"text","text":"Choose a label."}]}]`)
		return res, nil
	}
	res.Tokens = b.secondTokens
	return res, nil
}

// ownedFailureCountingStore counts the approval claim's own failure writes.
type ownedFailureCountingStore struct {
	*store.FilesystemRunStore
	owned atomic.Int32
}

func (s *ownedFailureCountingStore) FailOwnedToolApproval(ctx context.Context, id string, claim store.ToolApprovalClaim, cp *store.Checkpoint, msg string, code store.FailureCode) (store.FailureCode, error) {
	s.owned.Add(1)
	return s.FilesystemRunStore.FailOwnedToolApproval(ctx, id, claim, cp, msg, code)
}

// A run resumed on an approval claim re-invokes its claw node, which asks
// again with no durable conversation to resume: the run ends AMBIGUOUS_EFFECT,
// through the claim's own failure writer, which releases the claim — with the
// turn's usage refused (a negative count, latched) or bookable alike. Red when
// the early return goes back raw: with a refusal latched, the resume's exit
// records it through the run's own writer, which does not hold the claim;
// with none, nothing records it and the run stays running on its claim.
func TestAClaimedApprovalsConversationlessRePauseEndsOnTheClaim(t *testing.T) {
	for _, tc := range []struct {
		name   string
		tokens int
	}{
		{"usage refused", -5000},
		{"usage bookable", 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wf := compileGuaranteeBot(t, `prompt p:
  Choose a label.
agent chooser:
  backend: claw
  model: "test/test-model"
  system: p
  user: p
  permission: ask
  tools: [read_file]
workflow w:
  entry: chooser
  worktree: none
  sandbox: none
  chooser -> done
`)
			tr := tool.NewRegistry()
			if err := tr.RegisterBuiltin("read_file", "look up a label", json.RawMessage(`{"type":"object"}`), func(context.Context, json.RawMessage) (string, error) { return "cyan", nil }); err != nil {
				t.Fatal(err)
			}
			if err := tool.RegisterClawTodo(tr); err != nil {
				t.Fatal(err)
			}
			backend := &convolessClawBackend{secondTokens: tc.tokens}
			br := delegate.NewRegistry()
			br.Register(delegate.BackendClaw, backend)
			wd := t.TempDir()
			ex := model.NewClawExecutor(model.NewRegistry(), wf, model.WithBackendRegistry(br), model.WithToolRegistry(tr), model.WithLogger(iterlog.Nop()), model.WithWorkDir(wd))
			t.Cleanup(func() { _ = ex.Close() })
			fs, err := store.New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			s := &ownedFailureCountingStore{FilesystemRunStore: fs}
			engine := func() *runtime.Engine {
				return runtime.New(wf, s, ex, runtime.WithWorkDir(wd), runtime.WithLogger(iterlog.Nop()))
			}
			ctx := t.Context()
			const id = "conversationless-repause"
			if err := engine().Run(ctx, id, nil); !errors.Is(err, runtime.ErrRunPaused) {
				t.Fatalf("want the first approval's pause, got %v", err)
			}
			err = engine().Resume(ctx, id, map[string]any{delegate.AskUserQuestionKey: "no"})
			if !runtime.IsAmbiguousEffect(err) || !strings.Contains(err.Error(), "no durable conversation") {
				t.Fatalf("Resume = %v; want the conversationless re-pause ending the run undecided", err)
			}
			r, err := s.LoadRun(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if r.Status != store.RunStatusFailedResumable || r.FailureCode != store.FailureAmbiguousEffect || r.ToolApprovalClaim != nil {
				t.Fatalf("run %s (%s) %q, claim %+v; want failed_resumable AMBIGUOUS_EFFECT, the claim released", r.Status, r.FailureCode, r.Error, r.ToolApprovalClaim)
			}
			if n := s.owned.Load(); n != 1 || backend.calls.Load() != 2 {
				t.Fatalf("claim writer called %d time(s), backend ran %d time(s); want the failure written once, by the claim's writer", n, backend.calls.Load())
			}
			events, err := s.LoadEvents(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			failed := 0
			for _, ev := range events {
				if ev.Type == store.EventRunFailed {
					failed++
				}
			}
			if failed != 1 {
				t.Fatalf("%d run_failed; want one", failed)
			}
		})
	}
}
