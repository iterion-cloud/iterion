package identity

import (
	"context"
	"encoding/hex"
	"errors"
	"maps"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readconcern"

	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
)

// CredentialWrite increments only the facts this operation moves. Even
// a plain touch has to conflict with a concurrent standing change. A raise
// has no version predicate. A credential act must supply its admission.
type CredentialWrite struct {
	IfVersion *int64
	// IfProtection is the protection version an act judged the account at
	// before its transaction; a moved one is ErrProtectionMoved.
	IfProtection                                               *int64
	Advance, Standing, Protection, DisableTokens, RevokeTokens bool
}

func (w CredentialWrite) valid(ctx context.Context) bool {
	return credentialtx.InTransaction(ctx) && (!w.Advance || w.IfVersion != nil)
}

var ErrCredentialWrite = errors.New("identity: credential write outside its transaction or without admission")

// ErrProtectionMoved is a CredentialWrite whose IfProtection the account no
// longer holds. It was read outside the attempt, so a retry in place would
// miss again: it is permanent for the act, never credentialtx.ErrConflict.
var ErrProtectionMoved = errors.New("identity: the account's sources of protection changed since they were read")

func (m *MemoryStore) WriteCredential(ctx context.Context, id string, w CredentialWrite) (User, error) {
	if !w.valid(ctx) {
		return User{}, ErrCredentialWrite
	}
	m, release, err := m.view(ctx)
	if err != nil {
		return User{}, err
	}
	defer release()
	u, found := m.users[id]
	if !found {
		return User{}, ErrNotFound
	}
	if u.Status == UserStatusErased {
		return User{}, ErrUserStatusChanged
	}
	if w.IfVersion != nil && u.CredentialVersion != *w.IfVersion {
		return User{}, credentialtx.ErrConflict
	}
	if w.IfProtection != nil && u.ProtectionVersion != *w.IfProtection {
		return User{}, ErrProtectionMoved
	}
	u.Touch++
	if w.Advance {
		u.CredentialVersion++
	}
	if w.Standing {
		u.StandingStamp++
	}
	if w.Protection {
		u.ProtectionVersion++
	}
	if w.DisableTokens {
		u.TokenFloor++
	}
	if w.RevokeTokens {
		u.TokenRevocationFloor++
	}
	m.users[id] = u
	return u.snapshot(), nil
}

func (s *MongoStore) WriteCredential(ctx context.Context, id string, w CredentialWrite) (User, error) {
	if !w.valid(ctx) {
		return User{}, ErrCredentialWrite
	}
	filter := bson.M{"_id": id, "status": bson.M{"$ne": UserStatusErased}}
	if w.IfVersion != nil {
		if *w.IfVersion == 0 {
			filter["credential_version"] = bson.M{"$in": bson.A{nil, int64(0)}}
		} else {
			filter["credential_version"] = *w.IfVersion
		}
	}
	if w.IfProtection != nil {
		if *w.IfProtection == 0 {
			filter["protection_version"] = bson.M{"$in": bson.A{nil, int64(0)}}
		} else {
			filter["protection_version"] = *w.IfProtection
		}
	}
	inc := bson.M{"touch": int64(1)}
	if w.Advance {
		inc["credential_version"] = int64(1)
	}
	if w.Standing {
		inc["standing_stamp"] = int64(1)
	}
	if w.Protection {
		inc["protection_version"] = int64(1)
	}
	if w.DisableTokens {
		inc["token_floor"] = int64(1)
	}
	if w.RevokeTokens {
		inc["token_revocation_floor"] = int64(1)
	}
	var u User
	err := s.users.FindOneAndUpdate(ctx, filter, bson.M{"$inc": inc}, options.FindOneAndUpdate().SetReturnDocument(options.After)).Decode(&u)
	if errors.Is(err, mongo.ErrNoDocuments) {
		cur, e := s.GetUser(ctx, id)
		if e != nil {
			return User{}, e
		}
		if cur.Status == UserStatusErased {
			return User{}, ErrUserStatusChanged
		}
		if w.IfProtection != nil && (w.IfVersion == nil || cur.CredentialVersion == *w.IfVersion) {
			return User{}, ErrProtectionMoved
		}
		return User{}, credentialtx.ErrConflict
	}
	return u, err
}

// A persistent counter survives removal and re-grant. Field paths are
// encoded because tenant identifiers can contain Mongo path separators.
func grantKey(org bool, id string) string {
	prefix := "team_"
	if org {
		prefix = "org_"
	}
	return prefix + hex.EncodeToString([]byte(id))
}

type GrantVersions struct{ Team, Org int64 }

func (u User) Grants(orgID, teamID string) GrantVersions {
	return GrantVersions{Team: u.GrantVersions[grantKey(false, teamID)], Org: u.GrantVersions[grantKey(true, orgID)]}
}
func (m *MemoryStore) bumpGrant(userID string, org bool, id string) {
	u, ok := m.users[userID]
	if !ok || u.Status == UserStatusErased {
		return
	}
	u.GrantVersions = maps.Clone(u.GrantVersions)
	if u.GrantVersions == nil {
		u.GrantVersions = map[string]int64{}
	}
	u.GrantVersions[grantKey(org, id)]++
	u.Touch++
	m.users[userID] = u
}
func (s *MongoStore) bumpGrant(ctx context.Context, userID string, org bool, id string) error {
	if org {
		// Serializing the org row prevents concurrent removals from each
		// relying on the other owner under transaction snapshot isolation.
		if _, err := s.orgs.UpdateOne(ctx, bson.M{"_id": id}, bson.M{"$inc": bson.M{"membership_touch": int64(1)}}); err != nil {
			return err
		}
	}
	_, err := s.users.UpdateOne(ctx, bson.M{"_id": userID, "status": bson.M{"$ne": UserStatusErased}}, bson.M{"$inc": bson.M{"grant_versions." + grantKey(org, id): int64(1), "touch": int64(1)}})
	return err
}
func (s *MongoStore) grantTransaction(ctx context.Context, fn func(context.Context) error) error {
	return credentialtx.Retry(ctx, credentialtx.DefaultTimeout, func(attempt context.Context) error {
		return credentialtx.NewMongo(s.db).Run(attempt, fn)
	})
}

func (m *MemoryStore) AccountDisabled(ctx context.Context, id string, _ bool) (bool, error) {
	u, err := m.GetUser(ctx, id)
	return u.Status == UserStatusDisabled, err
}

func (s *MongoStore) AccountDisabled(ctx context.Context, id string, majority bool) (bool, error) {
	users := s.users
	if majority {
		users = users.Clone(options.Collection().SetReadConcern(readconcern.Majority()))
	}
	err := users.FindOne(ctx, bson.M{"_id": id, "status": UserStatusDisabled}, options.FindOne().SetProjection(bson.M{"_id": 1})).Err()
	if errors.Is(err, mongo.ErrNoDocuments) {
		return false, nil
	}
	return err == nil, err
}

func (m *MemoryStore) DurableErasure(ctx context.Context, id string) (User, error) {
	u, err := m.GetUser(ctx, id)
	if err == nil && u.Status != UserStatusErased {
		return User{}, ErrNotFound
	}
	return u, err
}

func (s *MongoStore) DurableErasure(ctx context.Context, id string) (User, error) {
	var u User
	err := s.users.Clone(options.Collection().SetReadConcern(readconcern.Majority())).FindOne(ctx, bson.M{"_id": id, "status": UserStatusErased}).Decode(&u)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return User{}, ErrNotFound
	}
	return u, err
}
