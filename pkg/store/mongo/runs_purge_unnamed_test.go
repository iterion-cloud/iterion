package mongo

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// nonStringRunIDs are _id values of every BSON kind an import or a hand edit
// can leave in the runs collection where the store writes a string.
var nonStringRunIDs = map[string]func(n int) any{
	"int64":    func(n int) any { return int64(4200 + n) },
	"objectID": func(int) any { return bson.NewObjectID() },
}

// TestListRunIDsForPurge_MongoNamesTheRowsNoDeleteCanTake: rows of the tenant
// whose _id is not a string — an int64 or an ObjectID — never break the
// purge listing. A complete tombstone among them (its cleanup state false,
// or, recording none, one of the historical protocol) is skipped, as under a
// string _id. A pending tombstone, or one whose cleanup state no delete
// reads, which no delete can finish since a run is named by a string, is
// named — its _id and the _id's BSON type — in an UnnamedRunRowsError
// returned beside the listing, which is complete otherwise. Each is named
// once: a tombstone whose cleanup state is an array holding true, which both
// the tenant scan and the pending read return, is one row.
func TestListRunIDsForPurge_MongoNamesTheRowsNoDeleteCanTake(t *testing.T) {
	for kind, newID := range nonStringRunIDs {
		t.Run(kind, func(t *testing.T) {
			s, ctx := valueFormatMongo(t, false)
			tenant, _ := store.TenantFromContext(ctx)
			finishedMongoRun(t, s, ctx, "live")
			finishedMongoRun(t, s, ctx, "stopped")
			stageStoppedMongoDeletion(ctx, t, s, "stopped")
			deletedAt := time.Now().UTC().Add(-time.Hour).Truncate(time.Millisecond)
			tombstone := func(id any, state ...any) bson.D {
				doc := bson.D{{Key: "_id", Value: id}, {Key: "tenant_id", Value: tenant}, {Key: "workflow_name", Value: "wf"}, {Key: "status", Value: "deleted"}, {Key: "deleted_at", Value: deletedAt}}
				if len(state) == 1 {
					doc = append(doc, bson.E{Key: valueCleanupPendingField, Value: state[0]})
				}
				return doc
			}
			complete := []any{newID(1), newID(2)}
			if _, err := s.runs.InsertMany(ctx, []any{tombstone(complete[0], false), tombstone(complete[1])}); err != nil {
				t.Fatalf("seed the complete tombstones: %v", err)
			}
			ids, err := s.ListRunIDsForPurge(ctx)
			slices.Sort(ids)
			if err != nil || !slices.Equal(ids, []string{"live", "stopped"}) {
				t.Fatalf("ListRunIDsForPurge beside complete tombstones under %s _ids = %v (%v), want live and stopped, nothing else", kind, ids, err)
			}

			pending, unreadable, holdingTrue := newID(3), newID(4), newID(5)
			if _, err := s.runs.InsertMany(ctx, []any{tombstone(pending, true), tombstone(unreadable, "yes"), tombstone(holdingTrue, bson.A{true})}); err != nil {
				t.Fatalf("seed the unfinished tombstones: %v", err)
			}
			ids, err = s.ListRunIDsForPurge(ctx)
			slices.Sort(ids)
			if !slices.Equal(ids, []string{"live", "stopped"}) {
				t.Fatalf("ListRunIDsForPurge beside unfinished tombstones under %s _ids listed %v, want live and stopped", kind, ids)
			}
			var unnamed *UnnamedRunRowsError
			if !errors.As(err, &unnamed) || !errors.Is(err, store.ErrRunMetadataUndecodable) {
				t.Fatalf("ListRunIDsForPurge beside unfinished tombstones under %s _ids = %v, want an UnnamedRunRowsError (store.ErrRunMetadataUndecodable)", kind, err)
			}
			if rows := unnamed.UnnamedRunRows(); len(rows) != 3 {
				t.Fatalf("the refusal names %d row(s) %q, want the pending, the unreadable and the [true] tombstone, each once: %v", len(rows), rows, err)
			}
			for _, id := range []any{pending, unreadable, holdingTrue} {
				raw, merr := bson.Marshal(bson.D{{Key: "_id", Value: id}})
				if merr != nil {
					t.Fatal(merr)
				}
				v := bson.Raw(raw).Lookup("_id")
				if want := fmt.Sprintf("_id %s (BSON %s)", v.String(), v.Type); !strings.Contains(err.Error(), want) {
					t.Fatalf("the refusal %q does not name %s", err, want)
				}
			}
			for _, id := range complete {
				raw, merr := bson.Marshal(bson.D{{Key: "_id", Value: id}})
				if merr != nil {
					t.Fatal(merr)
				}
				if v := bson.Raw(raw).Lookup("_id"); strings.Contains(err.Error(), v.String()) {
					t.Fatalf("the refusal %q names the complete tombstone %s", err, v)
				}
			}
		})
	}
}

