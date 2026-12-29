package mfa

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

const (
	PoliciesCollection     = "mfa_policies"
	RevisionsCollection    = "mfa_policy_revisions"
	TimelinesCollection    = "mfa_policy_timelines"
	PolicyFencesCollection = "mfa_policy_fences"
	// TrustChangesCollection is the trust-change log, keyed by sequence.
	TrustChangesCollection = "mfa_trust_changes"
)

type historyEntry struct {
	Sequence int64    `bson:"_id"`
	Change   Revision `bson:"change"`
}

func (m *MongoStore) PolicySnapshot(ctx context.Context, keys []string, after int64) (Snapshot, error) {
	filter := bson.M{}
	if keys != nil {
		filter["_id"] = bson.M{"$in": keys}
	}
	c, err := m.policies.Find(ctx, filter)
	if err != nil {
		return Snapshot{}, err
	}
	var rows []Revision
	if err = c.All(ctx, &rows); err != nil {
		return Snapshot{}, err
	}
	result := Snapshot{Current: map[string]Revision{}}
	pending := false
	for _, r := range rows {
		result.Current[r.Key] = r
		pending = pending || r.Sequence > after
	}
	if after < 0 || !pending {
		return result, nil
	}
	changes := bson.M{"_id": bson.M{"$gt": after}}
	if keys != nil {
		changes["change._id"] = bson.M{"$in": keys}
	}
	c, err = m.revisions.Find(ctx, changes, options.Find().SetSort(bson.D{{Key: "_id", Value: 1}}))
	if err != nil {
		return Snapshot{}, err
	}
	defer c.Close(ctx)
	for c.Next(ctx) {
		var e historyEntry
		if err = c.Decode(&e); err != nil {
			return Snapshot{}, err
		}
		result.Changes = append(result.Changes, e.Change)
	}
	return result, c.Err()
}

func policyWriteErr(err error) error {
	if mongo.IsDuplicateKeyError(err) {
		return credentialtx.ErrConflict
	}
	return err
}
func (m *MongoStore) FencePolicy(ctx context.Context, keys []string) error {
	if err := inAct(ctx); err != nil {
		return err
	}
	ordered := slices.Clone(keys)
	slices.Sort(ordered)
	for _, key := range slices.Compact(ordered) {
		if _, err := m.policyFences.UpdateOne(ctx, bson.M{"_id": key}, bson.M{"$inc": bson.M{"touch": int64(1)}}, options.UpdateOne().SetUpsert(true)); err != nil {
			return policyWriteErr(err)
		}
	}
	return nil
}
func (m *MongoStore) CommitPolicy(ctx context.Context, r Revision) error {
	if err := inAct(ctx); err != nil {
		return err
	}
	seq, err := m.nextSequence(ctx)
	if err != nil {
		return err
	}
	r.Sequence = seq
	if r.Revision == 1 {
		if _, err = m.policies.InsertOne(ctx, r); err != nil {
			return policyWriteErr(err)
		}
	} else {
		res, err := m.policies.ReplaceOne(ctx, bson.M{"_id": r.Key, "revision": r.Revision - 1}, r)
		if err != nil {
			return err
		}
		if res.MatchedCount != 1 {
			return credentialtx.ErrConflict
		}
	}
	_, err = m.revisions.InsertOne(ctx, historyEntry{seq, r})
	return policyWriteErr(err)
}

// sequenceCounter is the one counter policy revisions and trust changes
// share: its write is in the allocating transaction, so allocators
// serialize on it and a visible sequence implies every lower one.
var sequenceCounter = bson.M{"_id": "revisions"}

func (m *MongoStore) nextSequence(ctx context.Context) (int64, error) {
	var counter struct {
		N int64 `bson:"n"`
	}
	err := m.policyFences.FindOneAndUpdate(ctx, sequenceCounter, bson.M{"$inc": bson.M{"n": int64(1)}}, options.FindOneAndUpdate().SetUpsert(true).SetReturnDocument(options.After)).Decode(&counter)
	if err != nil {
		return 0, policyWriteErr(err)
	}
	return counter.N, nil
}

// Sequence is a read, not an allocation: transactions abort on write-write
// conflicts only, so an ending act stays out of the allocators' contention.
func (m *MongoStore) Sequence(ctx context.Context) (int64, error) {
	if err := inAct(ctx); err != nil {
		return 0, err
	}
	var counter struct {
		N int64 `bson:"n"`
	}
	err := m.policyFences.FindOne(ctx, sequenceCounter).Decode(&counter)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return 0, nil
	}
	return counter.N, err
}

func (m *MongoStore) CommitTrustChange(ctx context.Context, c TrustChange) (int64, error) {
	if err := m.FencePolicy(ctx, []string{TrustFenceKey(c.Key)}); err != nil {
		return 0, err
	}
	seq, err := m.nextSequence(ctx)
	if err != nil {
		return 0, err
	}
	c.Sequence = seq
	if _, err = m.trustChanges.InsertOne(ctx, c); err != nil {
		return 0, policyWriteErr(err)
	}
	return seq, nil
}

