package devicetoken

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"

	"github.com/iterion-cloud/iterion/pkg/internal/mongoutil"
	"github.com/iterion-cloud/iterion/pkg/internal/storekit"
)

const (
	colDevices = "agora_devices"
	colGrants  = "agora_device_grants"
)

// MongoStore is the production store. Every read is on the primary: a
// revocation is effective at the next request.
type MongoStore struct {
	devices *storekit.Mongo[Device]
	grants  *storekit.Mongo[Grant]
}

func onPrimary() *options.CollectionOptionsBuilder {
	return options.Collection().SetReadPreference(readpref.Primary())
}

func NewMongoStore(db *mongo.Database) *MongoStore {
	return &MongoStore{
		devices: storekit.NewMongo[Device](db.Collection(colDevices, onPrimary()), ErrNotFound, "agora device"),
		grants:  storekit.NewMongo[Grant](db.Collection(colGrants, onPrimary()), ErrNotFound, "agora device grant"),
	}
}

// EnsureSchema creates the indexes idempotently.
func EnsureSchema(ctx context.Context, db *mongo.Database) error {
	for _, c := range []struct {
		coll    *mongo.Collection
		indexes []mongo.IndexModel
	}{
		{db.Collection(colDevices), []mongo.IndexModel{
			{Keys: bson.D{{Key: "token_hash", Value: 1}}, Options: options.Index().SetUnique(true).SetName("token_hash_unique")},
			{Keys: bson.D{{Key: "user_id", Value: 1}, {Key: "created_at", Value: -1}}, Options: options.Index().SetName("user_recent")},
			{Keys: bson.D{{Key: "org_id", Value: 1}}, Options: options.Index().SetName("org")},
		}},
		{db.Collection(colGrants), []mongo.IndexModel{
			{Keys: bson.D{{Key: "expires_at", Value: 1}}, Options: options.Index().SetExpireAfterSeconds(0).SetName("expires_at_ttl")},
			{Keys: bson.D{{Key: "user_id", Value: 1}}, Options: options.Index().SetName("user")},
			{Keys: bson.D{{Key: "org_id", Value: 1}}, Options: options.Index().SetName("org")},
		}},
	} {
		if _, err := c.coll.Indexes().CreateMany(ctx, c.indexes); err != nil && !mongoutil.IsIndexConflict(err) {
			return fmt.Errorf("agora device: ensure the indexes of %s: %w", c.coll.Name(), err)
		}
	}
	return nil
}

func (s *MongoStore) PutGrant(ctx context.Context, g Grant) error {
	return s.grants.Insert(ctx, g, ErrDuplicate, "insert")
}

func (s *MongoStore) TakeGrant(ctx context.Context, codeHash string, now time.Time) (Grant, error) {
	var g Grant
	err := s.grants.Coll().FindOneAndDelete(ctx, bson.M{"_id": codeHash}).Decode(&g)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return Grant{}, ErrNotFound
	}
	if err != nil {
		return Grant{}, fmt.Errorf("agora device grant: take: %w", err)
	}
	if !now.Before(g.ExpiresAt) {
		return Grant{}, ErrNotFound
	}
	return g, nil
}

func (s *MongoStore) Create(ctx context.Context, d Device) error {
	return s.devices.Insert(ctx, d, ErrDuplicate, "insert")
}

