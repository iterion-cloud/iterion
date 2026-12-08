package mongo

import (
	"context"
	"errors"
	"fmt"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// runDeletionDecodedTypes are the BSON types LoadRun's decode reads as a
// deletion mark without judging their content (a string is parsed as an RFC
// 3339 date, which no query evaluates); runDeletionNoMarkTypes are those it
// reads as no mark.
var (
	runDeletionDecodedTypes = bson.A{"null", "undefined", "date", "long", "timestamp"}
	runDeletionNoMarkTypes  = bson.A{"null", "undefined"}
)

// runDeletionEntriesExpr lists a record's deletion mark entries as Mongo
// shows them: {k, v} in document order, every spelling, each entry of a
// repeated key with the value of its first entry. $toLower lowers ASCII
// letters only, which is the set of spellings runRecordMetadataKey accepts.
func runDeletionEntriesExpr() bson.M {
	return keyEntriesExpr(bson.A{"deleted_at"})
}

// runRecordMetadataExpr lists a record's schema version and deletion mark
// entries as Mongo shows them.
func runRecordMetadataExpr() bson.M {
	return keyEntriesExpr(bson.A{"v", "deleted_at"})
}

func keyEntriesExpr(lowered bson.A) bson.M {
	return bson.M{"$filter": bson.M{
		"input": bson.M{"$objectToArray": "$$ROOT"}, "as": "entry",
		"cond": bson.M{"$in": bson.A{bson.M{"$toLower": "$$entry.k"}, lowered}},
	}}
}

// withDeletionEntries binds $$marks to the record's deletion mark entries.
func withDeletionEntries(in bson.M) bson.M {
	return bson.M{"$let": bson.M{"vars": bson.M{"marks": runDeletionEntriesExpr()}, "in": in}}
}

// lastMarkType is the BSON type of the last deletion mark entry.
func lastMarkType() bson.M {
	return bson.M{"$type": bson.M{"$getField": bson.M{"field": "v", "input": bson.M{"$last": "$$marks"}}}}
}

// runNotDeletedExpr is LoadRun's verdict "not deleted" on a record's deletion
// mark, evaluated by the server on every record whose entries it reads as the
// decode reads them (runRecordMetadata.mongoReadable): no key repeated, every
// entry of a type the decode reads (a string is left to the decode), the last
// entry, which wins, null or undefined, and a format-2 record holding the
// canonical key only (the exact codec refuses another spelling). A record it
// cannot read that way matches nothing.
func runNotDeletedExpr() bson.M {
	return withDeletionEntries(runNotDeletedMarks())
}

// runNotDeletedMarks is runNotDeletedExpr on the entries bound to $$marks.
func runNotDeletedMarks() bson.M {
	return bson.M{"$and": bson.A{
		bson.M{"$eq": bson.A{bson.M{"$size": "$$marks"}, bson.M{"$size": bson.M{"$setUnion": bson.A{"$$marks.k"}}}}},
		bson.M{"$allElementsTrue": bson.A{bson.M{"$map": bson.M{"input": "$$marks", "as": "mark",
			"in": bson.M{"$in": bson.A{bson.M{"$type": "$$mark.v"}, runDeletionDecodedTypes}}}}}},
		bson.M{"$or": bson.A{
			bson.M{"$eq": bson.A{bson.M{"$size": "$$marks"}, 0}},
			bson.M{"$in": bson.A{lastMarkType(), runDeletionNoMarkTypes}},
		}},
		bson.M{"$or": bson.A{
			valueFormatExpr(store.LegacyValueFormat),
			bson.M{"$allElementsTrue": bson.A{bson.M{"$map": bson.M{"input": "$$marks", "as": "mark",
				"in": bson.M{"$eq": bson.A{"$$mark.k", "deleted_at"}}}}}},
		}},
	}}
}

// runDeletionUnreadableExpr matches a record whose deletion mark the server
// cannot read as LoadRun's decode does (runRecordMetadata.mongoReadable): a
// repeated key, or a string entry before the last.
func runDeletionUnreadableExpr() bson.M {
	return withDeletionEntries(runDeletionUnreadableMarks())
}

// runDeletionUnreadableMarks is runDeletionUnreadableExpr on the entries bound
// to $$marks.
func runDeletionUnreadableMarks() bson.M {
	return bson.M{"$or": bson.A{
		bson.M{"$ne": bson.A{bson.M{"$size": "$$marks"}, bson.M{"$size": bson.M{"$setUnion": bson.A{"$$marks.k"}}}}},
		bson.M{"$gt": bson.A{
			bson.M{"$size": bson.M{"$filter": bson.M{"input": "$$marks", "as": "mark", "cond": bson.M{"$eq": bson.A{bson.M{"$type": "$$mark.v"}, "string"}}}}},
			bson.M{"$cond": bson.A{bson.M{"$eq": bson.A{lastMarkType(), "string"}}, 1, 0}},
		}},
	}}
}

// runDeletionExpr is the deletion clause notDeleted puts in a filter's
// top-level $expr. Its own type lets runMetadataFormat.filter recognize the
// clause a caller's filter carries and replace it with the one the guard's
// read decided (runDeletionClause).
type runDeletionExpr bson.M

// notDeleted adds to a runs-collection filter the server's half of LoadRun's
// deletion verdict (runNotDeletedExpr): a writer filtered by it never lands
// on a deleted run, and a listing never lists one. A record whose deletion
// mark the server cannot read as LoadRun does matches nothing; a path that
// read the record first decides it with LoadRun's own decode instead
// (runDeletionClause, notDeletedCandidates).
//
// The clause is the filter's top-level $expr; a filter that carries its own
// $expr keeps it, both under one $and.
func notDeleted(filter bson.M) bson.M {
	return withRunDeletionExpr(filter, runNotDeletedExpr())
}

// notDeletedCandidates is notDeleted for a read that judges every record it
// receives with LoadRun's decode and drops those whose deletion mark it does
// not serve (runRecordMarkServed, servedRunMarks, decodeRunFormatRecord): it
// also lets through the records whose deletion mark the server cannot read
// as LoadRun does.
func notDeletedCandidates(filter bson.M) bson.M {
	return withRunDeletionExpr(filter, withDeletionEntries(bson.M{"$or": bson.A{runNotDeletedMarks(), runDeletionUnreadableMarks()}}))
}

// unreadableDeletion puts in a filter the clause that matches the records
// whose deletion mark the server cannot read as LoadRun does
// (runDeletionUnreadableExpr): the part notDeleted leaves out of a count,
// which counts those LoadRun serves apart (servedRunMarks).
func unreadableDeletion(filter bson.M) bson.M {
	return withRunDeletionExpr(filter, runDeletionUnreadableExpr())
}

func withRunDeletionExpr(filter, clause bson.M) bson.M {
	if own, ok := filter["$expr"]; ok {
		filter["$expr"] = bson.M{"$and": bson.A{own, clause}}
		return filter
	}
	filter["$expr"] = runDeletionExpr(clause)
	return filter
}

// withoutRunDeletionExpr returns filter without the deletion clause notDeleted
// put in it, the same map when it carries none.
func withoutRunDeletionExpr(filter bson.M) bson.M {
	if _, ok := filter["$expr"].(runDeletionExpr); !ok {
		return filter
	}
	out := make(bson.M, len(filter))
	for k, v := range filter {
		if k != "$expr" {
			out[k] = v
		}
	}
	return out
}

// runDeletionClause is the deletion clause of a write decided on a read of
// the record it writes, a record that read's decode serves: shown is its
// schema version and deletion mark entries as that read's projection showed
// them. A record the server reads as LoadRun does keeps the server's verdict
// (runNotDeletedExpr), evaluated in the write itself. On another, the read's
// verdict stands and the write matches only while the record still shows the
// server those deletion entries: the store's own deletion rewrites them
// (beginValueDeletion), so it cannot land between the read and the write.
func runDeletionClause(shown runRecordMetadata) bson.M {
	if shown.mongoReadable() {
		return runNotDeletedExpr()
	}
	return bson.M{"$eq": bson.A{runDeletionEntriesExpr(), bson.M{"$literal": shown.deletion().shownEntries()}}}
}

// withRunDeletionClause puts clause in filter as notDeleted would, a nil
// clause standing for notDeleted's own.
func withRunDeletionClause(filter, clause bson.M) bson.M {
	if clause == nil {
		return notDeleted(filter)
	}
	return withRunDeletionExpr(filter, clause)
}

type readRunDeletionKey struct{}

// withReadRunDeletion carries into a write's callback the deletion clause the
// write's read decided (withValueRecordWrite), for the callback's own writes
// of the same record in the same transaction (notDeletedAfterRead).
func withReadRunDeletion(ctx context.Context, clause bson.M) context.Context {
	return context.WithValue(ctx, readRunDeletionKey{}, clause)
}

// notDeletedAfterRead is notDeleted under the deletion clause the enclosing
// write's read decided (withReadRunDeletion), notDeleted's own outside such a
// write.
func notDeletedAfterRead(ctx context.Context, filter bson.M) bson.M {
	clause, _ := ctx.Value(readRunDeletionKey{}).(bson.M)
	return withRunDeletionClause(filter, clause)
}

// runRecordMarkServed reports whether LoadRun's decode reads the deletion
// mark a whole record (raw, its own elements) stores as none, the verdict a
// read filtered by notDeletedCandidates applies to every record it receives.
// A record whose format header is refused is left to the read's own decode,
// which refuses it.
func runRecordMarkServed(ctx context.Context, raw bson.Raw) bool {
	format, err := store.RunValueFormatFromBSON(ctx, raw)
	if err != nil {
		return true
	}
	marks, err := storedRunRecordMetadata(raw)
	if err != nil {
		return false
	}
	deletedAt, err := marks.deletedAt(ctx, format)
	return err == nil && deletedAt == nil
}

// updateNotDeleted runs a write filtered by notDeleted that read nothing
// first. When it matches nothing on a record whose deletion mark the server
// cannot read as LoadRun does, the mark is read with LoadRun's decode
// (readRunMarks) and, on a record that decode serves, the write runs once
// more under that read's deletion clause (runDeletionClause), its other
// predicates unchanged. A record the server reads as LoadRun does keeps the
// first answer.
func (s *Store) updateNotDeleted(ctx context.Context, runs *mongo.Collection, id string, filter bson.M, update any) (*mongo.UpdateResult, error) {
	result, err := runs.UpdateOne(ctx, filter, update)
	if err != nil || result.MatchedCount != 0 {
		return result, err
	}
	marks, err := readRunMarks(ctx, runs, id)
	if err != nil || !marks.served || marks.shown.mongoReadable() {
		return result, err
	}
	return runs.UpdateOne(ctx, withRunDeletionClause(withoutRunDeletionExpr(filter), runDeletionClause(marks.shown)), update)
}

// findNotDeleted reads, through projection, the record id unless LoadRun
// reads it as deleted: the server's verdict (notDeleted) where it reads the
// deletion mark as LoadRun does, LoadRun's own decode (readRunMarks)
// otherwise. A record it does not serve answers mongo.ErrNoDocuments.
func (s *Store) findNotDeleted(ctx context.Context, id string, projection bson.M) *mongo.SingleResult {
	result := s.runs.FindOne(ctx, notDeleted(withTenantFilter(ctx, bson.M{"_id": id})), options.FindOne().SetProjection(projection))
	if !errors.Is(result.Err(), mongo.ErrNoDocuments) {
		return result
	}
	marks, err := readRunMarks(ctx, s.runs, id)
	if err != nil {
		return mongo.NewSingleResultFromDocument(bson.D{}, err, nil)
	}
	if !marks.served || marks.shown.mongoReadable() {
		return result
	}
	return s.runs.FindOne(ctx, withRunDeletionClause(withTenantFilter(ctx, bson.M{"_id": id}), runDeletionClause(marks.shown)), options.FindOne().SetProjection(projection))
}

// runMarksField carries, in a listing's projection, the record's schema
// version and deletion mark entries (withRunMarks).
const runMarksField = "run_marks"

// withRunMarks adds to the projection of a listing filtered by
// notDeletedCandidates what servedRunMarks reads: the record's schema version
// and deletion mark entries as the server shows them, and its format header
// entries.
func withRunMarks(projection bson.M) bson.M {
	projection[runMarksField] = runRecordMetadataExpr()
	projection["value_format_headers"] = valueFormatHeaderEntries()
	return projection
}

// servedRunMarks reports whether LoadRun serves, for its deletion mark, the
// record id a listing filtered by notDeletedCandidates returned (raw, its
// projection carrying withRunMarks's fields): the server's verdict where it
// reads the mark as LoadRun does (the record matched notDeleted's half),
// LoadRun's own decode otherwise, the entries a repeated key stores read
// from the record itself.
func servedRunMarks(ctx context.Context, runs *mongo.Collection, id string, raw bson.Raw) (bool, error) {
	shown, err := runRecordMetadataEntries(raw.Lookup(runMarksField))
	if err != nil {
		return false, err
	}
	if shown.mongoReadable() {
		return true, nil
	}
	format, err := projectedValueFormat(ctx, raw)
	if err != nil {
		return false, nil
	}
	stored := shown
	if shown.repeated() {
		if stored, err = readStoredRunRecordMetadata(ctx, runs, id, shown); err != nil {
			return false, err
		}
	}
	deletedAt, err := stored.deletedAt(ctx, format)
	return err == nil && deletedAt == nil, nil
}

// servedRunIDs drains a cursor of a listing filtered by notDeletedCandidates
// and projected withRunMarks into the IDs of the records LoadRun serves for
// their deletion mark (servedRunMarks), in cursor order.
func servedRunIDs(ctx context.Context, runs *mongo.Collection, cur *mongo.Cursor) ([]string, error) {
	ids := []string{}
	for cur.Next(ctx) {
		id, ok := cur.Current.Lookup("_id").StringValueOK()
		if !ok {
			return nil, fmt.Errorf("store/mongo: decode run id: _id is BSON %s, not a string", cur.Current.Lookup("_id").Type)
		}
		served, err := servedRunMarks(ctx, runs, id, cur.Current)
		if err != nil {
			return nil, err
		}
		if served {
			ids = append(ids, id)
		}
	}
	if err := cur.Err(); err != nil {
		return nil, fmt.Errorf("store/mongo: cursor: %w", err)
	}
	return ids, nil
}
