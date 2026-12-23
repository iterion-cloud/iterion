//go:build iterion_exact

package mongo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// The protocol-1 legs of the stream selection gate of ADR-181 P10, which only
// the iterion_exact build stores: a selection reads the incarnation
// collections through its birth's data namespace, never serves the rows of
// another birth of the same run ID and tenant, and refuses a successor birth
// with ErrRunDataIdentityChanged. The subscription legs live in
// pkg/runview/runstream (mongo_resolved_birth_test.go).

// appendSelectionRows writes two events, markers <birth>0 and <birth>1, and
// two 4-byte log chunks, <birth> and its lower case four times each, under
// ctx's binding of run id.
func appendSelectionRows(t *testing.T, s *Store, ctx context.Context, id, birth string) {
	t.Helper()
	for i := 0; i < 2; i++ {
		if _, err := s.AppendEvent(ctx, id, store.Event{Data: map[string]any{"marker": fmt.Sprintf("%s%d", birth, i)}}); err != nil {
			t.Fatal(err)
		}
	}
	for i, chunk := range []string{strings.Repeat(birth, 4), strings.Repeat(strings.ToLower(birth), 4)} {
		if err := s.AppendRunLog(ctx, id, int64(4*i), []byte(chunk)); err != nil {
			t.Fatal(err)
		}
	}
}

// replaceSelectionBirth deletes the protocol-1 run a, bound by ca, prunes its
// tombstone and creates its successor under the same ID and tenant.
func replaceSelectionBirth(t *testing.T, s *Store, ctx, ca context.Context, a *store.Run, f store.ValueFormat) (*store.Run, context.Context) {
	t.Helper()
	if err := s.DeleteRun(ca, a.ID); err != nil {
		t.Fatal(err)
	}
	if n, err := s.PruneDeletionMarkers(ca, time.Now().Add(time.Hour)); err != nil || n != 1 {
		t.Fatalf("prune %d %v", n, err)
	}
	b, cb := streamSelectionTestCreate(t, s, ctx, f, store.IncarnationRunData)
	if b.BirthID == a.BirthID {
		t.Fatal("the successor reused the birth ID")
	}
	return b, cb
}

