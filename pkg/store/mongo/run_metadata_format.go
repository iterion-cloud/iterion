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

// A scalar projection can hide repeated BSON keys. Preserve their cardinality
// before selecting a header. Keep decoder-recognized aliases too: projecting
// them away would turn a refusal into a canonical or absent selector. Explicit
// character classes cover JSON EqualFold and BSON ToLower (long-s and dotted-I)
// without relying on Mongo Unicode case conversion. Payloads are not traversed.
// `\z` ends it, as every key pattern of this package (tenantHeaderAliasPattern
// says why).
const runFormatHeaderAliasPattern = `^[fF][oO][rR][mM][aA][tT]_[vV][eE][rR]([sSſ][iI]|[sS][iIİ])[oO][nN]\z`

func valueFormatHeaderEntries() bson.M {
	return bson.M{"$filter": bson.M{
		"input": bson.M{"$objectToArray": "$$ROOT"}, "as": "header",
		"cond": bson.M{"$regexMatch": bson.M{"input": "$$header.k", "regex": runFormatHeaderAliasPattern}},
	}}
}

// canonicalValueFormatPredicate is evaluated by the mutating command, not only
// by a preflight read. Neither arrays nor duplicate BSON headers can match.
func canonicalValueFormatPredicate(format store.ValueFormat) bson.M {
	return bson.M{"$expr": valueFormatExpr(format)}
}

// valueFormatExpr is canonicalValueFormatPredicate's expression: true on a
// record of format whose format header is absent (a legacy format) or one
// canonical 32- or 64-bit integer.
func valueFormatExpr(format store.ValueFormat) any {
	var accepted bson.A
	switch format {
	case store.LegacyValueFormat:
		accepted = bson.A{0, 1}
	case store.ExactValueFormat:
		accepted = bson.A{2}
	default:
		return false
	}
	singleton := bson.M{"$let": bson.M{
		"vars": bson.M{"value": bson.M{"$getField": bson.M{"field": "v", "input": bson.M{"$arrayElemAt": bson.A{"$$headers", 0}}}}},
		"in": bson.M{"$and": bson.A{
			bson.M{"$eq": bson.A{bson.M{"$getField": bson.M{"field": "k", "input": bson.M{"$arrayElemAt": bson.A{"$$headers", 0}}}}, "format_version"}},
			bson.M{"$in": bson.A{bson.M{"$type": "$$value"}, bson.A{"int", "long"}}},
			bson.M{"$in": bson.A{"$$value", accepted}},
		}},
	}}
	return bson.M{"$let": bson.M{
		"vars": bson.M{"headers": valueFormatHeaderEntries()},
		"in": bson.M{"$switch": bson.M{
			"branches": bson.A{
				bson.M{"case": bson.M{"$eq": bson.A{bson.M{"$size": "$$headers"}, 0}}, "then": format == store.LegacyValueFormat},
				bson.M{"case": bson.M{"$eq": bson.A{bson.M{"$size": "$$headers"}, 1}}, "then": singleton},
			}, "default": false,
		}},
	}}
}

// runFormatMetadataProjection preserves duplicate header cardinality before
// projecting ordinary metadata. The schema version and the deletion mark are
// read from data_headers, every spelling of their keys, as LoadRun's decode
// reads them (decodeRunFormatRecord). The cleanup state and the cleanup
// claim of a tombstone ride along, both of its instants: a deletion's
// transaction reads them on its own read of the record (beginValueDeletion).
func runFormatMetadataProjection() bson.M {
	return bson.M{"_id": 1, "version": 1, "status": 1, "tenant_id": 1,
		valueCleanupPendingField: 1, valueCleanupClaimedAtField: 1, valueCleanupRenewedAtField: 1, "value_format_headers": valueFormatHeaderEntries(),
		"data_headers": runDataHeaderProjection()["data_headers"]}
}

