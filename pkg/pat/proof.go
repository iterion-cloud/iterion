package pat

import (
	"context"
	"reflect"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
)

func (s *MemoryStore) ProofRecords(ctx context.Context, userID string) ([]auth.ProofRecord, error) {
	rows, err := s.ListByUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	out := make([]auth.ProofRecord, 0, len(rows))
	for _, r := range rows {
		out = append(out, auth.ProofRecord{ID: r.ID, UserID: r.UserID, CreatedAt: r.CreatedAt, Assurance: r.Assurance, ProofStamp: r.ProofStamp})
	}
	return out, nil
}

func (s *MemoryStore) ProofHeads(ctx context.Context, userID string) ([]auth.ProofRecord, error) {
	rows, err := s.ProofRecords(ctx, userID)
	for i, r := range rows {
		rows[i] = r.Head()
	}
	return rows, err
}

func (s *MemoryStore) AnnotateProof(ctx context.Context, before auth.ProofRecord, next mfa.Assurance, stamp *identity.ProvenanceStamp) error {
	s, unlock, err := s.view(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	updated, err := s.kit.Mutate(before.ID, func(t *Token) bool {
		if t.UserID != before.UserID || !reflect.DeepEqual(t.ProofStamp, before.ProofStamp) || !reflect.DeepEqual(t.Assurance, before.Assurance) || !t.CreatedAt.Equal(before.CreatedAt) {
			return false
		}
		a := next.Clone()
		t.Assurance = &a
		t.ProofStamp = stamp.Clone()
		return true
	})
	if err != nil {
		return err
	}
	if !updated {
		return credentialtx.ErrConflict
	}
	return nil
}

// Touch records a real write conflict on the very PAT whose live standing
// authorized this transaction. Usage accounting remains independently throttled.
func (s *MemoryStore) Touch(ctx context.Context, id, userID string) error {
	if !credentialtx.InTransaction(ctx) {
		return auth.ErrTokenInvalid
	}
	s, unlock, err := s.view(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	changed, err := s.kit.Mutate(id, func(t *Token) bool {
		if t.UserID != userID || t.RevokedAt != nil || t.DisabledAt != nil {
			return false
		}
		t.Touch++
		return true
	})
	if err != nil {
		return err
	}
	if !changed {
		return auth.ErrTokenRevoked
	}
	return nil
}
func (s *MongoStore) Touch(ctx context.Context, id, userID string) error {
	if !credentialtx.InTransaction(ctx) {
		return auth.ErrTokenInvalid
	}
	res, err := s.kit.Coll().UpdateOne(ctx, bson.M{"_id": id, "user_id": userID, "disabled_at": nil, "revoked_at": nil}, bson.M{"$inc": bson.M{"touch": int64(1)}})
	if err != nil {
		return err
	}
	if res.ModifiedCount != 1 {
		return auth.ErrTokenRevoked
	}
	return nil
}

func (t Token) StandsFor(u identity.User) bool {
	return t.UserID == u.ID && t.TokenFloor == u.TokenFloor && t.TokenRevocationFloor == u.TokenRevocationFloor
}

func (s *MemoryStore) EnableAtFloor(ctx context.Context, id, owner string, floor, revocation int64) error {
	if !credentialtx.InTransaction(ctx) {
		return auth.ErrTokenInvalid
	}
	s, unlock, err := s.view(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	changed, err := s.kit.Mutate(id, func(t *Token) bool {
		if t.UserID != owner || t.RevokedAt != nil || t.TokenRevocationFloor != revocation || t.TokenFloor > floor {
			return false
		}
		t.DisabledAt = nil
		t.TokenFloor = floor
		return true
	})
	if err != nil {
		return err
	}
	if !changed {
		return ErrRevoked
	}
	return nil
}
func (s *MongoStore) EnableAtFloor(ctx context.Context, id, owner string, floor, revocation int64) error {
	if !credentialtx.InTransaction(ctx) {
		return auth.ErrTokenInvalid
	}
	filter := bson.M{"_id": id, "user_id": owner, "revoked_at": nil, "token_revocation_floor": revocation,
		"$or": bson.A{bson.M{"token_floor": bson.M{"$lte": floor}}, bson.M{"token_floor": nil}}}
	if revocation == 0 {
		filter["token_revocation_floor"] = bson.M{"$in": bson.A{0, nil}}
	}
	result, err := s.kit.Coll().UpdateOne(ctx, filter, bson.M{"$set": bson.M{"token_floor": floor}, "$unset": bson.M{"disabled_at": ""}})
	if err != nil {
		return err
	}
	if result.MatchedCount == 0 {
		return ErrRevoked
	}
	return nil
}

func (m *MemoryStore) EraseProofs(ctx context.Context, userID string) error {
	s, unlock, err := m.view(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	for _, row := range s.kit.List(func(t Token) bool { return t.UserID == userID && t.RevokedAt != nil }) {
		_, err := s.kit.Mutate(row.ID, func(t *Token) bool {
			t.Assurance = nil
			t.ProofStamp = nil
			return true
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *MongoStore) EraseProofs(ctx context.Context, userID string) error {
	_, err := s.kit.Coll().UpdateMany(ctx,
		bson.M{"user_id": userID, "revoked_at": bson.M{"$ne": nil}},
		bson.M{"$unset": bson.M{"assurance": "", "proof_stamp": ""}})
	return err
}
