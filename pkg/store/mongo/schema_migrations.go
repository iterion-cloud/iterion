package mongo

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readconcern"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"
	"go.mongodb.org/mongo-driver/v2/mongo/writeconcern"

	"github.com/iterion-cloud/iterion/pkg/migrate"
)

// colSchemaMigrations is the migration ledger: one document per step,
// keyed by the step id. Platform-wide, it carries no tenant.
const colSchemaMigrations = "schema_migrations"

// colSchemaMigrationAborts holds the ledger's abort records
// (migrate.AbortRecord), one document per abort keyed by its id: a
// collection of its own, so no reader of the ledger — the boot floor, the
// password hash sealing's step listing — counts one as a step. Platform-wide,
// it carries no tenant.
const colSchemaMigrationAborts = "schema_migration_aborts"

// LedgerWriteTimeout bounds one swap of the ledger: its majority write
// concern waits for a majority of the replica set to acknowledge, which a
// replica set missing a data-bearing member (a PSA set with its secondary
// down) never does. It bounds a transaction's commit too (ledgerTransaction).
var LedgerWriteTimeout = 30 * time.Second

// ledgerRetryPause is the wait before a ledger transaction runs again after
// a conflicting write aborted it, or sends again a commit whose result is
// unknown.
const ledgerRetryPause = 50 * time.Millisecond

// SchemaMigrations is the Mongo twin of the migration ledger. It needs no
// index beyond _id and creates nothing until the first swap (nor the abort
// records' collection until the first abort), so reading a database that
// never ran a migration (no collection) is an empty ledger.
//
// Every swap — a step's claim, its apply, its census — is written with
// majority write concern, whatever the connection string asks: a claim
// only the primary holds is lost on a failover to a member that never
// had it, and the servers that armed on it would seal hashes a rollback
// target cannot read. Every read goes to the primary, whatever read
// preference the connection string asks (a lagging secondary would let a
// previous release past the floor): Entry and Entries read its own view,
// which sees a claim as soon as it is written (the boot floor refuses early
// rather than late); CommittedEntry reads what a majority holds.
type SchemaMigrations struct {
	coll      *mongo.Collection
	committed *mongo.Collection
	aborts    *mongo.Collection
}

var (
	_ migrate.Ledger             = (*SchemaMigrations)(nil)
	_ migrate.CommittedReader    = (*SchemaMigrations)(nil)
	_ migrate.ActivationObserver = (*SchemaMigrations)(nil)
	_ migrate.Remover            = (*SchemaMigrations)(nil)
)

// NewSchemaMigrations returns the ledger of db.
func NewSchemaMigrations(db *mongo.Database) *SchemaMigrations {
	return &SchemaMigrations{
		coll: db.Collection(colSchemaMigrations, options.Collection().
			SetReadPreference(readpref.Primary()).
			SetReadConcern(readconcern.Local()).
			SetWriteConcern(writeconcern.Majority())),
		committed: db.Collection(colSchemaMigrations, options.Collection().
			SetReadPreference(readpref.Primary()).
			SetReadConcern(readconcern.Majority())),
		aborts: db.Collection(colSchemaMigrationAborts, options.Collection().
			SetReadPreference(readpref.Primary()).
			SetReadConcern(readconcern.Local()).
			SetWriteConcern(writeconcern.Majority())),
	}
}

// Entries implements migrate.Ledger.
func (s *SchemaMigrations) Entries(ctx context.Context) ([]migrate.Entry, error) {
	cur, err := s.coll.Find(ctx, bson.D{}, options.Find().SetSort(bson.D{{Key: "_id", Value: 1}}))
	if err != nil {
		return nil, fmt.Errorf("store/mongo: read %s: %w", colSchemaMigrations, err)
	}
	var out []migrate.Entry
	if err := cur.All(ctx, &out); err != nil {
		return nil, fmt.Errorf("store/mongo: decode %s: %w", colSchemaMigrations, err)
	}
	return out, nil
}

// Entry implements migrate.Ledger.
func (s *SchemaMigrations) Entry(ctx context.Context, stepID string) (migrate.Entry, bool, error) {
	var e migrate.Entry
	err := s.coll.FindOne(ctx, bson.D{{Key: "_id", Value: stepID}}).Decode(&e)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return migrate.Entry{}, false, nil
	}
	if err != nil {
		return migrate.Entry{}, false, fmt.Errorf("store/mongo: read %s/%s: %w", colSchemaMigrations, stepID, err)
	}
	return e, true, nil
}

