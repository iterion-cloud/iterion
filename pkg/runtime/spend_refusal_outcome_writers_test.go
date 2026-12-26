package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/store"
)

var errOwnedApprovalFailureWrite = errors.New("owned approval failure: storage unavailable")

// unwrittenClaimedFailureStore parks the run's first pause with a token
// counter no booking could write — the resume refuses it and latches the
// refusal — and answers every owned approval failure with a storage error:
// the claim's writer could not record the failure.
type unwrittenClaimedFailureStore struct {
	*store.FilesystemRunStore
	approvalFailures atomic.Int32
}

func (s *unwrittenClaimedFailureStore) PauseRun(ctx context.Context, id string, cp *store.Checkpoint) error {
	parked := *cp
	parked.BudgetTokensUsed = -5000
	return s.FilesystemRunStore.PauseRun(ctx, id, &parked)
}

func (s *unwrittenClaimedFailureStore) FailOwnedToolApproval(context.Context, string, store.ToolApprovalClaim, *store.Checkpoint, string, store.FailureCode) (store.FailureCode, error) {
	s.approvalFailures.Add(1)
	return "", errOwnedApprovalFailureWrite
}

// A run resumed on an approval claim ends a latched refusal through the
// claim's own failure writer, FailOwnedToolApproval. When that write fails in
// storage, the storage error goes back to the caller and nothing is
// announced: the resume's exit must not record the refusal through the run's
// own writer in its place, which does not hold the claim. Red when the
// claim's storage error reaches the exit unsettled: the run's writer records
// SPEND_REFUSED over the claimed run and announces run_failed.
func TestAClaimedApprovalsUnwrittenFailureIsNotRecordedByTheRunsWriter(t *testing.T) {
	fs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := &unwrittenClaimedFailureStore{FilesystemRunStore: fs}
	x := newStubExecutor()
	calls := 0
	x.on("worker", func(map[string]any) (map[string]any, error) {
		calls++
		if calls == 1 {
			return nil, &model.ErrNeedsInteraction{
				NodeID: "worker", Questions: map[string]any{"approval": "approve?"},
				SessionID: "session-approval", Backend: delegate.BackendClaw,
				PermissionInput: json.RawMessage(`{"tool":"bash"}`),
			}
		}
		return map[string]any{"result": "ran"}, nil
	})
	const id = "claimed-failure-unwritten"
	wf := interactionWorkflow(ir.InteractionHuman)
	if err := New(wf, s, x).Run(context.Background(), id, nil); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("Run = %v, want the approval pause", err)
	}
	err = New(wf, s, x).Resume(context.Background(), id, map[string]any{delegate.AskUserQuestionKey: "no"})
	if !errors.Is(err, errOwnedApprovalFailureWrite) || !errors.Is(err, errSpendRefused) {
		t.Fatalf("Resume = %v, want the claim writer's storage error, with the refusal it could not record", err)
	}
	if n := s.approvalFailures.Load(); n != 1 || calls != 1 {
		t.Fatalf("owned approval failure tried %d time(s), the delegate ran %d time(s); want the claim's writer tried once and no re-invocation", n, calls)
	}
	run, err := fs.LoadRun(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != store.RunStatusRunning || run.FailureCode != "" || run.ToolApprovalClaim == nil {
		t.Fatalf("run %s (%s) %q, claim %+v; want it left running on its claim: no writer but the claim's records its failure", run.Status, run.FailureCode, run.Error, run.ToolApprovalClaim)
	}
	if n := countOutcomeEvent(t, fs, id, store.EventRunFailed); n != 0 {
		t.Fatalf("%d run_failed announced for a failure no write recorded", n)
	}
}

// The budget preflight of a resume (failSpentBudgetBeforeResume) judges the
// checkpoint's counters before any run state holds the latch. A counter no
// booking could have written is the restore's to refuse
// (restoredSpendCounters), which latches the refusal and ends the resume
// SPEND_REFUSED at its first transition, never auto-resumed. The preflight
// reads the counters as the restore does, so it does not park such a counter
// BUDGET_EXCEEDED first — a class whose remedy, raising the cap, cannot clear
// an infinite counter. A counter over the cap that a booking could have
// written still stops the resume. Red when the preflight restores the
// counters as is: the infinite cost reads as a cap crossing.
//
// Read at the preflight's decision, not through Engine.Resume: the
// filesystem store cannot encode a non-finite counter, which only a store
// that can (Mongo) hands back.
func TestTheBudgetPreflightLeavesAnUnbookableCounterToTheRefusal(t *testing.T) {
	wf := charResumeWF()
	wf.Budget = &ir.Budget{MaxCostUSD: 1.0, MaxTokens: 1000}
	e := New(wf, tmpStore(t), newStubExecutor())
	for _, tc := range []struct {
		name string
		cp   store.Checkpoint
		stop bool
	}{
		{"an infinite cost", store.Checkpoint{BudgetCostUSD: math.Inf(1)}, false},
		{"a cost that is not a number", store.Checkpoint{BudgetCostUSD: math.NaN()}, false},
		{"a negative cost beside a bookable token count", store.Checkpoint{BudgetCostUSD: -5, BudgetTokensUsed: 10}, false},
		{"a negative token count", store.Checkpoint{BudgetTokensUsed: -5000}, false},
		{"a bookable cost over the cap", store.Checkpoint{BudgetCostUSD: 5}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cp := tc.cp
			cp.NodeID = "step_b"
			check, _ := e.resumeBudgetStop(&store.Run{ID: "preflight", Checkpoint: &cp})
			if stopped := check != nil; stopped != tc.stop {
				t.Fatalf("preflight stop = %+v; want stopped=%v: a counter the restore refuses is no cap crossing, a bookable one over the cap is", check, tc.stop)
			}
		})
	}
	// The restore refuses what the preflight let through, naming it.
	rs := e.newRunState("preflight", nil)
	if err := restoreBudgetAccounting(rs, &store.Checkpoint{NodeID: "step_b", BudgetCostUSD: math.Inf(1)}); err != nil {
		t.Fatal(err)
	}
	if stop := rs.spendRefusalStop("step_b"); stop == nil || !strings.Contains(stop.Error(), "budget_cost_usd +Inf is not a finite number") {
		t.Fatalf("restored infinite cost latched %v; want the refusal naming the counter", stop)
	}
}