func (m *MongoStore) TrustChanges(ctx context.Context, keys []ProviderKey, after int64) ([]TrustChange, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	c, err := m.trustChanges.Find(ctx, bson.M{"key": bson.M{"$in": keys}, "_id": bson.M{"$gt": after}}, options.Find().SetSort(bson.D{{Key: "_id", Value: 1}}))
	if err != nil {
		return nil, err
	}
	var changes []TrustChange
	if err = c.All(ctx, &changes); err != nil {
		return nil, err
	}
	return changes, nil
}
func (m *MongoStore) ReadTimeline(ctx context.Context, id string) (Timeline, error) {
	var t Timeline
	err := m.timelines.FindOne(ctx, bson.M{"_id": id}).Decode(&t)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return Timeline{UserID: id}, nil
	}
	return t, err
}
func (m *MongoStore) SaveTimeline(ctx context.Context, t Timeline) error {
	if err := inAct(ctx); err != nil {
		return err
	}
	t.Version++
	if t.Version == 1 {
		_, err := m.timelines.InsertOne(ctx, t)
		return policyWriteErr(err)
	}
	res, err := m.timelines.ReplaceOne(ctx, bson.M{"_id": t.UserID, "version": t.Version - 1}, t)
	if err != nil {
		return err
	}
	if res.MatchedCount != 1 {
		return credentialtx.ErrConflict
	}
	return nil
}
func (m *MongoStore) EraseTimeline(ctx context.Context, id string) error {
	if err := inAct(ctx); err != nil {
		return err
	}
	_, err := m.timelines.DeleteOne(ctx, bson.M{"_id": id})
	return err
}
func (m *MongoStore) PurgePolicies(ctx context.Context, keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	scopes := bson.M{"$in": keys}
	if _, err := m.policies.DeleteMany(ctx, bson.M{"_id": scopes}); err != nil {
		return err
	}
	if _, err := m.revisions.DeleteMany(ctx, bson.M{"change._id": scopes}); err != nil {
		return err
	}
	// Preserve shared fences and the global revision sequence.
	var tenantKeys []string
	for _, k := range keys {
		if strings.HasPrefix(k, "org:") || strings.HasPrefix(k, "team:") {
			tenantKeys = append(tenantKeys, k)
		}
	}
	if len(tenantKeys) > 0 {
		if _, err := m.policyFences.DeleteMany(ctx, bson.M{"_id": bson.M{"$in": tenantKeys}}); err != nil {
			return err
		}
	}
	// Drop only the matching setters and landings. Version advancement,
	// warning deletion and rescheduling are one document update, so a
	// concurrent writer cannot resurrect a purged scope with a stale CAS.
	filter := bson.M{"$or": bson.A{bson.M{"levels.key": scopes}, bson.M{"awards.setter": scopes}, bson.M{"awards.at": scopes},
		bson.M{"ended.setter": scopes}, bson.M{"ended.at": scopes}, bson.M{"warnings.scope": scopes}}}
	keep := func(path string, fields ...string) bson.M {
		var matches bson.A
		for _, field := range fields {
			matches = append(matches, bson.M{"$in": bson.A{"$$this." + field, bson.M{"$literal": keys}}})
		}
		return bson.M{"$filter": bson.M{"input": bson.M{"$ifNull": bson.A{path, bson.A{}}}, "cond": bson.M{"$not": bson.A{bson.M{"$or": matches}}}}}
	}
	// Use the previous due instant as the baseline, just like Reschedule.
	pending := bson.M{"$filter": bson.M{"input": "$warnings", "cond": bson.M{"$and": bson.A{
		bson.M{"$not": bson.A{"$$this.sent"}}, bson.M{"$gt": bson.A{"$$this.deadline", "$next_notice"}},
	}}}}
	dates := bson.M{"$map": bson.M{"input": pending, "in": bson.M{"$ifNull": bson.A{"$$this.lease_until", "$next_notice"}}}}
	_, err := m.timelines.UpdateMany(ctx, filter, mongo.Pipeline{
		{{Key: "$set", Value: bson.M{
			"version": bson.M{"$add": bson.A{"$version", 1}},
			"levels":  keep("$levels", "key"), "awards": keep("$awards", "setter", "at"), "ended": keep("$ended", "setter", "at"),
			"warnings": keep("$warnings", "scope"),
		}}},
		{{Key: "$set", Value: bson.M{"next_notice": bson.M{"$ifNull": bson.A{bson.M{"$min": dates}, "$$REMOVE"}}}}},
	})
	return err
}
func (m *MongoStore) DueWarnings(ctx context.Context, now time.Time, limit int) ([]string, error) {
	c, err := m.timelines.Find(ctx, bson.M{"next_notice": bson.M{"$lte": now}}, options.Find().SetSort(bson.D{{Key: "next_notice", Value: 1}, {Key: "_id", Value: 1}}).SetProjection(bson.M{"_id": 1}).SetLimit(int64(limit)))
	if err != nil {
		return nil, err
	}
	var rows []struct {
		ID string `bson:"_id"`
	}
	if err = c.All(ctx, &rows); err != nil {
		return nil, err
	}
	var ids []string
	for _, r := range rows {
		ids = append(ids, r.ID)
	}
	return ids, nil
}
