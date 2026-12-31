package cloudsched

import (
	"context"
	"errors"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/event"

	"github.com/iterion-cloud/iterion/pkg/internal/mongotest"
	"github.com/iterion-cloud/iterion/pkg/llmroute"
)

// Hold the first writer just before the driver sends its write, after any
// read it made. Let the other writer finish first. A read/replace PATCH
// used to restore the due slot when a claim slipped between them (#3479).
func TestScheduleMongoPatchAndClaim(t *testing.T) {
	for _, hold := range []string{"patch", "claim"} {
		t.Run("hold_"+hold, func(t *testing.T) {
			ctx, cancel := mongotest.Ctx(t)
			defer cancel()
			started, release := make(chan struct{}), make(chan struct{})
			var armed atomic.Bool
			db := scheduleMongoWithMonitor(t, &event.CommandMonitor{
				Started: func(_ context.Context, e *event.CommandStartedEvent) {
					if (e.CommandName == "update" || e.CommandName == "findAndModify") && armed.CompareAndSwap(true, false) {
						close(started)
						select {
						case <-release:
						case <-ctx.Done():
						}
					}
				},
			})
			// A paused Started callback holds a connection. Give the other
			// writer a client of its own even if the URI sets maxPoolSize=1.
			st := NewMongoStore(db)
			other := NewMongoStore(scheduleMongoClient(t, nil).Database(db.Name()))
			slot := time.Date(2026, 12, 22, 14, 0, 0, 0, time.UTC)
			next := slot.Add(time.Hour)
			const id = "hourly"
			if err := st.Create(ctx, ScheduledBot{ID: id, Cron: "0 * * * *", NextFireAt: slot}); err != nil {
				t.Fatal(err)
			}
			ref := "release"
			var updated ScheduledBot
			patch := func(st *MongoStore) error {
				var err error
				updated, err = st.Update(ctx, id, SchedulePatch{RepoRef: &ref})
				return err
			}
			claim := func(st *MongoStore) error {
				ok, err := st.ClaimTick(ctx, id, slot, next, slot)
				if err != nil {
					return err
				}
				if !ok {
					return errors.New("first claim lost the slot")
				}
				if err := st.MarkLaunchError(ctx, id, "refused", slot); err != nil {
					return err
				}
				return st.MarkRunOutcome(ctx, id, "prior", "finished", "", "", slot)
			}
			first, second := patch, claim
			if hold == "claim" {
				first, second = claim, patch
			}
			armed.Store(true)
			done := make(chan error, 1)
			go func() { done <- first(st) }()
			select {
			case err := <-done:
				t.Fatalf("%s finished before the write barrier: %v", hold, err)
			case <-started:
			}
			err := second(other)
			close(release)
			if heldErr := <-done; heldErr != nil || err != nil {
				t.Fatalf("held %s: %v, other writer: %v", hold, heldErr, err)
			}

			got, err := st.Get(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if got.RepoRef != ref || !got.NextFireAt.Equal(next) || got.LastFireAt == nil || !got.LastFireAt.Equal(slot) {
				t.Errorf("lost patch or claim: ref=%q next=%v last=%v", got.RepoRef, got.NextFireAt, got.LastFireAt)
			}
			if got.LastError != "refused" || got.LastRunID != "prior" {
				t.Error("the patch lost a launch verdict or run outcome")
			}
			wantNext := slot
			if hold == "patch" {
				wantNext = next
			}
			if updated.RepoRef != ref || !updated.NextFireAt.Equal(wantNext) {
				t.Errorf("Update returned ref=%q next=%v, want %q and %v", updated.RepoRef, updated.NextFireAt, ref, wantNext)
			}
			if ok, err := st.ClaimTick(ctx, id, slot, next, slot); err != nil || ok {
				t.Errorf("the consumed slot must stay unclaimable: claimed=%v err=%v", ok, err)
			}
		})
	}
}

// Every edit must agree with the in-memory patch, including explicit clears
// and projection flags. Compare the stored BSON too: omitting an optional
// field and persisting its zero value look identical after decoding.
func TestScheduleMongoPatchFields(t *testing.T) {
	ctx, cancel := mongotest.Ctx(t)
	defer cancel()
	db := scheduleMongo(t)
	st := NewMongoStore(db)
	now := time.Date(2026, 12, 22, 14, 0, 0, 0, time.UTC)
	sb := ScheduledBot{
		ID: "edit", BotID: "bot", TenantID: "team", Cron: "0 * * * *", NextFireAt: now,
		Routing: &llmroute.Policy{}, RoutingFromIntegration: true,
		Pool: &PoolBinding{PoolID: "original"}, PoolFromIntegration: true,
		CreatedAt: now, UpdatedAt: now,
	}
	if err := st.Create(ctx, sb); err != nil {
		t.Fatal(err)
	}
	check := func(name string, p SchedulePatch) {
		t.Helper()
		applySchedulePatch(&sb, p)
		got, err := st.Update(ctx, sb.ID, p)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		raw, err := bson.Marshal(sb)
		if err != nil {
			t.Fatal(err)
		}
		var expected ScheduledBot
		if err := bson.Unmarshal(raw, &expected); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, expected) {
			t.Errorf("%s: returned schedule differs from the patch", name)
		}
		var want, stored bson.M
		if err := bson.Unmarshal(raw, &want); err != nil {
			t.Fatal(err)
		}
		if err := db.Collection(Collection).FindOne(ctx, bson.M{"_id": sb.ID}).Decode(&stored); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(stored, want) {
			t.Errorf("%s: stored fields differ from the patch", name)
		}
	}
	check("empty", SchedulePatch{})
	check("retain projections", SchedulePatch{Disabled: new(true)})
	check("set", SchedulePatch{
		Cron: new(""), IntervalSeconds: new(30), NextFireAt: new(now.Add(30 * time.Second)),
		Vars: &map[string]string{"mode": "weekly"}, RepoURL: new("https://example.org/repo"), RepoRef: new("release"),
		Overlap: new("keepalive"), MaxConcurrent: new(2), Guard: new("true"), GuardTimeout: new("2s"),
		GuardVar: new("ready"), StaleAfter: new("3m"),
		Routing: &llmroute.Policy{PairOrder: []string{"pair"}}, Pool: &PoolBinding{PoolID: "chosen", Enabled: true},
		KeyOverrides:     &map[string]string{"provider": "pin"},
		RetryUsageWindow: new("resume"), RetryMaxAttempts: new(3), RetryMaxWait: new("30m"), RetryJitter: new("2s"),
		UpdatedAt: now.Add(time.Second),
	})
	check("clear", SchedulePatch{
		Cron: new("0 * * * *"), IntervalSeconds: new(0), NextFireAt: new(now.Add(time.Hour)),
		Vars: &map[string]string{}, RepoURL: new(""), RepoRef: new(""), Disabled: new(false),
		Overlap: new(""), MaxConcurrent: new(0), Guard: new(""), GuardTimeout: new(""), GuardVar: new(""), StaleAfter: new(""),
		ClearRouting: true, ClearPool: true, KeyOverrides: new(map[string]string),
		RetryUsageWindow: new(""), RetryMaxAttempts: new(0), RetryMaxWait: new(""), RetryJitter: new(""),
	})
	if _, err := st.Update(ctx, "absent", SchedulePatch{ClearPool: true}); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing schedule update: got %v, want ErrNotFound", err)
	}
}