// CommittedEntry implements migrate.CommittedReader: Entry under majority
// read concern, the entry a failover cannot roll back. On a replica set
// missing a member it answers the last entry a majority acknowledged.
func (s *SchemaMigrations) CommittedEntry(ctx context.Context, stepID string) (migrate.Entry, bool, error) {
	var e migrate.Entry
	err := s.committed.FindOne(ctx, bson.D{{Key: "_id", Value: stepID}}).Decode(&e)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return migrate.Entry{}, false, nil
	}
	if err != nil {
		return migrate.Entry{}, false, fmt.Errorf("store/mongo: read %s/%s at majority: %w", colSchemaMigrations, stepID, err)
	}
	return e, true, nil
}

// ObserveActivation handles the interval between a majority committing
// the claim and the runner writing its acknowledgement. Both writers
// install the first store instant in the ledger entry itself. A poll
// observes only its own step and cannot create a claim or move its revision.
func (s *SchemaMigrations) ObserveActivation(ctx context.Context, e migrate.Entry) (time.Time, error) {
	ctx, cancel := context.WithTimeout(ctx, LedgerWriteTimeout)
	defer cancel()
	claim := e.FirstApplyAt()
	read := func() (migrate.Entry, error) {
		cur, ok, err := s.CommittedEntry(ctx, e.StepID)
		if err != nil {
			return migrate.Entry{}, err
		}
		if !ok || cur.Activation == nil || cur.Apply == nil || claim.IsZero() || !cur.FirstApplyAt().Equal(claim) {
			return migrate.Entry{}, fmt.Errorf("%w: no matching activation claim for %s", migrate.ErrLedgerConflict, e.StepID)
		}
		return cur, nil
	}
	cur, err := read()
	if err != nil {
		return time.Time{}, err
	}
	if !cur.Activation.At.IsZero() {
		return cur.Activation.At, nil
	}
	// A racing runner can move the revision or complete the stamp, and a
	// competing server can stamp without changing the revision. Re-read
	// at majority in all cases before allowing service.
	filter := bson.M{"_id": e.StepID, "revision": cur.Revision, "activation.at": bson.M{"$exists": false}}
	if _, err := s.coll.UpdateOne(ctx, filter, mongo.Pipeline{
		{{Key: "$set", Value: bson.M{"activation.at": "$$NOW"}}},
	}); err != nil {
		return time.Time{}, swapFailed("activation", cur, LedgerWriteTimeout, err)
	}
	cur, err = read()
	if err != nil {
		return time.Time{}, err
	}
	if cur.Activation.At.IsZero() {
		return time.Time{}, fmt.Errorf("%w: activation of %s is still pending", migrate.ErrLedgerConflict, e.StepID)
	}
	return cur.Activation.At, nil
}

