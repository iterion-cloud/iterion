package store

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode/utf8"
)

// ModelEffectStore records a possible effect before dispatch. Re-arming a
// reservation is idempotent while its original execution is still running.
type ModelEffectStore interface {
	ArmModelEffectIf(ctx context.Context, id string, authority RunExecutionAuthority, effectID string) (bool, error)
	// ReleaseModelEffectIf drops a reservation none of whose dispatches had an
	// effect, as only the execution that armed it can know. Releasing one that
	// is gone is idempotent.
	ReleaseModelEffectIf(ctx context.Context, id string, authority RunExecutionAuthority, effectID string) (bool, error)
}

// AsModelEffectStore resolves the capability through transparent decorators.
func AsModelEffectStore(s RunStore) ModelEffectStore { return capability[ModelEffectStore](s) }

// ValidateModelEffectID keeps the opaque ID a single field in both stores.
func ValidateModelEffectID(id string) error {
	if id == "" || !utf8.ValidString(id) || strings.ContainsAny(id, ".$\x00") {
		return errors.New("store: invalid model effect ID")
	}
	return nil
}

type modelResumeKey struct{}

// WithModelEffectResume binds a fresh reservation to the pause claim alone.
// The claim consumes the old cursor. An approved tool can run immediately,
// before the first prompt of the new invocation.
func WithModelEffectResume(ctx context.Context) context.Context {
	return context.WithValue(ctx, modelResumeKey{}, NewExecutionEpoch())
}

// ModelResumeEffectID returns the reservation minted for this claim, if any.
func ModelResumeEffectID(ctx context.Context) string {
	id, _ := ctx.Value(modelResumeKey{}).(string)
	return id
}

func reserveModelResume(ctx context.Context, r *Run) {
	if id := ModelResumeEffectID(ctx); id != "" {
		r.PendingModelEffects = map[string]bool{id: true}
	}
}

type modelCheckpointOwnerKey struct{}
type branchPauseEpochKey struct{}

// WithModelBranchPause nominates the epoch of the elected pause. Only after
// PauseRun succeeds may the saver use it to flush interrupted sibling cursors.
// A late reply never supplies a grant read back from another execution.
func WithModelBranchPause(ctx context.Context, a RunExecutionAuthority) (context.Context, RunExecutionAuthority) {
	next := RunExecutionAuthority{RunID: a.RunID, Epoch: NewExecutionEpoch()}
	return context.WithValue(WithModelCheckpointOwner(ctx, a), branchPauseEpochKey{}, next.Epoch), next
}

func ModelBranchPauseEpoch(ctx context.Context) string {
	epoch, _ := ctx.Value(branchPauseEpochKey{}).(string)
	return epoch
}

// WithModelCheckpointOwner binds a checkpoint to the execution that produced
// it. Bookkeeping writes carry no right to settle any reservation.
func WithModelCheckpointOwner(ctx context.Context, a RunExecutionAuthority) context.Context {
	return context.WithValue(ctx, modelCheckpointOwnerKey{}, a)
}

func ModelCheckpointOwner(ctx context.Context) (RunExecutionAuthority, bool) {
	a, ok := ctx.Value(modelCheckpointOwnerKey{}).(RunExecutionAuthority)
	return a, ok
}

type modelEffectKey struct{}
type modelEffectContinuation struct {
	authority RunExecutionAuthority
	id        string
}

// WithModelEffectContinuation scopes one checkpoint or pause write to the
// execution that armed effectID. A failed comparison rejects the entire write.
func WithModelEffectContinuation(ctx context.Context, authority RunExecutionAuthority, effectID string) context.Context {
	return context.WithValue(ctx, modelEffectKey{}, modelEffectContinuation{authority, effectID})
}

// ModelEffectContinuationFromContext returns the fence for a continuation
// write. A malformed fence must reject the write just like an expired grant.
func ModelEffectContinuationFromContext(ctx context.Context) (RunExecutionAuthority, string, bool) {
	c, ok := ctx.Value(modelEffectKey{}).(modelEffectContinuation)
	return c.authority, c.id, ok
}

func (s *FilesystemRunStore) ArmModelEffectIf(ctx context.Context, id string, authority RunExecutionAuthority, effectID string) (bool, error) {
	if err := ValidateModelEffectID(effectID); err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	r, unlock, err := s.lockExistingRunMetadata(ctx, id)
	if err != nil {
		return false, err
	}
	defer unlock()
	if !authority.Matches(r) {
		return false, nil
	}
	if r.PendingModelEffects[effectID] {
		return true, nil
	}
	if r.PendingModelEffects == nil {
		r.PendingModelEffects = make(map[string]bool)
	}
	r.PendingModelEffects[effectID] = true
	r.UpdatedAt = time.Now().UTC()
	err = s.writeRunLockedContext(ctx, r, false, &authority.Epoch)
	return err == nil, err
}

func (s *FilesystemRunStore) ReleaseModelEffectIf(ctx context.Context, id string, authority RunExecutionAuthority, effectID string) (bool, error) {
	if err := ValidateModelEffectID(effectID); err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	r, unlock, err := s.lockExistingRunMetadata(ctx, id)
	if err != nil {
		return false, err
	}
	defer unlock()
	if !authority.Matches(r) {
		return false, nil
	}
	if !r.PendingModelEffects[effectID] {
		return true, nil
	}
	delete(r.PendingModelEffects, effectID)
	r.UpdatedAt = time.Now().UTC()
	err = s.writeRunLockedContext(ctx, r, false, &authority.Epoch)
	return err == nil, err
}

// Called under the run write lock on a private preimage, before any status
// transition (a pause rotates the epoch). Never called on a failure path.
func consumeModelEffect(ctx context.Context, r *Run, cp *Checkpoint) bool {
	owner, found := ModelCheckpointOwner(ctx)
	if found && !owner.Matches(r) {
		// The pause rotates the epoch. After that only sibling progress for
		// exactly that interaction may pass, never another pause or claim.
		if ModelBranchPauseEpoch(ctx) != "" || r.Status != RunStatusPausedWaitingHuman || owner.RunID != r.ID || owner.Epoch == "" || owner.Epoch != r.ExecutionEpoch ||
			cp == nil || cp.InteractionID == "" || r.Checkpoint == nil || r.Checkpoint.InteractionID != cp.InteractionID {
			return false
		}
	}
	a, id, ok := ModelEffectContinuationFromContext(ctx)
	if !ok {
		return true
	}
	// A paused sibling may finish its already armed invocation under the
	// nominated pause epoch. That grant never lets it dispatch a new call.
	if found && owner != a {
		return false
	}
	if cp == nil || cp.NodeID == "" || ValidateModelEffectID(id) != nil || !r.PendingModelEffects[id] {
		return false
	}
	siblingFlush := found && cp.Parallel != nil && cp.Parallel.PendingInteractionID == cp.InteractionID
	if !a.Matches(r) && !siblingFlush {
		return false
	}
	delete(r.PendingModelEffects, id)
	return true
}
