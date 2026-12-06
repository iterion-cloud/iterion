package secrets

import (
	"context"
	"errors"
	"fmt"

	"github.com/SocialGouv/iterion/pkg/authz"
	"github.com/SocialGouv/iterion/pkg/store"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func reservedAPIKeyScope(scope string) bool {
	return scope == PlatformTenantID || (IsOrgTierScope(scope) && scope != OrgTierTenantID(""))
}

// IsTeamKey identifies shared team credentials, excluding personal and reserved tiers.
func (k ApiKey) IsTeamKey() bool {
	return k.ScopeUserID == "" && k.ScopeTeamID != "" && k.ScopeTeamID != PlatformTenantID && !IsOrgTierScope(k.ScopeTeamID)
}

func initializeAPIKeyAccess(k ApiKey) ApiKey {
	k.Access = authz.Access{}
	k.AccessVersion = 0
	if k.IsTeamKey() {
		k.Access.OwnerID = k.CreatedBy
		k.AccessVersion = 1
	}
	return k
}

func cloneAPIKey(k ApiKey) ApiKey {
	k.Access = k.Access.Clone()
	k.Bots = append([]string(nil), k.Bots...)
	k.Repos = append([]string(nil), k.Repos...)
	k.SealedSecret = append([]byte(nil), k.SealedSecret...)
	if k.LastUsedAt != nil {
		v := *k.LastUsedAt
		k.LastUsedAt = &v
	}
	if k.ExpiresAt != nil {
		v := *k.ExpiresAt
		k.ExpiresAt = &v
	}
	return k
}

// Version zero adopts historical rows without silently inferring an owner.
// Subsequent writes require the exact persisted revision, including delegation changes.
func guardAccessVersion(filter bson.M, version int) {
	if version == 0 {
		filter["$or"] = bson.A{bson.M{"access_version": 0}, bson.M{"access_version": bson.M{"$exists": false}}}
	} else {
		filter["access_version"] = version
	}
}

func validAccessWrite(ctx context.Context, version int, access authz.Access, actor string) error {
	if tenant, ok := store.TenantFromContext(ctx); !ok || tenant == "" {
		return ErrApiKeyTenantMissing
	}
	if version < 0 || actor == "" {
		return ErrApiKeyChanged
	}
	return authz.KeyPolicy().ValidateAccess(access)
}

func (m *MemoryApiKeyStore) UpdateAccess(ctx context.Context, id string, version int, access authz.Access, actor string) (ApiKey, error) {
	if err := validAccessWrite(ctx, version, access, actor); err != nil {
		return ApiKey{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	k, ok := m.keys[id]
	if !ok || !visibleToTenant(ctx, k.TenantID) || !k.IsTeamKey() {
		return ApiKey{}, ErrApiKeyNotFound
	}
	if k.AccessVersion != version {
		return ApiKey{}, ErrApiKeyChanged
	}
	k.Access, k.AccessVersion = access.Clone(), version+1
	m.keys[id] = k
	return cloneAPIKey(k), nil
}

func (m *MemoryApiKeyStore) DeleteIfAccessVersion(ctx context.Context, id string, version int) error {
	if tenant, ok := store.TenantFromContext(ctx); !ok || tenant == "" {
		return ErrApiKeyTenantMissing
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	k, ok := m.keys[id]
	if !ok || !visibleToTenant(ctx, k.TenantID) {
		return ErrApiKeyNotFound
	}
	if version < 0 || k.AccessVersion != version {
		return ErrApiKeyChanged
	}
	delete(m.keys, id)
	return nil
}

func (s *MongoApiKeyStore) UpdateAccess(ctx context.Context, id string, version int, access authz.Access, actor string) (ApiKey, error) {
	if err := validAccessWrite(ctx, version, access, actor); err != nil {
		return ApiKey{}, err
	}
	// Verify shape without widening the atomic tenant + revision guard below.
	k, err := s.Get(ctx, id)
	if err != nil {
		return ApiKey{}, err
	}
	if !k.IsTeamKey() {
		return ApiKey{}, ErrApiKeyNotFound
	}
	filter, err := withApiKeyTenantFilter(ctx, bson.M{"_id": id})
	if err != nil {
		return ApiKey{}, err
	}
	guardAccessVersion(filter, version)
	var out ApiKey
	err = s.coll.FindOneAndUpdate(ctx, filter, bson.M{"$set": bson.M{"access": access, "access_version": version + 1}}, options.FindOneAndUpdate().SetReturnDocument(options.After)).Decode(&out)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return ApiKey{}, ErrApiKeyChanged
	}
	if err != nil {
		return ApiKey{}, fmt.Errorf("secrets: update api key access: %w", err)
	}
	return out, nil
}

func (s *MongoApiKeyStore) DeleteIfAccessVersion(ctx context.Context, id string, version int) error {
	if version < 0 {
		return ErrApiKeyChanged
	}
	filter, err := withApiKeyTenantFilter(ctx, bson.M{"_id": id})
	if err != nil {
		return err
	}
	guardAccessVersion(filter, version)
	result, err := s.coll.DeleteOne(ctx, filter)
	if err != nil {
		return fmt.Errorf("secrets: delete api key: %w", err)
	}
	if result.DeletedCount == 0 {
		return ErrApiKeyChanged
	}
	return nil
}
