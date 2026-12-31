package mfa

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"
	"go.mongodb.org/mongo-driver/v2/mongo/writeconcern"

	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
)

const (
	FactorsCollection     = "mfa_factors"
	RecoveryCollection    = "mfa_recovery_batches"
	ChallengesCollection  = "mfa_challenges"
	EnrollmentsCollection = "mfa_enrollments"
)

type MongoStore struct {
	policies, revisions, timelines, policyFences *mongo.Collection
	trustChanges                                 *mongo.Collection
	factors, batches, challenges, enrollments    *mongo.Collection
	devices, risk                                *mongo.Collection
	linkEvidence                                 *mongo.Collection
	// watermark is the link evidence collection's write-one handle: a
	// watermark advance is a signal written and read on the primary, never
	// waiting for a majority. ObserveLinkEvidence alone uses it.
	watermark *mongo.Collection
}

var _ DeviceStore = (*MongoStore)(nil)
var _ RiskStore = (*MongoStore)(nil)
var _ EvidenceStore = (*MongoStore)(nil)

var _ Store = (*MongoStore)(nil)

func NewMongoStore(db *mongo.Database) *MongoStore {
	// Override any URI read preference. Transaction commits inherit the
	// coordinator's majority write concern. Flow reservations also require it.
	opts := options.Collection().SetReadPreference(readpref.Primary()).SetWriteConcern(writeconcern.Majority())
	w1 := options.Collection().SetReadPreference(readpref.Primary()).SetWriteConcern(writeconcern.W1())
	return &MongoStore{
		policies: db.Collection(PoliciesCollection, opts), revisions: db.Collection(RevisionsCollection, opts),
		timelines: db.Collection(TimelinesCollection, opts), policyFences: db.Collection(PolicyFencesCollection, opts),
		trustChanges: db.Collection(TrustChangesCollection, opts),
		factors:      db.Collection(FactorsCollection, opts),
		batches:      db.Collection(RecoveryCollection, opts),
		challenges:   db.Collection(ChallengesCollection, opts),
		enrollments:  db.Collection(EnrollmentsCollection, opts),
		devices:      db.Collection(DevicesCollection, opts),
		risk:         db.Collection(RiskMarksCollection, opts),

		linkEvidence: db.Collection(LinkEvidenceCollection, opts),
		watermark:    db.Collection(LinkEvidenceCollection, w1),
	}
}

