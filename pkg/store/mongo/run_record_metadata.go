package mongo

import (
	"context"
	"fmt"
	"strings"

	"github.com/iterion-cloud/iterion/pkg/store"
	"go.mongodb.org/mongo-driver/v2/bson"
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
// ASCII case.
func runRecordMetadataKey(key string) bool {
	switch strings.ToLower(key) {
	case "v", "deleted_at":
		return true
	}
	return false
}

// repeated reports whether an entry's key is spelled exactly as an earlier
// entry's: Mongo's $objectToArray lists every entry of such a key with the
// value of the first one, so the header projection cannot tell which value
// LoadRun's decode takes (ObserveRunDataHeader then reads the record's own
// elements, readRunDataHeaderRecord).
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

// loaded decodes the entries of a protocol-0 record into store.Run, the type
// LoadRun decodes the whole record into (decodeRunValueRecord), through the
// store's registry, and answers with LoadRun's own verdict on what it decoded
// (runRecordRefusal). The header observation's verdict on the schema version
// and the deletion mark of a protocol-0 record is therefore LoadRun's:
//   - a legacy record decodes as the driver decodes it: a key in another ASCII
//     case names the same field, the last entry of a field wins, a null schema
//     version reads as 0 and a null deletion mark as none;
//   - a format-2 record first meets the exact codec's structural rule, which
//     refuses a duplicate or noncanonical key (canonical);
//   - a value the decode refuses (a fractional or a string schema version, a
//     deletion mark that is no date) refuses the record, as LoadRun refuses it.
//
// A record LoadRun serves is then refused when the stream reads find it
// deleted (streamDeletion).
func (m runRecordMetadata) loaded(ctx context.Context, id string, format store.ValueFormat) error {
	if format == store.ExactValueFormat {
		if err := m.canonical(); err != nil {
			return err
		}
	}
	doc := make(bson.D, 0, len(m))
	for _, e := range m {
		doc = append(doc, bson.E{Key: e.key, Value: e.value})
	}
	raw, err := bson.Marshal(doc)
	if err != nil {
		return err
	}
	var r store.Run
	if err := decodeValueBSON(ctx, store.LegacyValueFormat, store.ExactRun, raw, &r); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return fmt.Errorf("%w: run %s schema version or deletion mark: %w", store.ErrInvalidRunDataIdentity, id, err)
	}
	if err := runRecordRefusal(id, &r); err != nil {
		return err
	}
	return m.streamDeletion(id)
}

// streamDeletion refuses, with store.ErrInvalidRunDataIdentity, a record whose
// deletion mark the stream reads and the writer fence read as deleted. They
// project deleted_at by name (runFormatMetadataProjection), which keeps the
// first entry spelled exactly deleted_at and drops every other spelling, and
// decode that projection with bson.Unmarshal into store.Run
// (decodeRunFormatObservation); LoadRun decodes every spelling and keeps the
// last entry. On a record LoadRun serves whose first deleted_at entry marks
// the run deleted (deleted_at date then null, deleted_at date then Deleted_At
// null), a binding taken through the observation would have its bound stream
// reads and turn reads, and a write through the writer fence such as
// WriteTurn, refused as deleted.
func (m runRecordMetadata) streamDeletion(id string) error {
	for _, e := range m {
		if e.key != "deleted_at" {
			continue
		}
		raw, err := bson.Marshal(bson.D{{Key: e.key, Value: e.value}})
		if err != nil {
			return err
		}
		var projected store.Run
		if err := bson.Unmarshal(raw, &projected); err != nil {
			return fmt.Errorf("%w: run %s deletion mark: %w", store.ErrInvalidRunDataIdentity, id, err)
		}
		if projected.DeletedAt != nil {
			return fmt.Errorf("%w: run %s deletion mark: its first deleted_at entry marks the run deleted for the stream reads, its last entry does not for LoadRun", store.ErrInvalidRunDataIdentity, id)
		}
		return nil
	}
	return nil
}
