package secrets

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/SocialGouv/iterion/pkg/authz"
	"github.com/SocialGouv/iterion/pkg/store"
)

func TestMemoryAPIKeyAccess(t *testing.T) { apiKeyAccessConformance(t, NewMemoryApiKeyStore()) }
func TestMongoAPIKeyAccess(t *testing.T)  { s, _ := mongoKeyStore(t); apiKeyAccessConformance(t, s) }

func apiKeyAccessConformance(t *testing.T, s ApiKeyStore) {
	ctx := store.WithTenant(context.Background(), "access-team")
	k := ApiKey{ID: "access-key", ScopeTeamID: "access-team", CreatedBy: "alice", SealedSecret: []byte("synthetic-sealed-fixture"), Access: authz.Access{OwnerID: "forged"}}
	if err := s.Create(ctx, k); err != nil {
		t.Fatal(err)
	}
	if err := s.Create(ctx, ApiKey{ID: k.ID, ScopeTeamID: "access-team", CreatedBy: "mallory"}); err == nil {
		t.Fatal("duplicate creation replaced owner")
	}
	k, err := s.Get(ctx, k.ID)
	if err != nil {
		t.Fatal(err)
	}
	if k.Access.OwnerID != "alice" || k.AccessVersion != 1 {
		t.Fatalf("untrusted ownership: %+v", k.Access)
	}
	grant := authz.Access{OwnerID: "alice", Grants: []authz.Grant{{UserID: "bob", Actions: []authz.Action{authz.KeyUse}}}}
	k, err = s.UpdateAccess(ctx, k.ID, 1, grant, "alice")
	if err != nil {
		t.Fatal(err)
	}
	grant.Grants[0].Actions[0] = authz.KeyDelete
	k.Access.Grants[0].Actions[0] = authz.KeyDelete
	k, err = s.Get(ctx, k.ID)
	if err != nil {
		t.Fatal(err)
	}
	if k.Access.Grants[0].Actions[0] != authz.KeyUse {
		t.Fatal("ACL aliases caller")
	}
	rows, err := s.ListByTeam(ctx, "access-team", "")
	if err != nil {
		t.Fatal(err)
	}
	rows[0].Access.Grants[0].Actions[0] = authz.KeyDelete
	k, _ = s.Get(ctx, k.ID)
	if k.Access.Grants[0].Actions[0] != authz.KeyUse {
		t.Fatal("ACL aliases listing")
	}
	if _, err := s.UpdateAccess(store.WithTenant(ctx, "foreign"), k.ID, 2, k.Access, "alice"); !errors.Is(err, ErrApiKeyNotFound) {
		t.Fatalf("foreign ACL: %v", err)
	}
	if _, err := s.UpdateAccess(context.Background(), k.ID, 2, k.Access, "alice"); !errors.Is(err, ErrApiKeyTenantMissing) {
		t.Fatalf("unscoped ACL: %v", err)
	}
	var wins atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := s.UpdateAccess(ctx, k.ID, 2, authz.Access{OwnerID: "carol"}, "alice")
			if err == nil {
				wins.Add(1)
			} else if !errors.Is(err, ErrApiKeyChanged) {
				t.Errorf("CAS: %v", err)
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("CAS winners = %d", wins.Load())
	}
	stale := 2
	name := "changed"
	if _, err := s.Patch(ctx, k.ID, ApiKeyPatch{Name: &name, ExpectAccessVersion: &stale}); !errors.Is(err, ErrApiKeyChanged) {
		t.Fatalf("stale patch: %v", err)
	}
	if _, err := s.Patch(ctx, k.ID, ApiKeyPatch{Name: &name, ExpectAccessVersion: &stale, ExpectSealed: []byte("synthetic-sealed-fixture")}); !errors.Is(err, ErrApiKeyChanged) {
		t.Fatalf("rotation guard erased access guard: %v", err)
	}
	if _, err := s.Patch(ctx, k.ID, ApiKeyPatch{ExpectAccessVersion: &stale}); !errors.Is(err, ErrApiKeyChanged) {
		t.Fatalf("stale empty patch: %v", err)
	}
	if err := s.DeleteIfAccessVersion(ctx, k.ID, stale); !errors.Is(err, ErrApiKeyChanged) {
		t.Fatalf("stale delete: %v", err)
	}
	k, err = s.Patch(ctx, k.ID, ApiKeyPatch{Name: &name})
	if err != nil {
		t.Fatal(err)
	}
	if k.Access.OwnerID != "carol" || k.AccessVersion != 3 {
		t.Fatal("content reverted ACL")
	}
	if err := s.DeleteIfAccessVersion(ctx, k.ID, 3); err != nil {
		t.Fatal(err)
	}
}

