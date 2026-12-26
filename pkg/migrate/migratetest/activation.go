package migratetest

import (
	"errors"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/migrate"
)

// ActivationContract covers both serialization orders of the serving
// observer and the runner. A stamp must survive a stale copy of the
// runner's revision, a re-open, a new census and a second apply.
func ActivationContract(t *testing.T, b Backend) {
	for _, order := range []string{"observer-first", "runner-first"} {
		t.Run(order, func(t *testing.T) {
			ctx := t.Context()
			env := b.New(t)
			peer, closePeer, err := b.Reopen(ctx, env.Locator)
			if err != nil {
				t.Fatal("opening independent reader failed")
			}
			defer closePeer()
			observe := peer.Ledger.(migrate.ActivationObserver).ObserveActivation
			now := func() time.Time {
				t.Helper()
				if source := env.Handles.Source(); source.Mongo != nil {
					at, err := source.Mongo.Now(ctx)
					if err != nil {
						t.Fatal(err)
					}
					return at
				}
				return time.Now().UTC().Truncate(time.Millisecond)
			}
			swap := func(prev, next migrate.Entry) migrate.Entry {
				t.Helper()
				stored, err := env.Ledger.Swap(ctx, prev, next)
				if err != nil {
					t.Fatal(err)
				}
				return stored
			}
			const id = "tracked"
			census := swap(migrate.Entry{}, migrate.Entry{StepID: id, State: migrate.StateCensused, Census: &migrate.CensusRecord{Fingerprint: "fixture"}})
			if _, err := observe(ctx, census); !errors.Is(err, migrate.ErrLedgerConflict) {
				t.Fatal("observed a census without a claim")
			}
			next := census.Clone()
			next.Apply, next.Activation, next.State = &migrate.ApplyRecord{}, &migrate.Activation{}, migrate.StateApplying
			next.History = []migrate.Event{{Kind: migrate.EventApplyStart, At: time.Unix(1, 0)}}
			start := now()
			claim := swap(census, next)
			if claim.FirstApplyAt().Before(start) || claim.Activation == nil || !claim.Activation.At.IsZero() {
				t.Fatal("claim must have only the first store instant")
			}
			wrong := claim.Clone()
			wrong.History[0].At = wrong.FirstApplyAt().Add(time.Hour)
			if _, err := observe(ctx, wrong); !errors.Is(err, migrate.ErrLedgerConflict) {
				t.Fatal("observation accepted an unrelated claim")
			}
			// Wait one store tick to distinguish confirmation from the claim.
			time.Sleep(2 * time.Millisecond)
			lower := now()
			var first time.Time
			if order == "observer-first" {
				first, err = observe(ctx, claim)
				if err != nil || first.IsZero() {
					t.Fatalf("first observation: %v", err)
				}
				if got := mustEntry(t, env.Ledger, id); got.Revision != claim.Revision || !got.Activation.At.Equal(first) {
					t.Fatal("observer displaced runner")
				}
				time.Sleep(2 * time.Millisecond)
			}
			ack := claim.Clone()
			ack.Apply.ClaimAcknowledgedAt = time.Unix(2, 0)
			stored := swap(claim, ack)
			at := stored.Activation.At
			if at.Before(lower) || at.After(now()) || !at.After(claim.FirstApplyAt()) || (!first.IsZero() && !at.Equal(first)) {
				t.Fatal("activation must be the first store confirmation")
			}
			if got, err := observe(ctx, claim); err != nil || !got.Equal(at) {
				t.Fatal("peer recovered a different activation")
			}
			changed := stored.Clone()
			changed.Activation.At = at.Add(time.Hour)
			if _, err := env.Ledger.Swap(ctx, stored, changed); err == nil {
				t.Fatal("runner forged activation")
			}
			changed.Activation = nil
			if _, err := env.Ledger.Swap(ctx, stored, changed); err == nil {
				t.Fatal("runner dropped activation")
			}
			next = stored.Clone()
			next.State = migrate.StateCensused
			stored = swap(stored, next)
			next = stored.Clone()
			next.Apply, next.State = &migrate.ApplyRecord{}, migrate.StateApplying
			next.History = append(next.History, migrate.Event{Kind: migrate.EventApplyStart, At: time.Unix(3, 0)})
			_ = swap(stored, next)
			got := mustEntry(t, peer.Ledger, id)
			if !got.FirstApplyAt().Equal(claim.FirstApplyAt()) || !got.Activation.At.Equal(at) {
				t.Fatal("second apply moved the first claim or activation")
			}
		})
	}
}