// unnamedRowRaw is a row whose _id is id, as a read of the runs collection
// returns it.
func unnamedRowRaw(t *testing.T, id any) bson.Raw {
	t.Helper()
	raw, err := bson.Marshal(bson.D{{Key: "_id", Value: id}, {Key: "status", Value: "deleted"}})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// TestPurgeListing_NamesEachUnnamedRowOnce: a row the tenant scan and the
// pending read both return is named once, and rows that differ by their _id
// or by its BSON type stay apart.
func TestPurgeListing_NamesEachUnnamedRowOnce(t *testing.T) {
	oid := bson.NewObjectID()
	for _, c := range []struct {
		name string
		ids  []any
		want int
	}{
		{"one int64 row read twice", []any{int64(77), int64(77)}, 1},
		{"one objectID row read twice", []any{oid, oid}, 1},
		{"two int64 rows", []any{int64(77), int64(78), int64(77), int64(78)}, 2},
		{"an int32 and an int64 row", []any{int32(77), int64(78), int32(77), int64(78)}, 2},
		{"an int32 and an int64 of one value", []any{int32(77), int64(77)}, 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			var l purgeListing
			for _, id := range c.ids {
				l.addUnnamed(unnamedRowRaw(t, id))
			}
			ids, err := l.answer()
			var unnamed *UnnamedRunRowsError
			if len(ids) != 0 || !errors.As(err, &unnamed) {
				t.Fatalf("answer = %v (%v), want no id and an UnnamedRunRowsError", ids, err)
			}
			if rows := unnamed.UnnamedRunRows(); len(rows) != c.want || len(slices.Compact(slices.Sorted(slices.Values(rows)))) != len(rows) {
				t.Fatalf("the refusal names %q, want %d distinct row(s)", rows, c.want)
			}
			if !strings.Contains(err.Error(), fmt.Sprintf(": %d row(s) ", c.want)) {
				t.Fatalf("the refusal %q does not count %d row(s)", err, c.want)
			}
		})
	}
}

