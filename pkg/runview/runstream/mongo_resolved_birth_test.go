package runstream

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/store"
	mongostore "github.com/iterion-cloud/iterion/pkg/store/mongo"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// The subscription legs of the stream selection gate of ADR-181 P10, through
// NewMongoResolved over the Mongo store's ResolveStreamSelection, as the
// server wires it. The selection legs live in pkg/store/mongo
// (stream_selection_birth*_test.go).

// birthStreamDeadline bounds every wait of these legs on a delivery or a
// closure; a leg never waits on a tick.
const birthStreamDeadline = 15 * time.Second

// resolveFromStore is the production resolver: one fresh selection of the
// store per subscription.
func resolveFromStore(st *mongostore.Store) MongoResolver {
	return func(ctx context.Context, id string) (MongoSelection, error) {
		sel, err := st.ResolveStreamSelection(ctx, id)
		if err != nil {
			return nil, err
		}
		return sel, nil
	}
}

// appendBirthEvent appends one event whose "marker" datum is marker, under
// ctx's binding of run id.
func appendBirthEvent(t *testing.T, st *mongostore.Store, ctx context.Context, id, marker string) {
	t.Helper()
	if _, err := st.AppendEvent(ctx, id, store.Event{Data: map[string]any{"marker": marker}}); err != nil {
		t.Fatal(err)
	}
}

// replaceResolvedBirth deletes the protocol-1 run a, bound by ca, prunes its
// tombstone and creates its successor under the same ID and tenant.
func replaceResolvedBirth(t *testing.T, st *mongostore.Store, ctx, ca context.Context, a *store.Run, f store.ValueFormat) (context.Context, *store.Run) {
	t.Helper()
	if err := st.DeleteRun(ca, a.ID); err != nil {
		t.Fatal(err)
	}
	if n, err := st.PruneDeletionMarkers(ca, time.Now().Add(time.Hour)); err != nil || n != 1 {
		t.Fatalf("prune %d %v", n, err)
	}
	cb, b := resolvedBirth(t, st, ctx, f, store.IncarnationRunData)
	if b.BirthID == a.BirthID {
		t.Fatal("the successor reused the birth ID")
	}
	return cb, b
}

// birthNamespace is the data namespace of ctx's binding of run r.
func birthNamespace(t *testing.T, ctx context.Context, r *store.Run, f store.ValueFormat) string {
	t.Helper()
	scope, err := store.ResolveIncarnationDataScope(ctx, store.RunDataHeader{RunID: r.ID, Format: f, Protocol: store.IncarnationRunData, BirthID: r.BirthID})
	if err != nil {
		t.Fatal(err)
	}
	namespace, err := scope.BlobPrefix()
	if err != nil {
		t.Fatal(err)
	}
	if want := fmt.Sprintf("run-data-v1/f%d/%s/%s/", f, r.ID, r.BirthID); namespace != want {
		t.Fatalf("data namespace %s, want %s", namespace, want)
	}
	return namespace
}

// birthRows copies the rows coll holds under namespace, by position.
func birthRows(t *testing.T, ctx context.Context, coll *mongo.Collection, namespace, position string) []bson.Raw {
	t.Helper()
	cur, err := coll.Find(ctx, bson.M{"data_namespace": namespace}, options.Find().SetSort(bson.D{{Key: position, Value: 1}}))
	if err != nil {
		t.Fatal(err)
	}
	defer cur.Close(ctx)
	var rows []bson.Raw
	for cur.Next(ctx) {
		rows = append(rows, slices.Clone(cur.Current))
	}
	if err = cur.Err(); err != nil {
		t.Fatal(err)
	}
	return rows
}

// expectBirthEvent reads the next batch of sub: one event marked want.
func expectBirthEvent(t *testing.T, sub EventSubscription, want string) {
	t.Helper()
	select {
	case rows, ok := <-sub.Events():
		if !ok || len(rows) != 1 || rows[0].Data["marker"] != want {
			markers := make([]any, 0, len(rows))
			for _, e := range rows {
				markers = append(markers, e.Data["marker"])
			}
			t.Fatalf("shipped events %v (open %v), want the one event %s", markers, ok, want)
		}
	case err := <-sub.Errors():
		t.Fatalf("event error %v, want the event %s", err, want)
	case <-time.After(birthStreamDeadline):
		t.Fatalf("no event within %s, want %s", birthStreamDeadline, want)
	}
}

