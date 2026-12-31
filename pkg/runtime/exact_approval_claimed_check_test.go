package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/backend/permission"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// approvalClaimSpy counts the claim writer's failures (FailOwnedToolApproval).
// With parkedTokens set, it parks the run's pause with that token counter:
// what an engine that booked an unbookable figure as is left, which the
// resume's restore refuses and latches. Once armed, it hands the run to a
// successor the moment this attempt's run_resumed lands: the run is queued
// again and another delivery claims it `running` for itself — a failure
// resume after an operator's cancel and resume, which holds no approval claim.
type approvalClaimSpy struct {
	*store.FilesystemRunStore
	ownedFailures atomic.Int32
	parkedTokens  int
	handOver      bool
	handedOver    bool
}

func (s *approvalClaimSpy) PauseRun(ctx context.Context, id string, cp *store.Checkpoint) error {
	if s.parkedTokens == 0 {
		return s.FilesystemRunStore.PauseRun(ctx, id, cp)
	}
	parked := *cp
	parked.BudgetTokensUsed = s.parkedTokens
	return s.FilesystemRunStore.PauseRun(ctx, id, &parked)
}

func (s *approvalClaimSpy) FailOwnedToolApproval(ctx context.Context, id string, claim store.ToolApprovalClaim, cp *store.Checkpoint, reason string, code store.FailureCode) (store.FailureCode, error) {
	s.ownedFailures.Add(1)
	return s.FilesystemRunStore.FailOwnedToolApproval(ctx, id, claim, cp, reason, code)
}

func (s *approvalClaimSpy) AppendEvent(ctx context.Context, id string, ev store.Event) (*store.Event, error) {
	appended, err := s.FilesystemRunStore.AppendEvent(ctx, id, ev)
	if err != nil || ev.Type != store.EventRunResumed || !s.handOver || s.handedOver {
		return appended, err
	}
	s.handedOver = true
	if err := s.UpdateRunStatus(ctx, id, store.RunStatusQueued, ""); err != nil {
		return nil, err
	}
	if won, err := s.UpdateRunStatusIf(ctx, id, store.RunStatusRunning, "", []store.RunStatus{store.RunStatusQueued}); err != nil || !won {
		return nil, errors.Join(errors.New("fixture: the successor could not claim the run"), err)
	}
	return appended, nil
}

// pauseOnExactApproval launches a claw-backed worker whose first turn asks
// for a tool's exact approval, and returns the paused run's checkpoint.
func pauseOnExactApproval(t *testing.T, s store.RunStore, id string) *store.Checkpoint {
	t.Helper()
	x := newStubExecutor()
	x.on("worker", func(map[string]any) (map[string]any, error) {
		return nil, &model.ErrNeedsInteraction{
			NodeID: "worker", Questions: map[string]any{"approval": "approve bash?"},
			SessionID: "session-approval", Backend: delegate.BackendClaw,
			PermissionInput: json.RawMessage(`{"tool":"bash"}`),
		}
	})
	if err := New(interactionWorkflow(ir.InteractionHuman), s, x).Run(context.Background(), id, nil); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("Run = %v, want the exact approval's pause", err)
	}
	r, err := s.LoadRun(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if r.Checkpoint == nil || r.Checkpoint.InteractionID == "" || len(r.Checkpoint.BackendPermissionInput) == 0 {
		t.Fatalf("checkpoint %+v, want an exact approval pause", r.Checkpoint)
	}
	return r.Checkpoint
}

