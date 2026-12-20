package secrets

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
	"github.com/iterion-cloud/iterion/pkg/internal/mongoutil"
)

// OAuthPending is the short-lived server-side state held between the
// browser OAuth /authorize/start and /authorize/complete calls. It
// keeps the PKCE verifier (sealed) and the expected state so the
// completion can finish the exchange and validate CSRF — without
// trusting anything the client echoes back except the code.
//
// Keyed by (OwnerKey, Kind): one in-flight connect per owner+kind. A
// second start simply overwrites the first. Persisted (Mongo) rather
// than in-process so the start and complete may land on different
// replicas (HA-safe). Mirrors the TTL pattern of run_secrets.
type OAuthPending struct {
	// A successful TakeIf replaces the start with an unredeemable
	// marker. It retains the unique public state, expiry and erasure
	// keys only. A newer start replaces this marker at the same key.
	ClaimedState string `bson:"claimed_state" json:"-"`
	// The starter includes its own act, authority and destination. The
	// account id lets erasure find starts on shared connections too.
	StarterID      string    `bson:"starter_id" json:"-"`
	SealedStarter  []byte    `bson:"sealed_starter" json:"-"`
	ID             string    `bson:"_id" json:"id"`
	OwnerKey       string    `bson:"owner_key" json:"owner_key"`
	Kind           OAuthKind `bson:"kind" json:"kind"`
	SealedVerifier []byte    `bson:"sealed_verifier" json:"-"`
	State          string    `bson:"state" json:"state"`
	RedirectURI    string    `bson:"redirect_uri" json:"redirect_uri"`
	CreatedAt      time.Time `bson:"created_at" json:"created_at"`
	ExpiresAt      time.Time `bson:"expires_at" json:"expires_at"`
}

// OAuthPendingStore persists in-flight browser-OAuth connects.
type OAuthPendingStore interface {
	// Inspect reads a pending grant for preparation. The completion
	// transaction consumes and compares this exact state before publishing.
	Inspect(ctx context.Context, ownerKey string, kind OAuthKind) (OAuthPending, error)
	// Put upserts the pending record (overwriting any existing one for
	// the same owner+kind).
	Put(ctx context.Context, rec OAuthPending) error
	// TakeIf consumes only the inspected, unexpired state. A newer start
	// survives a racing completion on the other replica.
	TakeIf(ctx context.Context, expected OAuthPending) error
	// FinishIf consumes the exact claim in the publication transaction.
	// An absent, expired, erased or superseded claim cannot authorize it.
	FinishIf(ctx context.Context, expected OAuthPending) error
	DeleteByUser(ctx context.Context, userID string) error
}

// ErrOAuthPendingNotFound is the sentinel for a missing/expired pending.
var ErrOAuthPendingNotFound = errors.New("secrets: oauth pending not found")

// DefaultOAuthPendingTTL bounds how long a started browser-OAuth flow
// can wait for the user to paste the code back.
const DefaultOAuthPendingTTL = 10 * time.Minute

func mkPendingKey(ownerKey string, kind OAuthKind) string {
	return ownerKey + "|" + string(kind)
}

func oauthPendingAAD(ownerKey string, kind OAuthKind) []byte {
	return []byte("oauth_pending:" + ownerKey + ":" + string(kind))
}

// SealOAuthVerifier seals a PKCE verifier bound to (ownerKey, kind) so a
// persisted pending record never stores a usable verifier at rest.
func SealOAuthVerifier(sealer Sealer, ownerKey string, kind OAuthKind, verifier string) ([]byte, error) {
	if sealer == nil {
		return nil, errors.New("secrets: nil sealer for SealOAuthVerifier")
	}
	return sealer.Seal([]byte(verifier), oauthPendingAAD(ownerKey, kind))
}

