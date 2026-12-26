package mongo

import (
	"context"
	"errors"
	"fmt"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/blob"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"
	"io/fs"
	"maps"
	"slices"
	"strconv"
	"time"
)

var (
	_ store.RunValueFormatCreator = (*Store)(nil)
	_ store.RunLaunchCreator      = (*Store)(nil)
	_ store.BirthPolicyStore      = (*Store)(nil)
)

// AtomicExactBirth is Mongo's platform capability (ADR-181 D2): the insert
// is one transaction, and the blob store keeps exact-format artifacts apart
// (blob.ValueFormatArtifacts).
func (s *Store) AtomicExactBirth() bool {
	_, ok := s.blob.(blob.ValueFormatArtifacts)
	return ok
}

// CreateRunWithValueFormat births spec as SealRunLaunch then Insert do: the
// birth policy and the parent are read in a primary transaction, the
// identity is minted and the document encoded once, and one transaction
// re-reads them and inserts those bytes, so a retried transaction inserts
// the same birth. That transaction is the creator's own, never one ctx
// carries: the run it returns is committed. An explicit exact spec on a
// store without exact artifacts is refused before any read.
func (s *Store) CreateRunWithValueFormat(ctx context.Context, spec store.RunCreateSpec) (*store.Run, error) {
	normalized, err := spec.Normalize(ctx)
	if err != nil {
		return nil, err
	}
	if normalized.Format == store.ExactValueFormat && !s.AtomicExactBirth() {
		return nil, store.ErrValueFormatCapability
	}
	p, err := store.FreezeRunCreateSpec(ctx, spec, store.Run{ID: spec.ID, WorkflowName: spec.WorkflowName, ParentRunID: spec.ParentRunID, FilePath: spec.FilePath, BotID: spec.BotID, Inputs: spec.Inputs})
	if err != nil {
		return nil, err
	}
	res, err := s.resolveLaunch(ctx, p)
	if err != nil {
		return nil, err
	}
	birth, born, err := s.sealResolvedLaunch(ctx, p, res, false)
	if err != nil {
		return nil, err
	}
	if err := birth.Insert(ctx); err != nil {
		return nil, err
	}
	return born, nil
}

// SealRunLaunch is Mongo's phase 2 (ADR-181 D3). It reads the birth policy
// and the parent (resolveLaunch), mints the birth and encodes its document
// once (sealResolvedLaunch). It writes nothing. The birth's Insert joins a
// transaction running in its context only when a launch persistence guard
// marked it as its own (store.InLaunchTransaction); otherwise it runs in its
// own, whatever transaction the context carries. Either way it re-reads the
// policy and the parent (Verify), then inserts the sealed bytes: a parked launch
// through an insert-only upsert whose second stage arms the park's retry with
// the arming SaveParkedLaunchRun uses (retryArmingSet).
func (s *Store) SealRunLaunch(ctx context.Context, p *store.RunLaunchPreimage) (store.RunLaunchBirth, error) {
	res, err := s.resolveLaunch(ctx, p)
	if err != nil {
		return nil, err
	}
	birth, _, err := s.sealResolvedLaunch(ctx, p, res, true)
	return birth, err
}

// resolveLaunch reads the birth policy and the parent of p
// (ResolveLaunchBirth) in a transaction on the primary, whatever the URI
// prefers: a read inside a transaction under any other preference fails.
func (s *Store) resolveLaunch(ctx context.Context, p *store.RunLaunchPreimage) (*store.LaunchResolution, error) {
	if p == nil {
		return nil, fmt.Errorf("%w: no preimage", store.ErrRunLaunchPreimage)
	}
	session, err := s.client.StartSession()
	if err != nil {
		return nil, err
	}
	defer session.EndSession(ctx)
	var res *store.LaunchResolution
	_, err = session.WithTransaction(ctx, func(sc context.Context) (any, error) {
		var e error
		res, e = store.ResolveLaunchBirth(sc, s, p, store.RunStatusQueued)
		return nil, e
	}, options.Transaction().SetReadPreference(readpref.Primary()))
	if err != nil {
		return nil, err
	}
	return res, nil
}