func (m *MongoStore) EnsureSchema(ctx context.Context) error {
	// Recovery batches are keyed by user, with a fresh batch ID per issue.
	// Explicit indexes also ensure the collections predate the first act.
	for _, index := range []struct {
		coll  *mongo.Collection
		model mongo.IndexModel
	}{
		{m.policies, mongo.IndexModel{Keys: bson.D{{Key: "scope.org_id", Value: 1}}}},
		{m.revisions, mongo.IndexModel{Keys: bson.D{{Key: "change._id", Value: 1}, {Key: "_id", Value: 1}}}},
		{m.timelines, mongo.IndexModel{Keys: bson.D{{Key: "next_notice", Value: 1}}, Options: options.Index().SetSparse(true)}},
		// Purge selectors are separate multikey paths. A single compound
		// index cannot cover several independent arrays in one document.
		{m.timelines, mongo.IndexModel{Keys: bson.D{{Key: "levels.key", Value: 1}}, Options: options.Index().SetSparse(true)}},
		{m.timelines, mongo.IndexModel{Keys: bson.D{{Key: "awards.setter", Value: 1}}, Options: options.Index().SetSparse(true)}},
		{m.timelines, mongo.IndexModel{Keys: bson.D{{Key: "awards.at", Value: 1}}, Options: options.Index().SetSparse(true)}},
		{m.timelines, mongo.IndexModel{Keys: bson.D{{Key: "ended.setter", Value: 1}}, Options: options.Index().SetSparse(true)}},
		{m.timelines, mongo.IndexModel{Keys: bson.D{{Key: "ended.at", Value: 1}}, Options: options.Index().SetSparse(true)}},
		{m.timelines, mongo.IndexModel{Keys: bson.D{{Key: "warnings.scope", Value: 1}}, Options: options.Index().SetSparse(true)}},
		{m.policyFences, mongo.IndexModel{Keys: bson.D{{Key: "touch", Value: 1}}}},
		{m.trustChanges, mongo.IndexModel{Keys: bson.D{{Key: "key", Value: 1}, {Key: "_id", Value: 1}}}},
		{m.factors, mongo.IndexModel{Keys: bson.D{{Key: "user_id", Value: 1}}}},
		{m.batches, mongo.IndexModel{Keys: bson.D{{Key: "batch_id", Value: 1}}, Options: options.Index().SetUnique(true)}},
		{m.devices, mongo.IndexModel{Keys: bson.D{{Key: "user_id", Value: 1}}}},
		{m.devices, mongo.IndexModel{Keys: bson.D{{Key: "user_id", Value: 1}, {Key: "key_id", Value: 1}, {Key: "digest", Value: 1}}}},
		// A link's hint row is read with its links, and the trust view
		// lists a provider's seen methods by their first sight.
		{m.linkEvidence, mongo.IndexModel{Keys: bson.D{{Key: "user_id", Value: 1}}}},
		{m.linkEvidence, mongo.IndexModel{Keys: bson.D{{Key: "trust_key", Value: 1}, {Key: "first_seen", Value: 1}}}},
	} {
		if _, err := index.coll.Indexes().CreateOne(ctx, index.model); err != nil {
			return fmt.Errorf("mfa: index %s: %w", index.coll.Name(), err)
		}
	}
	for _, coll := range []*mongo.Collection{m.challenges, m.enrollments} {
		if _, err := coll.Indexes().CreateMany(ctx, []mongo.IndexModel{
			{Keys: bson.D{{Key: "binding.user_id", Value: 1}, {Key: "binding.generation", Value: 1}}},
			{Keys: bson.D{{Key: "expires_at", Value: 1}}, Options: options.Index().SetExpireAfterSeconds(0)},
		}); err != nil {
			return fmt.Errorf("mfa: index %s: %w", coll.Name(), err)
		}
	}
	return nil
}

func (m *MongoStore) Factors(ctx context.Context, userID string) ([]Factor, error) {
	cursor, err := m.factors.Find(ctx, bson.M{"user_id": userID}, options.Find().SetSort(bson.D{{Key: "_id", Value: 1}}))
	if err != nil {
		return nil, err
	}
	var factors []Factor
	if err := cursor.All(ctx, &factors); err != nil {
		return nil, err
	}
	return factors, nil
}
func (m *MongoStore) Recovery(ctx context.Context, userID string) (RecoveryBatch, error) {
	var b RecoveryBatch
	err := m.batches.FindOne(ctx, bson.M{"_id": userID}).Decode(&b)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return RecoveryBatch{}, nil
	}
	return b, err
}

func visitRecords[T any](ctx context.Context, coll *mongo.Collection, visit func(T) error) error {
	cursor, err := coll.Find(ctx, bson.D{})
	if err != nil {
		return err
	}
	defer func() { _ = cursor.Close(ctx) }()
	for cursor.Next(ctx) {
		var row T
		if err := cursor.Decode(&row); err != nil {
			return err
		}
		if err := visit(row); err != nil {
			return err
		}
	}
	return cursor.Err()
}

func (m *MongoStore) Visit(ctx context.Context, visitFactor func(Factor) error, visitBatch func(RecoveryBatch) error) error {
	if err := visitRecords(ctx, m.factors, visitFactor); err != nil {
		return err
	}
	return visitRecords(ctx, m.batches, visitBatch)
}

