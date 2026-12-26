package pricefeed

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/backend/modelspecs"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestPriceFeedStateCASCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, store := range []StateStore{NewMemoryStateStore(), &MongoStateStore{}} {
		prev := &StateRecord{UpdatedAt: time.Unix(1, 1)}
		if ok, err := store.PutIfUnchanged(ctx, "missing", &StateRecord{}, prev); ok || !errors.Is(err, context.Canceled) {
			t.Errorf("%T put with cancelled context: %t, %v", store, ok, err)
		}
		if ok, err := store.DeleteIfUnchanged(ctx, "missing", nil); ok || !errors.Is(err, context.Canceled) {
			t.Errorf("%T delete with cancelled context: %t, %v", store, ok, err)
		}
	}
}

func runPriceFeedStateCAS(t *testing.T, ctx context.Context, states StateStore, tx credentialtx.Runner) {
	t.Helper()
	read := func(t *testing.T, id string) *StateRecord {
		t.Helper()
		got, err := states.Get(ctx, id)
		if err != nil || got == nil {
			t.Fatalf("Get(%s): %+v, %v", id, got, err)
		}
		return got
	}
	reject := func(t *testing.T, id string, prev *StateRecord) {
		t.Helper()
		if ok, err := states.PutIfUnchanged(ctx, id, &StateRecord{Feed: "loser"}, prev); err != nil || ok {
			t.Fatalf("unexpected CAS with prev %+v: %v, %v", prev, ok, err)
		}
		if ok, err := states.DeleteIfUnchanged(ctx, id, prev); err != nil || ok {
			t.Fatalf("unexpected delete with prev %+v: %v, %v", prev, ok, err)
		}
	}
	t.Run("state-cas", func(t *testing.T) {
		id := StateDocID(OrgConfigDocID("cas"), "prices")
		reject(t, id, &StateRecord{})
		at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
		rec := &StateRecord{
			Feed: "prices", Type: TypeLiteLLM, SourceID: "gateway-A", Status: StateOK,
			Entries:     map[string]modelspecs.Spec{"m": {InputCostPerM: 1.2, ReasoningEfforts: []string{"high"}}},
			RefreshedAt: at, LastAttempt: at, FreshFor: D(time.Hour), Revision: "caller",
		}
		want := cloneStateRecord(rec)
		if ok, err := states.PutIfUnchanged(ctx, id, rec, nil); err != nil || !ok {
			t.Fatalf("first CAS: %v, %v", ok, err)
		}
		if !reflect.DeepEqual(rec, want) {
			t.Fatalf("CAS changed the caller's record: %+v", rec)
		}
		rec.Entries["m"].ReasoningEfforts[0] = "mutated"
		old := read(t, id)
		if old.Revision == "" || old.Revision == rec.Revision || old.UpdatedAt.IsZero() {
			t.Fatalf("first CAS did not stamp its own version: %+v", old)
		}
		want.Revision, want.UpdatedAt = old.Revision, old.UpdatedAt
		if !reflect.DeepEqual(old, want) {
			t.Fatalf("first CAS lost fields: %+v, want %+v", old, want)
		}
		reject(t, id, nil)
		// Isolate each predicate. A revisionless legacy snapshot at the
		// current timestamp must lose just as a mismatched timestamp does.
		reject(t, id, &StateRecord{UpdatedAt: old.UpdatedAt})
		reject(t, id, &StateRecord{Revision: old.Revision, UpdatedAt: old.UpdatedAt.Add(time.Nanosecond)})
		reject(t, id, &StateRecord{Revision: old.Revision, UpdatedAt: old.UpdatedAt.Add(time.Millisecond)})
		if got := read(t, id); !reflect.DeepEqual(got, want) {
			t.Fatalf("failed CAS changed the record: %+v", got)
		}
		next := &StateRecord{Feed: "prices", Type: TypeExec, SourceID: "B", Status: StateNever, Revision: old.Revision}
		if ok, err := states.PutIfUnchanged(ctx, id, next, old); err != nil || !ok {
			t.Fatalf("replacement CAS: %v, %v", ok, err)
		}
		current := read(t, id)
		if !reflect.DeepEqual(old, want) || next.Revision != old.Revision || !next.UpdatedAt.IsZero() {
			t.Fatal("replacement CAS changed its caller's arguments")
		}
		if current.Revision == "" || current.Revision == old.Revision || current.UpdatedAt.IsZero() ||
			current.SourceID != next.SourceID || current.Type != next.Type || current.Status != next.Status ||
			len(current.Entries) != 0 || !current.RefreshedAt.IsZero() || !current.LastAttempt.IsZero() || current.FreshFor != 0 {
			t.Fatalf("replacement CAS merged fields or reused its revision: %+v", current)
		}
		reject(t, id, old)
		if ok, err := states.DeleteIfUnchanged(ctx, id, current); err != nil || !ok {
			t.Fatalf("current delete: %v, %v", ok, err)
		}
		reject(t, id, current)
		if got, err := states.Get(ctx, id); err != nil || got != nil {
			t.Fatalf("deleted state: %+v, %v", got, err)
		}
		// Recreate and overwrite the same value. Model the same BSON
		// millisecond deterministically by replaying the old revision at
		// the new time, without waiting for or racing a clock tick.
		for _, step := range []string{"recreate", "overwrite"} {
			before := *current
			if err := states.Put(ctx, id, current); err != nil {
				t.Fatal(err)
			}
			after := read(t, id)
			if after.Revision == "" || after.Revision == before.Revision || !reflect.DeepEqual(*current, before) {
				t.Fatalf("%s reused a revision or mutated its input: %+v, %+v", step, before, after)
			}
			before.UpdatedAt = after.UpdatedAt
			reject(t, id, &before)
			current = after
		}
	})
	t.Run("state-cas-concurrent", func(t *testing.T) {
		id := StateDocID(TeamConfigDocID("cas-race"), "prices")
		var prev *StateRecord
		for _, step := range []string{"insert", "replace", "replace-or-delete"} {
			winner := requireSingleCASWinner(t, func(writer string) (bool, error) {
				if step == "replace-or-delete" && writer == "writer-0" {
					return states.DeleteIfUnchanged(ctx, id, prev)
				}
				return states.PutIfUnchanged(ctx, id, &StateRecord{Feed: "prices", SourceID: writer}, prev)
			})
			got, err := states.Get(ctx, id)
			if step == "replace-or-delete" && winner == "writer-0" {
				if err != nil || got != nil {
					t.Fatalf("loser resurrected deleted state: %+v, %v", got, err)
				}
			} else if err != nil || got == nil || got.SourceID != winner {
				t.Fatalf("%s loser overwrote %s: %+v, %v", step, winner, got, err)
			}
			prev = got
		}
	})
	t.Run("state-cas-legacy", func(t *testing.T) {
		for _, tc := range []struct {
			name            string
			stamp, revision any
		}{
			{"absent", nil, nil},
			{"null", nil, nil},
			{"zero", time.Time{}, ""},
			{"dated", time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), nil},
		} {
			t.Run(tc.name, func(t *testing.T) {
				for _, op := range []string{"replace", "delete"} {
					id := StateDocID(TeamConfigDocID("legacy-"+tc.name+"-"+op), "prices")
					stamp, _ := tc.stamp.(time.Time)
					switch s := states.(type) {
					case *MemoryStateStore:
						live, release, err := s.view(ctx)
						if err != nil {
							t.Fatal(err)
						}
						live.states[id] = &StateRecord{Feed: "prices", UpdatedAt: stamp}
						release()
					case *MongoStateStore:
						doc := bson.M{"_id": id, "feed": "prices"}
						if tc.name != "absent" {
							doc["updated_at"] = tc.stamp
						}
						if tc.name == "null" || tc.name == "zero" {
							doc["revision"] = tc.revision
						}
						if _, err := s.col.InsertOne(ctx, doc); err != nil {
							t.Fatal(err)
						}
					}
					prev := read(t, id)
					if !prev.UpdatedAt.Equal(stamp) || prev.Revision != "" {
						t.Fatalf("legacy version changed: %+v", prev)
					}
					reject(t, id, nil)
					reject(t, id, &StateRecord{UpdatedAt: stamp.Add(time.Millisecond)})
					if op == "delete" {
						if ok, err := states.DeleteIfUnchanged(ctx, id, prev); err != nil || !ok {
							t.Fatalf("legacy delete: %v, %v", ok, err)
						}
						reject(t, id, prev)
						continue
					}
					if ok, err := states.PutIfUnchanged(ctx, id, prev, prev); err != nil || !ok {
						t.Fatalf("legacy CAS: %v, %v", ok, err)
					}
					if got := read(t, id); got.Revision == "" || got.UpdatedAt.IsZero() || got.Feed != prev.Feed {
						t.Fatalf("legacy CAS did not stamp a successor: %+v", got)
					}
					reject(t, id, prev)
				}
			})
		}
	})
	t.Run("state-cas-transaction", func(t *testing.T) {
		id := StateDocID(PlatformConfigDocID, "transaction")
		peer := StateDocID(PlatformConfigDocID, "peer")
		if err := states.Put(ctx, id, &StateRecord{Feed: "transaction"}); err != nil {
			t.Fatal(err)
		}
		before := read(t, id)
		write := func(sc context.Context) error {
			if ok, err := states.PutIfUnchanged(sc, id, before, nil); err != nil || ok {
				return fmt.Errorf("insert over existing row: %v, %v", ok, err)
			}
			if ok, err := states.PutIfUnchanged(sc, id, before, before); err != nil || !ok {
				return fmt.Errorf("replace after CAS miss: %v, %v", ok, err)
			}
			current, err := states.Get(sc, id)
			if err != nil || current == nil || current.Revision == before.Revision {
				return fmt.Errorf("read own write: %+v, %v", current, err)
			}
			if ok, err := states.DeleteIfUnchanged(sc, id, current); err != nil || !ok {
				return fmt.Errorf("delete own write: %v, %v", ok, err)
			}
			if ok, err := states.PutIfUnchanged(sc, peer, &StateRecord{Feed: "peer"}, nil); err != nil || !ok {
				return fmt.Errorf("insert peer: %v, %v", ok, err)
			}
			return nil
		}
		abort := errors.New("abort sync")
		if err := tx.Run(ctx, func(sc context.Context) error {
			if err := write(sc); err != nil {
				return err
			}
			return abort
		}); !errors.Is(err, abort) {
			t.Fatal(err)
		}
		if got, err := states.List(ctx); err != nil || !reflect.DeepEqual(got[id], before) || got[peer] != nil {
			t.Fatalf("aborted writes escaped: %+v, %+v, %v", got[id], got[peer], err)
		}
		if err := tx.Run(ctx, write); err != nil {
			t.Fatal(err)
		}
		if got, err := states.List(ctx); err != nil || got[id] != nil || got[peer] == nil || got[peer].Feed != "peer" {
			t.Fatalf("commit lost writes: %+v, %+v, %v", got[id], got[peer], err)
		}
	})
}