// expectBirthLog reads the next chunk of sub: data at offset.
func expectBirthLog(t *testing.T, sub LogSubscription, offset int64, data string) {
	t.Helper()
	select {
	case chunk, ok := <-sub.Chunks():
		if !ok || chunk.Offset != offset || string(chunk.Data) != data {
			t.Fatalf("shipped log %q at %d (open %v), want %q at %d", chunk.Data, chunk.Offset, ok, data, offset)
		}
	case err := <-sub.Errors():
		t.Fatalf("log error %v, want %q at %d", err, data, offset)
	case <-time.After(birthStreamDeadline):
		t.Fatalf("no log within %s, want %q at %d", birthStreamDeadline, data, offset)
	}
}

// requireBirthRefusal waits, within birthStreamDeadline, until both channels
// of a subscription close. A delivered row fails it; so does an error that
// names a reconnect (mongoRetryLabel): the refusal is final, never retried.
// One error must carry ErrRunDataIdentityChanged.
func requireBirthRefusal[T any](t *testing.T, name string, data <-chan T, errs <-chan error) {
	t.Helper()
	deadline := time.NewTimer(birthStreamDeadline)
	defer deadline.Stop()
	refused := false
	for data != nil || errs != nil {
		select {
		case v, ok := <-data:
			if ok {
				t.Fatalf("%s: shipped %+v after the selected birth was replaced", name, v)
			}
			data = nil
		case err, ok := <-errs:
			if !ok {
				errs = nil
				continue
			}
			if strings.Contains(err.Error(), mongoRetryLabel) {
				t.Fatalf("%s: retried a successor refusal: %v", name, err)
			}
			refused = refused || errors.Is(err, store.ErrRunDataIdentityChanged)
		case <-deadline.C:
			t.Fatalf("%s: the subscription did not close within %s (data open %v, errors open %v)", name, birthStreamDeadline, data != nil, errs != nil)
		}
	}
	if !refused {
		t.Fatalf("%s: closed without ErrRunDataIdentityChanged", name)
	}
}

