package mongo

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/iterion-cloud/iterion/pkg/store"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// runRecordMetadata holds the entries of a run record that decide whether a
// read serves it, its schema version (v) and its deletion mark (deleted_at),
// in the order and the spellings the document stores them: every ASCII case
// of either key, duplicates included, as runDataHeaderProjection keeps them.
type runRecordMetadata []runRecordMetadataEntry

type runRecordMetadataEntry struct {
	key   string
	value bson.RawValue
}

// runRecordMetadataKey reports whether key spells v or deleted_at in some
// ASCII case: the keys LoadRun's decode reads into those two fields (the
// driver matches a key it does not find under its lowercase form, and no
// other rune lowercases into these letters).
func runRecordMetadataKey(key string) bool {
	switch strings.ToLower(key) {
	case "v", "deleted_at":
		return true
	}
	return false
}

// runRecordDeletionKey reports whether key spells deleted_at in some ASCII
// case.
func runRecordDeletionKey(key string) bool { return strings.ToLower(key) == "deleted_at" }

// runRecordMetadataEntries reads the schema version and deletion mark entries
// of an array of {k, v} documents, an $objectToArray projection of a record.
func runRecordMetadataEntries(array bson.RawValue) (runRecordMetadata, error) {
	values, ok := array.ArrayOK()
	if !ok {
		return nil, store.ErrInvalidRunDataIdentity
	}
	entries, err := values.Values()
	if err != nil {
		return nil, err
	}
	var m runRecordMetadata
	for _, entry := range entries {
		document, ok := entry.DocumentOK()
		if !ok {
			return nil, store.ErrInvalidRunDataIdentity
		}
		key, ok := document.Lookup("k").StringValueOK()
		if !ok {
			return nil, store.ErrInvalidRunDataIdentity
		}
		if runRecordMetadataKey(key) {
			m = append(m, runRecordMetadataEntry{key: key, value: document.Lookup("v")})
		}
	}
	return m, nil
}

// storedRunRecordMetadata reads the schema version and deletion mark entries
// of a record's own elements, each with the value it stores.
func storedRunRecordMetadata(raw bson.Raw) (runRecordMetadata, error) {
	elements, err := raw.Elements()
	if err != nil {
		return nil, err
	}
	var m runRecordMetadata
	for _, el := range elements {
		if key := el.Key(); runRecordMetadataKey(key) {
			m = append(m, runRecordMetadataEntry{key: key, value: el.Value()})
		}
	}
	return m, nil
}

// repeated reports whether an entry's key is spelled exactly as an earlier
// entry's. Mongo reads a field by its first entry: a query, and $objectToArray
// in a find's projection or in a $project that follows a $match, give every
// entry of such a key the value of the first one, so a projection cannot tell
// which value LoadRun's decode takes, and the record's own elements must be
// read (readStoredRunRecordMetadata). ListRoutableRuns' pipeline shows the
// first value too (TestUnreadableDeletionMarkListings). Another plan can show
// each entry's stored value (a $lookup on localField after a $match on other
// fields than _id): the re-read's pin, a query, then refuses the entries
// shown, and the read answers store.ErrRunConflict, never a verdict.
func (m runRecordMetadata) repeated() bool {
	seen := map[string]bool{}
	for _, e := range m {
		if seen[e.key] {
			return true
		}
		seen[e.key] = true
	}
	return false
}

// canonical refuses a duplicate or noncanonical v or deleted_at key. The
// writer fence reads a protocol-1 record under this rule, and the exact record
// codec refuses the same keys of a format-2 record (a duplicate or
// noncanonical structural key).
func (m runRecordMetadata) canonical() error {
	seen := map[string]bool{}
	for _, e := range m {
		canonical := strings.ToLower(e.key)
		if e.key != canonical || seen[canonical] {
			return fmt.Errorf("%w: duplicate or noncanonical %s", store.ErrInvalidRunDataIdentity, canonical)
		}
		seen[canonical] = true
	}
	return nil
}

