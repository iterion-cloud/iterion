package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// fencedCounterStore parks every pause with the checkpoint's token counter at
// -5000 — what an engine that booked `_tokens: -5000` as is left — and counts
// the resumable failures written without the run's execution grant
// (FailRunResumable), which an engine that holds the grant never writes.
type fencedCounterStore struct {
	*unbookedCounterStore
	unfenced atomic.Int32
}

func (s *fencedCounterStore) FailRunResumable(ctx context.Context, id string, cp *store.Checkpoint, msg string, code store.FailureCode) error {
	s.unfenced.Add(1)
	return s.unbookedCounterStore.FailRunResumable(ctx, id, cp, msg, code)
}

func newFencedCounterStore(t *testing.T) *fencedCounterStore {
	t.Helper()
	fs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatalf("create store: %v", err)
	}
	return &fencedCounterStore{unbookedCounterStore: &unbookedCounterStore{FilesystemRunStore: fs, tokens: -5000}}
}

// carrierModes runs a scenario once per executor: the plain one, and the
// accounting carrier (the claw executor's correction protocol), whose resume
// prepares its accounting before the claim (prepareCorrectionAccounting).
var carrierModes = []struct {
	name    string
	carrier bool
}{{"plain", false}, {"accounting carrier", true}}

func carrierExecutor(t *testing.T, x NodeExecutor, carrier bool) NodeExecutor {
	t.Helper()
	if carrier {
		return preparedAccountingExecutor{x}
	}
	return x
}

// oneResumeEnd is what the resume that refuses a checkpoint's counter, and
// the resume after it, leave behind.
type oneResumeEnd struct {
	resumeErr, runError string
	status              store.RunStatus
	code                store.FailureCode
	tokens              int
	nodeCalls           int
	next                store.RunStatus
}

// A checkpoint written by an engine that booked `_tokens: -5000` as is holds
// a negative counter. Refused before the claim, every resume under the
// accounting carrier fails with `output correction: invalid checkpoint
// accounting` and the run stays paused_waiting_human, resume after resume.
// The carrier's resume ends as the plain one does: once, failed_resumable
// under SPEND_REFUSED naming the checkpoint's counter, before any node runs,
// written by the grant-fenced writer; the checkpoint that failure writes holds
// the counter as 0, so the next resume goes on and the run finishes. Red when
// the carrier refuses the counter before its claim (the run stays parked), or
// writes back the counter it reconciled from as 0 (the resume goes on past
// it, no refusal).
func TestAnUnbookableCheckpointCounterEndsOneResumeUnderEitherExecutor(t *testing.T) {
	ends := map[bool]oneResumeEnd{}
	for _, mode := range carrierModes {
		t.Run(mode.name, func(t *testing.T) {
			wf := humanModeWorkflow(ir.InteractionHuman)
			wf.Budget = &ir.Budget{MaxTokens: 1000}
			integrateCalls := 0
			x := newStubExecutor()
			x.on("analyze", func(map[string]any) (map[string]any, error) {
				return map[string]any{"summary": "change", "_tokens": 10}, nil
			})
			x.on("integrate", func(map[string]any) (map[string]any, error) {
				integrateCalls++
				return map[string]any{"done": true}, nil
			})
			exec := carrierExecutor(t, x, mode.carrier)
			s := newFencedCounterStore(t)
			if got := New(wf, s, exec).correctionProtocolCapable(); got != mode.carrier {
				t.Fatalf("fixture: engine carrier = %v, want %v", got, mode.carrier)
			}
			if err := New(wf, s, exec).Run(context.Background(), "run", nil); !errors.Is(err, ErrRunPaused) {
				t.Fatalf("want the run parked at the human node, got %v", err)
			}
			if parked := loadEndedRun(t, s, "run"); parked.checkpoint == nil || parked.checkpoint.BudgetTokensUsed != -5000 {
				t.Fatalf("fixture: parked checkpoint %+v, want the token counter at -5000", parked.checkpoint)
			}
			err := New(wf, s, exec).Resume(context.Background(), "run", map[string]any{"approved": true, "reason": "ok"})
			got := loadEndedRun(t, s, "run")
			if !errors.Is(err, errSpendRefused) || got.status != store.RunStatusFailedResumable || got.code != store.FailureSpendRefused {
				t.Fatalf("Resume = %v, status %s (%s); want failed_resumable SPEND_REFUSED on the checkpoint's counter", err, got.status, got.code)
			}
			if !strings.Contains(got.run.Error, `the checkpoint at node "review": spend refused: budget_tokens_used -5000 is negative`) || integrateCalls != 0 {
				t.Fatalf("the run records %q after %d integrate call(s); want the refusal naming the checkpoint's counter, before any node runs", got.run.Error, integrateCalls)
			}
			if got.checkpoint == nil || got.checkpoint.BudgetTokensUsed != 0 {
				t.Fatalf("failure checkpoint = %+v, want the refused counter held as 0", got.checkpoint)
			}
			if n := s.unfenced.Load(); mode.carrier && n != 0 {
				t.Fatalf("the carrier's resume wrote %d resumable failure(s) without its execution grant; want the grant-fenced writer", n)
			}
			end := oneResumeEnd{resumeErr: err.Error(), runError: got.run.Error, status: got.status, code: got.code, tokens: got.checkpoint.BudgetTokensUsed, nodeCalls: integrateCalls}
			if err := New(wf, s, exec).Resume(context.Background(), "run", nil); err != nil {
				t.Fatalf("the operator's resume = %v, want the run to go on", err)
			}
			after := loadEndedRun(t, s, "run")
			if after.status != store.RunStatusFinished || integrateCalls != 1 {
				t.Fatalf("after the operator's resume: status %s, integrate ran %d time(s); want the run finished", after.status, integrateCalls)
			}
			end.next = after.status
			ends[mode.carrier] = end
		})
	}
	if len(ends) == 2 && ends[true] != ends[false] {
		t.Fatalf("the carrier's resume ends unlike the plain one:\ncarrier %+v\nplain   %+v", ends[true], ends[false])
	}
}

