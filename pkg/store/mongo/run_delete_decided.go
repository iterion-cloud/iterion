package mongo

import (
	"context"
	"errors"
	"fmt"

	"github.com/iterion-cloud/iterion/pkg/store"
)

var _ store.DecidedRunDeleter = (*Store)(nil)

// DeleteDecidedRun is the Mongo decided-only delete (store.DecidedRunDeleter):
// it finishes the deletion whose tombstone stands under id, and plants none.
// It is DeleteRun under the decided mark (withDecidedOnly): the same
// reads, the same sweep of the run's objects and side tables, the same
// completion under the tombstone's own deleted_at — so a deletion this call
// finishes leaves exactly what a delete that never stopped leaves. What the
// mark changes is the decision, made on the transaction's own read of the
// record (beginValueDeletion): an absent ID or a live run is refused with
// store.ErrRunNotFound before any write (a live protocol-1 run refuses even
// earlier, by the writer fence of DeleteRun's own reads), and a tombstone
// whose cleanup completed answers that there was nothing to finish.
func (s *Store) DeleteDecidedRun(ctx context.Context, id string) (bool, error) {
	if id == "" {
		return false, fmt.Errorf("store/mongo: DeleteDecidedRun requires a run id")
	}
	if ctx == nil {
		return false, store.ErrInvalidValueFormat
	}
	// The tombstone is the deletion's only anchor: the binding and the
	// format intent the context carries belong to a read of another
	// incarnation. The identity and the deadline stay.
	err := s.DeleteRun(withDecidedOnly(store.WithoutRunDataBinding(ctx)), id)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, errDecidedDeletionComplete):
		return false, nil
	default:
		return false, err
	}
}