// Swap implements migrate.Ledger: an insert when prev is absent (a
// duplicate _id is the conflict), otherwise a replace whose filter pins
// the revision, the state and the census fingerprint prev carries. The
// insert is one transaction that reads the step's abort records and inserts
// one revision past the last one removed: an abort committed after that read
// wrote the entry's _id, so the insert's write conflicts with it and the
// transaction runs again, reading it.
func (s *SchemaMigrations) Swap(ctx context.Context, prev, next migrate.Entry) (migrate.Entry, error) {
	if err := migrate.CheckSwap(prev, next); err != nil {
		return migrate.Entry{}, err
	}
	stored := next.Clone()
	stored.Revision = prev.Revision + 1
	ctx, cancel := context.WithTimeout(ctx, LedgerWriteTimeout)
	defer cancel()
	bound := LedgerWriteTimeout
	if d, ok := ctx.Deadline(); ok {
		bound = time.Until(d)
	}
	if prev.Revision == 0 {
		err := s.ledgerTransaction(ctx, func(tx context.Context) error {
			last, err := s.lastRemovedRevision(tx, next.StepID)
			if err != nil {
				return err
			}
			stored.Revision = last + 1
			_, err = s.coll.InsertOne(tx, stored)
			return err
		})
		if err != nil {
			if mongo.IsDuplicateKeyError(err) {
				return migrate.Entry{}, fmt.Errorf("%w: %s already recorded", migrate.ErrLedgerConflict, next.StepID)
			}
			return migrate.Entry{}, swapFailed("insert", next, bound, err)
		}
		return stored, nil
	}
	filter := entryFilter(prev)
	var pipeline mongo.Pipeline
	if stored.ClaimsFirstApply() && prev.FirstApplyAt().IsZero() {
		// Pin the first claim to the primary's clock in the winning swap.
		// Keep every operator-provided value literal (including strings
		// starting with '$'). The post-image feeds the acknowledgement.
		pipeline = mongo.Pipeline{
			{{Key: "$replaceWith", Value: bson.M{"$literal": stored}}},
			{{Key: "$set", Value: bson.M{"history": bson.M{"$map": bson.M{
				"input": "$history", "as": "event",
				"in": bson.M{"$cond": bson.A{
					bson.M{"$eq": bson.A{"$$event.kind", migrate.EventApplyStart}},
					bson.M{"$mergeObjects": bson.A{"$$event", bson.M{"at": "$$NOW"}}},
					"$$event",
				}},
			}}}}},
		}
	} else if prev.Activation != nil {
		// A server can observe an acknowledged write before the runner
		// returns from its claim swap. Use the actual document's activation
		// even on a resume with an older in-memory copy of this revision.
		var activation any = "$activation"
		if stored.Apply != nil && !stored.Apply.ClaimAcknowledgedAt.IsZero() {
			activation = bson.M{"at": bson.M{"$ifNull": bson.A{"$activation.at", "$$NOW"}}}
		}
		pipeline = mongo.Pipeline{
			{{Key: "$replaceWith", Value: bson.M{"$mergeObjects": bson.A{
				bson.M{"$literal": stored}, bson.M{"activation": activation},
			}}}},
		}
	}
	if len(pipeline) != 0 {
		var post migrate.Entry
		err := s.coll.FindOneAndUpdate(ctx, filter, pipeline,
			options.FindOneAndUpdate().SetReturnDocument(options.After)).Decode(&post)
		if errors.Is(err, mongo.ErrNoDocuments) {
			return migrate.Entry{}, fmt.Errorf("%w: %s is no longer at revision %d state %s", migrate.ErrLedgerConflict, next.StepID, prev.Revision, prev.State)
		}
		if err != nil {
			return migrate.Entry{}, swapFailed("claim", next, bound, err)
		}
		return post, nil
	}
	res, err := s.coll.ReplaceOne(ctx, filter, stored)
	if err != nil {
		return migrate.Entry{}, swapFailed("replace", next, bound, err)
	}
	if res.MatchedCount == 0 {
		return migrate.Entry{}, fmt.Errorf("%w: %s is no longer at revision %d state %s", migrate.ErrLedgerConflict, next.StepID, prev.Revision, prev.State)
	}
	return stored, nil
}

// entryFilter matches the stored entry prev names: its step id, revision and
// state, and its census fingerprint (no census when prev has none) — the
// fields migrate.Matches compares, for Swap and Remove alike.
func entryFilter(prev migrate.Entry) bson.D {
	filter := bson.D{
		{Key: "_id", Value: prev.StepID},
		{Key: "revision", Value: prev.Revision},
		{Key: "state", Value: prev.State},
	}
	if fp := prev.CensusFingerprint(); fp != "" {
		return append(filter, bson.E{Key: "census.fingerprint", Value: fp})
	}
	return append(filter, bson.E{Key: "census", Value: bson.D{{Key: "$exists", Value: false}}})
}