// deletion is the entries of the deletion mark alone.
func (m runRecordMetadata) deletion() runRecordMetadata {
	var out runRecordMetadata
	for _, e := range m {
		if runRecordDeletionKey(e.key) {
			out = append(out, e)
		}
	}
	return out
}

// schema is the entries of the schema version alone.
func (m runRecordMetadata) schema() runRecordMetadata {
	var out runRecordMetadata
	for _, e := range m {
		if !runRecordDeletionKey(e.key) {
			out = append(out, e)
		}
	}
	return out
}

// decode is LoadRun's reading of the entries m holds, the one every
// in-process verdict on a run record's schema version or deletion mark reads
// through: they are decoded into store.Run, the type LoadRun decodes the
// whole record into (decodeRunValueRecord), by the same decoder.
//   - A legacy record decodes as the driver decodes it: a key in another
//     ASCII case names the same field, every entry must decode and the last
//     one of a field wins. A schema version decodes from a 32- or 64-bit
//     integer, a whole double or null (0); a deletion mark from a date, a
//     64-bit integer, a timestamp or an RFC 3339 string (deleted), or null or
//     undefined (none).
//   - A format-2 record first meets the exact codec's structural rule, which
//     refuses a duplicate or noncanonical key (canonical).
//
// The verdict on what it decoded is runRecordRefusal's.
func (m runRecordMetadata) decode(ctx context.Context, format store.ValueFormat) (store.Run, error) {
	var r store.Run
	if format == store.ExactValueFormat {
		if err := m.canonical(); err != nil {
			return r, err
		}
	}
	doc := make(bson.D, 0, len(m))
	for _, e := range m {
		doc = append(doc, bson.E{Key: e.key, Value: e.value})
	}
	raw, err := bson.Marshal(doc)
	if err != nil {
		return r, err
	}
	err = decodeValueBSON(ctx, store.LegacyValueFormat, store.ExactRun, raw, &r)
	return r, err
}

// deletedAt is LoadRun's reading of the deletion mark the entries hold.
func (m runRecordMetadata) deletedAt(ctx context.Context, format store.ValueFormat) (*time.Time, error) {
	r, err := m.deletion().decode(ctx, format)
	return r.DeletedAt, err
}

// schemaVersion is LoadRun's reading of the schema version the entries hold.
func (m runRecordMetadata) schemaVersion(ctx context.Context, format store.ValueFormat) (int, error) {
	r, err := m.schema().decode(ctx, format)
	return r.SchemaVersion, err
}

// fencedRunRecordMetadata is the schema version and the deletion mark of a
// protocol-1 record, read under the writer fence's rules.
type fencedRunRecordMetadata struct {
	schemaVersion int64
	deleted       bool
}

// fenced reads a protocol-1 record's v and deleted_at under the writer fence's
// rules: one canonical key each, a schema version stored as a 32- or 64-bit
// integer, and a deletion mark that marks the run deleted unless it is null.
func (m runRecordMetadata) fenced() (fencedRunRecordMetadata, error) {
	var out fencedRunRecordMetadata
	if err := m.canonical(); err != nil {
		return out, err
	}
	for _, e := range m {
		if e.key == "deleted_at" {
			out.deleted = e.value.Type != bson.TypeNull
			continue
		}
		switch e.value.Type {
		case bson.TypeInt32:
			out.schemaVersion = int64(e.value.Int32())
		case bson.TypeInt64:
			out.schemaVersion = e.value.Int64()
		default:
			return out, fmt.Errorf("%w: noninteger schema version", store.ErrInvalidRunDataIdentity)
		}
	}
	return out, nil
}

// refusal answers a fenced record whose schema version this binary does not
// know, then a deleted one.
func (f fencedRunRecordMetadata) refusal(id string) error {
	if f.schemaVersion > SchemaVersion {
		return fmt.Errorf("store/mongo: run %s schema version %d unknown, upgrade required: %w", id, f.schemaVersion, store.ErrRunMetadataUndecodable)
	}
	if f.deleted {
		return store.ErrRunDeleted
	}
	return nil
}