// TestMongoResolvedServesOnlyItsBirthRows subscribes to birth B of a run
// while the rows of its predecessor A, same run ID and tenant, still sit in
// the incarnation collections at the positions B writes. That is the cleanup
// lag window: rows of A that outlive A's deletion beside its successor.
// DeleteRun purges A's namespace before B can be born, so the test puts A's
// rows back as they were. Neither the replay nor the live tail ships them: a
// raw row of A's namespace, inserted during the subscription past B's last
// delivered position, never precedes B's next row, and a log subscription
// resumed past a chunk of A replays from B's chunk that holds its offset.
// Events and logs are separate subscriptions, each with its own verdict.
func TestMongoResolvedServesOnlyItsBirthRows(t *testing.T) {
	storetest.RequireIncarnation(t)
	for _, f := range []store.ValueFormat{store.LegacyValueFormat, store.ExactValueFormat} {
		t.Run(fmt.Sprintf("f%d", f), func(t *testing.T) {
			st, ctx := resolvedMongoFixture(t)
			ca, a := resolvedBirth(t, st, ctx, f, store.IncarnationRunData)
			appendBirthEvent(t, st, ca, a.ID, "A0")
			if err := st.AppendRunLog(ca, a.ID, 0, []byte("AAAA")); err != nil {
				t.Fatal(err)
			}
			nsA := birthNamespace(t, ca, a, f)
			events, logs := st.DB().Collection("run_data_v1_events"), st.DB().Collection("run_data_v1_logs")
			saved := map[*mongo.Collection][]bson.Raw{events: birthRows(t, ctx, events, nsA, "seq"), logs: birthRows(t, ctx, logs, nsA, "offset")}
			cb, b := replaceResolvedBirth(t, st, ctx, ca, a, f)
			for coll, rows := range saved {
				if len(rows) != 1 {
					t.Fatalf("%s held %d rows of A, want 1", coll.Name(), len(rows))
				}
				n, err := coll.CountDocuments(ctx, bson.M{"data_namespace": nsA})
				if err != nil {
					t.Fatal(err)
				}
				if n == 0 {
					if _, err = coll.InsertOne(ctx, rows[0]); err != nil {
						t.Fatal(err)
					}
				} else if n != 1 {
					t.Fatalf("%s holds %d rows of A after its deletion, want 0 or 1", coll.Name(), n)
				}
			}
			appendBirthEvent(t, st, cb, b.ID, "B0")
			if err := st.AppendRunLog(cb, b.ID, 0, []byte("BBBB")); err != nil {
				t.Fatal(err)
			}
			src := NewMongoResolved(resolveFromStore(st), quietLogger())
			defer src.Close()
			t.Run("events", func(t *testing.T) {
				sub, err := src.SubscribeEvents(ctx, b.ID, 0)
				if err != nil {
					t.Fatal(err)
				}
				defer sub.Close()
				expectBirthEvent(t, sub, "B0")
				// The watch opened before the replay, so the rows below reach
				// it live, A's first.
				raw, err := store.EncodeValueRecordBSON(ctx, f, store.ExactEvent, &store.Event{RunID: b.ID, TenantID: "stream-tenant", Seq: 1, Timestamp: time.Now().UTC(), Data: map[string]any{"marker": "A1"}})
				if err != nil {
					t.Fatal(err)
				}
				var row bson.M
				if err = bson.Unmarshal(raw, &row); err != nil {
					t.Fatal(err)
				}
				row["run_id"], row["tenant_id"], row["data_namespace"] = b.ID, "stream-tenant", nsA
				if _, err = events.InsertOne(ctx, row); err != nil {
					t.Fatal(err)
				}
				appendBirthEvent(t, st, cb, b.ID, "B1")
				expectBirthEvent(t, sub, "B1")
			})
			t.Run("logs", func(t *testing.T) {
				sub, err := src.SubscribeLogs(ctx, b.ID, 0)
				if err != nil {
					t.Fatal(err)
				}
				defer sub.Close()
				expectBirthLog(t, sub, 0, "BBBB")
				if _, err = logs.InsertOne(ctx, bson.M{"run_id": b.ID, "tenant_id": "stream-tenant", "data_namespace": nsA, "offset": int64(4), "data": []byte("aaaa"), "ts": time.Now().UTC()}); err != nil {
					t.Fatal(err)
				}
				if err = st.AppendRunLog(cb, b.ID, 4, []byte("bbbb")); err != nil {
					t.Fatal(err)
				}
				expectBirthLog(t, sub, 4, "bbbb")
				// A subscription resumed at 6 replays from B's chunk that
				// holds offset 6, past a chunk of A at offset 5.
				if _, err = logs.InsertOne(ctx, bson.M{"run_id": b.ID, "tenant_id": "stream-tenant", "data_namespace": nsA, "offset": int64(5), "data": []byte("xxxx"), "ts": time.Now().UTC()}); err != nil {
					t.Fatal(err)
				}
				if err = st.AppendRunLog(cb, b.ID, 8, []byte("late")); err != nil {
					t.Fatal(err)
				}
				resumed, err := src.SubscribeLogs(ctx, b.ID, 6)
				if err != nil {
					t.Fatal(err)
				}
				defer resumed.Close()
				expectBirthLog(t, resumed, 6, "bb")
				expectBirthLog(t, resumed, 8, "late")
			})
		})
	}
}

// TestMongoResolvedRefusesSuccessorBirth resolves birth A, replaces it by
// its successor B, which writes rows, then subscribes with A's selection:
// each subscription publishes ErrRunDataIdentityChanged and closes without a
// retry, shipping nothing. A subscriber still bound to A is refused at
// resolution, permanently.
func TestMongoResolvedRefusesSuccessorBirth(t *testing.T) {
	storetest.RequireIncarnation(t)
	for _, f := range []store.ValueFormat{store.LegacyValueFormat, store.ExactValueFormat} {
		t.Run(fmt.Sprintf("f%d", f), func(t *testing.T) {
			st, ctx := resolvedMongoFixture(t)
			ca, a := resolvedBirth(t, st, ctx, f, store.IncarnationRunData)
			appendBirthEvent(t, st, ca, a.ID, "A0")
			if err := st.AppendRunLog(ca, a.ID, 0, []byte("AAAA")); err != nil {
				t.Fatal(err)
			}
			selected, err := st.ResolveStreamSelection(ctx, a.ID)
			if err != nil {
				t.Fatal(err)
			}
			cb, b := replaceResolvedBirth(t, st, ctx, ca, a, f)
			appendBirthEvent(t, st, cb, b.ID, "B0")
			if err = st.AppendRunLog(cb, b.ID, 0, []byte("BBBB")); err != nil {
				t.Fatal(err)
			}
			var resolutions atomic.Int64
			src := NewMongoResolved(func(context.Context, string) (MongoSelection, error) {
				resolutions.Add(1)
				return selected, nil
			}, quietLogger())
			defer src.Close()
			t.Run("events", func(t *testing.T) {
				sub, err := src.SubscribeEvents(ctx, a.ID, 0)
				if err != nil {
					t.Fatal(err)
				}
				defer sub.Close()
				requireBirthRefusal(t, "events", sub.Events(), sub.Errors())
			})
			t.Run("logs", func(t *testing.T) {
				sub, err := src.SubscribeLogs(ctx, a.ID, 0)
				if err != nil {
					t.Fatal(err)
				}
				defer sub.Close()
				requireBirthRefusal(t, "logs", sub.Chunks(), sub.Errors())
			})
			if n := resolutions.Load(); n != 2 {
				t.Errorf("%d resolutions for two subscriptions", n)
			}
			stale := NewMongoResolved(resolveFromStore(st), quietLogger())
			defer stale.Close()
			if sub, err := stale.SubscribeEvents(ca, a.ID, 0); !errors.Is(err, store.ErrRunDataIdentityChanged) || !IsPermanentError(err) || sub != nil {
				t.Errorf("events subscription bound to A after its successor: %v, want a permanent ErrRunDataIdentityChanged", err)
			}
			if sub, err := stale.SubscribeLogs(ca, a.ID, 0); !errors.Is(err, store.ErrRunDataIdentityChanged) || !IsPermanentError(err) || sub != nil {
				t.Errorf("logs subscription bound to A after its successor: %v, want a permanent ErrRunDataIdentityChanged", err)
			}
		})
	}
}