// sealResolvedLaunch mints the birth res resolves and encodes its document
// once: the exact or legacy record, the PR URL projection, and for a parked
// launch the park's arming. It returns the sealed birth and the run it
// minted. join says whether the birth's Insert runs in a transaction its
// context carries (insertRunLaunch).
func (s *Store) sealResolvedLaunch(ctx context.Context, p *store.RunLaunchPreimage, res *store.LaunchResolution, join bool) (store.RunLaunchBirth, *store.Run, error) {
	format := res.Format()
	if format == store.ExactValueFormat && !s.AtomicExactBirth() {
		return nil, nil, store.ErrValueFormatCapability
	}
	born := res.Mint(time.Now().UTC())
	born.SchemaVersion = SchemaVersion
	stampTenant(ctx, born)
	raw, err := store.EncodeValueRecordBSON(ctx, format, store.ExactRun, born)
	if err != nil {
		// A cancelled encoding is no refusal of an input.
		if legacy, formatErr := store.NormalizeValueFormat(int(format)); ctx.Err() == nil && formatErr == nil && legacy == store.LegacyValueFormat {
			return nil, nil, legacyInputsRefusal(born.ID, born.Inputs, err)
		}
		return nil, nil, err
	}
	var doc bson.M
	if err = bson.Unmarshal(raw, &doc); err != nil {
		return nil, nil, err
	}
	if err = setInputPRURLProjection(ctx, doc, format); err != nil {
		return nil, nil, fmt.Errorf("store/mongo: project run PR URL: %w", err)
	}
	if raw, err = runDocumentBytes(doc); err != nil {
		return nil, nil, err
	}
	var arming bson.Raw
	if park := res.Park(); park != nil {
		// A birth has no retry to keep and no attempt spent: the arming reads
		// the sealed document alone, and states the park's code itself. It is
		// encoded once too, its keys in a fixed order, so every attempt arms
		// the same bytes.
		armed := retryArmingSet(park.RetryAfter, time.Time{}, park.Reason, string(park.Code), park.Charge, born.UpdatedAt)
		armed["failure_code"] = bson.M{"$literal": string(park.Code)}
		if arming, err = bson.Marshal(bson.D{{Key: "$set", Value: sortedDocument(armed)}}); err != nil {
			return nil, nil, err
		}
	}
	id := born.ID
	birth, err := store.SealLaunchBirth(p, res, born, raw, func(ctx context.Context, raw []byte) error {
		return s.insertRunLaunch(ctx, res, id, format, bson.Raw(raw), arming, join)
	})
	if err != nil {
		return nil, nil, err
	}
	return birth, born, nil
}

// legacyInputsRefusal explains err, the failure of a run's legacy BSON
// encoding, by the first input, in byte order of the names, the driver fails
// to encode alone. The driver writes a json.Number as a 64-bit integer when
// its text is one, otherwise as a double, and fails with strconv's range
// error on a text no double holds (1e400, an integer of 400 digits): such an
// input is refused typed ErrRunLaunchPreimage, naming it. Phase 0 reads such
// a number from an input the exact codec refuses (a *big.Int, a
// json.RawMessage), and a caller may pass one as given. Any other failure of
// an input is returned naming it; err is returned when each input encodes.
func legacyInputsRefusal(id string, inputs map[string]any, err error) error {
	names := make([]string, 0, len(inputs))
	for name := range inputs {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		_, inputErr := bson.Marshal(bson.M{name: inputs[name]})
		if inputErr == nil {
			continue
		}
		var num *strconv.NumError
		if errors.As(inputErr, &num) && errors.Is(num.Err, strconv.ErrRange) {
			return fmt.Errorf("%w: run %s: input %q holds the number %s, which a legacy BSON record holds neither as a 64-bit integer nor as a double", store.ErrRunLaunchPreimage, id, name, num.Num)
		}
		return fmt.Errorf("store/mongo: run %s: encode input %q: %w", id, name, inputErr)
	}
	return err
}

// runDocumentBytes encodes a run document with its top-level keys in a
// fixed order, _id first: the server keeps a document whose _id leads as it
// was sent, so the row holds the very bytes the birth sealed.
func runDocumentBytes(doc bson.M) ([]byte, error) {
	ordered := make(bson.D, 0, len(doc))
	if id, ok := doc["_id"]; ok {
		ordered = append(ordered, bson.E{Key: "_id", Value: id})
	}
	for _, e := range sortedDocument(doc) {
		if e.Key != "_id" {
			ordered = append(ordered, e)
		}
	}
	return bson.Marshal(ordered)
}

// sortedDocument is doc with its top-level keys in byte order.
func sortedDocument(doc bson.M) bson.D {
	out := make(bson.D, 0, len(doc))
	for _, k := range slices.Sorted(maps.Keys(doc)) {
		out = append(out, bson.E{Key: k, Value: doc[k]})
	}
	return out
}

// launchRefusal is a refusal of the insert's own reading (Verify, a deleted
// run, an incumbent, a preexisting payload, the context's transaction
// after a write conflict), returned unwrapped by the creator's own
// transaction.
type launchRefusal struct{ error }

