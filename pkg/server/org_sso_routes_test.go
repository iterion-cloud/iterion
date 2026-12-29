package server

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/orgsso"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/secrets"
)

func newOrgSSOTestServer(t *testing.T) *Server {
	t.Helper()
	s := newOrgTestServer(t)
	s.orgSSO = orgsso.NewMemoryStore()
	s.cfg.PublicURL = "https://iterion.test"
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	sealer, err := secrets.NewAESGCMSealer(key)
	if err != nil {
		t.Fatal(err)
	}
	s.sealer = sealer
	// SSO is org-level; storage is keyed on the org's primary team. Seed
	// two orgs each with a team so the org path id resolves a tenant.
	for _, o := range []struct{ org, slug, team string }{
		{"t1", "acme", "t1team"},
		{"t2", "acme2", "t2team"},
	} {
		if _, err := s.authStore().CreateOrg(context.Background(), identity.Org{ID: o.org, Name: o.org, Slug: o.slug}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.authStore().CreateTeam(context.Background(), identity.Team{ID: o.team, OrgID: o.org, Name: o.org, Slug: o.slug + "-team"}); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func ssoReq(ctx context.Context, method, path, body, teamID, providerID string) *http.Request {
	var r *http.Request
	if body == "" {
		r = httptest.NewRequest(method, path, nil)
	} else {
		r = httptest.NewRequest(method, path, strings.NewReader(body))
	}
	r = r.WithContext(ctx)
	if teamID != "" {
		r.SetPathValue("id", teamID)
	}
	if providerID != "" {
		r.SetPathValue("provider_id", providerID)
	}
	return r
}

func TestOrgSSO_OIDC_CRUD(t *testing.T) {
	s := newOrgSSOTestServer(t)
	ctx := superAdminCtx()
	const base = "/api/teams/t1/sso/providers"

	// Create OIDC provider.
	w := httptest.NewRecorder()
	body := `{"kind":"oidc","display_name":"Acme KC","enabled":true,"issuer_url":"https://sso.acme.example/realms/main","client_id":"iterion","client_secret":"s3cr3t","default_role":"member"}`
	s.handleCreateOrgSSOProvider(w, ssoReq(ctx, "POST", base, body, "t1", ""))
	if w.Code != http.StatusOK {
		t.Fatalf("create: code=%d body=%s", w.Code, w.Body.String())
	}
	// Secret must never be serialised; redirect_uri must be present.
	if strings.Contains(w.Body.String(), "s3cr3t") || strings.Contains(w.Body.String(), "sealed") {
		t.Fatalf("secret leaked in response: %s", w.Body.String())
	}
	var created orgSSOProviderView
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.ID == "" || created.RedirectURI == "" {
		t.Fatalf("created=%+v", created)
	}
	if !strings.Contains(created.RedirectURI, "oidc-org-"+created.ID) {
		t.Errorf("redirect_uri=%q should embed the per-org slug", created.RedirectURI)
	}

	// List.
	w = httptest.NewRecorder()
	s.handleListOrgSSOProviders(w, ssoReq(ctx, "GET", base, "", "t1", ""))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), created.ID) {
		t.Fatalf("list: code=%d body=%s", w.Code, w.Body.String())
	}

	// Update (rename; empty client_secret keeps the stored one).
	w = httptest.NewRecorder()
	upd := `{"kind":"oidc","display_name":"Renamed","enabled":true,"issuer_url":"https://sso.acme.example/realms/main","client_id":"iterion","default_role":"member"}`
	s.handleUpdateOrgSSOProvider(w, ssoReq(ctx, "PATCH", base+"/"+created.ID, upd, "t1", created.ID))
	if w.Code != http.StatusOK {
		t.Fatalf("update: code=%d body=%s", w.Code, w.Body.String())
	}
	row, _ := s.orgSSO.Get(context.Background(), created.ID)
	if row.DisplayName != "Renamed" || len(row.SealedSecret) == 0 {
		t.Fatalf("update lost rename or wiped secret: %+v sealedLen=%d", row.DisplayName, len(row.SealedSecret))
	}

	// Delete.
	w = httptest.NewRecorder()
	s.handleDeleteOrgSSOProvider(w, ssoReq(ctx, "DELETE", base+"/"+created.ID, "", "t1", created.ID))
	if w.Code != http.StatusNoContent {
		t.Fatalf("delete: code=%d", w.Code)
	}
}

// TestOrgSSO_ConfigMakesABinding: an issuer or a client id no trust binding is
// made on is refused, at create and at update; a stored one that makes none
// can still be disabled.
func TestOrgSSO_ConfigMakesABinding(t *testing.T) {
	s := newOrgSSOTestServer(t)
	ctx := superAdminCtx()
	const issuer = "https://sso.acme.example"
	body := func(issuer, client string, enabled bool) string {
		raw, err := json.Marshal(map[string]any{"kind": "oidc", "enabled": enabled, "issuer_url": issuer, "client_id": client, "client_secret": "s3cr3t", "default_role": "member"})
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	send := func(handle http.HandlerFunc, method, body, id string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		handle(w, ssoReq(ctx, method, "/x", body, "t1", id))
		return w
	}
	w := send(s.handleCreateOrgSSOProvider, "POST", body(issuer, "iterion", true), "")
	var created orgSSOProviderView
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil || w.Code != http.StatusOK {
		t.Fatalf("create: %d %v", w.Code, err)
	}
	for name, refused := range map[string]string{
		"ClientID": body(issuer, strings.Repeat("c", 2049), true),
		"Issuer":   body(issuer+"/"+strings.Repeat("i", 1<<20), "iterion", true),
		"Host":     body("https://\u00e9xample.com", "iterion", true),
	} {
		for route, w := range map[string]*httptest.ResponseRecorder{
			"create": send(s.handleCreateOrgSSOProvider, "POST", refused, ""),
			"update": send(s.handleUpdateOrgSSOProvider, "PATCH", refused, created.ID),
		} {
			if w.Code != http.StatusBadRequest || w.Body.Len() > 1024 {
				t.Errorf("%s at %s: HTTP %d, a body of %d bytes; want a short 400", name, route, w.Code, w.Body.Len())
			}
		}
	}
	row, err := s.orgSSO.Get(ctx, created.ID)
	if err != nil || row.IssuerURL != issuer || row.ClientID != "iterion" {
		t.Fatalf("a refused update changed the row: %+v, %v", row, err)
	}

	row.IssuerURL = "https://\u00e9xample.com"
	if err := s.orgSSO.Update(ctx, row); err != nil {
		t.Fatal(err)
	}
	if w := send(s.handleUpdateOrgSSOProvider, "PATCH", body(row.IssuerURL, row.ClientID, false), row.ID); w.Code != http.StatusOK {
		t.Fatalf("disabling a stored provider: HTTP %d %s", w.Code, w.Body)
	}
	if row, err = s.orgSSO.Get(ctx, row.ID); err != nil || row.Enabled {
		t.Fatalf("the provider stayed enabled (%v)", err)
	}
	if w := send(s.handleUpdateOrgSSOProvider, "PATCH", body(row.IssuerURL, "other", false), row.ID); w.Code != http.StatusBadRequest {
		t.Fatalf("a new client id on an issuer that makes no binding: HTTP %d, want 400", w.Code)
	}
}

func TestOrgSSO_GitHubCreate(t *testing.T) {
	s := newOrgSSOTestServer(t)
	ctx := superAdminCtx()
	const base = "/api/teams/t1/sso/providers"

	// A member-grant github row is accepted.
	w := httptest.NewRecorder()
	body := `{"kind":"github","enabled":true,"auto_provision":true,"grants":[{"github_org":"acme","team_slug":"eng","role":"member"}]}`
	s.handleCreateOrgSSOProvider(w, ssoReq(ctx, "POST", base, body, "t1", ""))
	if w.Code != http.StatusOK {
		t.Fatalf("github create: code=%d body=%s", w.Code, w.Body.String())
	}
	// Super-admin bypass: the platform operator is trusted, so the grant is
	// auto-verified even without a forge connection (the proof-of-control gate
	// is for NON-super org admins — asserted on t2 below).
	var created orgSSOProviderView
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if len(created.Grants) != 1 || !created.Grants[0].Verified {
		t.Errorf("super-admin grant should be auto-verified: %+v", created.Grants)
	}

	// A second github row for the same org is refused (one allow-list per org).
	w = httptest.NewRecorder()
	s.handleCreateOrgSSOProvider(w, ssoReq(ctx, "POST", base, body, "t1", ""))
	if w.Code != http.StatusConflict {
		t.Fatalf("second github row: code=%d want 409", w.Code)
	}

	// An admin-role grant is rejected (github grants are capped at member).
	w = httptest.NewRecorder()
	adminGrant := `{"kind":"github","enabled":true,"grants":[{"github_org":"beta","team_slug":"x","role":"admin"}]}`
	s.handleCreateOrgSSOProvider(w, ssoReq(ctx, "POST", "/api/teams/t2/sso/providers", adminGrant, "t2", ""))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("admin github grant: code=%d want 400 body=%s", w.Code, w.Body.String())
	}

	// Proof-of-control gate for a NON-super org admin: without a forge GitHub
	// connection proving control, the grant is stored UNVERIFIED (inert at login).
	if err := s.authStore().UpsertOrgMembership(context.Background(),
		identity.OrgMembership{UserID: "adm2", OrgID: "t2", Role: identity.OrgRoleAdmin}); err != nil {
		t.Fatal(err)
	}
	admCtx := auth.WithIdentity(context.Background(),
		auth.Identity{UserID: "adm2", OrgID: "t2", OrgRole: identity.OrgRoleAdmin})
	w = httptest.NewRecorder()
	s.handleCreateOrgSSOProvider(w, ssoReq(admCtx, "POST", "/api/teams/t2/sso/providers", body, "t2", ""))
	if w.Code != http.StatusOK {
		t.Fatalf("t2 non-super github create: code=%d body=%s", w.Code, w.Body.String())
	}
	var t2created orgSSOProviderView
	if err := json.Unmarshal(w.Body.Bytes(), &t2created); err != nil {
		t.Fatal(err)
	}
	if len(t2created.Grants) != 1 || t2created.Grants[0].Verified {
		t.Errorf("non-super grant should be unverified without a forge connection: %+v", t2created.Grants)
	}
}

func TestOrgSSO_NonAdminForbidden(t *testing.T) {
	s := newOrgSSOTestServer(t)
	ctx := context.Background()
	if err := s.authStore().UpsertOrgMembership(ctx, identity.OrgMembership{UserID: "m", OrgID: "t1", Role: identity.OrgRoleMember}); err != nil {
		t.Fatal(err)
	}
	member := auth.WithIdentity(ctx, auth.Identity{UserID: "m", OrgID: "t1", OrgRole: identity.OrgRoleMember})
	body := `{"kind":"oidc","enabled":true,"issuer_url":"https://sso.x/realms/m","client_id":"c","client_secret":"s"}`
	w := httptest.NewRecorder()
	s.handleCreateOrgSSOProvider(w, ssoReq(member, "POST", "/api/teams/t1/sso/providers", body, "t1", ""))
	if w.Code != http.StatusForbidden {
		t.Fatalf("member create: code=%d want 403", w.Code)
	}
	// A member CAN view.
	w = httptest.NewRecorder()
	s.handleListOrgSSOProviders(w, ssoReq(member, "GET", "/api/teams/t1/sso/providers", "", "t1", ""))
	if w.Code != http.StatusOK {
		t.Fatalf("member list: code=%d want 200", w.Code)
	}
}

func TestOrgSSO_CrossTenantNotFound(t *testing.T) {
	s := newOrgSSOTestServer(t)
	ctx := superAdminCtx()
	// Create in t1.
	w := httptest.NewRecorder()
	body := `{"kind":"oidc","enabled":true,"issuer_url":"https://sso.acme/realms/m","client_id":"c","client_secret":"s"}`
	s.handleCreateOrgSSOProvider(w, ssoReq(ctx, "POST", "/api/teams/t1/sso/providers", body, "t1", ""))
	var created orgSSOProviderView
	_ = json.Unmarshal(w.Body.Bytes(), &created)
	// Delete via a different tenant path → 404 (row belongs to t1).
	w = httptest.NewRecorder()
	s.handleDeleteOrgSSOProvider(w, ssoReq(ctx, "DELETE", "/api/teams/t2/sso/providers/"+created.ID, "", "t2", created.ID))
	if w.Code != http.StatusNotFound {
		t.Fatalf("cross-tenant delete: code=%d want 404", w.Code)
	}
}

func TestListProviders_ByOrgSlug(t *testing.T) {
	s := newOrgSSOTestServer(t)
	// Seed an enabled OIDC row for org acme's primary team (the storage tenant).
	if err := s.orgSSO.Create(context.Background(), orgsso.OrgSSOProvider{
		ID: "p1", TenantID: "t1team", Kind: orgsso.KindOIDC, Enabled: true,
		DisplayName: "Acme KC", IssuerURL: "https://sso.acme/realms/m", ClientID: "c",
	}); err != nil {
		t.Fatal(err)
	}
	// With ?org=acme the per-org provider appears.
	w := httptest.NewRecorder()
	s.handleListProviders(w, httptest.NewRequest("GET", "/api/auth/providers?org=acme", nil))
	if !strings.Contains(w.Body.String(), "oidc-org-p1") {
		t.Fatalf("expected per-org provider for slug acme: %s", w.Body.String())
	}
	// Unknown slug → no per-org providers, and NOT a 404 (no org-existence oracle).
	w = httptest.NewRecorder()
	s.handleListProviders(w, httptest.NewRequest("GET", "/api/auth/providers?org=ghost", nil))
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "oidc-org-") {
		t.Fatalf("unknown slug should leak nothing: code=%d body=%s", w.Code, w.Body.String())
	}
}