// loaded answers a protocol-0 record with LoadRun's verdict: its schema
// version and its deletion mark read by decode, judged by runRecordRefusal.
// A value the decode refuses (a fractional or a string schema version, a
// deletion mark of another type or a string that is no RFC 3339 date) refuses
// the record, as LoadRun refuses it.
func (m runRecordMetadata) loaded(ctx context.Context, id string, format store.ValueFormat) error {
	r, err := m.decode(ctx, format)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if errors.Is(err, store.ErrInvalidRunDataIdentity) {
			return err
		}
		return fmt.Errorf("%w: run %s schema version or deletion mark: %w", store.ErrInvalidRunDataIdentity, id, err)
	}
	return runRecordRefusal(id, &r)
}

// readStoredRunRecordMetadata reads the schema version and deletion mark
// entries a record stores, for a record whose projection repeats one of their
// keys (shown, runRecordMetadata.repeated). The projection is that of a read
// under its caller's own scope, which returned the record: this read names it
// by its _id and carries no tenant clause, so a listing across every tenant,
// under a context of another tenant or of none (ListAliveRunsForCapacity,
// ListWarmHolds), reads the record it listed. The read matches only while the
// record still shows Mongo the entries shown, so the entries it returns are
// those of the record the projection read: a record rewritten in between
// answers store.ErrRunConflict. Inside a transaction both reads see one
// snapshot. The recorded workflow source and the codemode scratch stay on the
// server (listingProjection), and no payload field is decoded.
func readStoredRunRecordMetadata(ctx context.Context, runs *mongo.Collection, id string, shown runRecordMetadata) (runRecordMetadata, error) {
	filter := bson.M{"_id": id, "$expr": bson.M{"$eq": bson.A{runRecordMetadataExpr(), bson.M{"$literal": shown.shownEntries()}}}}
	raw, err := runs.FindOne(ctx, filter, options.FindOne().SetProjection(listingProjection())).Raw()
	if err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return nil, fmt.Errorf("store/mongo: run %s changed while its schema version and deletion mark were read: %w", id, store.ErrRunConflict)
		}
		return nil, err
	}
	stored, err := storedRunRecordMetadata(raw)
	if err != nil {
		return nil, store.RunMetadataUndecodable(id, err)
	}
	return stored, nil
}

// shown is m as Mongo shows it to a query: every entry of a repeated key with
// the value of its first entry.
func (m runRecordMetadata) shown() runRecordMetadata {
	first := map[string]bson.RawValue{}
	out := make(runRecordMetadata, 0, len(m))
	for _, e := range m {
		value, ok := first[e.key]
		if !ok {
			value = e.value
			first[e.key] = value
		}
		out = append(out, runRecordMetadataEntry{key: e.key, value: value})
	}
	return out
}

// shownEntries is m as the {k, v} documents $objectToArray lists for it.
func (m runRecordMetadata) shownEntries() bson.A {
	out := make(bson.A, 0, len(m))
	for _, e := range m {
		out = append(out, bson.D{{Key: "k", Value: e.key}, {Key: "v", Value: e.value}})
	}
	return out
}

// mongoReadable reports whether a query reads the deletion mark entries m
// shows as LoadRun's decode reads them, so runNotDeletedExpr answers for the
// record what LoadRun answers: no deletion key repeated (a query reads a
// repeated key by its first entry) and no string before the last entry (a
// query cannot tell an RFC 3339 string the decode accepts from one it
// refuses, and only the last entry's value decides when it is not refused).
func (m runRecordMetadata) mongoReadable() bool {
	marks := m.deletion()
	if marks.repeated() {
		return false
	}
	for i, e := range marks {
		if i < len(marks)-1 && e.value.Type == bson.TypeString {
			return false
		}
	}
	return true
}
