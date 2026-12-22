package store

import (
	"context"
	"errors"
	"fmt"
)

// DecidedRunDeleter finishes a deletion the store already decided. The read
// door refuses the run such a deletion leaves behind (ErrRunDeleted: its
// marker stands, its record may still sit beside it), so no caller holds a
// binding for it, and DeleteRun under the caller's context decides again,
// unbound: after a prune reaps the tombstone it removes a successor born
// under the same ID, and on the ID the prune freed it plants a fresh
// tombstone (#4479).
//
// DeleteDecidedRun decides under the store's own locks that the run's
// deletion marker still stands, and only then removes what that deletion
// left. The marker is the deletion's only anchor: the binding and the format
// intent the context carries belong to a read of another incarnation and are
// not consulted.
type DecidedRunDeleter interface {
	// DeleteDecidedRun finishes the deletion of id whose marker the store
	// wrote, and reports whether this call removed anything of the run.
	//   - (true, nil): this call finished the removal;
	//   - (false, nil): the tombstone was already complete, nothing to do;
	//   - (false, err): ErrRunNotFound when the deletion is no longer decided
	//     (its marker is gone: reaped, and maybe another run holds the ID
	//     now) and nothing was written; the removal's own error when it was
	//     refused again; ErrRunDeletionHeld while another call holds the
	//     cleanup of the still-pending tombstone, this call having swept
	//     nothing.
	//
	// A caller reports a deletion only on finished.
	DeleteDecidedRun(ctx context.Context, id string) (finished bool, err error)
}

// ErrRunDeletionHeld answers a delete — the decided-only delete, or the
// DeleteRun of a store that claims its cleanups (Mongo) — that met the
// cleanup of the still-pending tombstone in another call's hands: this call
// swept nothing. That call finishes the deletion, or stopped and its claim
// ages out for a later call to take the cleanup over. A caller answers it as
// a conflict to retry, never as a run that does not exist nor as a
// finished deletion.
var ErrRunDeletionHeld = errors.New("store: the cleanup of the decided deletion is held by another call")

// AsDecidedRunDeleter returns s as a DecidedRunDeleter, or nil for a store
// that finishes no decided deletion.
func AsDecidedRunDeleter(s RunStore) DecidedRunDeleter {
	return capability[DecidedRunDeleter](s)
}

// FinishDecidedDeletion is the one call the delete authorities make when the
// read door refused a run with ErrRunDeleted. It answers what
// DecidedRunDeleter.DeleteDecidedRun answers, and ErrRunDataCapability for a
// store that finishes no decided deletion: never an unbound DeleteRun.
func FinishDecidedDeletion(ctx context.Context, s RunStore, id string) (finished bool, err error) {
	deleter := AsDecidedRunDeleter(s)
	if deleter == nil {
		return false, fmt.Errorf("%w: run store %T finishes no decided deletion", ErrRunDataCapability, s)
	}
	return deleter.DeleteDecidedRun(ctx, id)
}

var _ DecidedRunDeleter = (*FilesystemRunStore)(nil)