// decodeRunFormatRecord decodes a runFormatMetadataProjection read of the
// record id from runs (decodeRunFormatObservation) and reads its deletion
// mark, and its schema version when schema, as LoadRun reads them
// (runRecordMetadata.decode): every spelling of their keys, the last entry
// winning, the entries a repeated key stores read from the record itself
// (readStoredRunRecordMetadata). A mark the decode refuses refuses the read
// as LoadRun refuses the record. shown is the entries as the projection
// showed them (runDeletionClause).
func decodeRunFormatRecord(ctx context.Context, runs *mongo.Collection, raw bson.Raw, capture, schema bool) (parent *store.Run, shown runRecordMetadata, err error) {
	parent, err = decodeRunFormatObservation(ctx, raw, capture)
	if err != nil || parent == nil {
		return parent, nil, err
	}
	shown, err = runRecordMetadataEntries(raw.Lookup("data_headers"))
	if err != nil {
		return nil, nil, err
	}
	stored := shown
	if shown.repeated() {
		if stored, err = readStoredRunRecordMetadata(ctx, runs, parent.ID, shown); err != nil {
			return nil, nil, err
		}
	}
	format := store.ValueFormat(parent.FormatVersion)
	if parent.DeletedAt, err = stored.deletedAt(ctx, format); err != nil {
		return nil, nil, fmt.Errorf("%w: %w", errRunRecordMarkUndecodable, store.RunMetadataUndecodable(parent.ID, err))
	}
	if schema {
		if parent.SchemaVersion, err = stored.schemaVersion(ctx, format); err != nil {
			return nil, nil, store.RunMetadataUndecodable(parent.ID, err)
		}
	}
	return parent, shown, nil
}

// errRunRecordMarkUndecodable marks a read refused because LoadRun's decode
// refuses the record's deletion mark (decodeRunFormatRecord).
var errRunRecordMarkUndecodable = errors.New("store/mongo: run deletion mark undecodable")

// projectedValueFormat is the value format of a record as its
// value_format_headers projection (valueFormatHeaderEntries) shows it.
func projectedValueFormat(ctx context.Context, raw bson.Raw) (store.ValueFormat, error) {
	values, ok := raw.Lookup("value_format_headers").ArrayOK()
	if !ok {
		return 0, store.ErrInvalidValueFormat
	}
	entries, err := values.Values()
	if err != nil {
		return 0, err
	}
	headers := make(bson.D, 0, len(entries))
	for _, entry := range entries {
		document, ok := entry.DocumentOK()
		if !ok {
			return 0, store.ErrInvalidValueFormat
		}
		key, ok := document.Lookup("k").StringValueOK()
		if !ok {
			return 0, store.ErrInvalidValueFormat
		}
		headers = append(headers, bson.E{Key: key, Value: document.Lookup("v")})
	}
	encoded, err := bson.Marshal(headers)
	if err != nil {
		return 0, err
	}
	return store.RunValueFormatFromBSON(ctx, encoded)
}

// capture is reserved for initial subscription observation after tenant-scoped
// metadata lookup. Existing bound readers keep their original validation path.
func decodeRunFormatObservation(ctx context.Context, raw bson.Raw, capture bool) (*store.Run, error) {
	values, err := raw.Lookup("value_format_headers").Array().Values()
	if err != nil {
		return nil, err
	}
	headers := make(bson.D, 0, len(values))
	for _, entry := range values {
		headers = append(headers, bson.E{Key: entry.Document().Lookup("k").StringValue(), Value: entry.Document().Lookup("v")})
	}
	encoded, err := bson.Marshal(headers)
	if err != nil {
		return nil, err
	}
	if _, err = store.RunValueFormatFromBSON(ctx, encoded); err != nil {
		return nil, err
	}
	var header struct {
		FormatVersion int `bson:"format_version"`
	}
	if err = bson.Unmarshal(encoded, &header); err != nil {
		return nil, err
	}
	dataHeader, err := projectedRunDataHeader(ctx, raw)
	if err != nil {
		return nil, err
	}
	if err := store.RequireRunDataStorage(dataHeader.Protocol); err != nil {
		return nil, err
	}
	if capture {
		if _, bound := store.RunDataBindingFrom(ctx); !bound {
			binding, e := store.CaptureRunDataBinding(dataHeader)
			if e != nil {
				return nil, e
			}
			ctx, e = store.WithRunDataBinding(ctx, binding)
			if e != nil {
				return nil, e
			}
		}
	}
	if err := store.CheckRunDataBinding(ctx, dataHeader); err != nil {
		return nil, err
	}
	var parent store.Run
	if err = bson.Unmarshal(raw, &parent); err != nil {
		return nil, err
	}
	parent.FormatVersion = header.FormatVersion
	parent.BirthID = dataHeader.BirthID
	parent.DataProtocol = dataHeader.Protocol
	if parent.ID != dataHeader.RunID {
		return nil, store.ErrRunDataIdentityChanged
	}
	return &parent, nil
}