// OpenOAuthVerifier is the inverse of SealOAuthVerifier.
func OpenOAuthVerifier(sealer Sealer, ownerKey string, kind OAuthKind, sealed []byte) (string, error) {
	if sealer == nil {
		return "", errors.New("secrets: nil sealer for OpenOAuthVerifier")
	}
	b, err := sealer.Open(sealed, oauthPendingAAD(ownerKey, kind))
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// SealOAuthStarter binds the short-lived authorization context to this
// specific start. The verifier has a separate AAD and is never part of it.
func SealOAuthStarter(sealer Sealer, state string, binding []byte) ([]byte, error) {
	if sealer == nil || state == "" {
		return nil, ErrOAuthPendingNotFound
	}
	return sealer.Seal(binding, []byte("oauth/starter/"+state))
}

// OpenOAuthStarter opens only the binding for the inspected state.
func OpenOAuthStarter(sealer Sealer, state string, sealed []byte) ([]byte, error) {
	if sealer == nil || state == "" {
		return nil, ErrOAuthPendingNotFound
	}
	return sealer.Open(sealed, []byte("oauth/starter/"+state))
}

// MemoryOAuthPendingStore — for tests / local mode.
type MemoryOAuthPendingStore struct {
	m map[string]OAuthPending
}

func NewMemoryOAuthPendingStore() *MemoryOAuthPendingStore {
	return &MemoryOAuthPendingStore{m: make(map[string]OAuthPending)}
}

func (s *MemoryOAuthPendingStore) Put(ctx context.Context, rec OAuthPending) error {
	s, unlock := s.view(ctx)
	defer unlock()
	rec.ClaimedState = ""
	if rec.ID == "" {
		rec.ID = mkPendingKey(rec.OwnerKey, rec.Kind)
	}
	s.m[mkPendingKey(rec.OwnerKey, rec.Kind)] = rec.clone()
	return nil
}

func (p OAuthPending) clone() OAuthPending {
	p.SealedVerifier = bytes.Clone(p.SealedVerifier)
	p.SealedStarter = bytes.Clone(p.SealedStarter)
	return p
}

func (p OAuthPending) validAt(now time.Time) bool {
	return p.State != "" && now.Before(p.ExpiresAt)
}

func (s *MemoryOAuthPendingStore) TakeIf(ctx context.Context, expected OAuthPending) error {
	s, unlock := s.view(ctx)
	defer unlock()
	key := mkPendingKey(expected.OwnerKey, expected.Kind)
	rec, ok := s.m[key]
	if !ok || !rec.validAt(time.Now()) || rec.State != expected.State ||
		rec.StarterID != expected.StarterID || !bytes.Equal(rec.SealedStarter, expected.SealedStarter) ||
		!bytes.Equal(rec.SealedVerifier, expected.SealedVerifier) || !rec.ExpiresAt.Equal(expected.ExpiresAt) ||
		rec.RedirectURI != expected.RedirectURI {
		return ErrOAuthPendingNotFound
	}
	s.m[key] = OAuthPending{ID: rec.ID, OwnerKey: rec.OwnerKey, Kind: rec.Kind, StarterID: rec.StarterID,
		ClaimedState: rec.State, ExpiresAt: rec.ExpiresAt}
	return nil
}

func (s *MemoryOAuthPendingStore) FinishIf(ctx context.Context, p OAuthPending) error {
	s, unlock := s.view(ctx)
	defer unlock()
	key := mkPendingKey(p.OwnerKey, p.Kind)
	rec, ok := s.m[key]
	if !ok || !p.validAt(time.Now()) || rec.State != "" || rec.ClaimedState != p.State ||
		rec.StarterID != p.StarterID || !rec.ExpiresAt.Equal(p.ExpiresAt) {
		return ErrOAuthPendingNotFound
	}
	delete(s.m, key)
	return nil
}

func (s *MemoryOAuthPendingStore) DeleteByUser(ctx context.Context, userID string) error {
	if userID == "" {
		return errors.New("missing OAuth user id")
	}
	s, unlock := s.view(ctx)
	defer unlock()
	maps.DeleteFunc(s.m, func(_ string, p OAuthPending) bool { return p.OwnerKey == userID || p.StarterID == userID })
	return nil
}

// MongoOAuthPendingStore — production impl with a TTL guard.
type MongoOAuthPendingStore struct {
	coll *mongo.Collection
}

const OAuthPendingCollectionName = "oauth_pending"

func NewMongoOAuthPendingStore(db *mongo.Database) *MongoOAuthPendingStore {
	return &MongoOAuthPendingStore{coll: db.Collection(OAuthPendingCollectionName)}
}

func (s *MongoOAuthPendingStore) EnsureSchema(ctx context.Context) error {
	_, err := s.coll.Indexes().CreateMany(ctx, []mongo.IndexModel{
		{Keys: bson.D{{Key: "owner_key", Value: 1}, {Key: "kind", Value: 1}}, Options: options.Index().SetUnique(true).SetName("owner_kind_unique")},
		{Keys: bson.D{{Key: "expires_at", Value: 1}}, Options: options.Index().SetName("oauth_pending_ttl").SetExpireAfterSeconds(0)},
	})
	if err != nil && !mongoutil.IsIndexConflict(err) {
		return fmt.Errorf("secrets: ensure oauth_pending indexes: %w", err)
	}
	return nil
}

func (s *MongoOAuthPendingStore) Put(ctx context.Context, rec OAuthPending) error {
	rec.ClaimedState = ""
	if rec.ID == "" {
		rec.ID = mkPendingKey(rec.OwnerKey, rec.Kind)
	}
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = time.Now().UTC()
	}
	setBody, err := mongoutil.SetBodyWithoutID(rec, "secrets: oauth pending")
	if err != nil {
		return err
	}
	_, err = s.coll.UpdateOne(
		ctx,
		bson.M{"owner_key": rec.OwnerKey, "kind": rec.Kind},
		bson.M{"$set": setBody, "$setOnInsert": bson.M{"_id": rec.ID}},
		options.UpdateOne().SetUpsert(true),
	)
	if err != nil {
		return fmt.Errorf("secrets: upsert oauth pending: %w", err)
	}
	return nil
}