func (r launchRefusal) Unwrap() error { return r.error }

// refuseOccupiedRunID is the refusal of a launch whose run ID a run already
// holds, committed or uncommitted in the context's transaction: "already
// exists" wrapping fs.ErrExist, the filesystem twin's refusal of an occupied
// ID (writeRunNewContext), so errors.Is answers the same on every path.
func refuseOccupiedRunID(id string) error {
	return launchRefusal{fmt.Errorf("store/mongo: run %s already exists: %w", id, fs.ErrExist)}
}

// insertRunLaunch performs a sealed birth's database operations: with join,
// in the transaction ctx holds when a launch persistence guard marked it as
// its own (store.InLaunchTransaction); otherwise, or when ctx holds none, in
// its own on the primary, which commits on its own. Any other transaction of
// ctx is a caller's and is not joined, with or without a guard: the caller
// would hold a receipt for a row that its abort rolls back. An insert that
// meets a write conflict reads the run ID through that transaction and
// refuses at once an ID it sees (refuseRunHeldByContext).
func (s *Store) insertRunLaunch(ctx context.Context, res *store.LaunchResolution, id string, format store.ValueFormat, raw, arming bson.Raw, join bool) error {
	if session := mongo.SessionFromContext(ctx); join && store.InLaunchTransaction(ctx) && session != nil && session.TransactionRunning() {
		return s.insertRunLaunchIn(ctx, res, id, format, raw, arming)
	}
	session, err := s.client.StartSession()
	if err != nil {
		return err
	}
	defer session.EndSession(ctx)
	_, err = session.WithTransaction(ctx, func(sc context.Context) (any, error) {
		err := s.insertRunLaunchIn(sc, res, id, format, raw, arming)
		if isWriteConflict(err) {
			if held := s.refuseRunHeldByContext(ctx, id); held != nil {
				return nil, held
			}
		}
		return nil, err
	}, options.Transaction().SetReadPreference(readpref.Primary()))
	var refusal launchRefusal
	switch {
	case err == nil:
		return nil
	case errors.As(err, &refusal):
		return refusal.error
	}
	return fmt.Errorf("store/mongo: insert run: %w", err)
}

// isWriteConflict reports a WriteConflict (code 112), which a transaction's
// insert or insert-only upsert meets on a row another transaction holds
// uncommitted under the same _id.
func isWriteConflict(err error) bool {
	var se mongo.ServerError
	return errors.As(err, &se) && se.HasErrorCode(112)
}

// refuseRunHeldByContext runs when the own-transaction insert meets a write
// conflict and ctx carries a running transaction it does not join: it reads
// run id through that transaction and refuses a run it sees as the insert's
// own refusal of an incumbent does (refuseOccupiedRunID). An uncommitted row
// of that transaction under the same ID would otherwise hold the store's
// insert, retried, until the server kills the transaction
// (transactionLifetimeLimitSeconds), then let it commit and hand out a
// receipt while the caller's commit fails. The read keys on _id alone, the
// unique key the insert's duplicate meets, whatever the tenant. It returns
// nil when ctx carries no running transaction or that transaction sees no
// such run, and the conflict is retried. A failed read is the callback's
// failure, with its cause: a transaction of another client, or one whose
// read preference is not primary, refuses the insert. A failure the driver
// labels transient (a context transaction the server already aborted,
// NoSuchTransaction) keeps its label through the wrap, so WithTransaction
// retries the insert until the holder leaves, ctx ends or the driver's 120 s
// budget runs out. The read cannot tell the caller's own uncommitted row
// from a committed run that its older snapshot still sees: an ID deleted
// after that snapshot is refused as "already exists" while another
// transaction holds it. A transaction holds a row only after an operation,
// which fixed its snapshot; one that has run none takes its snapshot at this
// read, which only a write conflict brings about. Without a conflict the
// store never reads through ctx's transaction, so the caller's next read
// there sees the committed run.
func (s *Store) refuseRunHeldByContext(ctx context.Context, id string) error {
	if session := mongo.SessionFromContext(ctx); session == nil || !session.TransactionRunning() {
		return nil
	}
	err := s.runs.FindOne(ctx, bson.M{"_id": id}, options.FindOne().SetProjection(bson.M{"_id": 1})).Err()
	switch {
	case err == nil:
		return refuseOccupiedRunID(id)
	case errors.Is(err, mongo.ErrNoDocuments):
		return nil
	}
	return launchRefusal{fmt.Errorf("store/mongo: insert run: read run %s through the context's transaction: %w", id, err)}
}