// projectedRunDataHeader is the strict data header of a record as its
// data_headers projection (runDataHeaderProjection) shows it.
func projectedRunDataHeader(ctx context.Context, raw bson.Raw) (store.RunDataHeader, error) {
	dataEntries, ok := raw.Lookup("data_headers").ArrayOK()
	if !ok {
		return store.RunDataHeader{}, store.ErrInvalidRunDataIdentity
	}
	entries, err := dataEntries.Values()
	if err != nil {
		return store.RunDataHeader{}, err
	}
	dataHeaders := bson.D{}
	for _, entry := range entries {
		document, ok := entry.DocumentOK()
		if !ok {
			return store.RunDataHeader{}, store.ErrInvalidRunDataIdentity
		}
		key, ok := document.Lookup("k").StringValueOK()
		if !ok {
			return store.RunDataHeader{}, store.ErrInvalidRunDataIdentity
		}
		dataHeaders = append(dataHeaders, bson.E{Key: key, Value: document.Lookup("v")})
	}
	dataEncoded, err := bson.Marshal(dataHeaders)
	if err != nil {
		return store.RunDataHeader{}, err
	}
	return store.RunDataHeaderFromBSON(ctx, dataEncoded)
}

// decidedDeletion answers, for a writer that finishes a deletion (DeleteRun
// and the prune, readDecidedDeletion), a record whose decode under ctx
// (decodeRunFormatRecord) answered refusal. Only the refusal of an unbound
// read of a protocol-1 record this build stores
// (store.ErrRunDataBindingRequired) is judged again: a record whose deletion
// mark LoadRun reads is a deletion its tombstone already decided. No birth
// takes its ID until the reap (insertRunLaunchIn: guardNotDeleted, then an
// insert-only write), and no read hands out a binding for a deleted run
// (LoadRun answers store.ErrRunDeleted). Its writer finishes that deletion
// under the capability fence and the identity check, without the binding
// requirement, as the filesystem's requireRunJSONStorage does for a run whose
// marker exists: raw is decoded again under the binding of its own header,
// and ctx comes back bound to that header, so the deletion's later reads,
// namespaces and transaction hold that incarnation, and the tombstone's
// cleanup state is read as every deletion reads it (valueCleanupPending). A
// record that is no tombstone LoadRun reads keeps refusal; a record the
// second decode refuses answers refusal and that decode's error.
func decidedDeletion(ctx context.Context, runs *mongo.Collection, raw bson.Raw, refusal error) (context.Context, *store.Run, error) {
	if !errors.Is(refusal, store.ErrRunDataBindingRequired) {
		return ctx, nil, refusal
	}
	if _, bound := store.RunDataBindingFrom(ctx); bound {
		return ctx, nil, refusal
	}
	header, err := projectedRunDataHeader(ctx, raw)
	if err != nil {
		return ctx, nil, fmt.Errorf("%w: %w", refusal, err)
	}
	binding, err := store.CaptureRunDataBinding(header)
	if err != nil {
		return ctx, nil, fmt.Errorf("%w: %w", refusal, err)
	}
	bound, err := store.WithRunDataBinding(ctx, binding)
	if err != nil {
		return ctx, nil, fmt.Errorf("%w: %w", refusal, err)
	}
	tombstone, _, err := decodeRunFormatRecord(bound, runs, raw, false, false)
	if err != nil {
		return ctx, nil, fmt.Errorf("%w: %w", refusal, err)
	}
	if tombstone == nil || tombstone.DeletedAt == nil {
		return ctx, nil, refusal
	}
	return bound, tombstone, nil
}