// exactApprovalCheckRows are the two checks a resumed exact approval makes
// once its claim landed: the approval names another interaction, or the
// paused question carries no valid permission marker. answer prepares the
// row and returns the answers the resume ships.
var exactApprovalCheckRows = []struct {
	name   string
	reason string
	answer func(t *testing.T, s store.RunStore, id string, cp *store.Checkpoint) map[string]any
}{
	{
		// The answer the interaction already holds — a resume that ships
		// none goes on from it — approves without naming this pause.
		name:   "mismatched interaction",
		reason: "approval does not match the pending interaction",
		answer: func(t *testing.T, s store.RunStore, id string, cp *store.Checkpoint) map[string]any {
			t.Helper()
			interaction, err := s.LoadInteraction(context.Background(), id, cp.InteractionID)
			if err != nil {
				t.Fatal(err)
			}
			interaction.Answers = map[string]any{delegate.AskUserQuestionKey: permission.AnswerAllowOnce, permission.ApprovalInteractionKey: "an-earlier-question"}
			if err := s.WriteInteraction(context.Background(), interaction); err != nil {
				t.Fatal(err)
			}
			return nil
		},
	},
	{
		// The paused question holds no permission marker to bind the
		// approval to a tool.
		name:   "invalid permission marker",
		reason: "exact approval has no valid permission marker",
		answer: func(t *testing.T, _ store.RunStore, _ string, cp *store.Checkpoint) map[string]any {
			t.Helper()
			if _, ok := cp.InteractionQuestions[permission.InteractionMarkerKey]; ok {
				t.Fatalf("questions %v carry a marker: the row needs none", cp.InteractionQuestions)
			}
			return map[string]any{delegate.AskUserQuestionKey: permission.AnswerAllowOnce, permission.ApprovalInteractionKey: cp.InteractionID}
		},
	},
}

// An exact approval that fails one of its own checks after its claim landed
// is failed by the claim's writer (failClaimedApproval), as every other
// failure of a claimed approval is: FailOwnedToolApproval records the failure
// on the run that still holds this attempt's claim and releases it, and the
// record says no platform continuation exists. Red when the run's own writer
// records it (failRunWithCheckpoint), which never asks whether the claim is
// still this attempt's.
func TestAnExactApprovalsFailedCheckIsWrittenByTheClaimsWriter(t *testing.T) {
	for _, row := range exactApprovalCheckRows {
		t.Run(row.name, func(t *testing.T) {
			fs, err := store.New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			s := &approvalClaimSpy{FilesystemRunStore: fs}
			const id = "exact-check"
			r, err := resumeOnAFailedExactCheck(t, s, id, row.answer)
			if err == nil || !strings.Contains(err.Error(), row.reason) {
				t.Fatalf("Resume = %v; want the check's failure, %q", err, row.reason)
			}
			if r.Status != store.RunStatusFailedResumable || r.FailureCode != ErrCodeExecutionFailed || !strings.Contains(r.Error, row.reason) || r.ToolApprovalClaim != nil {
				t.Fatalf("run %s (%s) %q, claim %+v; want failed_resumable naming the check, the claim released", r.Status, r.FailureCode, r.Error, r.ToolApprovalClaim)
			}
			if r.ContinuationState != store.ContinuationFinal {
				t.Fatalf("continuation %q; want %q, the claim writer's record", r.ContinuationState, store.ContinuationFinal)
			}
			if n := countOutcomeEvent(t, fs, id, store.EventRunFailed); n != 1 {
				t.Fatalf("%d run_failed announced; want one for the landed failure", n)
			}
		})
	}
}

// The resume's restore refused the checkpoint's token counter, and the
// refusal is latched when the approval fails its check: the claim's writer
// reads the latch (withSpendRefusal) and the run ends SPEND_REFUSED, the
// check's words in the record beside the refusal's — never a code a resume
// re-drives past the refused figure. Red when the run's own writer records it.
func TestAnExactApprovalsFailedCheckEndsOnALatchedRefusalThroughTheClaimsWriter(t *testing.T) {
	for _, row := range exactApprovalCheckRows {
		t.Run(row.name, func(t *testing.T) {
			fs, err := store.New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			s := &approvalClaimSpy{FilesystemRunStore: fs, parkedTokens: -5000}
			const id = "exact-check-refused"
			r, err := resumeOnAFailedExactCheck(t, s, id, row.answer)
			if !errors.Is(err, errSpendRefused) || !strings.Contains(err.Error(), row.reason) {
				t.Fatalf("Resume = %v; want the latched refusal, with the check's words", err)
			}
			if r.Status != store.RunStatusFailedResumable || r.FailureCode != store.FailureSpendRefused || !strings.Contains(r.Error, "budget_tokens_used -5000 is negative") || r.ToolApprovalClaim != nil {
				t.Fatalf("run %s (%s) %q, claim %+v; want failed_resumable SPEND_REFUSED naming the refused counter, the claim released", r.Status, r.FailureCode, r.Error, r.ToolApprovalClaim)
			}
			if n := countOutcomeEvent(t, fs, id, store.EventRunFailed); n != 1 {
				t.Fatalf("%d run_failed announced; want one for the landed failure", n)
			}
		})
	}
}