// Remove implements migrate.Remover: one transaction (ledgerTransaction),
// committed under majority write concern, deletes the entry entryFilter(prev)
// matches and inserts rec, with the deleted document as its Removed entry,
// into the abort records. No match is migrate.ErrLedgerConflict, a deleted
// document migrate.CheckRemovable refuses aborts the transaction
// (migrate.ErrAbortRefused), and either writes nothing; a commit a majority
// did not acknowledge within LedgerWriteTimeout is
// migrate.ErrLedgerUnacknowledged.
func (s *SchemaMigrations) Remove(ctx context.Context, prev migrate.Entry, rec migrate.AbortRecord) (migrate.AbortRecord, error) {
	if err := migrate.CheckRemove(prev, rec); err != nil {
		return migrate.AbortRecord{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, LedgerWriteTimeout)
	defer cancel()
	bound := LedgerWriteTimeout
	if d, ok := ctx.Deadline(); ok {
		bound = time.Until(d)
	}
	var stored migrate.AbortRecord
	err := s.ledgerTransaction(ctx, func(tx context.Context) error {
		var removed migrate.Entry
		err := s.coll.FindOneAndDelete(tx, entryFilter(prev)).Decode(&removed)
		if errors.Is(err, mongo.ErrNoDocuments) {
			return fmt.Errorf("%w: %s is no longer at revision %d state %s", migrate.ErrLedgerConflict, prev.StepID, prev.Revision, prev.State)
		}
		if err != nil {
			return err
		}
		if err := migrate.CheckRemovable(removed); err != nil {
			return err
		}
		stored = rec
		stored.Removed = removed
		_, err = s.aborts.InsertOne(tx, stored)
		return err
	})
	switch {
	case errors.Is(err, migrate.ErrLedgerConflict) || errors.Is(err, migrate.ErrAbortRefused):
		return migrate.AbortRecord{}, err
	case err != nil && (errors.Is(err, context.DeadlineExceeded) || mongo.IsTimeout(err)):
		return migrate.AbortRecord{}, fmt.Errorf("store/mongo: the removal of the %s ledger entry (state %s) and its abort record %s, a transaction a majority of the replica set must acknowledge, did not answer within %s — a replica set member may be down, or the primary overloaded; the primary may hold it already, and it replicates once the set is whole; a set that answers slower raises the bound (ITERION_MIGRATE_LEDGER_WRITE_TIMEOUT): %w (%w)",
			prev.StepID, prev.State, rec.ID, bound.Round(time.Second), migrate.ErrLedgerUnacknowledged, err)
	case err != nil:
		return migrate.AbortRecord{}, fmt.Errorf("store/mongo: remove %s/%s and record abort %s in %s: %w", colSchemaMigrations, prev.StepID, rec.ID, colSchemaMigrationAborts, err)
	}
	return stored, nil
}

// ledgerTransaction runs fn in one transaction on the primary, committed
// under majority write concern on ctx itself, so ctx's deadline
// (LedgerWriteTimeout) bounds the commit's wait for a majority:
// Session.WithTransaction commits on a context stripped of its deadline,
// which a set missing a data-bearing member holds until the member is back.
// A transaction a conflicting write aborted (TransientTransactionError) runs
// again, and a commit whose result is unknown (UnknownTransactionCommitResult)
// is sent again, while ctx lasts. An error of fn aborts the transaction and
// is returned as fn gave it.
func (s *SchemaMigrations) ledgerTransaction(ctx context.Context, fn func(tx context.Context) error) error {
	session, err := s.coll.Database().Client().StartSession()
	if err != nil {
		return fmt.Errorf("start a session: %w", err)
	}
	defer func() {
		end, cancel := context.WithTimeout(context.WithoutCancel(ctx), ledgerAbortWait())
		defer cancel()
		session.EndSession(end)
	}()
	for {
		err := ledgerTransactionOnce(ctx, session, fn)
		if err == nil || !hasErrorLabel(err, "TransientTransactionError") || !pauseLedger(ctx) {
			return err
		}
	}
}

func ledgerTransactionOnce(ctx context.Context, session *mongo.Session, fn func(tx context.Context) error) error {
	if err := session.StartTransaction(options.Transaction().
		SetReadPreference(readpref.Primary()).
		SetReadConcern(readconcern.Local()).
		SetWriteConcern(writeconcern.Majority())); err != nil {
		return fmt.Errorf("start a transaction: %w", err)
	}
	if err := fn(mongo.NewSessionContext(ctx, session)); err != nil {
		// The abort waits on a context of its own: ctx may be over, and the
		// abort, sent with the majority write concern too, publishes nothing.
		abort, cancel := context.WithTimeout(context.WithoutCancel(ctx), ledgerAbortWait())
		defer cancel()
		_ = session.AbortTransaction(abort)
		return err
	}
	for {
		err := session.CommitTransaction(ctx)
		if err == nil || !hasErrorLabel(err, "UnknownTransactionCommitResult") || !pauseLedger(ctx) {
			return err
		}
	}
}

// ledgerAbortWait bounds the abort of a ledger transaction and the end of its
// session: a tenth of LedgerWriteTimeout, a second at least.
func ledgerAbortWait() time.Duration {
	return max(LedgerWriteTimeout/10, time.Second)
}

// pauseLedger waits ledgerRetryPause; false when ctx ends first.
func pauseLedger(ctx context.Context) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(ledgerRetryPause):
		return true
	}
}

func hasErrorLabel(err error, label string) bool {
	var labeled mongo.LabeledError
	return errors.As(err, &labeled) && labeled.HasErrorLabel(label)
}

