package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"sync"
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
// written still stops the resume — unless the checkpoint also holds a counter
// the restore refuses: the refusal outranks the cap crossing. Red when the
// preflight restores the counters as is (the infinite cost reads as a cap
// crossing), or judges the bookable counters beside a refused one.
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
		{"a negative token count beside a bookable cost over the cap", store.Checkpoint{BudgetCostUSD: 5, BudgetTokensUsed: -5000}, false},
		{"an infinite cost beside a bookable token count over the cap", store.Checkpoint{BudgetCostUSD: math.Inf(1), BudgetTokensUsed: 5000}, false},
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

// refusedSpendCheckpointStore wraps the filesystem store: it records every
// status UpdateRunStatus writes, and it can rewrite the checkpoint a
// resumable failure parks — what an engine that booked an unbookable figure
// as is left.
type refusedSpendCheckpointStore struct {
	*store.FilesystemRunStore
	mu        sync.Mutex
	statuses  []store.RunStatus
	parkedAs  func(*store.Checkpoint)
	ownedFail atomic.Int32
}

func (s *refusedSpendCheckpointStore) UpdateRunStatus(ctx context.Context, id string, status store.RunStatus, msg string) error {
	s.mu.Lock()
	s.statuses = append(s.statuses, status)
	s.mu.Unlock()
	return s.FilesystemRunStore.UpdateRunStatus(ctx, id, status, msg)
}

func (s *refusedSpendCheckpointStore) written() []store.RunStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]store.RunStatus(nil), s.statuses...)
}

func (s *refusedSpendCheckpointStore) FailRunResumable(ctx context.Context, id string, cp *store.Checkpoint, msg string, code store.FailureCode) error {
	if s.parkedAs != nil && cp != nil {
		parked := *cp
		s.parkedAs(&parked)
		cp = &parked
	}
	return s.FilesystemRunStore.FailRunResumable(ctx, id, cp, msg, code)
}

func (s *refusedSpendCheckpointStore) FailOwnedToolApproval(ctx context.Context, id string, claim store.ToolApprovalClaim, cp *store.Checkpoint, msg string, code store.FailureCode) (store.FailureCode, error) {
	s.ownedFail.Add(1)
	return s.FilesystemRunStore.FailOwnedToolApproval(ctx, id, claim, cp, msg, code)
}

func newRefusedSpendCheckpointStore(t *testing.T) *refusedSpendCheckpointStore {
	t.Helper()
	fs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return &refusedSpendCheckpointStore{FilesystemRunStore: fs}
}

// The duration deadline cuts a node under the budget pause policy, and the
// cut attempt's booking refuses its `_tokens: -5000`. The deadline exit books
// the attempt, then parks the run through the budget-cap pause — before the
// dispatch's own read of the latch. The pause writer reads the latch first
// (pauseOperatorWithCheckpoint): the run ends SPEND_REFUSED, never auto-resumed,
// and no paused_operator or run_paused lands before it — a resumable park an
// operator's raise would resume past the refused figure, should the failure
// written after it never land. Red when the budget-cap pause skips the latch:
// paused_operator is written and run_paused announced, then the loop's exit
// writes the refusal over them.
func TestADeadlineCutRefusedSpendUnderThePausePolicyParksNothing(t *testing.T) {
	wf := &ir.Workflow{
		Name:  "deadline_refusal_pause",
		Entry: "a",
		Nodes: map[string]ir.Node{
			"a":    &ir.AgentNode{BaseNode: ir.BaseNode{ID: "a"}},
			"slow": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "slow"}},
			"done": &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}},
		},
		Edges:   []*ir.Edge{{From: "a", To: "slow"}, {From: "slow", To: "done"}},
		Schemas: map[string]*ir.Schema{},
		Prompts: map[string]*ir.Prompt{},
		Vars:    map[string]*ir.Var{},
		Loops:   map[string]*ir.Loop{},
		Budget:  &ir.Budget{MaxDuration: "300ms", OnExceeded: "pause"},
	}
	clockNow, spendTheCap := expireDurationBudget(t, wf)
	exec := &ctxBlockingExecutor{blockNode: "slow", usage: map[string]any{"_tokens": -5000}, expire: spendTheCap}
	s := newRefusedSpendCheckpointStore(t)
	eng := New(wf, s, exec)
	eng.budgetClock = clockNow
	err := eng.Run(context.Background(), "run", nil)
	if !exec.armed.Load() {
		t.Fatalf("node %q never ran under its budget deadline (%v): no deadline cut to book", exec.blockNode, err)
	}
	got := loadEndedRun(t, s, "run")
	if !errors.Is(err, errSpendRefused) || got.status != store.RunStatusFailedResumable || got.code != store.FailureSpendRefused {
		t.Fatalf("Engine.Run = %v, run %s (%s); want the refused spend ending the run", err, got.status, got.code)
	}
	if !strings.Contains(got.run.Error, `node "slow": spend refused: _tokens -5000 is negative`) {
		t.Fatalf("the run records %q; want slow's refusal", got.run.Error)
	}
	for _, status := range s.written() {
		if status == store.RunStatusPausedOperator {
			t.Fatalf("statuses written %v: a budget-cap park landed before the refusal", s.written())
		}
	}
	if paused, failed := countOutcomeEvent(t, s, "run", store.EventRunPaused), countOutcomeEvent(t, s, "run", store.EventRunFailed); paused != 0 || failed != 1 {
		t.Fatalf("%d run_paused, %d run_failed; want no pause announced and one failure", paused, failed)
	}
}