// The same checkpoint counter on a claw tool approval's pause: the resume
// claims the approval through the specialized claim (casSpecializedResumeClaim),
// which prepares the carrier's accounting again on the claimed document. It
// ends SPEND_REFUSED naming the counter before the node is re-invoked, under
// either executor, and the next resume re-invokes it. Red when the carrier's
// preparation refuses the counter (the approval stays parked) or writes back
// the 0 it reconciled from (the node is re-invoked past the counter).
func TestAnUnbookableCheckpointCounterEndsAToolApprovalClaimOnce(t *testing.T) {
	for _, mode := range carrierModes {
		t.Run(mode.name, func(t *testing.T) {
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
				return map[string]any{"result": "ok"}, nil
			})
			exec := carrierExecutor(t, x, mode.carrier)
			s := newFencedCounterStore(t)
			const id = "approval-counter"
			wf := interactionWorkflow(ir.InteractionHuman)
			if err := New(wf, s, exec).Run(context.Background(), id, nil); !errors.Is(err, ErrRunPaused) {
				t.Fatalf("Run = %v, want the approval pause", err)
			}
			if parked := loadEndedRun(t, s, id); parked.checkpoint == nil || parked.checkpoint.BudgetTokensUsed != -5000 || len(parked.checkpoint.BackendPermissionInput) == 0 {
				t.Fatalf("fixture: parked checkpoint %+v, want a tool approval holding the token counter at -5000", parked.checkpoint)
			}
			err := New(wf, s, exec).Resume(context.Background(), id, map[string]any{delegate.AskUserQuestionKey: "yes"})
			got := loadEndedRun(t, s, id)
			if !errors.Is(err, errSpendRefused) || got.status != store.RunStatusFailedResumable || got.code != store.FailureSpendRefused {
				t.Fatalf("Resume = %v, run %s (%s); want failed_resumable SPEND_REFUSED on the checkpoint's counter", err, got.status, got.code)
			}
			if !strings.Contains(got.run.Error, "budget_tokens_used -5000 is negative") || calls != 1 {
				t.Fatalf("the run records %q after %d call(s); want the counter refused before the node is re-invoked", got.run.Error, calls)
			}
			if got.checkpoint == nil || got.checkpoint.BudgetTokensUsed != 0 {
				t.Fatalf("failure checkpoint = %+v, want the refused counter held as 0", got.checkpoint)
			}
			if n := s.unfenced.Load(); mode.carrier && n != 0 {
				t.Fatalf("the carrier's resume wrote %d resumable failure(s) without its execution grant; want the grant-fenced writer", n)
			}
			if err := New(wf, s, exec).Resume(context.Background(), id, nil); err != nil {
				t.Fatalf("the operator's resume = %v, want the run to go on", err)
			}
			if after := loadEndedRun(t, s, id); after.status != store.RunStatusFinished || calls != 2 {
				t.Fatalf("after the operator's resume: status %s, worker ran %d time(s); want the node re-invoked once and the run finished", after.status, calls)
			}
		})
	}
}

