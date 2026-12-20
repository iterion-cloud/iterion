package secrets

import (
	"context"
	"errors"

	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
)

// OAuthWrite is the transaction-bound view used by subscription handlers.
// Background renewal, erasure and the pool have independent entry points.
// Never retain a view past the synchronous callback.
type OAuthWrite struct {
	ctx     context.Context
	store   OAuthStore
	pending OAuthPendingStore
}

func InOAuthWrite(ctx context.Context, store OAuthStore, pending OAuthPendingStore, fn func(OAuthWrite) error) error {
	if !credentialtx.InTransaction(ctx) {
		return errors.New("OAuth write outside transaction")
	}
	return fn(OAuthWrite{ctx, store, pending})
}

func (w OAuthWrite) Context() context.Context {
	if w.ctx == nil || !credentialtx.InTransaction(w.ctx) {
		panic("inactive OAuth write")
	}
	return w.ctx
}

func (w OAuthWrite) Put(p OAuthPending) error      { return w.pending.Put(w.Context(), p) }
func (w OAuthWrite) TakeIf(p OAuthPending) error   { return w.pending.TakeIf(w.Context(), p) }
func (w OAuthWrite) FinishIf(p OAuthPending) error { return w.pending.FinishIf(w.Context(), p) }
func (w OAuthWrite) Upsert(rec OAuthRecord) error  { return w.store.Upsert(w.Context(), rec) }
func (w OAuthWrite) Delete(id string) error        { return w.store.Delete(w.Context(), id) }
func (w OAuthWrite) SetAccountLabel(id, label string) error {
	return w.store.SetAccountLabel(w.Context(), id, label)
}