// lastRemovedRevision is the highest revision an abort removed of stepID
// (migrate.LastRemovedRevision), read in tx.
func (s *SchemaMigrations) lastRemovedRevision(tx context.Context, stepID string) (int64, error) {
	cur, err := s.aborts.Find(tx, bson.D{{Key: "step_id", Value: stepID}})
	if err != nil {
		return 0, fmt.Errorf("store/mongo: read %s of %s: %w", colSchemaMigrationAborts, stepID, err)
	}
	var recs []migrate.AbortRecord
	if err := cur.All(tx, &recs); err != nil {
		return 0, fmt.Errorf("store/mongo: decode %s of %s: %w", colSchemaMigrationAborts, stepID, err)
	}
	return migrate.LastRemovedRevision(recs, stepID), nil
}

// AbortRecords implements migrate.Remover, from the primary.
func (s *SchemaMigrations) AbortRecords(ctx context.Context) ([]migrate.AbortRecord, error) {
	cur, err := s.aborts.Find(ctx, bson.D{}, options.Find().SetSort(bson.D{{Key: "at", Value: 1}, {Key: "_id", Value: 1}}))
	if err != nil {
		return nil, fmt.Errorf("store/mongo: read %s: %w", colSchemaMigrationAborts, err)
	}
	var out []migrate.AbortRecord
	if err := cur.All(ctx, &out); err != nil {
		return nil, fmt.Errorf("store/mongo: decode %s: %w", colSchemaMigrationAborts, err)
	}
	return out, nil
}

// swapFailed names a failed swap. A write a majority did not acknowledge
// within bound — the deadline that fired, the caller's when it was the
// shorter — is migrate.ErrLedgerUnacknowledged, saying what the primary may
// hold.
func swapFailed(op string, next migrate.Entry, bound time.Duration, err error) error {
	if errors.Is(err, context.DeadlineExceeded) || mongo.IsTimeout(err) {
		return fmt.Errorf("store/mongo: the %s ledger entry (state %s), a write a majority of the replica set must acknowledge, did not answer within %s — a replica set member may be down, or the primary overloaded; the primary may hold it already, and it replicates once the set is whole; a set that answers slower raises the bound (ITERION_MIGRATE_LEDGER_WRITE_TIMEOUT): %w (%w)",
			next.StepID, next.State, bound.Round(time.Second), migrate.ErrLedgerUnacknowledged, err)
	}
	return fmt.Errorf("store/mongo: %s %s/%s: %w", op, colSchemaMigrations, next.StepID, err)
}

// MigrationDatabase is a connection opened for the migration runner.
type MigrationDatabase struct {
	client *mongo.Client
	db     *mongo.Database
}

// OpenMigrationDatabase connects to the database the runner migrates. It
// uses the store's codec registry, so a step decodes documents as the
// store does, reads from the primary (migrationClientOptions), and it skips
// the store's EnsureSchema: a census writes nothing, not even an index.
func OpenMigrationDatabase(ctx context.Context, uri, database string) (*MigrationDatabase, error) {
	if uri == "" {
		return nil, errors.New("store/mongo: migration database: URI is required")
	}
	if database == "" {
		return nil, errors.New("store/mongo: migration database: database name is required")
	}
	cli, err := mongo.Connect(migrationClientOptions(uri))
	if err != nil {
		return nil, fmt.Errorf("store/mongo: migration database: connect: %w", err)
	}
	if err := pingPrimary(ctx, cli, defaultPingPolicy); err != nil {
		_ = cli.Disconnect(context.Background())
		return nil, err
	}
	return &MigrationDatabase{client: cli, db: cli.Database(database)}, nil
}

// migrationClientOptions are the options of the migration database's
// client: the store's codec registry, and every read from the primary under
// a local read concern, whatever read preference and read concern the
// connection string asks — a census, an apply's count, a verify and the
// password-hashes reseal read what the primary holds, never a lagging
// secondary nor a majority snapshot that would under-count, and a primary
// whose majority is down still answers them. A collection that needs the
// majority's view (the ledger's committed read, the key pins) sets its own.
func migrationClientOptions(uri string) *options.ClientOptions {
	return options.Client().ApplyURI(uri).SetRegistry(Registry()).SetReadPreference(readpref.Primary()).SetReadConcern(readconcern.Local())
}

// DB returns the database.
func (m *MigrationDatabase) DB() *mongo.Database { return m.db }

// Close disconnects.
func (m *MigrationDatabase) Close(ctx context.Context) error { return m.client.Disconnect(ctx) }