// A launch reaches the carrier's preparation too (Run, before and after
// run_started) over a run whose document already holds a checkpoint that
// names no node: runResolveDoc refuses only a checkpoint anchored on a node
// (ErrStartHasCheckpoint). The carrier's launch restores that checkpoint's
// counters (restoreCheckpointBudget), so one no booking could have written
// ends the launch failed_resumable under SPEND_REFUSED naming the counter, at
// its first transition, before any node runs, written by the grant-fenced
// writer; the failure checkpoint, anchored on the entry, holds the counter as
// 0, so the next resume goes on and the run finishes. Red when the carrier's
// preparation refuses the counter (the launch returns `invalid checkpoint
// accounting` and the run is left running), writes back the 0 it
// reconciled from (the launch goes on past the counter, no refusal), or
// words the refusal with the empty node name the checkpoint carries.
func TestAnUnbookableCheckpointCounterEndsACarrierLaunchOnce(t *testing.T) {
	wf := charResumeWF()
	calls := 0
	x := newStubExecutor()
	for _, node := range []string{"step_a", "step_b"} {
		x.on(node, func(map[string]any) (map[string]any, error) {
			calls++
			return map[string]any{"ok": true}, nil
		})
	}
	exec := carrierExecutor(t, x, true)
	s := newFencedCounterStore(t)
	ctx := context.Background()
	const id = "launch-counter"
	if _, err := s.CreateRun(ctx, id, wf.Name, nil); err != nil {
		t.Fatalf("create run: %v", err)
	}
	if err := s.SaveCheckpoint(ctx, id, &store.Checkpoint{BudgetTokensUsed: -5000}); err != nil {
		t.Fatalf("save checkpoint: %v", err)
	}
	if held := loadEndedRun(t, s, id); held.checkpoint == nil || held.checkpoint.NodeID != "" || held.checkpoint.BudgetTokensUsed != -5000 {
		t.Fatalf("fixture: checkpoint %+v, want one naming no node, its token counter at -5000", held.checkpoint)
	}
	err := New(wf, s, exec).Run(ctx, id, nil)
	got := loadEndedRun(t, s, id)
	if !errors.Is(err, errSpendRefused) || got.status != store.RunStatusFailedResumable || got.code != store.FailureSpendRefused {
		t.Fatalf("Run = %v, status %s (%s); want failed_resumable SPEND_REFUSED on the checkpoint's counter", err, got.status, got.code)
	}
	if !strings.Contains(got.run.Error, "the checkpoint: spend refused: budget_tokens_used -5000 is negative") || strings.Contains(got.run.Error, `node ""`) || calls != 0 {
		t.Fatalf("the run records %q after %d node call(s); want the refusal naming the checkpoint's counter, worded without an empty node name, before any node runs", got.run.Error, calls)
	}
	if got.checkpoint == nil || got.checkpoint.NodeID != wf.Entry || got.checkpoint.BudgetTokensUsed != 0 {
		t.Fatalf("failure checkpoint = %+v, want it anchored on %q with the refused counter held as 0", got.checkpoint, wf.Entry)
	}
	if n := s.unfenced.Load(); n != 0 {
		t.Fatalf("the carrier's launch wrote %d resumable failure(s) without its execution grant; want the grant-fenced writer", n)
	}
	if err := New(wf, s, exec).Resume(ctx, id, nil); err != nil {
		t.Fatalf("the operator's resume = %v, want the run to go on", err)
	}
	if after := loadEndedRun(t, s, id); after.status != store.RunStatusFinished || calls != 2 {
		t.Fatalf("after the operator's resume: status %s, %d node call(s); want both nodes run once and the run finished", after.status, calls)
	}
}

// accountingCarrierEngine is an engine whose executor runs the correction
// protocol over the filesystem store: prepareCorrectionAccounting applies.
func accountingCarrierEngine(t *testing.T) *Engine {
	t.Helper()
	e := New(charResumeWF(), tmpStore(t), preparedAccountingExecutor{newStubExecutor()})
	if !e.correctionProtocolCapable() {
		t.Fatal("fixture: the engine must run the correction protocol")
	}
	return e
}