// readDecidedDeletion is readRunFormatMetadata for a writer that finishes a
// deletion: an unbound read of a protocol-1 tombstone this build stores
// answers the tombstone and ctx bound to its header (decidedDeletion), every
// other read what readRunFormatMetadata answers, under ctx.
func (s *Store) readDecidedDeletion(ctx context.Context, id string) (context.Context, *store.Run, bson.Raw, error) {
	parent, raw, err := s.readRunFormatMetadata(ctx, id)
	if err == nil || raw == nil {
		return ctx, parent, raw, err
	}
	bound, tombstone, err := decidedDeletion(ctx, s.runs, raw, err)
	if err != nil {
		return ctx, parent, raw, err
	}
	return bound, tombstone, raw, nil
}

// readRunFormatMetadata includes tombstones without decoding payload values.
func (s *Store) readRunFormatMetadata(ctx context.Context, id string) (*store.Run, bson.Raw, error) {
	return s.readRunFormatObservation(ctx, id, false)
}
func (s *Store) readRunFormatObservation(ctx context.Context, id string, capture bool) (*store.Run, bson.Raw, error) {
	return s.readRunFormatObservationPolicy(ctx, id, capture, false)
}

// readRunFormatObservationPolicy is the read every Mongo stream read, scan
// batch and metadata read goes through. retained asks for the canonical tenant
// (parent.TenantID). A binding that observed a tenant forces it too and is
// compared with it after the header: another tenant under the same header
// answers ErrRunDataIdentityChanged, whatever the tenant filter lets through.
// Under such a binding a tenant the strict parser refuses is reported after
// the header comparison too, so a successor answers ErrRunDataIdentityChanged
// whatever tenant shape it carries — the answer LoadRun gives.
func (s *Store) readRunFormatObservationPolicy(ctx context.Context, id string, capture, retained bool) (*store.Run, bson.Raw, error) {
	return readRunMetadataProjection(ctx, s.runs, id, capture, retained, false, runFormatMetadataProjection())
}

// readRunMetadataProjection reads the record id through projection, a
// runFormatMetadataProjection, and decodes it (decodeRunFormatRecord): its
// deletion mark, and its schema version when schema, as LoadRun reads them.
func readRunMetadataProjection(ctx context.Context, runs *mongo.Collection, id string, capture, retained, schema bool, projection bson.M) (*store.Run, bson.Raw, error) {
	if ctx == nil {
		return nil, nil, store.ErrInvalidValueFormat
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	observed := observesTenant(ctx)
	retained = retained || observed
	if retained {
		// The canonical tenant replaces the decoded one, so the plain field is
		// not projected: a tenant_id of another BSON type is judged by the
		// strict parser alone (ErrInvalidRunDataIdentity), never by the
		// struct decoder's untyped error.
		delete(projection, "tenant_id")
		projection["retained_tenant_headers"] = tenantHeaderEntries()
	}
	cursor, err := runs.Aggregate(ctx, mongo.Pipeline{
		{{Key: "$match", Value: withTenantFilter(ctx, bson.M{"_id": id})}},
		{{Key: "$project", Value: projection}},
	})
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = cursor.Close(ctx) }()
	if !cursor.Next(ctx) {
		if err := cursor.Err(); err != nil {
			return nil, nil, err
		}
		return nil, nil, store.CheckMissingRunDataParent(ctx, id)
	}
	raw := append(bson.Raw(nil), cursor.Current...)
	var tenant string
	var tenantErr error
	if retained {
		tenant, tenantErr = retainedCanonicalTenant(raw)
		if tenantErr != nil && !observed {
			return nil, raw, tenantErr
		}
	}
	parent, _, err := decodeRunFormatRecord(ctx, runs, raw, capture, schema)
	if err != nil {
		return parent, raw, err
	}
	if tenantErr != nil {
		return nil, raw, tenantErr
	}
	if retained {
		parent.TenantID = tenant
	}
	if observed {
		if err := store.CheckRunObservedTenant(ctx, tenant); err != nil {
			return nil, raw, err
		}
	}
	return parent, raw, nil
}

func (s *Store) readRunFormatParent(ctx context.Context, id string) (*store.Run, error) {
	parent, _, err := s.readRunFormatParentShown(ctx, id)
	return parent, err
}