func (s *MongoStore) Renew(ctx context.Context, r Renewal) (Device, error) {
	owner := bson.M{"_id": r.ID, "user_id": r.UserID, "org_id": r.OrgID}
	set := bson.M{
		"token_hash": r.TokenHash, "issued_at": r.IssuedAt,
		"token_floor": r.TokenFloor, "token_revocation_floor": r.TokenRevocationFloor,
	}
	unset := bson.M{}
	if r.Assurance != nil {
		set["assurance"] = r.Assurance
	} else {
		unset["assurance"] = ""
	}
	if r.ProofStamp != nil {
		set["proof_stamp"] = r.ProofStamp
	} else {
		unset["proof_stamp"] = ""
	}
	update := bson.M{"$set": set}
	if len(unset) > 0 {
		update["$unset"] = unset
	}
	var d Device
	err := s.devices.Coll().FindOneAndUpdate(ctx,
		bson.M{"_id": r.ID, "user_id": r.UserID, "org_id": r.OrgID, "revoked_at": bson.M{"$exists": false}},
		update, options.FindOneAndUpdate().SetReturnDocument(options.After)).Decode(&d)
	if err == nil {
		return d, nil
	}
	if mongo.IsDuplicateKeyError(err) {
		return Device{}, ErrDuplicate
	}
	if !errors.Is(err, mongo.ErrNoDocuments) {
		return Device{}, fmt.Errorf("agora device: renew %s: %w", r.ID, err)
	}
	if _, err := s.devices.FindOne(ctx, owner, "renew"); err != nil {
		return Device{}, err
	}
	return Device{}, ErrRevoked
}

func (s *MongoStore) Get(ctx context.Context, id string) (Device, error) {
	return s.devices.GetByID(ctx, id, "get")
}

func (s *MongoStore) GetByTokenHash(ctx context.Context, hash string) (Device, error) {
	return s.devices.FindOne(ctx, bson.M{"token_hash": hash}, "get by hash")
}

func (s *MongoStore) ListByUser(ctx context.Context, userID string) ([]Device, error) {
	return s.devices.List(ctx, bson.M{"user_id": userID}, "list", "decode",
		options.Find().SetSort(bson.D{{Key: "created_at", Value: -1}, {Key: "_id", Value: 1}}))
}

func (s *MongoStore) Revoke(ctx context.Context, id, userID string, at time.Time) (bool, error) {
	n, err := s.revoke(ctx, bson.M{"_id": id, "user_id": userID}, at)
	if err != nil || n == 1 {
		return n == 1, err
	}
	_, err = s.devices.FindOne(ctx, bson.M{"_id": id, "user_id": userID}, "revoke")
	return false, err
}

func (s *MongoStore) RevokeAllByUser(ctx context.Context, userID string, at time.Time) (int64, error) {
	return s.end(ctx, bson.M{"user_id": userID}, at)
}

func (s *MongoStore) RevokeByUserInOrg(ctx context.Context, userID, orgID string, at time.Time) (int64, error) {
	return s.end(ctx, bson.M{"user_id": userID, "org_id": orgID}, at)
}

// end deletes the pending approvals owner selects, then revokes its devices.
func (s *MongoStore) end(ctx context.Context, owner bson.M, at time.Time) (int64, error) {
	if err := s.grants.DeleteWhere(ctx, owner, "delete pending"); err != nil {
		return 0, err
	}
	return s.revoke(ctx, owner, at)
}

func (s *MongoStore) revoke(ctx context.Context, owner bson.M, at time.Time) (int64, error) {
	filter := bson.M{"revoked_at": bson.M{"$exists": false}}
	for k, v := range owner {
		filter[k] = v
	}
	res, err := s.devices.Coll().UpdateMany(ctx, filter, bson.M{"$set": bson.M{"revoked_at": at}})
	if err != nil {
		return 0, fmt.Errorf("agora device: revoke: %w", err)
	}
	return res.ModifiedCount, nil
}

func (s *MongoStore) Discard(ctx context.Context, id, userID string) error {
	return s.devices.DeleteWhere(ctx, bson.M{"_id": id, "user_id": userID}, "discard")
}

func (s *MongoStore) DeleteByUser(ctx context.Context, userID string) (int64, error) {
	if err := s.grants.DeleteWhere(ctx, bson.M{"user_id": userID}, "delete by user"); err != nil {
		return 0, err
	}
	res, err := s.devices.Coll().DeleteMany(ctx, bson.M{"user_id": userID})
	if err != nil {
		return 0, fmt.Errorf("agora device: delete the devices of an account: %w", err)
	}
	return res.DeletedCount, nil
}

func (s *MongoStore) MarkUsed(ctx context.Context, id string, at time.Time) error {
	return s.devices.SetAny(ctx, id, bson.M{"last_used_at": at}, "mark used")
}
