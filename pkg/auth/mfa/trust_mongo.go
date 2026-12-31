package mfa

import (
	"context"
	"errors"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readconcern"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"
	"go.mongodb.org/mongo-driver/v2/mongo/writeconcern"

	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
)

// ProviderTrustCollection holds the provider trust records. A provider's
// trust history survives the provider's removal.
const ProviderTrustCollection = "mfa_provider_trust"

// MongoTrustStore is the Mongo twin. Its acts run in the credential
// transaction; the log is the policy store of the same database.
type MongoTrustStore struct {
	records *mongo.Collection
	// majority reads the same collection on the primary at read concern
	// majority: the trust generation's one handle.
	majority *mongo.Collection
	log      TrustLog
}

var _ TrustStore = (*MongoTrustStore)(nil)

// NewMongoTrustStore returns the trust store of db logging to log. A nil
// log panics: every record write that changes a projection is logged.
func NewMongoTrustStore(db *mongo.Database, log TrustLog) *MongoTrustStore {
	if log == nil {
		panic("mfa: a trust store needs its trust log")
	}
	opts := options.Collection().SetReadPreference(readpref.Primary()).SetWriteConcern(writeconcern.Majority())
	majority := options.Collection().SetReadPreference(readpref.Primary()).SetReadConcern(readconcern.Majority())
	return &MongoTrustStore{records: db.Collection(ProviderTrustCollection, opts), majority: db.Collection(ProviderTrustCollection, majority), log: log}
}

// sameOrMissing matches a counter a slice-1 document may lack: the
// document reads zero for a field it does not hold.
func sameOrMissing(n int64) any {
	if n == 0 {
		return bson.M{"$in": bson.A{int64(0), nil}}
	}
	return n
}

func (s *MongoTrustStore) read(ctx context.Context, key ProviderKey) (ProviderTrust, bool, error) {
	var rec ProviderTrust
	err := s.records.FindOne(ctx, bson.M{"_id": key}).Decode(&rec)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return ProviderTrust{}, false, nil
	}
	return rec, err == nil, err
}

func (s *MongoTrustStore) Get(ctx context.Context, key ProviderKey) (ProviderTrust, error) {
	rec, _, err := s.read(ctx, key)
	return rec, err
}

func (s *MongoTrustStore) EnsureOff(ctx context.Context, key ProviderKey, at time.Time) (ProviderTrust, error) {
	var rec ProviderTrust
	err := s.records.FindOneAndUpdate(ctx, bson.M{"_id": key},
		bson.M{"$setOnInsert": bson.M{"enabled": false, "created_at": at}},
		options.FindOneAndUpdate().SetUpsert(true).SetReturnDocument(options.After)).Decode(&rec)
	if err != nil {
		return ProviderTrust{}, policyWriteErr(err)
	}
	return rec, nil
}

func (s *MongoTrustStore) ProviderEverOn(ctx context.Context, key ProviderKey, after int64) (bool, error) {
	rec, found, err := s.read(ctx, key)
	if err != nil || !found || rec.Stood() {
		return err == nil, err
	}
	return everStood(ctx, s.log, key, after)
}

func (s *MongoTrustStore) Put(ctx context.Context, next ProviderTrust, ifRevision, ifLinkSeq int64, cause TrustCause, now time.Time) (ProviderTrust, error) {
	if err := inAct(ctx); err != nil {
		return ProviderTrust{}, err
	}
	if next.Key == "" {
		return ProviderTrust{}, errors.New("mfa: a trust write names its record")
	}
	prev, existed, err := s.read(ctx, next.Key)
	if err != nil {
		return ProviderTrust{}, err
	}
	if prev.Revision != ifRevision || prev.LinkSeq != ifLinkSeq {
		return ProviderTrust{}, ErrTrustMoved
	}
	prev.Key = next.Key
	return s.write(ctx, prev, existed, next, cause, now)
}

func (s *MongoTrustStore) AdvanceLinkSeq(ctx context.Context, key ProviderKey, at time.Time) (ProviderTrust, error) {
	if err := inAct(ctx); err != nil {
		return ProviderTrust{}, err
	}
	var rec ProviderTrust
	err := s.records.FindOneAndUpdate(ctx, bson.M{"_id": key},
		bson.M{"$setOnInsert": bson.M{"enabled": false, "created_at": at}, "$inc": bson.M{"link_seq": int64(1)}},
		options.FindOneAndUpdate().SetUpsert(true).SetReturnDocument(options.After)).Decode(&rec)
	if err != nil {
		return ProviderTrust{}, policyWriteErr(err)
	}
	return rec, nil
}

func (s *MongoTrustStore) MaterializeBinding(ctx context.Context, key ProviderKey, fenceRevision int64, live Live, direct BindingCause, reopened bool, now time.Time) (ProviderTrust, BindingOutcome, error) {
	if err := inAct(ctx); err != nil {
		return ProviderTrust{}, BindingOutcome{}, err
	}
	prev, existed, err := s.read(ctx, key)
	if err != nil {
		return ProviderTrust{}, BindingOutcome{}, err
	}
	if prev.Revision != fenceRevision {
		return ProviderTrust{}, BindingOutcome{}, ErrTrustMoved
	}
	if !existed {
		return ProviderTrust{}, BindingOutcome{}, nil
	}
	next, out, err := materialization(prev, live, direct, reopened, now)
	if err != nil || out.Kind == OutcomeUnchanged {
		return prev, out, err
	}
	written, err := s.write(ctx, prev, true, next, outcomeCause(out), now)
	return written, out, err
}

// Generation reads at majority outside any transaction: inside one the
// driver drops the collection's read concern for the transaction's own.
func (s *MongoTrustStore) Generation(ctx context.Context, key ProviderKey) (int64, int64, error) {
	if credentialtx.InTransaction(ctx) {
		return 0, 0, ErrGenerationInTransaction
	}
	var rec struct {
		Revision int64 `bson:"revision"`
		Epoch    int64 `bson:"epoch"`
	}
	err := s.majority.FindOne(ctx, bson.M{"_id": key}, options.FindOne().SetProjection(bson.M{"revision": 1, "epoch": 1})).Decode(&rec)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return 0, 0, nil
	}
	return rec.Revision, rec.Epoch, err
}

// write is the Mongo twin's one record writer (TestTrustRecordWritesLogged).
// The caller read prev in this transaction, so the compare-and-set holds
// in its snapshot; a concurrent writer's commit is a write conflict, which
// aborts and retries the attempt, and the retry misses permanently.
func (s *MongoTrustStore) write(ctx context.Context, prev ProviderTrust, existed bool, next ProviderTrust, cause TrustCause, now time.Time) (ProviderTrust, error) {
	next, err := stageTrustWrite(ctx, s.log, prev, next, cause, now)
	if err != nil {
		return ProviderTrust{}, err
	}
	if !existed {
		// A record another writer inserted since this attempt's read: the
		// retried attempt reads it and judges the expectations then.
		if _, err = s.records.InsertOne(ctx, next); mongo.IsDuplicateKeyError(err) {
			return ProviderTrust{}, credentialtx.ErrConflict
		}
		if err != nil {
			return ProviderTrust{}, err
		}
		return next, nil
	}
	res, err := s.records.ReplaceOne(ctx, bson.M{"_id": prev.Key, "revision": sameOrMissing(prev.Revision), "link_seq": sameOrMissing(prev.LinkSeq)}, next)
	if err != nil {
		return ProviderTrust{}, err
	}
	if res.MatchedCount != 1 {
		return ProviderTrust{}, ErrTrustMoved
	}
	return next, nil
}