// readRunFormatParentShown is readRunFormatParent with the deletion clause of
// a write decided on this read (runDeletionClause): nil for an absent run.
func (s *Store) readRunFormatParentShown(ctx context.Context, id string) (*store.Run, bson.M, error) {
	parent, raw, err := s.readRunFormatMetadata(ctx, id)
	if err != nil || parent == nil {
		return parent, nil, err
	}
	if parent.DeletedAt != nil {
		return nil, nil, fmt.Errorf("store/mongo: run %s: %w", id, store.ErrRunDeleted)
	}
	clause, err := runDeletionClauseOf(raw)
	if err != nil {
		return nil, nil, err
	}
	return parent, clause, nil
}

// runWriteFence is the writer fence of a run-document write whose own filter
// reads nothing of the run, the tool-approval compare-and-set writers: the
// read every fenced writer crosses (readRunFormatMetadata) refuses, before
// the write, a run whose data protocol this binary cannot store or whose
// binding the context does not carry. It refuses a protocol or a binding,
// never a deletion: a tombstone it passes is answered by the write's own
// filter, as before. An absent run passes without a binding, so the write
// answers it as before too; under a binding it answers what a bound read of
// an absent run answers (store.CheckMissingRunDataParent). The clauses it
// returns hold the write to the run that read saw, as
// runMetadataFormat.filter holds a metadata write: its value format, and
// under a binding its birth, so a successor born under the same ID in
// between matches nothing. They are nil for an absent run.
func (s *Store) runWriteFence(ctx context.Context, id string) (bson.A, error) {
	parent, _, err := s.readRunFormatMetadata(ctx, id)
	if err != nil {
		return nil, err
	}
	var clauses bson.A
	if parent != nil {
		format, err := store.NormalizeValueFormat(parent.FormatVersion)
		if err != nil {
			return nil, err
		}
		clauses = bson.A{canonicalValueFormatPredicate(format)}
		if _, bound := store.RunDataBindingFrom(ctx); bound {
			clauses = append(clauses, canonicalBirthPredicate(parent.BirthID))
		}
	}
	if s.afterRunMetadataPrepare != nil {
		s.afterRunMetadataPrepare(id)
	}
	return clauses, nil
}

// runDeletionClauseOf is runDeletionClause for the record a
// runFormatMetadataProjection read returned as raw.
func runDeletionClauseOf(raw bson.Raw) (bson.M, error) {
	shown, err := runRecordMetadataEntries(raw.Lookup("data_headers"))
	if err != nil {
		return nil, err
	}
	return runDeletionClause(shown), nil
}

// runMetadataFormat holds an operation's original format and, when its context
// carries a run data binding, the birth that binding observed. It is not
// execution authority. Preparing again in a retry would incorrectly adopt a
// successor.
type runMetadataFormat struct {
	original store.RunValueFormat
	// birth is the bound birth, "" included (the historical empty birth);
	// bound tells it from an unbound write, which carries no birth predicate.
	birth string
	bound bool
	// deletion is the deletion clause the guard's read decided
	// (runDeletionClause); nil when it read no run (notDeleted's own).
	deletion bson.M
}

func (s *Store) prepareRunMetadataFormat(ctx context.Context, id string) (runMetadataFormat, error) {
	g, err := s.prepareRunMetadataValueFormat(ctx, id)
	if err != nil {
		return runMetadataFormat{}, err
	}
	if b, bound := store.RunDataBindingFrom(ctx); bound {
		g.birth, g.bound = b.Header().BirthID, true
	}
	return g, nil
}

func (s *Store) prepareRunMetadataValueFormat(ctx context.Context, id string) (runMetadataFormat, error) {
	parent, deletion, err := s.readRunFormatParentShown(ctx, id)
	if err != nil {
		return runMetadataFormat{}, err
	}
	if parent == nil {
		// This is a noncreating mutation. An explicit binding remains explicit;
		// absent bindings retain legacy intent even if birth races the command.
		format, err := store.ValueFormatForWrite(ctx, id)
		return runMetadataFormat{original: store.RunValueFormat{RunID: id, Format: format}}, err
	}
	if _, err = store.CheckRunFormatReplacement(ctx, parent, parent); err != nil {
		return runMetadataFormat{}, err
	}
	original, err := store.CaptureRunValueFormat(parent)
	return runMetadataFormat{original: original, deletion: deletion}, err
}