func (s *MongoOAuthPendingStore) TakeIf(ctx context.Context, p OAuthPending) error {
	if !p.validAt(time.Now()) {
		return ErrOAuthPendingNotFound
	}
	filter := bson.M{
		"owner_key": p.OwnerKey, "kind": p.Kind, "state": p.State,
		"sealed_verifier": p.SealedVerifier, "redirect_uri": p.RedirectURI,
		"expires_at":     bson.M{"$eq": p.ExpiresAt, "$gt": time.Now().UTC()},
		"sealed_starter": p.SealedStarter, "starter_id": p.StarterID,
	}
	if p.StarterID == "" {
		filter["starter_id"] = bson.M{"$in": bson.A{nil, ""}}
	}
	result, err := s.coll.ReplaceOne(ctx, filter, bson.M{
		"owner_key": p.OwnerKey, "kind": p.Kind, "starter_id": p.StarterID,
		"state": "", "claimed_state": p.State, "expires_at": p.ExpiresAt,
	})
	if err != nil {
		return fmt.Errorf("claim oauth pending: %w", err)
	}
	if result.MatchedCount != 1 {
		return ErrOAuthPendingNotFound
	}
	return nil
}

func (s *MongoOAuthPendingStore) FinishIf(ctx context.Context, p OAuthPending) error {
	if !p.validAt(time.Now()) {
		return ErrOAuthPendingNotFound
	}
	// A conditional write makes a concurrent start conflict even under
	// snapshot isolation. A partial legacy $set can leave claimed_state
	// behind, so the active state must still be empty too.
	result, err := s.coll.DeleteOne(ctx, bson.M{
		"owner_key": p.OwnerKey, "kind": p.Kind, "starter_id": p.StarterID,
		"state": "", "claimed_state": p.State,
		"expires_at": bson.M{"$eq": p.ExpiresAt, "$gt": time.Now().UTC()},
	})
	if err != nil {
		return fmt.Errorf("consume oauth claim: %w", err)
	}
	if result.DeletedCount != 1 {
		return ErrOAuthPendingNotFound
	}
	return nil
}

func (s *MongoOAuthPendingStore) DeleteByUser(ctx context.Context, userID string) error {
	if userID == "" {
		return errors.New("missing OAuth user id")
	}
	_, err := s.coll.DeleteMany(ctx, bson.M{"$or": bson.A{bson.M{"owner_key": userID}, bson.M{"starter_id": userID}}})
	return err
}

func (m *MemoryOAuthPendingStore) view(ctx context.Context) (*MemoryOAuthPendingStore, func()) {
	return credentialtx.View(ctx, credentialtx.SharedMemory(), m, func() *MemoryOAuthPendingStore {
		return &MemoryOAuthPendingStore{m: maps.Clone(m.m)}
	}, func(v *MemoryOAuthPendingStore) { m.m = v.m })
}

func (s *MemoryOAuthPendingStore) Inspect(ctx context.Context, ownerKey string, kind OAuthKind) (OAuthPending, error) {
	s, unlock := s.view(ctx)
	defer unlock()
	p, ok := s.m[mkPendingKey(ownerKey, kind)]
	if !ok || !p.validAt(time.Now()) {
		return OAuthPending{}, ErrOAuthPendingNotFound
	}
	return p.clone(), nil
}
func (s *MongoOAuthPendingStore) Inspect(ctx context.Context, ownerKey string, kind OAuthKind) (OAuthPending, error) {
	var p OAuthPending
	err := s.coll.FindOne(ctx, bson.M{"owner_key": ownerKey, "kind": kind}).Decode(&p)
	if errors.Is(err, mongo.ErrNoDocuments) || err == nil && !p.validAt(time.Now()) {
		return OAuthPending{}, ErrOAuthPendingNotFound
	}
	return p, err
}