// TestMongoResolvedRawStampedProtocolOne subscribes to a run born under
// protocol 0, with rows in the historical collections, whose document is
// then stamped protocol 1 by hand. A build without iterion_exact has no
// protocol-1 storage: both subscriptions are refused at resolution with a
// permanent ErrRunDataCapability, and no subscription exists to ship
// anything. The iterion_exact build stores protocol 1: the selection binds
// itself to the stamped header and ships the rows written under it, never
// the historical rows.
func TestMongoResolvedRawStampedProtocolOne(t *testing.T) {
	for _, f := range []store.ValueFormat{store.LegacyValueFormat, store.ExactValueFormat} {
		t.Run(fmt.Sprintf("f%d", f), func(t *testing.T) {
			st, ctx := resolvedMongoFixture(t)
			historical, r := resolvedBirth(t, st, ctx, f, store.HistoricalRunData)
			appendBirthEvent(t, st, historical, r.ID, "historical")
			if err := st.AppendRunLog(historical, r.ID, 0, []byte("historical")); err != nil {
				t.Fatal(err)
			}
			if _, err := st.DB().Collection("runs").UpdateOne(ctx, bson.M{"_id": r.ID}, bson.M{"$set": bson.M{"data_protocol": int(store.IncarnationRunData)}}); err != nil {
				t.Fatal(err)
			}
			src := NewMongoResolved(resolveFromStore(st), quietLogger())
			defer src.Close()
			eventSub, eventErr := src.SubscribeEvents(ctx, r.ID, 0)
			logSub, logErr := src.SubscribeLogs(ctx, r.ID, 0)
			if !storetest.ProtocolOneStorage {
				if !errors.Is(eventErr, store.ErrRunDataCapability) || !IsPermanentError(eventErr) || eventSub != nil {
					t.Errorf("events subscription to a stamped run in a build without protocol-1 storage: %v, want a permanent ErrRunDataCapability", eventErr)
				}
				if !errors.Is(logErr, store.ErrRunDataCapability) || !IsPermanentError(logErr) || logSub != nil {
					t.Errorf("logs subscription to a stamped run in a build without protocol-1 storage: %v, want a permanent ErrRunDataCapability", logErr)
				}
				return
			}
			if eventErr != nil || logErr != nil {
				t.Fatalf("the iterion_exact build refused a stamped run: events %v, logs %v", eventErr, logErr)
			}
			defer eventSub.Close()
			defer logSub.Close()
			binding, err := store.CaptureRunDataBinding(store.RunDataHeader{RunID: r.ID, Format: f, Protocol: store.IncarnationRunData, BirthID: r.BirthID})
			if err != nil {
				t.Fatal(err)
			}
			stamped, err := store.WithRunDataBinding(ctx, binding)
			if err != nil {
				t.Fatal(err)
			}
			if stamped, err = store.WithRunValueFormat(stamped, store.RunValueFormat{RunID: r.ID, Format: f}); err != nil {
				t.Fatal(err)
			}
			appendBirthEvent(t, st, stamped, r.ID, "incarnation")
			expectBirthEvent(t, eventSub, "incarnation")
			if err = st.AppendRunLog(stamped, r.ID, 0, []byte("incarnation")); err != nil {
				t.Fatal(err)
			}
			expectBirthLog(t, logSub, 0, "incarnation")
		})
	}
}
