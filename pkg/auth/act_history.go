package auth

import (
	"context"
	"errors"
	"maps"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readconcern"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"

	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
)

// A record names the target for erasure. No part of the submitted body is
// persisted here. Its keyed binding also covers the actor and operation.
type actRecord struct {
	ID        string          `bson:"_id"`
	UserID    string          `bson:"user_id"`
	Actor     string          `bson:"actor"`
	Kind      string          `bson:"kind"`
	KeyID     string          `bson:"kid"`
	Binding   []byte          `bson:"binding"`
	Removal   *RemovalScope   `bson:"removal,omitempty"`
	Dispatch  *dispatchRecord `bson:"dispatch,omitempty"`
	ExpiresAt time.Time       `bson:"expires_at,omitempty"`
}

type actHistory interface {
	lookup(context.Context, string, bool) (actRecord, bool, error)
	insert(context.Context, actRecord) error
	erase(context.Context, string) error
	change(context.Context, actRecord, *actRecord) error
}

type memoryHistory struct {
	coord *credentialtx.Memory
	rows  map[string]actRecord
}

func (h *memoryHistory) view(ctx context.Context) (*memoryHistory, func(), error) {
	return credentialtx.ViewContext(ctx, h.coord, h, func() *memoryHistory { return &memoryHistory{coord: h.coord, rows: maps.Clone(h.rows)} }, func(v *memoryHistory) { h.rows = v.rows })
}
func (h *memoryHistory) lookup(ctx context.Context, id string, _ bool) (actRecord, bool, error) {
	v, unlock, err := h.view(ctx)
	if err != nil {
		return actRecord{}, false, err
	}
	defer unlock()
	r, ok := v.rows[id]
	if ok && !r.ExpiresAt.IsZero() && !time.Now().Before(r.ExpiresAt) {
		delete(v.rows, id)
		return actRecord{}, false, nil
	}
	return r, ok, nil
}
func (h *memoryHistory) insert(ctx context.Context, r actRecord) error {
	if !credentialtx.InTransaction(ctx) {
		return errActOutsideTransaction
	}
	v, unlock, err := h.view(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	if prior, ok := v.rows[r.ID]; ok && (prior.ExpiresAt.IsZero() || time.Now().Before(prior.ExpiresAt)) {
		return ErrCredentialConflict
	}
	v.rows[r.ID] = r
	return nil
}
func (h *memoryHistory) erase(ctx context.Context, id string) error {
	if !credentialtx.InTransaction(ctx) {
		return errActOutsideTransaction
	}
	v, unlock, err := h.view(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	maps.DeleteFunc(v.rows, func(_ string, r actRecord) bool { return r.UserID == id || r.Actor == id })
	return nil
}

const actsCollection = "credential_acts"

type mongoHistory struct{ majority, local *mongo.Collection }

func newMongoHistory(db *mongo.Database) *mongoHistory {
	coll := func(rc *readconcern.ReadConcern) *mongo.Collection {
		return db.Collection(actsCollection, options.Collection().SetReadPreference(readpref.Primary()).SetReadConcern(rc))
	}
	return &mongoHistory{majority: coll(readconcern.Majority()), local: coll(readconcern.Local())}
}
func (h *mongoHistory) ensure(ctx context.Context) error {
	_, err := h.local.Indexes().CreateMany(ctx, []mongo.IndexModel{
		{Keys: bson.D{{Key: "user_id", Value: 1}}},
		{Keys: bson.D{{Key: "actor", Value: 1}}},
		{Keys: bson.D{{Key: "expires_at", Value: 1}}, Options: options.Index().SetExpireAfterSeconds(0)},
	})
	return err
}
func (h *mongoHistory) lookup(ctx context.Context, id string, majority bool) (actRecord, bool, error) {
	c := h.local
	if majority {
		c = h.majority
	}
	var r actRecord
	err := c.FindOne(ctx, bson.M{"_id": id}).Decode(&r)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return actRecord{}, false, nil
	}
	return r, err == nil, err
}
func (h *mongoHistory) insert(ctx context.Context, r actRecord) error {
	if !credentialtx.InTransaction(ctx) {
		return errActOutsideTransaction
	}
	_, err := h.local.InsertOne(ctx, r)
	if mongo.IsDuplicateKeyError(err) {
		return ErrCredentialConflict
	}
	return err
}
func (h *mongoHistory) erase(ctx context.Context, id string) error {
	if !credentialtx.InTransaction(ctx) {
		return errActOutsideTransaction
	}
	_, err := h.local.DeleteMany(ctx, bson.M{"$or": bson.A{bson.M{"user_id": id}, bson.M{"actor": id}}})
	return err
}
