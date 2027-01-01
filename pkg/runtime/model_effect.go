package runtime

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// CheckModelEffectReplay is independent of approval replay. Force may come
// from a previous delivery and cannot acknowledge a later, unfinished effect.
func CheckModelEffectReplay(r *store.Run) error {
	if r != nil && len(r.PendingModelEffects) != 0 {
		return &RuntimeError{Code: ErrCodeAmbiguousEffect, Message: "model invocation has no durable continuation, refusing to replay it"}
	}
	return nil
}

// One reservation per node invocation, shared by its model calls. The cursor
// is branch-local. Only the owner of the runState may seal it, after joining
// the executor. A retained callback cannot reopen a sealed reservation.
type modelEffect struct {
	mu        sync.Mutex
	authority store.RunExecutionAuthority
	bank      store.ModelEffectStore
	id        string
	calls     int // armed, and not released since
	sealed    bool
}

func missingModelAuthority(context.Context) error {
	return errors.New("runtime: model invocation requires execution ownership and durable effect storage")
}

func (rs *runState) withModelEffect(ctx context.Context) context.Context {
	if rs == nil {
		return delegate.WithModelEffectGuard(ctx, missingModelAuthority, nil)
	}
	if rs.modelEffect == nil {
		x := correctionExecutionFromContext(ctx)
		if x == nil || x.authority.RunID != rs.runID {
			return delegate.WithModelEffectGuard(ctx, missingModelAuthority, nil)
		}
		rs.modelEffect = &modelEffect{authority: x.authority, bank: store.AsModelEffectStore(x.runs)}
	}
	ctx = store.WithInboxOwner(ctx, rs.modelEffect.authority)
	return delegate.WithModelEffectGuard(ctx, rs.modelEffect.arm, rs.modelEffect.release)
}

func (m *modelEffect) arm(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.sealed || m.bank == nil {
		return missingModelAuthority(ctx)
	}
	if m.id == "" {
		m.id = store.NewExecutionEpoch()
	}
	// Recheck ownership even for the second model call in the same node.
	ok, err := m.bank.ArmModelEffectIf(ctx, m.authority.RunID, m.authority, m.id)
	if err != nil {
		return fmt.Errorf("runtime: reserve model effect: %w", err)
	}
	if !ok {
		return errCorrectionOwnershipLost
	}
	m.calls++
	return nil
}

// release undoes one arm. The reservation goes with the last of them: it stays
// while any other call of the invocation was answered, or may have been. A
// release that is not recorded leaves the reservation, which refuses a replay.
func (m *modelEffect) release(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.sealed || m.calls == 0 {
		return nil
	}
	if m.calls--; m.calls > 0 {
		return nil
	}
	// The refusal is a fact also when the node was stopped since.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	ok, err := m.bank.ReleaseModelEffectIf(ctx, m.authority.RunID, m.authority, m.id)
	if err != nil {
		return fmt.Errorf("runtime: release model effect: %w", err)
	}
	if !ok {
		return errCorrectionOwnershipLost
	}
	m.id = ""
	return nil
}

func (rs *runState) modelEffectPending() bool {
	m := rs.modelEffect
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.id != ""
}

// Only use on a durable successor, a saved routing decision or an interaction
// that resumes the conversation. Never attach it to a failure or spend write.
func (rs *runState) modelContinuation(ctx context.Context) context.Context {
	m := rs.modelEffect
	if m == nil {
		return ctx
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sealed = true
	if m.id == "" {
		return ctx
	}
	return store.WithModelEffectContinuation(ctx, m.authority, m.id)
}

func (e *Engine) commitModelSuccessor(rs *runState, next string) error {
	if !rs.modelEffectPending() {
		return nil
	}
	return e.saveModelContinuation(rs, rs.ctx, buildCheckpoint(rs, next))
}

// Caller holds saveMu, or is initializing the invocation before launch.
func (p *parallelExecutionState) checkpointContext(ctx context.Context) context.Context {
	if p.modelOwner.Epoch == "" {
		return ctx
	}
	return store.WithModelCheckpointOwner(ctx, p.modelOwner)
}

// Even bookkeeping before a model node must use this invocation's grant.
// Otherwise a delayed write could overwrite the next owner's successor.
func checkpointOwnerContext(ctx context.Context, id string) context.Context {
	if x := correctionExecutionFromContext(ctx); x != nil && x.authority.RunID == id {
		return store.WithModelCheckpointOwner(ctx, x.authority)
	}
	return ctx
}

func (e *Engine) saveOwnedCheckpoint(ctx context.Context, id string, cp *store.Checkpoint) error {
	ctx = checkpointOwnerContext(ctx, id)
	err := e.store.SaveCheckpoint(ctx, id, stillOwed(ctx, id, cp))
	if _, bound := store.ModelCheckpointOwner(ctx); bound && errors.Is(err, store.ErrRunConflict) {
		return errors.Join(errCorrectionOwnershipLost, err)
	}
	return err
}

// The server may have committed even if the client lost the reply. Never
// let cancellation or failure handling overwrite a possible continuation.
func modelContinuationError(ctx context.Context, err error) error {
	if _, _, guarded := store.ModelEffectContinuationFromContext(ctx); guarded {
		return &RuntimeError{Code: ErrCodeAmbiguousEffect, Message: "could not confirm model continuation", Cause: errors.Join(errCorrectionOwnershipLost, err)}
	}
	if _, bound := store.ModelCheckpointOwner(ctx); bound && errors.Is(err, store.ErrRunConflict) {
		return errors.Join(errCorrectionOwnershipLost, err)
	}
	return err
}

func (e *Engine) saveModelContinuation(rs *runState, ctx context.Context, cp *store.Checkpoint) error {
	ctx = rs.modelContinuation(ctx)
	if err := e.store.SaveCheckpoint(ctx, rs.runID, cp); err != nil {
		return modelContinuationError(ctx, err)
	}
	if err := e.confirmModelContinuation(ctx); err != nil {
		return err
	}
	rs.modelEffect = nil
	return nil
}

func (e *Engine) confirmModelContinuation(ctx context.Context) error {
	owner, _, guarded := store.ModelEffectContinuationFromContext(ctx)
	if !guarded {
		return nil
	}
	// The response can arrive after another owner has already consumed
	// this successor. Never let a late success drive another tool or join.
	_, current, err := store.ObserveRun(ctx, e.store, owner.RunID)
	if err != nil || !owner.Matches(current) {
		return errors.Join(errCorrectionOwnershipLost, err)
	}
	return nil
}