// insertRunLaunchIn re-reads the birth policy and the parent, then inserts
// the sealed document: one insert, or for a parked launch one insert-only
// upsert that arms the park's retry. An exact birth refuses a namespace a
// legacy payload already holds, and a protocol-1 birth an ID whose run_id-keyed
// domains already hold rows (refusePreexistingPayload).
//
// A birth over an incumbent is refused the same way whether the insert joins
// a guard's transaction or runs in the store's own, as the filesystem's
// exclusive create refuses it (writeRunNewContext): a run deleted under id is
// store.ErrRunDeleted, read before the write in the insert's transaction,
// since the server aborts a transaction at its first failed write and no
// read can follow it there; any other incumbent is the write's DuplicateKey,
// refused by refuseOccupiedRunID.
func (s *Store) insertRunLaunchIn(sc context.Context, res *store.LaunchResolution, id string, format store.ValueFormat, raw, arming bson.Raw) error {
	if err := res.Verify(sc, s); err != nil {
		return launchRefusal{err}
	}
	if err := s.guardNotDeleted(sc, id); err != nil {
		return launchRefusal{err}
	}
	var err error
	if arming == nil {
		_, err = s.runs.InsertOne(sc, raw)
	} else {
		// The equality seeds the upsert's _id; the contradictory existence
		// clause makes it insert-only, so it carries no deletion clause (the
		// server refuses an $expr in an upsert's query). An incumbent, a
		// deleted run the read above does not see included (another
		// tenant's), yields DuplicateKey.
		filter := withTenantFilter(sc, bson.M{"_id": id, "$and": bson.A{bson.M{"_id": bson.M{"$exists": false}}}})
		pipeline := bson.A{bson.D{{Key: "$replaceWith", Value: bson.D{{Key: "$literal", Value: raw}}}}, arming}
		_, err = s.runs.UpdateOne(sc, filter, pipeline, options.UpdateOne().SetUpsert(true))
	}
	if mongo.IsDuplicateKeyError(err) {
		return refuseOccupiedRunID(id)
	}
	if err != nil {
		return err
	}
	return s.refusePreexistingPayload(sc, id, format, raw)
}

// refusePreexistingPayload refuses, in the birth's transaction, a birth of run
// id over rows the run ID already holds, which the born run would read as its
// own or collide with:
//
//   - a protocol-1 birth, whatever its format, refuses run ID
//     routerWatermarkRunID, whose run_route_decisions row
//     (EnsureRouterWatermark) writes no key in runs: a watermark committed
//     inside or after the birth's snapshot meets no write conflict, so no
//     count could refuse it;
//   - a protocol-1 birth, whatever its format, refuses rows of run_turns,
//     run_tags, run_gitmeta, run_route_decisions and interactions, whatever
//     their tenant. These keep a run's records by run_id under every data
//     protocol, and an unbound writer of an ID no run holds writes such rows
//     (withValueRecordWrite's orphan path). The bound reads of the protocol-1
//     birth would serve them though no write of that birth made them: under
//     its tenant the rows of that tenant, under store.WithoutTenantFilter
//     every tenant's. Their unique keys, like the runs _id, ignore the tenant,
//     so another tenant's row, or one with no tenant, would also refuse the
//     birth's own write of the same key (run_tags and run_gitmeta hold one
//     row per run ID, a route decision's _id is "<run>:<outcome>"), and the
//     routing sweep's anti-join (ListRoutableRuns) matches a decision by
//     run_id alone;
//   - an exact birth refuses rows of events, and under data protocol 0 of
//     interactions, under the tenant of sc: a legacy payload it cannot
//     reinterpret.
//
// The counts read the birth's snapshot. An orphan writer that commits after
// that snapshot also wrote the run ID's key in runs (the orphan path inserts
// and deletes it), so the birth's insert meets a write conflict and its
// transaction retries on a snapshot that holds the rows. raw is the sealed
// document, whose header names the birth's data protocol. The refusal is
// store.ErrInvalidValueFormat naming the run, and the collection and its rows
// when every counted row is under the tenant of sc. Rows another tenant, or
// no tenant, holds refuse the birth with the run alone: the collection and
// count of rows the caller does not own go to the store's log, never to the
// error.
func (s *Store) refusePreexistingPayload(sc context.Context, id string, format store.ValueFormat, raw bson.Raw) error {
	header, err := store.RunDataHeaderFromBSON(sc, raw)
	if err != nil {
		return err
	}
	type payloadCount struct {
		collection *mongo.Collection
		filter     bson.M
	}
	var counts []payloadCount
	if header.Protocol == store.IncarnationRunData {
		if id == routerWatermarkRunID {
			return launchRefusal{fmt.Errorf("%w: run %s: reserved for the router watermark", store.ErrInvalidValueFormat, id)}
		}
		for _, c := range []*mongo.Collection{s.runTurns, s.runTags, s.runGitMeta, s.routeDecisions, s.interactions} {
			counts = append(counts, payloadCount{c, bson.M{"run_id": id}})
		}
	}
	if format == store.ExactValueFormat {
		tenant := withTenantFilter(sc, bson.M{"run_id": id})
		counts = append(counts, payloadCount{s.events, tenant})
		if header.Protocol != store.IncarnationRunData {
			counts = append(counts, payloadCount{s.interactions, tenant})
		}
	}
	for _, c := range counts {
		n, err := c.collection.CountDocuments(sc, c.filter)
		if err != nil {
			return err
		}
		if n == 0 {
			continue
		}
		own, err := c.collection.CountDocuments(sc, withTenantFilter(sc, c.filter))
		if err != nil {
			return err
		}
		if own != n {
			s.logger.Warn("store/mongo: birth of run %s refused: preexisting %s payload, %d rows, %d of them outside the birth's tenant", id, c.collection.Name(), n, n-own)
			return launchRefusal{fmt.Errorf("%w: run %s: preexisting rows another tenant, or no tenant, holds", store.ErrInvalidValueFormat, id)}
		}
		return launchRefusal{fmt.Errorf("%w: run %s: preexisting %s payload, %d rows", store.ErrInvalidValueFormat, id, c.collection.Name(), n)}
	}
	return nil
}