// checkpointPrint renders every field of cp, a non-finite cost included, and
// the carrier's pointer: a write-back into cp changes it.
func checkpointPrint(cp *store.Checkpoint) string { return fmt.Sprintf("%+v", *cp) }

// prepareCorrectionAccounting judges a checkpoint's spend counters as the
// restore does (restoredSpendCounters), and every caller shares it. A counter
// no booking could have written is no longer refused before the claim, and is
// not repaired in place either: the run's checkpoint comes back as read, and
// the restore (restoreBudgetAccounting, which validates the carrier's
// checkpoint again) latches the refusal naming the counter and restores it
// as 0. Red when the carrier refuses the counter (it returns an error), when
// it writes back the counter it reconciled from as 0 (the checkpoint moves,
// the restore latches nothing), when it reconciles from the counter as read
// (the overflow guard refuses it), or when it raises the run's daily base on a
// cost_usd_total as read (the daily base refuses it).
func TestCorrectionAccountingLeavesAnUnbookableCounterToTheRestore(t *testing.T) {
	carried := func() *store.CorrectionAccounting {
		return &store.CorrectionAccounting{Version: 1, DailyScopeCostUSD: map[string]float64{"run": 0.25}}
	}
	for _, tc := range []struct {
		name    string
		cp      store.Checkpoint
		refusal string
		read    func(rs *runState) float64
	}{
		{"a negative token count", store.Checkpoint{BudgetTokensUsed: -5000}, "budget_tokens_used -5000 is negative",
			func(rs *runState) float64 { v, _, _, _, _, _, _ := rs.budget.Snapshot(); return float64(v) }},
		{"a negative cost", store.Checkpoint{BudgetCostUSD: -2}, "budget_cost_usd -2 is negative",
			func(rs *runState) float64 { _, v, _, _, _, _, _ := rs.budget.Snapshot(); return v }},
		{"an infinite cost", store.Checkpoint{BudgetCostUSD: math.Inf(1)}, "budget_cost_usd +Inf is not a finite number",
			func(rs *runState) float64 { _, v, _, _, _, _, _ := rs.budget.Snapshot(); return v }},
		{"a cost that is not a number", store.Checkpoint{BudgetCostUSD: math.NaN()}, "budget_cost_usd NaN is not a finite number",
			func(rs *runState) float64 { _, v, _, _, _, _, _ := rs.budget.Snapshot(); return v }},
		{"a negative unpriced token count", store.Checkpoint{BudgetUnpricedTokens: -7}, "budget_unpriced_tokens -7 is negative",
			func(rs *runState) float64 { _, _, _, _, v, _, _ := rs.budget.Snapshot(); return float64(v) }},
		{"a negative unpriced node count", store.Checkpoint{BudgetUnpricedNodes: -1}, "budget_unpriced_nodes -1 is negative",
			func(rs *runState) float64 { _, _, _, _, _, v, _ := rs.budget.Snapshot(); return float64(v) }},
		{"a negative unreported call count", store.Checkpoint{BudgetUnreportedCalls: -3}, "budget_unreported_calls -3 is negative",
			func(rs *runState) float64 { _, _, _, _, _, _, v := rs.budget.Snapshot(); return float64(v) }},
		{"a negative cost_usd_total", store.Checkpoint{CostUSDTotal: -4}, "cost_usd_total -4 is negative",
			func(rs *runState) float64 { return rs.costUSDTotal }},
		{"a negative token count beside bookable counters", store.Checkpoint{BudgetTokensUsed: -5000, BudgetCostUSD: 0.5, BudgetIterationsUsed: 2, CostUSDTotal: 0.5}, "budget_tokens_used -5000 is negative",
			func(rs *runState) float64 { v, _, _, _, _, _, _ := rs.budget.Snapshot(); return float64(v) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := accountingCarrierEngine(t)
			cp := tc.cp
			cp.NodeID = "step_b"
			cp.CorrectionAccounting = carried()
			r := &store.Run{ID: "run", Checkpoint: &cp}
			before := checkpointPrint(r.Checkpoint)
			if err := e.prepareCorrectionAccounting(context.Background(), r); err != nil {
				t.Fatalf("prepareCorrectionAccounting = %v; want the counter left to the restore's refusal, not refused before the claim", err)
			}
			if r.Checkpoint != &cp || checkpointPrint(r.Checkpoint) != before {
				t.Fatalf("the checkpoint was repaired in place:\nbefore %s\nafter  %s", before, checkpointPrint(r.Checkpoint))
			}
			rs := e.newRunState("run", nil)
			if err := restoreBudgetAccounting(rs, r.Checkpoint); err != nil {
				t.Fatalf("restoreBudgetAccounting = %v; want the counter refused through the latch", err)
			}
			stop := rs.spendRefusal()
			if stop == nil || stop.Code != ErrCodeSpendRefused || !strings.Contains(stop.Error(), `the checkpoint at node "step_b": spend refused: `+tc.refusal) {
				t.Fatalf("the restore latched %v; want SPEND_REFUSED naming %q", stop, tc.refusal)
			}
			if v := tc.read(rs); v != 0 {
				t.Fatalf("the refused counter restored as %v, want 0", v)
			}
		})
	}
}