// resumeOnAFailedExactCheck pauses id on an exact approval, prepares the
// check the approval fails (answer), resumes it, and returns the run it left
// and the resume's error. The claim's writer must have recorded the
// failure, once, and the node must not have run again.
func resumeOnAFailedExactCheck(t *testing.T, s *approvalClaimSpy, id string, answer func(*testing.T, store.RunStore, string, *store.Checkpoint) map[string]any) (*store.Run, error) {
	t.Helper()
	cp := pauseOnExactApproval(t, s, id)
	answers := answer(t, s, id, cp)
	calls := 0
	x := newStubExecutor()
	x.on("worker", func(map[string]any) (map[string]any, error) { calls++; return map[string]any{"result": "ran"}, nil })
	resumeErr := New(interactionWorkflow(ir.InteractionHuman), s, x).Resume(context.Background(), id, answers)
	if calls != 0 {
		t.Fatalf("the worker ran %d time(s) after a failed check (Resume = %v)", calls, resumeErr)
	}
	if n := s.ownedFailures.Load(); n != 1 {
		t.Fatalf("FailOwnedToolApproval ran %d time(s) (Resume = %v); want the claim's writer to record the failure once", n, resumeErr)
	}
	r, err := s.LoadRun(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return r, resumeErr
}

// A successor took the run after this attempt's claim landed: the run was
// queued again and another delivery claimed it `running` for itself. This
// attempt's failed check writes nothing over the successor's run: the claim's
// writer declines a run that no longer holds this attempt's claim, the resume
// hands back the supersession, and nothing is announced. Red when the run's
// own writer, which holds no claim and no execution grant here, records the
// failure over the successor's `running` run.
func TestAnExactApprovalsFailedCheckLeavesASuccessorsClaimAlone(t *testing.T) {
	for _, row := range exactApprovalCheckRows {
		t.Run(row.name, func(t *testing.T) {
			fs, err := store.New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			s := &approvalClaimSpy{FilesystemRunStore: fs}
			const id = "exact-check-successor"
			cp := pauseOnExactApproval(t, s, id)
			answers := row.answer(t, s, id, cp)
			s.handOver = true
			e := New(interactionWorkflow(ir.InteractionHuman), s, newStubExecutor())
			if e.correctionProtocolCapable() {
				t.Fatal("the engine holds an execution grant: its own writer would be fenced, and this test proves nothing")
			}
			err = e.Resume(context.Background(), id, answers)
			if !s.handedOver {
				t.Fatalf("the successor never claimed the run (Resume = %v)", err)
			}
			if !errors.Is(err, ErrResumeSuperseded) {
				t.Fatalf("Resume = %v; want the supersession: the claim is the successor's", err)
			}
			r, err := fs.LoadRun(context.Background(), id)
			if err != nil {
				t.Fatal(err)
			}
			if r.Status != store.RunStatusRunning || r.FailureCode != "" || r.Error != "" {
				t.Fatalf("run %s (%s) %q; want the successor's run left running", r.Status, r.FailureCode, r.Error)
			}
			if n := countOutcomeEvent(t, fs, id, store.EventRunFailed); n != 0 {
				t.Fatalf("%d run_failed announced for a failure written over the successor's run", n)
			}
		})
	}
}