// A failed_resumable run whose checkpoint holds a negative token counter — no
// booking could have written it — beside a bookable cost over its cap. The
// resume's budget preflight judges no cap on such a checkpoint: the restore
// refuses the counter, and the resume ends SPEND_REFUSED before the node runs,
// not BUDGET_EXCEEDED, which would send the operator to raise a cap first.
// The next resume reads the failure's checkpoint, the refused counter now 0,
// and parks on the cost cap. Red when the preflight judges the bookable cost
// beside the refused counter: the first resume parks BUDGET_EXCEEDED.
func TestAResumedRefusedCounterOutranksABookableCapCrossing(t *testing.T) {
	wf := charResumeWF()
	wf.Budget = &ir.Budget{MaxCostUSD: 1.0}
	s := newRefusedSpendCheckpointStore(t)
	s.parkedAs = func(cp *store.Checkpoint) { cp.BudgetTokensUsed, cp.BudgetCostUSD = -5000, 5 }
	stepB := 0
	x := newStubExecutor()
	x.on("step_b", func(map[string]any) (map[string]any, error) {
		stepB++
		return nil, errors.New("step_b failed")
	})
	if err := New(wf, s, x).Run(context.Background(), "run", nil); err == nil {
		t.Fatal("step_b's failure was supposed to park the run")
	}
	parked := loadEndedRun(t, s, "run")
	if parked.status != store.RunStatusFailedResumable || parked.checkpoint == nil || parked.checkpoint.BudgetTokensUsed != -5000 || parked.checkpoint.BudgetCostUSD != 5 {
		t.Fatalf("run %s, checkpoint %+v; want failed_resumable holding tokens -5000 and cost 5", parked.status, parked.checkpoint)
	}
	s.parkedAs = nil
	err := New(wf, s, x).Resume(context.Background(), "run", nil)
	got := loadEndedRun(t, s, "run")
	if !errors.Is(err, errSpendRefused) || got.code != store.FailureSpendRefused || !strings.Contains(err.Error(), "budget_tokens_used -5000 is negative") {
		t.Fatalf("Resume = %v, run %s (%s); want the checkpoint's refused counter ending the resume, not the cost cap", err, got.status, got.code)
	}
	if stepB != 1 {
		t.Fatalf("step_b ran %d time(s); want the resume ended before it re-ran", stepB)
	}
	if got.checkpoint == nil || got.checkpoint.BudgetTokensUsed != 0 || got.checkpoint.BudgetCostUSD != 5 {
		t.Fatalf("failure checkpoint %+v; want the refused counter held as 0 beside the bookable cost", got.checkpoint)
	}
	err = New(wf, s, x).Resume(context.Background(), "run", nil)
	if got := loadEndedRun(t, s, "run"); !errors.Is(err, ErrBudgetExceeded) || got.code != store.FailureBudgetExceeded || stepB != 1 {
		t.Fatalf("the next Resume = %v, run %s (%s), step_b ran %d time(s); want the bookable cost parked on its cap", err, got.status, got.code, stepB)
	}
}

