package pat

import (
	"context"
	"errors"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readconcern"
)

func ended(t Token, owner string, disable bool) (bool, error) {
	if t.UserID != owner {
		return false, ErrNotFound
	}
	if disable && t.RevokedAt != nil {
		return false, ErrRevoked
	}
	return t.RevokedAt != nil || disable && t.DisabledAt != nil, nil
}

func (m *MemoryStore) AccessEnded(ctx context.Context, id, owner string, disable, _ bool) (bool, error) {
	t, err := m.Get(ctx, id)
	if err != nil {
		return false, err
	}
	return ended(t, owner, disable)
}

func (m *MemoryStore) EndAccess(ctx context.Context, id, owner string, disable bool, at time.Time) (bool, error) {
	s, unlock, err := m.view(ctx)
	if err != nil {
		return false, err
	}
	defer unlock()
	var refusal error
	changed, err := s.kit.Mutate(id, func(t *Token) bool {
		done, err := ended(*t, owner, disable)
		if err != nil {
			refusal = err
			return false
		}
		if done {
			return false
		}
		if disable {
			t.DisabledAt = &at
		} else {
			t.RevokedAt = &at
		}
		return true
	})
	if refusal != nil {
		return false, refusal
	}
	return changed, err
}

func (m *MongoStore) AccessEnded(ctx context.Context, id, owner string, disable, majority bool) (bool, error) {
	c := m.kit.Coll()
	if majority {
		c = c.Clone(options.Collection().SetReadConcern(readconcern.Majority()))
	}
	var row Token
	err := c.FindOne(ctx, bson.M{"_id": id, "user_id": owner}, options.FindOne().SetProjection(bson.M{"user_id": 1, "revoked_at": 1, "disabled_at": 1})).Decode(&row)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return false, ErrNotFound
	}
	if err != nil {
		return false, err
	}
	return ended(row, owner, disable)
}

func (m *MongoStore) EndAccess(ctx context.Context, id, owner string, disable bool, at time.Time) (bool, error) {
	filter := bson.M{"_id": id, "user_id": owner, "revoked_at": bson.M{"$exists": false}}
	field := "revoked_at"
	if disable {
		field = "disabled_at"
		filter[field] = bson.M{"$exists": false}
	}
	res, err := m.kit.Coll().UpdateOne(ctx, filter, bson.M{"$set": bson.M{field: at}})
	if err != nil {
		return false, err
	}
	if res.ModifiedCount == 1 {
		return true, nil
	}
	_, err = m.AccessEnded(ctx, id, owner, disable, false)
	return false, err
}