func (s *Store) loadRunValueRecord(ctx context.Context, id string, opts ...options.Lister[options.FindOneOptions]) (store.Run, error) {
	return s.loadRunValueRecordFrom(ctx, s.runs, id, opts...)
}

// loadRunValueRecordFrom is loadRunValueRecord on a clone of the runs
// collection — one with its own read preference.
func (s *Store) loadRunValueRecordFrom(ctx context.Context, runs *mongo.Collection, id string, opts ...options.Lister[options.FindOneOptions]) (store.Run, error) {
	result := runs.FindOne(ctx, withTenantFilter(ctx, bson.M{"_id": id}), opts...)
	raw, err := result.Raw()
	if err != nil {
		if err == mongo.ErrNoDocuments {
			return store.Run{}, fmt.Errorf("store/mongo: run %s: %w", id, store.ErrRunNotFound)
		}
		return store.Run{}, err
	}
	return decodeRunValueRecord(ctx, id, raw, result.Decode)
}

// decodeRunValueRecord is the one decode every run read crosses, whether the
// document came from a single FindOne or from a listing cursor: value format,
// data header, storage and binding checks, the strict tenant rule and its
// observation (checkRunDocumentTenant), then the legacy registry
// (decodeLegacy, the reader's own Decode, so the client's registry applies) or
// the exact codec. A listing that decoded more laxly than LoadRun would be a
// second door into the same documents.
func decodeRunValueRecord(ctx context.Context, id string, raw bson.Raw, decodeLegacy func(any) error) (store.Run, error) {
	// The document is already read: a failure to decode it answers the same
	// on every re-read, so it is reported as ErrRunMetadataUndecodable.
	f, err := store.RunValueFormatFromBSON(ctx, raw)
	if err != nil {
		return store.Run{}, store.RunMetadataUndecodable(id, err)
	}
	h, err := store.RunDataHeaderFromBSON(ctx, raw)
	if err != nil {
		return store.Run{}, store.RunMetadataUndecodable(id, err)
	}
	if err := store.RequireRunDataStorage(h.Protocol); err != nil {
		return store.Run{}, err
	}
	if h.RunID != id {
		return store.Run{}, store.ErrRunDataIdentityChanged
	}
	if err := store.CheckRunDataBinding(ctx, h); err != nil {
		return store.Run{}, err
	}
	if err := checkRunDocumentTenant(ctx, raw); err != nil {
		return store.Run{}, fmt.Errorf("store/mongo: run %s: %w", id, err)
	}

	var r store.Run
	if f == store.LegacyValueFormat {
		err = decodeLegacy(&r)
	} else {
		var codecErr error
		codec, codecErr := store.ExactRecordCodec(store.ExactRun)
		if codecErr != nil {
			return r, codecErr
		}
		err = codec.DecodeBSON(ctx, raw, &r)
	}
	return r, store.RunMetadataUndecodable(id, err)
}
func valueFormatPredicate(f store.ValueFormat) bson.M {
	return canonicalValueFormatPredicate(f)
}
