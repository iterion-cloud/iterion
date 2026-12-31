package mongo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// The stream selection gate of ADR-181 P10, its leg whose verdict depends on
// the build: a run document stamped protocol 1 by hand, never born through
// a protocol-1 creator. The protocol-1 legs the iterion_exact build admits
// live in stream_selection_birth_exact_test.go.

// selectionFilterValue returns the one value filter holds under key.
func selectionFilterValue(t *testing.T, filter bson.D, key string) any {
	t.Helper()
	var values []any
	for _, entry := range filter {
		if entry.Key == key {
			values = append(values, entry.Value)
		}
	}
	if len(values) != 1 {
		t.Fatalf("filter %v holds %d %q entries, want 1", filter, len(values), key)
	}
	return values[0]
}

// selectionBackfillEvents collects what sel.BackfillEvents delivers from the
// start of the stream, in pages of pageSize.
func selectionBackfillEvents(ctx context.Context, sel *StreamSelection, pageSize int) ([]*store.Event, error) {
	var out []*store.Event
	err := sel.BackfillEvents(ctx, 0, false, pageSize, func(rows []*store.Event) bool {
		out = append(out, rows...)
		return true
	})
	return out, err
}

// selectionBackfillLogs collects what sel.BackfillLogs delivers from offset
// from: each chunk's offset and the bytes of every chunk in delivery order.
func selectionBackfillLogs(ctx context.Context, sel *StreamSelection, from int64) ([]int64, string, error) {
	var offsets []int64
	var data []byte
	err := sel.BackfillLogs(ctx, from, func(offset int64, chunk []byte) bool {
		offsets = append(offsets, offset)
		data = append(data, chunk...)
		return true
	})
	return offsets, string(data), err
}

// selectionEventMarkers lists the "marker" datum of each event, in order.
func selectionEventMarkers(events []*store.Event) []any {
	markers := make([]any, 0, len(events))
	for _, e := range events {
		markers = append(markers, e.Data["marker"])
	}
	return markers
}

// TestStreamSelectionRawStampedProtocolOne stamps protocol 1 by hand on the
// document of a run born under protocol 0, which already holds rows in the
// historical collections. A build without iterion_exact has no protocol-1
// storage: the selection refuses with ErrRunDataCapability, whether the
// caller is unbound or bound to the stamped header. The iterion_exact build
// stores protocol 1: the selection resolves, binds itself to the stamped
// header and reads that birth's incarnation namespace, where the historical
// rows are not. Neither verdict changes the document.
func TestStreamSelectionRawStampedProtocolOne(t *testing.T) {
	for _, f := range []store.ValueFormat{store.LegacyValueFormat, store.ExactValueFormat} {
		t.Run(fmt.Sprintf("f%d", f), func(t *testing.T) {
			s, ctx := valueFormatMongo(t, true)
			s.blob = &namespaceInboxBlob{&valueFormatTestBlob{newInMemoryBlob(), newInMemoryBlob()}}
			r, historical := streamSelectionTestCreate(t, s, ctx, f, store.HistoricalRunData)
			if _, err := s.AppendEvent(historical, r.ID, store.Event{Data: map[string]any{"marker": "historical"}}); err != nil {
				t.Fatal(err)
			}
			if err := s.AppendRunLog(historical, r.ID, 0, []byte("historical")); err != nil {
				t.Fatal(err)
			}
			if _, err := s.runs.UpdateOne(ctx, bson.M{"_id": r.ID}, bson.M{"$set": bson.M{"data_protocol": int(store.IncarnationRunData)}}); err != nil {
				t.Fatal(err)
			}
			before, err := s.runs.FindOne(ctx, bson.M{"_id": r.ID}).Raw()
			if err != nil {
				t.Fatal(err)
			}
			header := store.RunDataHeader{RunID: r.ID, Format: f, Protocol: store.IncarnationRunData, BirthID: r.BirthID}
			binding, err := store.CaptureRunDataBinding(header)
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
			namespace := fmt.Sprintf("run-data-v1/f%d/%s/%s/", f, r.ID, r.BirthID)
			for _, caller := range []struct {
				name string
				ctx  context.Context
			}{{"unbound", ctx}, {"stamped-binding", stamped}} {
				sel, err := s.ResolveStreamSelection(caller.ctx, r.ID)
				if !storetest.ProtocolOneStorage {
					if !errors.Is(err, store.ErrRunDataCapability) || sel != nil {
						t.Errorf("%s: a build without protocol-1 storage resolved a stamped run: sel %v, err %v, want ErrRunDataCapability", caller.name, sel != nil, err)
					}
					continue
				}
				if err != nil {
					t.Fatalf("%s: the iterion_exact build refused a stamped run: %v", caller.name, err)
				}
				if !sel.bound || sel.binding.Header() != header {
					t.Fatalf("%s: the selection did not bind itself to the stamped header: bound %v, header %+v, want %+v", caller.name, sel.bound, sel.binding.Header(), header)
				}
				if got := sel.EventsCollection().Name(); got != "run_data_v1_events" {
					t.Fatalf("%s: events collection %q, want run_data_v1_events", caller.name, got)
				}
				if got := selectionFilterValue(t, sel.EventFilter(), "data_namespace"); got != namespace {
					t.Fatalf("%s: data_namespace %v, want %s", caller.name, got, namespace)
				}
				if err = sel.Validate(caller.ctx); err != nil {
					t.Fatalf("%s: Validate: %v", caller.name, err)
				}
				events, err := selectionBackfillEvents(caller.ctx, sel, 1)
				if err != nil || len(events) != 0 {
					t.Fatalf("%s: the incarnation namespace served events %v, err %v: the historical rows are not its own", caller.name, selectionEventMarkers(events), err)
				}
				offsets, data, err := selectionBackfillLogs(caller.ctx, sel, 0)
				if err != nil || len(offsets) != 0 {
					t.Fatalf("%s: the incarnation namespace served logs %q at %v, err %v", caller.name, data, offsets, err)
				}
			}
			after, err := s.runs.FindOne(ctx, bson.M{"_id": r.ID}).Raw()
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(before, after) {
				t.Fatal("resolving a selection changed the stamped run document")
			}
		})
	}
}