// TestListRunIDsForPurge_MongoNamesEachUnnamedRowOnce: a row whose _id is not
// a string is named once whatever its cleanup state, though the tenant scan
// and the pending read both return a live row whose state is true or an
// array holding true, and a tombstone whose state is an array holding true.
// Two rows stay two.
func TestListRunIDsForPurge_MongoNamesEachUnnamedRowOnce(t *testing.T) {
	type row struct {
		id      any
		state   any
		deleted bool
	}
	oid := bson.NewObjectID()
	for _, c := range []struct {
		name string
		rows []row
		want int
	}{
		{"int64 tombstone [true]", []row{{int64(77), bson.A{true}, true}}, 1},
		{"int64 tombstone [true false]", []row{{int64(77), bson.A{true, false}, true}}, 1},
		{"objectID tombstone [true]", []row{{oid, bson.A{true}, true}}, 1},
		{"int64 tombstone true", []row{{int64(77), true, true}}, 1},
		{"int64 tombstone [false]", []row{{int64(77), bson.A{false}, true}}, 1},
		{"int64 tombstone yes", []row{{int64(77), "yes", true}}, 1},
		{"int64 live true", []row{{int64(77), true, false}}, 1},
		{"int64 live [true]", []row{{int64(77), bson.A{true}, false}}, 1},
		{"int64 live no state", []row{{int64(77), nil, false}}, 1},
		{"two int64 tombstones [true]", []row{{int64(77), bson.A{true}, true}, {int64(78), bson.A{true}, true}}, 2},
		{"int32 and int64 tombstones [true]", []row{{int32(77), bson.A{true}, true}, {int64(78), bson.A{true}, true}}, 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, ctx := valueFormatMongo(t, false)
			tenant, _ := store.TenantFromContext(ctx)
			for _, r := range c.rows {
				doc := bson.D{{Key: "_id", Value: r.id}, {Key: "tenant_id", Value: tenant}, {Key: "workflow_name", Value: "wf"}, {Key: "status", Value: "finished"}}
				if r.deleted {
					doc[3].Value = "deleted"
					doc = append(doc, bson.E{Key: "deleted_at", Value: time.Now().UTC().Truncate(time.Millisecond)})
				}
				if r.state != nil {
					doc = append(doc, bson.E{Key: valueCleanupPendingField, Value: r.state})
				}
				if _, err := s.runs.InsertOne(ctx, doc); err != nil {
					t.Fatalf("seed %v: %v", r.id, err)
				}
			}
			ids, err := s.ListRunIDsForPurge(ctx)
			var unnamed *UnnamedRunRowsError
			if len(ids) != 0 || !errors.As(err, &unnamed) {
				t.Fatalf("ListRunIDsForPurge = %v (%v), want no id and an UnnamedRunRowsError", ids, err)
			}
			if rows := unnamed.UnnamedRunRows(); len(rows) != c.want {
				t.Fatalf("the refusal names %d row(s) %q, want %d: %v", len(rows), rows, c.want, err)
			}
		})
	}
}

// TestUnnamedRunRowsError_NamesTheFirstRowsAndKeepsEvery: beside 10,000 rows
// the purge listing cannot name, the message names the first
// unnamedRowsShown and counts the rest in a bounded line, while
// UnnamedRunRows keeps every row.
func TestUnnamedRunRowsError_NamesTheFirstRowsAndKeepsEvery(t *testing.T) {
	const n = 10000
	var l purgeListing
	for range n {
		l.addUnnamed(unnamedRowRaw(t, bson.NewObjectID()))
	}
	_, err := l.answer()
	var unnamed *UnnamedRunRowsError
	if !errors.As(err, &unnamed) || !errors.Is(err, store.ErrRunMetadataUndecodable) {
		t.Fatalf("answer beside %d unnamed rows = %v, want an UnnamedRunRowsError (store.ErrRunMetadataUndecodable)", n, err)
	}
	rows := unnamed.UnnamedRunRows()
	if len(rows) != n {
		t.Fatalf("UnnamedRunRows holds %d row(s), want all %d", len(rows), n)
	}
	msg := err.Error()
	if len(msg) > 4096 {
		t.Fatalf("the refusal is %d bytes beside %d rows, want one bounded line: %.300s...", len(msg), n, msg)
	}
	for i, row := range rows {
		if named := strings.Contains(msg, row); named != (i < unnamedRowsShown) {
			t.Fatalf("row %d %q named in the refusal = %v, want the first %d named and no other: %.300s...", i, row, named, unnamedRowsShown, msg)
		}
	}
	for _, want := range []string{fmt.Sprintf(": %d row(s) ", n), fmt.Sprintf("the first %d shown, %d more", unnamedRowsShown, n-unnamedRowsShown), "UnnamedRunRows lists every one"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("the refusal does not say %q: %.600s", want, msg)
		}
	}

	few := (&UnnamedRunRowsError{Rows: rows[:unnamedRowsShown]}).Error()
	if strings.Contains(few, "more") || !strings.Contains(few, rows[unnamedRowsShown-1]) {
		t.Fatalf("the refusal beside %d rows = %q, want every row named and none counted", unnamedRowsShown, few)
	}
}