// A run resumed on an approval claim re-invokes its node, and the call fails
// with an output declaring `_tokens: -5000`. The booking of the failed output
// latches the refusal and the node fails with its own code; the claim's
// failure writer (failClaimedApproval) reads the latch, as the run's own does,
// and records SPEND_REFUSED, which nothing resumes automatically — not
// EXECUTION_FAILED, which the retry policy resumes past a figure no cap saw.
// Red when the claim's writer records the cause as is.
func TestAClaimedApprovalsFailedReinvocationEndsOnItsRefusedSpend(t *testing.T) {
	s := newRefusedSpendCheckpointStore(t)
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
		return map[string]any{"_tokens": -5000}, errors.New("re-invocation broke")
	})
	const id = "claimed-failure-refused"
	wf := interactionWorkflow(ir.InteractionHuman)
	if err := New(wf, s, x).Run(context.Background(), id, nil); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("Run = %v, want the approval pause", err)
	}
	err := New(wf, s, x).Resume(context.Background(), id, map[string]any{delegate.AskUserQuestionKey: "no"})
	got := loadEndedRun(t, s, id)
	if !errors.Is(err, errSpendRefused) || got.status != store.RunStatusFailedResumable || got.code != store.FailureSpendRefused {
		t.Fatalf("Resume = %v, run %s (%s); want the refused spend recorded, not the node's own code", err, got.status, got.code)
	}
	if !strings.Contains(got.run.Error, "re-invocation broke") || !strings.Contains(got.run.Error, `node "worker": spend refused: _tokens -5000 is negative`) {
		t.Fatalf("the run records %q; want the node's failure and its refused spend", got.run.Error)
	}
	if n := s.ownedFail.Load(); n != 1 || got.run.ToolApprovalClaim != nil || calls != 2 {
		t.Fatalf("claim writer called %d time(s), claim %+v, delegate ran %d time(s); want the claim's writer once, the claim released", n, got.run.ToolApprovalClaim, calls)
	}
}

// A child-resource restore that fails once the run ended is recorded over
// that end (recordResourceRestoreFailure), but never lowers a refused spend:
// over the verdict of the run's latch, which a parent latches its subbot
// node on, the park keeps SPEND_REFUSED and the refusal's remedy, its text
// naming the restore failure and the refused figure, and the error it
// returns carries the kept code, which the engine joins ahead of the run's
// end. An undecided remote effect outranks the refusal on the run's end, and
// the restore failure outranks that effect
// (TestChildResourcesAbandonedReaderReturnsBeforeRestore): over that end the
// park is RESOURCE_RESTORE_FAILED, and the latched refusal behind it is not
// promoted. Red when the park records RESOURCE_RESTORE_FAILED over the
// refusal, or SPEND_REFUSED over the undecided effect.
func TestARestoreFailureKeepsARefusedSpendsEnd(t *testing.T) {
	for _, tc := range []struct {
		name    string
		failure error
		ended   store.FailureCode
		want    store.FailureCode
		words   []string
	}{
		{"a refused spend", &RuntimeError{Code: ErrCodeExecutionFailed, Message: "boom"}, store.FailureSpendRefused, store.FailureSpendRefused,
			[]string{"resource restoration failed: restore: rename failed", "_tokens -5000 is negative", spendRefusedHint}},
		{"an undecided effect", &RuntimeError{Code: ErrCodeAmbiguousEffect, Message: "the push may have landed"}, store.FailureAmbiguousEffect, store.FailureResourceRestore,
			[]string{"restore: rename failed"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStatusWriterFixture(t)
			_ = f.rs.refuseSpend("step", errors.New("_tokens -5000 is negative"))
			end := f.e.failRunErrWithCheckpoint(f.rs, "step", tc.failure)
			prior, err := f.fs.LoadRun(context.Background(), statusWriterRun)
			if err != nil || prior.FailureCode != tc.ended {
				t.Fatalf("scenario broken: the run ended %+v, %v; want %s", prior, err, tc.ended)
			}
			// The end as the run could return it beside the latched refusal:
			// its sentinel rides the end whatever the code the writer kept,
			// so the undecided effect alone tells that end apart.
			end = errors.Join(end, f.rs.spendRefusal())
			hooks := f.hooks
			rerr := f.e.recordResourceRestoreFailure(f.rs.ctx, statusWriterRun, end, errors.New("restore: rename failed"))
			got, err := f.fs.LoadRun(context.Background(), statusWriterRun)
			if err != nil {
				t.Fatal(err)
			}
			if got.Status != store.RunStatusFailedResumable || got.FailureCode != tc.want {
				t.Fatalf("after the restore failure the run reads %s (%s) %q; want failed_resumable %s", got.Status, got.FailureCode, got.Error, tc.want)
			}
			for _, words := range tc.words {
				if !strings.Contains(got.Error, words) {
					t.Fatalf("the run's text %q does not name %q", got.Error, words)
				}
			}
			var rt *RuntimeError
			if !errors.As(rerr, &rt) || rt.Code != tc.want {
				t.Fatalf("returned %v; want %s", rerr, tc.want)
			}
			if f.hooks != hooks+1 {
				t.Fatalf("park hook fired %d time(s) for the restore failure, want once", f.hooks-hooks)
			}
		})
	}
}