func TestMemoryAPIKeyReplacePreservesAccess(t *testing.T) {
	s := NewMemoryApiKeyStore()
	ctx := store.WithTenant(context.Background(), "team")
	if err := s.Create(ctx, ApiKey{ID: "k", ScopeTeamID: "team", CreatedBy: "alice"}); err != nil {
		t.Fatal(err)
	}
	old, _ := s.Get(ctx, "k")
	if _, err := s.UpdateAccess(ctx, "k", 1, authz.Access{OwnerID: "bob"}, "alice"); err != nil {
		t.Fatal(err)
	}
	if err := s.Replace(ctx, old); err != nil {
		t.Fatal(err)
	}
	got, _ := s.Get(ctx, "k")
	if got.Access.OwnerID != "bob" || got.AccessVersion != 2 {
		t.Fatal("replace reverted ACL")
	}
}

func TestMemoryAPIKeyTeamNotLendable(t *testing.T) { apiKeyTeamNotLendable(t, NewMemoryApiKeyStore()) }
func TestMongoAPIKeyTeamNotLendable(t *testing.T) {
	s, _ := mongoKeyStore(t)
	apiKeyTeamNotLendable(t, s)
}
func apiKeyTeamNotLendable(t *testing.T, s ApiKeyStore) {
	ctx := store.WithTenant(context.Background(), "team")
	if err := s.Create(ctx, ApiKey{ID: "team-key", ScopeTeamID: "team", CreatedBy: "alice"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetOwned(ctx, "team-key", "alice"); !errors.Is(err, ErrApiKeyNotFound) {
		t.Fatalf("team key lent as personal: %v", err)
	}
	if _, err := s.GetForLend(ctx, "team-key", "team"); !errors.Is(err, ErrApiKeyNotFound) {
		t.Fatalf("team key lent as reserved: %v", err)
	}
}

func TestMemoryAPIKeyHistoricalAccessAdoption(t *testing.T) {
	s := NewMemoryApiKeyStore()
	s.keys["legacy"] = ApiKey{ID: "legacy", TenantID: "team", ScopeTeamID: "team", CreatedBy: "historical-author"}
	apiKeyHistoricalAccessAdoption(t, s)
}
func TestMongoAPIKeyHistoricalAccessAdoption(t *testing.T) {
	s, ctx := mongoKeyStore(t)
	if _, err := s.coll.InsertOne(ctx, ApiKey{ID: "legacy", TenantID: "team", ScopeTeamID: "team", CreatedBy: "historical-author"}); err != nil {
		t.Fatal(err)
	}
	apiKeyHistoricalAccessAdoption(t, s)
}
func apiKeyHistoricalAccessAdoption(t *testing.T, s ApiKeyStore) {
	ctx := store.WithTenant(context.Background(), "team")
	before, err := s.Get(ctx, "legacy")
	if err != nil {
		t.Fatal(err)
	}
	if before.Access.OwnerID != "" {
		t.Fatal("historical author silently promoted")
	}
	got, err := s.UpdateAccess(ctx, "legacy", 0, authz.Access{OwnerID: "explicit-owner"}, "administrator")
	if err != nil {
		t.Fatal(err)
	}
	if got.AccessVersion != 1 || got.Access.OwnerID != "explicit-owner" || got.CreatedBy != "historical-author" {
		t.Fatal("adoption changed provenance or lost owner")
	}
	if _, err := s.UpdateAccess(ctx, "legacy", 0, authz.Access{OwnerID: "stale-owner"}, "administrator"); !errors.Is(err, ErrApiKeyChanged) {
		t.Fatalf("legacy CAS reused: %v", err)
	}
}
