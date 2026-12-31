package auth

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/secrets"
)

func TestOAuthReservationReceipt(t *testing.T) {
	a, b, actor, _ := memoryActPods(t)
	ctx, err := WithActID(t.Context(), "")
	checkRecord(t, err)
	store := secrets.NewMemoryOAuthStore()
	rec := secrets.OAuthRecord{UserID: actor.UserID, Kind: secrets.OAuthKindCodex, Rank: 3, SealedPayload: []byte("fixture")}
	rec.ID = secrets.OAuthRecordID(rec.UserID, rec.Kind, rec.Rank)
	checkRecord(t, store.Upsert(ctx, rec))
	starter, err := a.PlanAction(ctx, actor, mfa.Action{Operation: OAuthRefreshOperation, Target: rec.ID, Scope: mfa.AccountScope(), Category: mfa.Credentials})
	checkRecord(t, err)
	acts := a.records.acts
	acts.runner = &dispatchAcknowledgement{Runner: acts.runner, at: 1}
	if replay, err := a.ReserveOAuthRefresh(ctx, starter, store, rec, "first"); replay || !errors.Is(err, ErrCredentialNotDurable) {
		t.Fatal("unacknowledged reservation authorized a send")
	}
	if done, err := b.OAuthRefreshReplay(ctx, starter); err != nil || !done {
		t.Fatal("committed claim not recoverable")
	}
	row, found, err := acts.history.lookup(ctx, ActID(ctx), true)
	var original oauthReservation
	if err != nil || !found || row.Dispatch == nil || json.Unmarshal([]byte(row.Dispatch.Version), &original) != nil || original.Version != rec.CredentialVersion() || original.Connection != rec.ID {
		t.Fatal("receipt omitted original version or connection")
	}
	history := b.records.acts.history
	b.records.acts.history = &testHistory{actHistory: history, localOnly: true}
	if done, err := b.OAuthRefreshReplay(ctx, starter); done || !errors.Is(err, ErrCredentialNotDurable) {
		t.Fatal("local receipt disclosed as durable")
	}
	b.records.acts.history = history
	// A structurally valid but different version must not verify under the
	// original receipt's binding, even for the same actor and slot.
	original.Version = "changed"
	v, err := json.Marshal(original)
	checkRecord(t, err)
	next := row
	d := *row.Dispatch
	d.Version = string(v)
	next.Dispatch = &d
	checkRecord(t, acts.runner.Run(ctx, func(tx context.Context) error { return acts.history.change(tx, row, &next) }))
	if done, err := b.OAuthRefreshReplay(ctx, starter); done || !errors.Is(err, ErrIdempotencyKeyMismatch) {
		t.Fatal("changed original version authorized replay")
	}
}

// A scheduled lease does not authorize completion of a manual request.
// The same connection kind at a different rank has its own intent.
func TestOAuthRefreshWorkerFence(t *testing.T) {
	a, _, actor, _ := memoryActPods(t)
	ctx, err := WithActID(t.Context(), "")
	checkRecord(t, err)
	store := secrets.NewMemoryOAuthStore()
	rec := secrets.OAuthRecord{UserID: actor.UserID, Kind: secrets.OAuthKindCodex, Rank: 3, SealedPayload: []byte("original")}
	rec.ID = secrets.OAuthRecordID(rec.UserID, rec.Kind, rec.Rank)
	checkRecord(t, store.Upsert(ctx, rec))
	starter, err := a.PlanAction(ctx, actor, mfa.Action{Operation: OAuthRefreshOperation, Target: rec.ID, Scope: mfa.AccountScope(), Category: mfa.Credentials})
	checkRecord(t, err)
	t.Run("target", func(t *testing.T) {
		wrong := starter.Clone()
		wrong.Action.Target = secrets.OAuthRecordID(rec.UserID, rec.Kind, 0)
		if _, err := a.ReserveOAuthRefresh(ctx, wrong, store, rec, "new"); !errors.Is(err, ErrNotDerivable) {
			t.Fatal("different rank authorized")
		}
	})
	t.Run("category", func(t *testing.T) {
		other, err := a.PlanAction(ctx, actor, mfa.Action{Operation: OAuthRefreshOperation, Target: rec.ID, Scope: mfa.AccountScope(), Category: mfa.AccountSecurity})
		checkRecord(t, err)
		if _, err := a.ReserveOAuthRefresh(ctx, other, store, rec, "new"); !errors.Is(err, ErrNotDerivable) {
			t.Fatal("different category authorized")
		}
	})
	t.Run("lease", func(t *testing.T) {
		now := time.Now().UTC()
		claimed, err := store.ClaimRefresh(ctx, rec.ID, "worker", now, now.Add(secrets.RefreshClaimTTL))
		if err != nil || !claimed {
			t.Fatal("could not seed scheduled lease")
		}
		upd := secrets.OAuthTokenUpdate{SealedPayload: []byte("wrong")}
		if _, err := a.CompleteOAuthRefresh(ctx, store, rec, upd.WithClaim("worker")); !errors.Is(err, secrets.ErrRefreshClaimLost) {
			t.Fatal("scheduled lease spent as manual")
		}
		if got, err := store.GetByID(ctx, rec.ID); err != nil || !rec.SameCredential(got) || got.RefreshClaimOwner != "worker" {
			t.Fatal("scheduled lease changed")
		}
	})
}