func insertRecord(ctx context.Context, coll *mongo.Collection, record any, conflict error) error {
	_, err := coll.InsertOne(ctx, record)
	if mongo.IsDuplicateKeyError(err) {
		return conflict
	}
	return err
}
func replaceRecord(ctx context.Context, coll *mongo.Collection, filter bson.M, record any) error {
	result, err := coll.ReplaceOne(ctx, filter, record)
	if err != nil {
		return err
	}
	if result.MatchedCount != 1 {
		return ErrFactorChanged
	}
	return nil
}
func (m *MongoStore) putFactor(ctx context.Context, old *Factor, f Factor) error {
	if old == nil {
		return insertRecord(ctx, m.factors, f, ErrFactorChanged)
	}
	// A stale sealer must not undo the replay high-water mark or anchor CAS.
	return replaceRecord(ctx, m.factors, bson.M{"_id": old.ID, "user_id": old.UserID, "version": old.Version, "last_step": old.LastStep, "anchors": old.Anchors, "sealed": old.Sealed, "stamp.digest": old.Stamp.Digest}, f)
}
func (m *MongoStore) putRecovery(ctx context.Context, oldID string, b RecoveryBatch) error {
	if oldID == "" {
		return insertRecord(ctx, m.batches, b, ErrFactorChanged)
	}
	return replaceRecord(ctx, m.batches, bson.M{"_id": b.UserID, "batch_id": oldID}, b)
}
func removeRecord(ctx context.Context, coll *mongo.Collection, filter bson.M, conflict error) error {
	if err := inAct(ctx); err != nil {
		return err
	}
	result, err := coll.DeleteOne(ctx, filter)
	if err != nil {
		return err
	}
	if result.DeletedCount != 1 {
		return conflict
	}
	return nil
}
func (m *MongoStore) RemoveFactor(ctx context.Context, userID, id string, version int64) error {
	return removeRecord(ctx, m.factors, bson.M{"_id": id, "user_id": userID, "version": version}, ErrFactorChanged)
}
func (m *MongoStore) RemoveRecovery(ctx context.Context, userID, id string) error {
	return removeRecord(ctx, m.batches, bson.M{"_id": userID, "batch_id": id}, ErrFactorChanged)
}

func (m *MongoStore) flowCollection(enrollment bool) *mongo.Collection {
	if enrollment {
		return m.enrollments
	}
	return m.challenges
}

func (m *MongoStore) putFlow(ctx context.Context, f flow, _ time.Time) error {
	return insertRecord(ctx, m.flowCollection(f.Pending != nil), f, ErrExpiredChallenge)
}
func (m *MongoStore) getFlow(ctx context.Context, id string, enrollment, attempt bool, now time.Time) (flow, error) {
	coll := m.flowCollection(enrollment)
	filter := bson.M{"_id": id, "expires_at": bson.M{"$gt": now}, "$expr": bson.M{"$lt": bson.A{"$attempts", "$max_attempts"}}}
	var result *mongo.SingleResult
	if attempt {
		result = coll.FindOneAndUpdate(ctx, filter, bson.M{"$inc": bson.M{"attempts": 1}}, options.FindOneAndUpdate().SetReturnDocument(options.After))
	} else {
		result = coll.FindOne(ctx, filter)
	}
	var f flow
	err := result.Decode(&f)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return flow{}, ErrExpiredChallenge
	}
	if err == nil && (f.Pending != nil) != enrollment {
		return flow{}, ErrExpiredChallenge
	}
	return f, err
}
func (m *MongoStore) consumeFlow(ctx context.Context, f flow, now time.Time, mailed bool) error {
	filter := bson.M{"_id": f.ID, "binding": f.Binding, "expires_at": bson.M{"$gt": now}}
	if mailed {
		if f.Mailed == nil {
			return ErrExpiredChallenge
		}
		filter["mailed.revision"] = f.Mailed.Revision
	}
	return removeRecord(ctx, m.flowCollection(f.Pending != nil), filter, ErrExpiredChallenge)
}

func (m *MongoStore) verifyFlow(ctx context.Context, f flow, receipt Proof, expires, now time.Time) error {
	if err := inAct(ctx); err != nil {
		return err
	}
	result, err := m.challenges.UpdateOne(ctx,
		bson.M{"_id": f.ID, "receipt": bson.M{"$exists": false}, "expires_at": bson.M{"$gt": now}},
		bson.M{"$set": bson.M{"receipt": receipt, "expires_at": expires}})
	if err != nil {
		return err
	}
	if result.MatchedCount != 1 {
		return ErrExpiredChallenge
	}
	return nil
}

