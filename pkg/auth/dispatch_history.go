package auth

import (
	"bytes"
	"context"

	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// Both the personal receipt and the anonymous target fence change in
// the same transaction. A fence never identifies an account or contains
// arguments. Erasing the operator cannot release an uncertain effect.
func (h *memoryHistory) change(ctx context.Context, old actRecord, next *actRecord) error {
	if !credentialtx.InTransaction(ctx) {
		return errActOutsideTransaction
	}
	v, unlock, err := h.view(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	row, ok := v.rows[old.ID]
	if !ok || row.Dispatch == nil || *row.Dispatch != *old.Dispatch || !bytes.Equal(row.Binding, old.Binding) {
		return ErrCredentialConflict
	}
	if next == nil {
		delete(v.rows, old.ID)
	} else {
		v.rows[old.ID] = *next
	}
	return nil
}

func (h *mongoHistory) change(ctx context.Context, old actRecord, next *actRecord) error {
	if !credentialtx.InTransaction(ctx) {
		return errActOutsideTransaction
	}
	filter := bson.M{"_id": old.ID, "binding": old.Binding, "dispatch": old.Dispatch}
	if next == nil {
		result, err := h.local.DeleteOne(ctx, filter)
		if err != nil {
			return err
		}
		if result.DeletedCount != 1 {
			return ErrCredentialConflict
		}
		return nil
	}
	result, err := h.local.ReplaceOne(ctx, filter, next)
	if err != nil {
		return err
	}
	if result.MatchedCount != 1 {
		return ErrCredentialConflict
	}
	return nil
}