// namespaceRows copies the rows coll holds under namespace, by position.
func namespaceRows(t *testing.T, ctx context.Context, coll *mongo.Collection, namespace, position string) []bson.Raw {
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

// insertMovedRow inserts into coll a copy of row, under a fresh _id, with its
// position field moved to at.
func insertMovedRow(t *testing.T, ctx context.Context, coll *mongo.Collection, row bson.Raw, position string, at int64) {
	t.Helper()
	var doc bson.D
	if err := bson.Unmarshal(row, &doc); err != nil {
		t.Fatal(err)
	}
	var copied bson.D
	found := false
	for _, e := range doc {
		switch e.Key {
		case "_id":
			continue
		case position:
			e.Value, found = at, true
		}
		copied = append(copied, e)
	}
	if !found {
		t.Fatalf("a row of %s holds no %s", coll.Name(), position)
	}
	if _, err := coll.InsertOne(ctx, copied); err != nil {
		t.Fatal(err)
	}
}

// TestStreamSelectionReadsIncarnationCollections holds a protocol-1
// selection, resolved unbound and bound alike, to the incarnation
// collections and to its birth's data namespace and tenant, and its backfill
// to exactly the rows AppendEvent and AppendRunLog wrote. The historical
// collections hold no row of the run.
func TestStreamSelectionReadsIncarnationCollections(t *testing.T) {
	storetest.RequireIncarnation(t)
	for _, f := range []store.ValueFormat{store.LegacyValueFormat, store.ExactValueFormat} {
		t.Run(fmt.Sprintf("f%d", f), func(t *testing.T) {
			s, ctx := valueFormatMongo(t, true)
			s.blob = &namespaceInboxBlob{&valueFormatTestBlob{newInMemoryBlob(), newInMemoryBlob()}}
			r, bound := streamSelectionTestCreate(t, s, ctx, f, store.IncarnationRunData)
			var wrote []*store.Event
			for i := 0; i < 3; i++ {
				data := map[string]any{"marker": fmt.Sprintf("e%d", i)}
				if f == store.ExactValueFormat {
					data["huge"] = json.Number("1e400")
				}
				e, err := s.AppendEvent(bound, r.ID, store.Event{Data: data})
				if err != nil {
					t.Fatal(err)
				}
				wrote = append(wrote, e)
			}
			if err := s.AppendRunLog(bound, r.ID, 0, []byte("first-")); err != nil {
				t.Fatal(err)
			}
			if err := s.AppendRunLog(bound, r.ID, 6, []byte("second")); err != nil {
				t.Fatal(err)
			}
			namespace := fmt.Sprintf("run-data-v1/f%d/%s/%s/", f, r.ID, r.BirthID)
			for _, caller := range []struct {
				name string
				ctx  context.Context
			}{{"unbound", ctx}, {"bound", bound}} {
				sel, err := s.ResolveStreamSelection(caller.ctx, r.ID)
				if err != nil {
					t.Fatalf("%s: %v", caller.name, err)
				}
				if got := sel.EventsCollection().Name(); got != "run_data_v1_events" {
					t.Errorf("%s: events collection %q, want run_data_v1_events", caller.name, got)
				}
				if got := sel.LogsCollection().Name(); got != "run_data_v1_logs" {
					t.Errorf("%s: logs collection %q, want run_data_v1_logs", caller.name, got)
				}
				for _, filter := range []struct {
					name string
					d    bson.D
				}{{"EventFilter", sel.EventFilter()}, {"LogFilter", sel.LogFilter()}} {
					for key, want := range map[string]string{"run_id": r.ID, "tenant_id": "format-tenant", "data_namespace": namespace} {
						if got := selectionFilterValue(t, filter.d, key); got != want {
							t.Errorf("%s: %s %s = %v, want %s", caller.name, filter.name, key, got, want)
						}
					}
				}
				events, err := selectionBackfillEvents(caller.ctx, sel, 2)
				if err != nil || len(events) != len(wrote) {
					t.Errorf("%s: backfill events %v, err %v, want %d rows", caller.name, selectionEventMarkers(events), err, len(wrote))
				} else {
					for i, e := range events {
						if e.Seq != wrote[i].Seq || e.RunID != r.ID || e.Data["marker"] != wrote[i].Data["marker"] {
							t.Errorf("%s: backfill row %d = seq %d run %q marker %v, want seq %d marker %v", caller.name, i, e.Seq, e.RunID, e.Data["marker"], wrote[i].Seq, wrote[i].Data["marker"])
						}
						if f == store.ExactValueFormat && e.Data["huge"] != json.Number("1e400") {
							t.Errorf("%s: backfill row %d lost its exact number: %#v", caller.name, i, e.Data["huge"])
						}
					}
				}
				offsets, data, err := selectionBackfillLogs(caller.ctx, sel, 0)
				if err != nil || data != "first-second" || !slices.Equal(offsets, []int64{0, 6}) {
					t.Errorf("%s: backfill logs %q at %v, err %v, want first-second at [0 6]", caller.name, data, offsets, err)
				}
			}
			for _, coll := range []*mongo.Collection{s.events, s.runLogs} {
				if n, err := coll.CountDocuments(ctx, bson.M{"run_id": r.ID}); err != nil || n != 0 {
					t.Errorf("historical collection %s holds %d rows of a protocol-1 run, err %v", coll.Name(), n, err)
				}
			}
		})
	}
}

// TestStreamSelectionServesOnlyItsBirthRows replaces birth A by its
// successor B under the same run ID and tenant, while A's rows still sit in
// the incarnation collections at the positions B writes. That is the cleanup
// lag window: rows of A that outlive A's deletion beside its successor.
// DeleteRun purges A's namespace before B can be born, so the test puts A's
// rows back as they were. The selection of B serves only B's rows, from the
// start and from a resume point past a chunk of A, and each backfill ends at
// B's tail as it stood when the backfill began, never at A's. The live half
// is pkg/runview/runstream TestMongoResolvedServesOnlyItsBirthRows.
func TestStreamSelectionServesOnlyItsBirthRows(t *testing.T) {
	storetest.RequireIncarnation(t)
	for _, f := range []store.ValueFormat{store.LegacyValueFormat, store.ExactValueFormat} {
		t.Run(fmt.Sprintf("f%d", f), func(t *testing.T) {
			s, ctx := valueFormatMongo(t, true)
			s.blob = &namespaceInboxBlob{&valueFormatTestBlob{newInMemoryBlob(), newInMemoryBlob()}}
			a, ca := streamSelectionTestCreate(t, s, ctx, f, store.IncarnationRunData)
			appendSelectionRows(t, s, ca, a.ID, "A")
			nsA, err := s.streamNamespace(ca, a.ID, a)
			if err != nil {
				t.Fatal(err)
			}
			saved := map[*mongo.Collection][]bson.Raw{nsA.events: namespaceRows(t, ctx, nsA.events, nsA.namespace, "seq"), nsA.logs: namespaceRows(t, ctx, nsA.logs, nsA.namespace, "offset")}
			b, cb := replaceSelectionBirth(t, s, ctx, ca, a, f)
			for coll, rows := range saved {
				if len(rows) != 2 {
					t.Fatalf("%s held %d rows of A, want 2", coll.Name(), len(rows))
				}
				n, err := coll.CountDocuments(ctx, bson.M{"data_namespace": nsA.namespace})
				if err != nil {
					t.Fatal(err)
				}
				if n == 0 {
					docs := make([]any, len(rows))
					for i, row := range rows {
						docs[i] = row
					}
					if _, err = coll.InsertMany(ctx, docs); err != nil {
						t.Fatal(err)
					}
				} else if n != int64(len(rows)) {
					t.Fatalf("%s holds %d rows of A after its deletion, want 0 or %d", coll.Name(), n, len(rows))
				}
			}
			appendSelectionRows(t, s, cb, b.ID, "B")
			// A's rows carry B's run ID and tenant at B's positions: only
			// the data namespace tells the two births apart.
			for coll := range saved {
				n, err := coll.CountDocuments(ctx, bson.M{"run_id": b.ID, "tenant_id": "format-tenant", "data_namespace": nsA.namespace})
				if err != nil || n != 2 {
					t.Fatalf("%s holds %d rows of A under B's run ID and tenant, err %v, want 2", coll.Name(), n, err)
				}
			}
			sel, err := s.ResolveStreamSelection(ctx, b.ID)
			if err != nil {
				t.Fatal(err)
			}
			if err = sel.Validate(ctx); err != nil {
				t.Fatal(err)
			}
			// A page of two holds both rows of a position, so a reader
			// that drops the namespace cannot hide A's row behind B's in
			// a tie at the page boundary.
			events, err := selectionBackfillEvents(ctx, sel, 2)
			if markers := selectionEventMarkers(events); err != nil || !slices.Equal(markers, []any{"B0", "B1"}) {
				t.Errorf("backfill of B served events %v, err %v, want [B0 B1]", markers, err)
			}
			offsets, data, err := selectionBackfillLogs(ctx, sel, 0)
			if err != nil || data != "BBBBbbbb" || !slices.Equal(offsets, []int64{0, 4}) {
				t.Errorf("backfill of B served logs %q at %v, err %v, want BBBBbbbb at [0 4]", data, offsets, err)
			}
			// The resume anchor and the tail that bounds each backfill are
			// queries of their own. Two copies of A's rows now sit past B's
			// tails: an event at seq 1000, and a log chunk at offset 5,
			// between B's chunk at 4 and the resume point 6.
			insertMovedRow(t, ctx, nsA.events, saved[nsA.events][1], "seq", 1000)
			insertMovedRow(t, ctx, nsA.logs, saved[nsA.logs][1], "offset", 5)
			offsets, data, err = selectionBackfillLogs(ctx, sel, 6)
			if err != nil || data != "bbbb" || !slices.Equal(offsets, []int64{4}) {
				t.Errorf("backfill of B resumed at 6 served logs %q at %v, err %v, want bbbb at [4]", data, offsets, err)
			}
			// A backfill ends at B's tail as it stood when the backfill
			// began, never at A's: a row B appends while the backfill
			// delivers its first row is not served.
			var markers []any
			err = sel.BackfillEvents(ctx, 0, false, 1, func(rows []*store.Event) bool {
				if len(markers) == 0 {
					if _, e := s.AppendEvent(cb, b.ID, store.Event{Data: map[string]any{"marker": "B2"}}); e != nil {
						t.Errorf("append B2 during the backfill: %v", e)
						return false
					}
				}
				markers = append(markers, selectionEventMarkers(rows)...)
				return true
			})
			if err != nil || !slices.Equal(markers, []any{"B0", "B1"}) {
				t.Errorf("backfill of B with B2 appended during its first page served events %v, err %v, want [B0 B1]", markers, err)
			}
			offsets, data = nil, ""
			err = sel.BackfillLogs(ctx, 0, func(offset int64, chunk []byte) bool {
				if len(offsets) == 0 {
					if e := s.AppendRunLog(cb, b.ID, 8, []byte("late")); e != nil {
						t.Errorf("append at 8 during the backfill: %v", e)
						return false
					}
				}
				offsets, data = append(offsets, offset), data+string(chunk)
				return true
			})
			if err != nil || data != "BBBBbbbb" || !slices.Equal(offsets, []int64{0, 4}) {
				t.Errorf("backfill of B with a chunk appended at 8 during its first row served logs %q at %v, err %v, want BBBBbbbb at [0 4]", data, offsets, err)
			}
		})
	}
}

// TestStreamSelectionRefusesSuccessorBirth resolves birth A, then replaces
// it by its successor B. Every read of A's selection refuses with
// ErrRunDataIdentityChanged and delivers nothing, from an unbound caller (the
// selection's own binding is then the one compared) and from a caller bound
// to B (merged with the selection's binding). A caller still bound to A is
// refused a new selection.
func TestStreamSelectionRefusesSuccessorBirth(t *testing.T) {
	storetest.RequireIncarnation(t)
	for _, f := range []store.ValueFormat{store.LegacyValueFormat, store.ExactValueFormat} {
		t.Run(fmt.Sprintf("f%d", f), func(t *testing.T) {
			s, ctx := valueFormatMongo(t, true)
			s.blob = &namespaceInboxBlob{&valueFormatTestBlob{newInMemoryBlob(), newInMemoryBlob()}}
			a, ca := streamSelectionTestCreate(t, s, ctx, f, store.IncarnationRunData)
			appendSelectionRows(t, s, ca, a.ID, "A")
			sel, err := s.ResolveStreamSelection(ctx, a.ID)
			if err != nil {
				t.Fatal(err)
			}
			if err = sel.Validate(ctx); err != nil {
				t.Fatal(err)
			}
			b, cb := replaceSelectionBirth(t, s, ctx, ca, a, f)
			appendSelectionRows(t, s, cb, b.ID, "B")
			for _, caller := range []struct {
				name string
				ctx  context.Context
			}{{"unbound", ctx}, {"successor-bound", cb}} {
				if err := sel.Validate(caller.ctx); !errors.Is(err, store.ErrRunDataIdentityChanged) {
					t.Errorf("%s: Validate of A after its successor = %v, want ErrRunDataIdentityChanged", caller.name, err)
				}
				if done, err := sel.Terminal(caller.ctx); done || !errors.Is(err, store.ErrRunDataIdentityChanged) {
					t.Errorf("%s: Terminal of A after its successor = %v, %v, want ErrRunDataIdentityChanged", caller.name, done, err)
				}
				var events []*store.Event
				err := sel.BackfillEvents(caller.ctx, 0, false, 1, func(rows []*store.Event) bool { events = append(events, rows...); return true })
				if !errors.Is(err, store.ErrRunDataIdentityChanged) || len(events) != 0 {
					t.Errorf("%s: BackfillEvents of A after its successor delivered %v, err %v, want ErrRunDataIdentityChanged", caller.name, selectionEventMarkers(events), err)
				}
				var logs []byte
				err = sel.BackfillLogs(caller.ctx, 0, func(_ int64, chunk []byte) bool { logs = append(logs, chunk...); return true })
				if !errors.Is(err, store.ErrRunDataIdentityChanged) || len(logs) != 0 {
					t.Errorf("%s: BackfillLogs of A after its successor delivered %q, err %v, want ErrRunDataIdentityChanged", caller.name, logs, err)
				}
			}
			if stale, err := s.ResolveStreamSelection(ca, a.ID); !errors.Is(err, store.ErrRunDataIdentityChanged) || stale != nil {
				t.Errorf("a caller bound to A resolved B: sel %v, err %v, want ErrRunDataIdentityChanged", stale != nil, err)
			}
			fresh, err := s.ResolveStreamSelection(ctx, b.ID)
			if err != nil {
				t.Fatal(err)
			}
			if fresh.ns.namespace == sel.ns.namespace {
				t.Errorf("A and B share the data namespace %s", sel.ns.namespace)
			}
		})
	}
}
