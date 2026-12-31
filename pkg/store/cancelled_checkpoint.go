package store

import "context"

// The scopes of Checkpoint.ReplayOwed that are no branch's ID.
const (
	ReplayOwedTrunk   = "trunk"
	ReplayOwedUnknown = "*"
)

// CancelledCheckpointStore lets the execution a publisher's cancel revoked
// hand over the checkpoint it stopped on.
//
// The write lands while nothing but that execution's own undecided effect was
// recorded since the cancel: the run reads cancelled, or failed_resumable,
// with CancelledActiveExecution set, the grant is still owner's, and no rewind
// has claimed it. It replaces the checkpoint and spends the grant, so it lands
// once, and leaves the status as it is — and updated_at with it, which names
// the cancel's outcome to who announces it (trigger.RunOutcomeEventID). A nil
// cp keeps the checkpoint on record: the execution ran no node past it.
//
// owed is what the resume runs again without a finish on record
// (Checkpoint.ReplayOwed): it replaces what the checkpoint says, on record or
// cp, and the mark stays for it, so the resume asks. With none the mark goes: a
// plain resume replays nothing. A pending model effect and an
// unresolved approval are never touched: each refuses the resume on its own.
//
// false means the run is another writer's, and is left as it is.
type CancelledCheckpointStore interface {
	HandOverCancelledCheckpoint(ctx context.Context, owner RunExecutionAuthority, cp *Checkpoint, owed map[string]string) (bool, error)
}

// AsCancelledCheckpointStore resolves the capability through decorators.
func AsCancelledCheckpointStore(s RunStore) CancelledCheckpointStore {
	return capability[CancelledCheckpointStore](s)
}

var _ CancelledCheckpointStore = (*FilesystemRunStore)(nil)

// spentGrantKey marks the one write that spends the run's execution grant,
// which every other write preserves.
type spentGrantKey struct{}

func (s *FilesystemRunStore) HandOverCancelledCheckpoint(ctx context.Context, owner RunExecutionAuthority, cp *Checkpoint, owed map[string]string) (bool, error) {
	r, unlock, err := s.lockExistingRunMetadata(ctx, owner.RunID)
	if err != nil {
		return false, err
	}
	defer unlock()
	if !r.Status.IsTerminalResumable() || !r.CancelledActiveExecution || r.ExecutionGrantEpoch != owner.Epoch || r.ResumeRequiresExplicit {
		return false, nil
	}
	if cp != nil {
		// Neither status carries a pause pointer (CarriesPausePointer).
		stopped := *cp
		stopped.InteractionID, stopped.InteractionQuestions = "", nil
		r.Checkpoint = &stopped
	}
	if r.Checkpoint != nil {
		stopped := *r.Checkpoint
		stopped.ReplayOwed = owed
		r.Checkpoint = &stopped
	}
	r.CancelledActiveExecution = len(owed) != 0
	if err := s.writeRunLockedContext(context.WithValue(ctx, spentGrantKey{}, true), r, false, nil); err != nil {
		return false, err
	}
	return true, nil
}