// filter evaluates the original format, and under a binding the bound birth,
// inside the mutating command: a successor recreated under the same ID after
// the guard's read matches nothing. An unbound write keeps the format
// predicate alone and lands on whatever run holds the ID. The deletion clause
// is the one the guard's read decided (runDeletionClause), in place of the
// one a caller's filter carries from notDeleted.
func (g runMetadataFormat) filter(ctx context.Context, caller bson.M) bson.M {
	clauses := bson.A{withoutRunDeletionExpr(caller), canonicalValueFormatPredicate(g.original.Format)}
	if g.bound {
		clauses = append(clauses, canonicalBirthPredicate(g.birth))
	}
	return withRunDeletionClause(withTenantFilter(ctx, bson.M{
		"_id":  g.original.RunID,
		"$and": clauses,
	}), g.deletion)
}

// checkMiss classifies the format boundary, and under a binding the identity:
// its read compares the carried binding, so a bound miss on another birth
// answers ErrRunDataIdentityChanged and a header the parser refuses answers
// the parser's error. A known-format business CAS miss (including a genuinely
// absent run) retains the caller's old result.
func (g runMetadataFormat) checkMiss(ctx context.Context, s *Store) error {
	parent, err := s.valueParent(ctx, g.original.RunID)
	if err != nil || parent == nil {
		return err
	}
	current, err := store.CaptureRunValueFormat(parent)
	if err != nil {
		return err
	}
	if current != g.original {
		return fmt.Errorf("%w: original %d, current %d", store.ErrValueFormatChanged, g.original.Format, current.Format)
	}
	return nil
}

// updateRunMetadata does not upsert and does not retry the caller's mutation.
func (s *Store) updateRunMetadata(ctx context.Context, id string, filter bson.M, update any) (*mongo.UpdateResult, error) {
	return s.updateRunMetadataOn(ctx, s.runs, id, filter, update)
}

// updateRunMetadataOn is updateRunMetadata on a clone of the runs collection
// — one with its own write concern.
func (s *Store) updateRunMetadataOn(ctx context.Context, runs *mongo.Collection, id string, filter bson.M, update any) (*mongo.UpdateResult, error) {
	guard, err := s.prepareRunMetadataFormat(ctx, id)
	if err != nil {
		return nil, err
	}
	if s.afterRunMetadataPrepare != nil {
		s.afterRunMetadataPrepare(id)
	}
	result, err := runs.UpdateOne(ctx, guard.filter(ctx, filter), update)
	if err != nil {
		return nil, err
	}
	if result.MatchedCount == 0 {
		err = guard.checkMiss(ctx, s)
	}
	return result, err
}

func (s *Store) findOneAndUpdateRunMetadata(ctx context.Context, id string, filter bson.M, update any, opts ...options.Lister[options.FindOneAndUpdateOptions]) (*mongo.SingleResult, error) {
	return s.findOneAndUpdateRunMetadataOn(ctx, s.runs, id, filter, update, opts...)
}

// findOneAndUpdateRunMetadataOn is findOneAndUpdateRunMetadata on a clone of
// the runs collection — one with its own write concern.
func (s *Store) findOneAndUpdateRunMetadataOn(ctx context.Context, runs *mongo.Collection, id string, filter bson.M, update any, opts ...options.Lister[options.FindOneAndUpdateOptions]) (*mongo.SingleResult, error) {
	var configured options.FindOneAndUpdateOptions
	for _, option := range opts {
		for _, apply := range option.List() {
			if err := apply(&configured); err != nil {
				return nil, err
			}
		}
	}
	if configured.Upsert != nil && *configured.Upsert {
		return nil, fmt.Errorf("%w: metadata mutation cannot create a run", store.ErrInvalidValueFormat)
	}
	guard, err := s.prepareRunMetadataFormat(ctx, id)
	if err != nil {
		return nil, err
	}
	if s.afterRunMetadataPrepare != nil {
		s.afterRunMetadataPrepare(id)
	}
	result := runs.FindOneAndUpdate(ctx, guard.filter(ctx, filter), update, opts...)
	if err = result.Err(); err != nil {
		if !errors.Is(err, mongo.ErrNoDocuments) {
			return nil, err
		}
		if err = guard.checkMiss(ctx, s); err != nil {
			return nil, err
		}
	}
	return result, nil
}