// Every other shape the carrier refuses before its claim is still refused
// there, an unbookable spend counter beside it or not: a negative iteration
// count or elapsed time (validateCorrectionCheckpoint), a carrier of another
// version or holding an invalid mark (newCorrectionAccounts), a daily base no
// counter of the restore holds — a fan-out branch's cost (raiseDailyBases) —
// and a malformed receipt (reconcile). The checkpoint comes back as read. Red
// when an unbookable counter lets the carrier skip those checks.
func TestCorrectionAccountingStillRefusesEveryOtherInvalidShape(t *testing.T) {
	malformedReceipt := map[string]store.OutputCorrectionReservation{
		"initial": {ID: "initial", InitialUsageID: "initial", Receipt: &store.OutputCorrectionReceipt{}},
	}
	for _, tc := range []struct {
		name     string
		cp       store.Checkpoint
		receipts map[string]store.OutputCorrectionReservation
		want     string
	}{
		{"a negative iteration count", store.Checkpoint{BudgetIterationsUsed: -1}, nil, "output correction: invalid checkpoint accounting"},
		{"a negative elapsed time", store.Checkpoint{BudgetElapsedNS: -1}, nil, "output correction: invalid checkpoint accounting"},
		{"a negative iteration count beside a negative token count", store.Checkpoint{BudgetIterationsUsed: -1, BudgetTokensUsed: -5000}, nil, "output correction: invalid checkpoint accounting"},
		{"a negative elapsed time beside an infinite cost", store.Checkpoint{BudgetElapsedNS: -1, BudgetCostUSD: math.Inf(1)}, nil, "output correction: invalid checkpoint accounting"},
		{"a carrier of another version beside a negative token count", store.Checkpoint{BudgetTokensUsed: -5000, CorrectionAccounting: &store.CorrectionAccounting{Version: 2}}, nil, "output correction: unsupported accounting version"},
		{"an invalid usage mark beside a negative token count", store.Checkpoint{BudgetTokensUsed: -5000, CorrectionAccounting: &store.CorrectionAccounting{Version: 1, UsageMarks: map[string]store.OutputCorrectionUsage{"k": {Tokens: -1}}}}, nil, "output correction: invalid saved usage mark"},
		{"an invalid daily mark beside a negative cost", store.Checkpoint{BudgetCostUSD: -2, CorrectionAccounting: &store.CorrectionAccounting{Version: 1, DailyMarks: map[string]float64{"k": math.Inf(1)}}}, nil, "output correction: invalid saved daily mark"},
		{"a negative branch cost beside a negative token count", store.Checkpoint{BudgetTokensUsed: -5000, Parallel: &store.ParallelCheckpoint{Branches: map[string]*store.BranchCheckpoint{"b": {CostUSD: -1}}}}, nil, "output correction: invalid daily base"},
		{"a malformed receipt beside a negative token count", store.Checkpoint{BudgetTokensUsed: -5000}, malformedReceipt, "output correction: malformed initial receipt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := accountingCarrierEngine(t)
			cp := tc.cp
			cp.NodeID = "step_b"
			r := &store.Run{ID: "run", Checkpoint: &cp, InitialUsageReservations: tc.receipts}
			before := checkpointPrint(r.Checkpoint)
			err := e.prepareCorrectionAccounting(context.Background(), r)
			if err == nil || err.Error() != tc.want {
				t.Fatalf("prepareCorrectionAccounting = %v; want %q, refused before the claim as before", err, tc.want)
			}
			if checkpointPrint(r.Checkpoint) != before {
				t.Fatalf("a refused checkpoint moved:\nbefore %s\nafter  %s", before, checkpointPrint(r.Checkpoint))
			}
		})
	}
}
