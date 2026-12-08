package mongo

import (
	"context"
	"errors"
	"fmt"

	"github.com/iterion-cloud/iterion/pkg/store"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// All original key spellings survive projection. The raw header parser, not
// projection's output spelling, decides whether a selector is canonical.
func runDataHeaderProjection() bson.M {
	aliases := bson.A{
		bson.M{"$regexMatch": bson.M{"input": "$$header.k", "regex": runFormatHeaderAliasPattern}},
		bson.M{"$regexMatch": bson.M{"input": "$$header.k", "regex": `^(?:_[iIİ][dD]|[bB][iIİ][rR][tT][hH]_[iIİ][dD]|[dD][aA][tT][aA]_[pP][rR][oO][tT][oO][cC][oO][lL]|[vV]|[dD][eE][lL][eE][tT][eE][dD]_[aA][tT])\z`}},
	}
	return bson.M{"_id": 0, "data_headers": bson.M{"$filter": bson.M{
		"input": bson.M{"$objectToArray": "$$ROOT"}, "as": "header", "cond": bson.M{"$or": aliases},
	}}}
}

// ObserveRunDataHeader never decodes Inputs, correction state or other payload
// fields. Header observation does not enable incarnation-scoped data storage.
// A binding that observed a tenant is compared with the canonical tenant of
// the same document after its header.
//
// The identity selectors are parsed strictly for every protocol
// (store.RunDataHeaderFromBSON). The schema version and the deletion mark of a
// protocol-1 record are read under the writer fence's rules
// (runRecordMetadata.fenced); those of a protocol-0 record are decoded as
// LoadRun decodes them and judged by LoadRun's verdict
// (runRecordMetadata.loaded), except a deletion mark the stream reads find
// deleted where LoadRun does not, which is refused
// (runRecordMetadata.streamDeletion). The tenant is read only under a binding
// that observed one: without such a binding, a tenant LoadRun refuses (a
// repeated tenant_id) does not refuse the observation.
func (s *Store) ObserveRunDataHeader(ctx context.Context, id string) (store.RunDataHeader, error) {
	if ctx == nil {
		return store.RunDataHeader{}, store.ErrInvalidRunDataIdentity
	}
	if err := ctx.Err(); err != nil {
		return store.RunDataHeader{}, err
	}
	if id == "" {
		return store.RunDataHeader{}, store.ErrInvalidRunDataIdentity
	}
	observed := observesTenant(ctx)
	record, err := s.projectRunDataHeader(ctx, id, observed)
	if err != nil {
		return store.RunDataHeader{}, err
	}
	if record.metadata.repeated() {
		if record, err = s.readRunDataHeaderRecord(ctx, id); err != nil {
			return store.RunDataHeader{}, err
		}
	}
	h, err := store.RunDataHeaderFromBSON(ctx, record.identity)
	if err != nil {
		return store.RunDataHeader{}, err
	}
	var fenced fencedRunRecordMetadata
	if h.Protocol == store.IncarnationRunData {
		if fenced, err = record.metadata.fenced(); err != nil {
			return store.RunDataHeader{}, err
		}
	}
	h, err = store.ValidateRunDataObservation(ctx, id, h)
	if err != nil {
		return store.RunDataHeader{}, err
	}
	if observed {
		tenant, err := record.tenant()
		if err != nil {
			return store.RunDataHeader{}, err
		}
		if err := store.CheckRunObservedTenant(ctx, tenant); err != nil {
			return store.RunDataHeader{}, err
		}
	}
	if h.Protocol == store.IncarnationRunData {
		err = fenced.refusal(id)
	} else {
		err = record.metadata.loaded(ctx, id, h.Format)
	}
	if err != nil {
		return store.RunDataHeader{}, err
	}
	return h, nil
}

// runDataHeaderRecord is what one read of a run record holds for its header
// observation: a document holding its identity selectors, for
// store.RunDataHeaderFromBSON; the entries of its schema version and its
// deletion mark; and its canonical tenant.
type runDataHeaderRecord struct {
	identity bson.Raw
	metadata runRecordMetadata
	tenant   func() (string, error)
}

// projectRunDataHeader reads the header entries of a run record through
// runDataHeaderProjection, and the tenant entries when the context's binding
// observed a tenant: no payload byte crosses the wire.
func (s *Store) projectRunDataHeader(ctx context.Context, id string, observed bool) (runDataHeaderRecord, error) {
	projection := runDataHeaderProjection()
	if observed {
		projection["retained_tenant_headers"] = tenantHeaderEntries()
	}
	cursor, err := s.runs.Aggregate(ctx, mongo.Pipeline{
		{{Key: "$match", Value: withTenantFilter(ctx, bson.M{"_id": id})}},
		{{Key: "$project", Value: projection}},
	})
	if err != nil {
		return runDataHeaderRecord{}, err
	}
	defer func() { _ = cursor.Close(ctx) }()
	if !cursor.Next(ctx) {
		if err := cursor.Err(); err != nil {
			return runDataHeaderRecord{}, err
		}
		return runDataHeaderRecord{}, store.ErrRunNotFound
	}
	raw := append(bson.Raw(nil), cursor.Current...)
	array, ok := raw.Lookup("data_headers").ArrayOK()
	if !ok {
		return runDataHeaderRecord{}, store.ErrInvalidRunDataIdentity
	}
	entries, err := array.Values()
	if err != nil {
		return runDataHeaderRecord{}, err
	}
	headers := bson.D{}
	record := runDataHeaderRecord{tenant: func() (string, error) { return retainedCanonicalTenant(raw) }}
	for _, entry := range entries {
		document, ok := entry.DocumentOK()
		if !ok {
			return runDataHeaderRecord{}, store.ErrInvalidRunDataIdentity
		}
		key, ok := document.Lookup("k").StringValueOK()
		if !ok {
			return runDataHeaderRecord{}, store.ErrInvalidRunDataIdentity
		}
		value := document.Lookup("v")
		if runRecordMetadataKey(key) {
			record.metadata = append(record.metadata, runRecordMetadataEntry{key: key, value: value})
			continue
		}
		headers = append(headers, bson.E{Key: key, Value: value})
	}
	if record.identity, err = bson.Marshal(headers); err != nil {
		return runDataHeaderRecord{}, err
	}
	return record, nil
}

// readRunDataHeaderRecord reads a run record's own elements, as LoadRun reads
// them, for a record whose projection repeats a schema version or deletion
// mark key (runRecordMetadata.repeated): $objectToArray lists every entry of a
// repeated key with the value of its first entry, where LoadRun's decode
// reads each entry's own value. Every header of the observation then comes
// from this one read; the projection read before it is discarded. The
// recorded workflow source and the codemode scratch stay on the server
// (listingProjection), and no payload field is decoded.
func (s *Store) readRunDataHeaderRecord(ctx context.Context, id string) (runDataHeaderRecord, error) {
	raw, err := s.runs.FindOne(ctx, withTenantFilter(ctx, bson.M{"_id": id}), options.FindOne().SetProjection(listingProjection())).Raw()
	if err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return runDataHeaderRecord{}, store.ErrRunNotFound
		}
		return runDataHeaderRecord{}, err
	}
	elements, err := raw.Elements()
	if err != nil {
		return runDataHeaderRecord{}, fmt.Errorf("%w: run %s record: %w", store.ErrInvalidRunDataIdentity, id, err)
	}
	record := runDataHeaderRecord{identity: raw, tenant: func() (string, error) { return documentCanonicalTenant(raw) }}
	for _, el := range elements {
		if key := el.Key(); runRecordMetadataKey(key) {
			record.metadata = append(record.metadata, runRecordMetadataEntry{key: key, value: el.Value()})
		}
	}
	return record, nil
}

var _ store.RunDataHeaderStore = (*Store)(nil)
