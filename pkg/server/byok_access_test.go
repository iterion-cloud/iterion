package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/SocialGouv/iterion/pkg/auth"
	"github.com/SocialGouv/iterion/pkg/authz"
	"github.com/SocialGouv/iterion/pkg/identity"
	"github.com/SocialGouv/iterion/pkg/secrets"
)

func keyAccessFixture(t *testing.T) (*Server, auth.Identity, auth.Identity) {
	t.Helper()
	s, _, viewer := newBotSourceTestServer(t)
	owner := seedTeamMember(t, s, t.Context(), "key-owner", identity.RoleMember)
	s.apiKeys = secrets.NewMemoryApiKeyStore()
	var err error
	s.sealer, err = secrets.NewAESGCMSealer(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	return s, owner, viewer
}
func keyRequest(id auth.Identity, method, body, key string) *http.Request {
	r := httptest.NewRequest(method, "/api/teams/t1/api-keys/"+key, strings.NewReader(body)).WithContext(auth.WithIdentity(context.Background(), id))
	r.SetPathValue("id", "t1")
	r.SetPathValue("key_id", key)
	return r
}
func createOwnedTestKey(t *testing.T, s *Server, owner auth.Identity) secrets.ApiKey {
	t.Helper()
	w := httptest.NewRecorder()
	s.handleCreateTeamApiKey(w, keyRequest(owner, "POST", `{"provider":"anthropic","name":"team key","secret":"sk-test-ownership-12345"}`, ""))
	if w.Code != 200 {
		t.Fatalf("create=%d %s", w.Code, w.Body.String())
	}
	var view apiKeyView
	if json.Unmarshal(w.Body.Bytes(), &view) != nil || !view.CanUpdate || !view.CanShare || view.OwnerID != owner.UserID {
		t.Fatalf("owner projection: %s", w.Body.String())
	}
	if strings.Contains(w.Body.String(), "sk-test-ownership") || strings.Contains(w.Body.String(), "sealed") {
		t.Fatal("credential leaked in create response")
	}
	key, err := s.apiKeys.Get(teamTenantCtx(t.Context(), "t1"), view.ID)
	if err != nil {
		t.Fatal(err)
	}
	return key
}
func TestTeamKeyOwnershipAndSharing(t *testing.T) {
	s, owner, viewer := keyAccessFixture(t)
	key := createOwnedTestKey(t, s, owner)
	request := func(id auth.Identity, method string, access authz.Access, version int) *httptest.ResponseRecorder {
		body, _ := json.Marshal(apiKeyAccessRequest{ID: key.ID, Version: version, Access: access})
		w := httptest.NewRecorder()
		s.handleApiKeyAccess(w, keyRequest(id, method, string(body), key.ID))
		return w
	}
	if w := request(viewer, "GET", authz.Access{}, 0); w.Code != 403 {
		t.Fatalf("peer sharing metadata=%d", w.Code)
	}
	w := httptest.NewRecorder()
	s.handleUpdateApiKey(w, keyRequest(viewer, "PATCH", `{"name":"stolen"}`, key.ID))
	if w.Code != 403 {
		t.Fatalf("peer edit=%d", w.Code)
	}
	grant := authz.Access{OwnerID: owner.UserID, Grants: []authz.Grant{{UserID: viewer.UserID, Actions: []authz.Action{authz.KeyUpdate}}}}
	w = request(owner, "PUT", grant, key.AccessVersion)
	if w.Code != 200 {
		t.Fatalf("share=%d %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), key.Last4) || strings.Contains(w.Body.String(), "sealed") {
		t.Fatal("access response contains credential metadata")
	}
	w = httptest.NewRecorder()
	s.handleUpdateApiKey(w, keyRequest(viewer, "PATCH", `{"name":"shared edit"}`, key.ID))
	if w.Code != 200 {
		t.Fatalf("delegate edit=%d %s", w.Code, w.Body.String())
	}
	if w = request(viewer, "PUT", grant, key.AccessVersion+1); w.Code != 403 {
		t.Fatalf("delegate reshare=%d", w.Code)
	}
	if w = request(owner, "PUT", grant, key.AccessVersion); w.Code != 409 {
		t.Fatalf("stale grant=%d", w.Code)
	}
	key, err := s.apiKeys.Get(teamTenantCtx(t.Context(), "t1"), key.ID)
	if err != nil {
		t.Fatal(err)
	}
	if w = request(owner, "PUT", authz.Access{OwnerID: viewer.UserID}, key.AccessVersion); w.Code != 200 {
		t.Fatalf("transfer=%d %s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	s.handleDeleteApiKey(w, keyRequest(owner, "DELETE", "", key.ID))
	if w.Code != 403 {
		t.Fatalf("old owner delete=%d", w.Code)
	}
	if err := s.authStore().DeleteMembership(t.Context(), viewer.UserID, "t1"); err != nil {
		t.Fatal(err)
	}
	w = httptest.NewRecorder()
	s.handleDeleteApiKey(w, keyRequest(viewer, "DELETE", "", key.ID))
	if w.Code != 403 {
		t.Fatalf("former member delete=%d", w.Code)
	}
}

func TestTeamKeyDefaultsAndScopeBoundaries(t *testing.T) {
	s, owner, _ := keyAccessFixture(t)
	key := createOwnedTestKey(t, s, owner)
	w := httptest.NewRecorder()
	s.handleUpdateApiKey(w, keyRequest(owner, "PATCH", `{"is_default":true}`, key.ID))
	if w.Code != 403 {
		t.Fatalf("owner changed team default=%d", w.Code)
	}
	pinned := owner
	pinned.TeamPin = "another-team"
	w = httptest.NewRecorder()
	s.handleUpdateApiKey(w, keyRequest(pinned, "PATCH", `{"name":"pin escape"}`, key.ID))
	if w.Code != 403 {
		t.Fatalf("pin escaped=%d", w.Code)
	}
	admin := seedTeamMember(t, s, t.Context(), "key-admin", identity.RoleAdmin)
	for _, k := range []secrets.ApiKey{
		{ID: "personal", ScopeTeamID: "t1", ScopeUserID: owner.UserID, Provider: secrets.ProviderAnthropic},
		{ID: "organization", ScopeTeamID: secrets.OrgTierTenantID("o1"), Provider: secrets.ProviderAnthropic},
	} {
		if err := s.apiKeys.Create(teamTenantCtx(t.Context(), k.ScopeTeamID), k); err != nil {
			t.Fatal(err)
		}
		w = httptest.NewRecorder()
		s.handleApiKeyAccess(w, keyRequest(admin, "GET", "", k.ID))
		if w.Code != 403 && w.Code != 404 {
			t.Fatalf("non-team sharing=%d", w.Code)
		}
	}
	w = httptest.NewRecorder()
	s.handleUpdateApiKey(w, keyRequest(admin, "PATCH", `{"is_default":true}`, key.ID))
	if w.Code != 200 {
		t.Fatalf("admin default=%d %s", w.Code, w.Body.String())
	}
}

type accessRevokingKeyStore struct {
	secrets.ApiKeyStore
	owner  string
	revoke bool
}

func (s *accessRevokingKeyStore) Patch(ctx context.Context, id string, p secrets.ApiKeyPatch) (secrets.ApiKey, error) {
	if s.revoke {
		key, err := s.Get(ctx, id)
		if err != nil {
			return secrets.ApiKey{}, err
		}
		_, err = s.UpdateAccess(ctx, id, key.AccessVersion, authz.Access{OwnerID: s.owner}, s.owner)
		if err != nil {
			return secrets.ApiKey{}, err
		}
	}
	return s.ApiKeyStore.Patch(ctx, id, p)
}
func (s *accessRevokingKeyStore) DeleteIfAccessVersion(ctx context.Context, id string, version int) error {
	key, err := s.Get(ctx, id)
	if err != nil {
		return err
	}
	_, err = s.UpdateAccess(ctx, id, key.AccessVersion, authz.Access{OwnerID: s.owner}, s.owner)
	if err != nil {
		return err
	}
	return s.ApiKeyStore.DeleteIfAccessVersion(ctx, id, version)
}
func TestTeamKeyCRUDCannotOutrunRevocation(t *testing.T) {
	for _, operation := range []string{"PATCH", "DELETE"} {
		t.Run(operation, func(t *testing.T) {
			s, owner, viewer := keyAccessFixture(t)
			key := createOwnedTestKey(t, s, owner)
			s.apiKeys = &accessRevokingKeyStore{ApiKeyStore: s.apiKeys, owner: viewer.UserID, revoke: true}
			w := httptest.NewRecorder()
			r := keyRequest(owner, operation, `{"name":"stale writer"}`, key.ID)
			if operation == "PATCH" {
				s.handleUpdateApiKey(w, r)
			} else {
				s.handleDeleteApiKey(w, r)
			}
			if w.Code != 409 {
				t.Fatalf("stale %s=%d %s", operation, w.Code, w.Body.String())
			}
			got, err := s.apiKeys.Get(teamTenantCtx(t.Context(), "t1"), key.ID)
			if err != nil || got.Name != key.Name || got.Access.OwnerID != viewer.UserID {
				t.Fatal("stale mutation changed revoked object")
			}
		})
	}
}
