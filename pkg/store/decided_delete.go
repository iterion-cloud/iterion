package store

import (
	"context"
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
	//     refused again.
	//
	// A caller reports a deletion only on finished.
	DeleteDecidedRun(ctx context.Context, id string) (finished bool, err error)
}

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
