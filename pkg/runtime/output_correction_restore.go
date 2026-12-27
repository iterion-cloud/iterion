package runtime

import (
	"context"
	"errors"
	"time"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// prepareCorrectionAccounting reconciles only into an invocation-local copy of
// the checkpoint. It changes neither authority nor cursor. Public entry calls
// it before effects; a successful resume claim repeats it on its fresh snapshot
// before any spend gate or workspace restore.
//
// A spend counter no booking could have written is judged as the restore
// judges it (restoredSpendCounters): the local copy reconciles from it as 0,
// so every other shape the carrier refuses is still refused here, before the
// claim. The reconciled copy is then dropped, not written back: the
// checkpoint keeps the counter as read, the restore refuses it once, latched
// (restoreBudgetAccounting), and the resume ends SPEND_REFUSED at its first
// transition. Written back, the 0 would hide the counter from that refusal,
// and the resume would go on past it.
func (e *Engine) prepareCorrectionAccounting(ctx context.Context, r *store.Run) error {
	if !e.correctionProtocolCapable() || r == nil {
		return nil
	}
	if r.Checkpoint == nil && len(r.InitialUsageReservations) == 0 && len(r.OutputCorrections) == 0 && len(r.OutputCorrectionHistory) == 0 {
		return nil
	}
	cp := &store.Checkpoint{NodeID: e.workflow.Entry}
	if r.Checkpoint != nil {
		copy := *r.Checkpoint
		cp = &copy
	}
	if err := validateCorrectionCheckpoint(cp); err != nil {
		return err
	}
	counters, unbookable := restoredSpendCounters(cp)
	b := e.newRunBudget()
	if b == nil {
		b = &SharedBudget{logger: e.logger, startedAt: time.Now(), warningsEmitted: map[string]bool{}}
	}
	b.Restore(counters.tokens, counters.costUSD, cp.BudgetIterationsUsed, time.Duration(cp.BudgetElapsedNS), counters.unpricedTokens, counters.unpricedNodes, counters.unreportedCalls)
	a, err := newCorrectionAccounts(b, cp.CorrectionAccounting)
	if err != nil {
		return err
	}
	bases := map[string]float64{r.ID: counters.costUSDTotal}
	if cp.Parallel != nil {
		for id, branch := range cp.Parallel.Branches {
			if branch != nil {
				bases[branchLedgerKey(r.ID, id, &runState{loopCounters: cp.LoopCounters})] = branch.CostUSD
			}
		}
	}
	if err = a.restoreDaily(ctx, e.dailyCap, bases); err != nil {
		return err
	}
	if err = a.reconcile(r); err != nil {
		return err
	}
	if len(unbookable) != 0 {
		return nil
	}
	snapshot := a.snapshot(cp)
	cp.CorrectionAccounting = &snapshot
	if r.Checkpoint == nil {
		r.Checkpoint = cp
	} else {
		copyCorrectionAccountingFields(r.Checkpoint, cp)
	}
	return nil
}
func copyCorrectionAccountingFields(dst, src *store.Checkpoint) {
	dst.BudgetTokensUsed = src.BudgetTokensUsed
	dst.BudgetCostUSD = src.BudgetCostUSD
	dst.BudgetIterationsUsed = src.BudgetIterationsUsed
	dst.BudgetElapsedNS = src.BudgetElapsedNS
	dst.BudgetUnpricedTokens = src.BudgetUnpricedTokens
	dst.BudgetUnpricedNodes = src.BudgetUnpricedNodes
	dst.BudgetUnreportedCalls = src.BudgetUnreportedCalls
	dst.CorrectionAccounting = src.CorrectionAccounting
}

// validateCorrectionCheckpoint refuses a checkpoint whose iteration count or
// elapsed time is negative. Its spend counters are restoredSpendCounters' to
// judge: one no booking could have written ends the resume SPEND_REFUSED
// through the restore's refusal, not here.
func validateCorrectionCheckpoint(cp *store.Checkpoint) error {
	if cp.BudgetIterationsUsed < 0 || cp.BudgetElapsedNS < 0 {
		return errors.New("output correction: invalid checkpoint accounting")
	}
	return nil
}