// receiptFilter names the receipts of one session root.
func receiptFilter(userID, root string, generation int64) bson.M {
	return bson.M{"binding.user_id": userID, "binding.generation": generation, "binding.root": root,
		"receipt": bson.M{"$exists": true}}
}

func (m *MongoStore) listReceipts(ctx context.Context, userID, root string, generation int64, now time.Time) ([]flow, error) {
	filter := receiptFilter(userID, root, generation)
	filter["expires_at"] = bson.M{"$gt": now}
	cur, err := m.challenges.Find(ctx, filter, options.Find().SetSort(bson.D{{Key: "_id", Value: 1}}))
	if err != nil {
		return nil, err
	}
	var flows []flow
	if err := cur.All(ctx, &flows); err != nil {
		return nil, err
	}
	return flows, nil
}

func (m *MongoStore) moveReceipts(ctx context.Context, userID, from, to string, generation int64) error {
	if err := inAct(ctx); err != nil {
		return err
	}
	_, err := m.challenges.UpdateMany(ctx, receiptFilter(userID, from, generation), bson.M{"$set": bson.M{"binding.root": to}})
	return err
}

// mailedRevision matches the mailed code revision a caller read: none yet,
// or that exact revision.
func mailedRevision(c *mailedCode) bson.M {
	if c == nil {
		return bson.M{"mailed": bson.M{"$exists": false}}
	}
	return bson.M{"mailed.revision": c.Revision}
}

func (m *MongoStore) putMailed(ctx context.Context, f flow, next mailedCode, expires, now time.Time) error {
	if err := inAct(ctx); err != nil {
		return err
	}
	live := bson.M{"_id": f.ID, "binding": f.Binding, "expires_at": bson.M{"$gt": now}}
	filter := bson.M{"$and": bson.A{live, mailedRevision(f.Mailed)}}
	result, err := m.challenges.UpdateOne(ctx, filter, bson.M{"$set": bson.M{"mailed": next, "expires_at": expires}})
	if err != nil {
		return err
	}
	if result.MatchedCount == 1 {
		return nil
	}
	if n, err := m.challenges.CountDocuments(ctx, live); err != nil {
		return err
	} else if n == 1 {
		return credentialtx.ErrConflict
	}
	return ErrExpiredChallenge
}
func (m *MongoStore) endMailed(ctx context.Context, userID string) error {
	if err := inAct(ctx); err != nil {
		return err
	}
	_, err := m.challenges.UpdateMany(ctx, bson.M{"binding.user_id": userID, "mailed.digest": bson.M{"$exists": true}},
		bson.M{"$unset": bson.M{"mailed.key_id": "", "mailed.digest": "", "mailed.address": ""}, "$inc": bson.M{"mailed.revision": 1}})
	return err
}

// claimMailedCode reads and rewrites the account's risk mark inside the
// caller's transaction: a concurrent claim conflicts and retries.
func (m *MongoStore) claimMailedCode(ctx context.Context, userID string, now time.Time) (time.Duration, error) {
	if err := inAct(ctx); err != nil {
		return 0, err
	}
	var r riskMark
	err := m.risk.FindOne(ctx, bson.M{"_id": userID}).Decode(&r)
	if err != nil && !errors.Is(err, mongo.ErrNoDocuments) {
		return 0, err
	}
	kept, wait := mailedWindow(r.MailedCodes, now)
	if wait > 0 {
		return wait, nil
	}
	_, err = m.risk.UpdateOne(ctx, bson.M{"_id": userID}, bson.M{"$set": bson.M{"mailed_codes": append(kept, now)}}, options.UpdateOne().SetUpsert(true))
	return 0, err
}
func (m *MongoStore) Invalidate(ctx context.Context, userID string, belowGeneration int64) error {
	if err := inAct(ctx); err != nil {
		return err
	}
	for _, coll := range []*mongo.Collection{m.challenges, m.enrollments} {
		if _, err := coll.DeleteMany(ctx, bson.M{"binding.user_id": userID, "binding.generation": bson.M{"$lt": belowGeneration}}); err != nil {
			return err
		}
	}
	return nil
}
func (m *MongoStore) DeleteByUser(ctx context.Context, userID string) error {
	if err := inAct(ctx); err != nil {
		return err
	}
	for _, target := range []struct {
		coll  *mongo.Collection
		owner string
	}{
		{m.challenges, "binding.user_id"}, {m.enrollments, "binding.user_id"}, {m.factors, "user_id"}, {m.batches, "_id"}, {m.devices, "user_id"}, {m.risk, "_id"},
		{m.linkEvidence, "user_id"},
	} {
		if _, err := target.coll.DeleteMany(ctx, bson.M{target.owner: userID}); err != nil {
			return err
		}
	}
	return nil
}

// RecordLinkEvidence writes next in the caller's transaction, by an exact
// compare-and-set on prior: a nil prior inserts.
func (m *MongoStore) RecordLinkEvidence(ctx context.Context, user, credential string, prior *LinkEvidence, next LinkEvidence) error {
	if err := inAct(ctx); err != nil {
		return err
	}
	row, err := linkEvidenceRowOf(user, credential, next)
	if err != nil {
		return err
	}
	if prior == nil {
		return insertRecord(ctx, m.linkEvidence, row, credentialtx.ErrConflict)
	}
	old, err := linkEvidenceRowOf(user, credential, *prior)
	if err != nil {
		return err
	}
	res, err := m.linkEvidence.ReplaceOne(ctx, linkEvidenceFilter(old), row)
	if err != nil {
		return err
	}
	if res.MatchedCount != 1 {
		return credentialtx.ErrConflict
	}
	return nil
}

// linkEvidenceFilter names prior's row exactly, the evidence document
// included: a row that moved in any field no longer matches. A pod that
// cannot read a field back matches no row carrying it: a new field is omitted
// while empty, and written only once every pod reads it.
func linkEvidenceFilter(prior linkEvidenceRow) bson.M {
	return bson.M{"_id": prior.ID, "user_id": prior.UserID, "trust_key": prior.TrustKey, "version": prior.Version,
		"evidence": prior.Evidence, "first_seen": prior.FirstSeen}
}

// ObserveLinkEvidence advances prior's watermark alone: one update, no
// upsert, through the write-one handle, answered false when the row is no
// longer prior.
func (m *MongoStore) ObserveLinkEvidence(ctx context.Context, user, credential string, prior, next LinkEvidence) (bool, error) {
	if credentialtx.InTransaction(ctx) {
		return false, ErrObserveInTransaction
	}
	if err := observeStep(prior, next); err != nil {
		return false, err
	}
	old, err := linkEvidenceRowOf(user, credential, prior)
	if err != nil {
		return false, err
	}
	if _, err := linkEvidenceRowOf(user, credential, next); err != nil {
		return false, err
	}
	res, err := m.watermark.UpdateOne(ctx, linkEvidenceFilter(old), bson.M{"$set": bson.M{"evidence.verified_at": next.Evidence.VerifiedAt}})
	if err != nil {
		return false, err
	}
	return res.MatchedCount == 1, nil
}

func (m *MongoStore) LinkEvidence(ctx context.Context, user string) (map[string]LinkEvidence, error) {
	cur, err := m.linkEvidence.Find(ctx, bson.M{"user_id": user})
	if err != nil {
		return nil, err
	}
	defer cur.Close(ctx)
	var rows []linkEvidenceRow
	if err := cur.All(ctx, &rows); err != nil {
		return nil, err
	}
	stored := make(map[string]linkEvidenceRow, len(rows))
	for _, r := range rows {
		stored[r.ID] = r
	}
	return linkEvidenceOf(stored, user), nil
}

// NewestLinkEvidence reads the last entry of the {trust_key, first_seen}
// index under key.
func (m *MongoStore) NewestLinkEvidence(ctx context.Context, key ProviderKey) (LinkEvidence, error) {
	var row linkEvidenceRow
	err := m.linkEvidence.FindOne(ctx, bson.M{"trust_key": key}, options.FindOne().SetSort(bson.D{{Key: "first_seen", Value: -1}})).Decode(&row)
	if err != nil && !errors.Is(err, mongo.ErrNoDocuments) {
		return LinkEvidence{}, err
	}
	return row.linkEvidence(), nil
}
