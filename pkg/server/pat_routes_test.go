package server

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/identity"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/pat"
)

// outageStore fails exactly one call — GetTeam — and passes everything
// else through: an infrastructure outage must read as a 5xx, never as the
// client-fault 400 the unknown-team refusal carries.
type outageStore struct {
	identity.Store
	err error
}

func (f outageStore) GetTeam(ctx context.Context, id string) (identity.Team, error) {
	return identity.Team{}, f.err
}

func newPATTestServer(t *testing.T) (*Server, context.Context) {
	t.Helper()
	s := newOrgTestServer(t)
	s.pats = pat.NewMemoryStore()
	s.wirePATState()
	seedTeam(t, s, "t1", "acme")
	if _, err := s.authStore().CreateUser(context.Background(), identity.User{
		ID: "u1", Email: "u1@x", Status: identity.UserStatusActive, DefaultTeamID: "t1",
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.authStore().UpsertMembership(context.Background(), identity.Membership{
		UserID: "u1", TeamID: "t1", Role: identity.RoleMember,
	}); err != nil {
		t.Fatal(err)
	}
	// The super-admin superAdminCtx presents — a token is minted from a live
	// account only (auth.Service.CheckDerivation reads it) — is the one
	// newOrgTestServer seeds.
	ctx := auth.WithIdentity(context.Background(), withLiveSession(t, s, auth.Identity{UserID: "u1", Email: "u1@x", TeamID: "t1", Role: identity.RoleMember}))
	return s, ctx
}

func createPAT(t *testing.T, s *Server, ctx context.Context, body string) (pat.Token, string) {
	t.Helper()
	w := httptest.NewRecorder()
	s.handleCreatePAT(w, orgReq(ctx, "POST", "/api/me/tokens", body, ""))
	if w.Code != http.StatusCreated {
		t.Fatalf("create status = %d body=%s", w.Code, w.Body.String())
	}
	var resp struct {
		PAT   pat.Token `json:"pat"`
		Token string    `json:"token"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	return resp.PAT, resp.Token
}

func TestPATLifecycle(t *testing.T) {
	s, ctx := newPATTestServer(t)
	created, plaintext := createPAT(t, s, ctx, `{"name":"ci"}`)
	if plaintext == "" || created.TokenLast4 == "" {
		t.Fatalf("create returned no plaintext/last4: %+v / %q", created, plaintext)
	}

	t.Run("bearer authenticates as the user", func(t *testing.T) {
		id, err := s.identityFromPAT(context.Background(), plaintext)
		if err != nil {
			t.Fatalf("identityFromPAT: %v", err)
		}
		if id.UserID != "u1" || id.TeamID != "t1" || id.Role != identity.RoleMember {
			t.Fatalf("identity = %+v", id)
		}
	})

	t.Run("list never returns plaintext", func(t *testing.T) {
		w := httptest.NewRecorder()
		s.handleListPATs(w, orgReq(ctx, "GET", "/api/me/tokens", "", ""))
		if w.Code != 200 {
			t.Fatalf("list status = %d", w.Code)
		}
		if strings.Contains(w.Body.String(), plaintext) {
			t.Fatal("list leaked plaintext")
		}
	})

	t.Run("revoke kills auth", func(t *testing.T) {
		w := httptest.NewRecorder()
		r := orgReq(ctx, "DELETE", "/api/me/tokens/"+created.ID, "", "")
		r.SetPathValue("token_id", created.ID)
		s.handleRevokePAT(w, r)
		if w.Code != http.StatusNoContent {
			t.Fatalf("revoke status = %d", w.Code)
		}
		if _, err := s.identityFromPAT(context.Background(), plaintext); err == nil {
			t.Fatal("revoked PAT still authenticates")
		}
	})
}

func TestPATExpiryAndPins(t *testing.T) {
	s, ctx := newPATTestServer(t)

	t.Run("expired token rejected", func(t *testing.T) {
		created, plaintext := createPAT(t, s, ctx, `{"name":"short","expires_in_days":1}`)
		// Force-expire by rewriting the stored row.
		tok, _ := s.pats.Get(context.Background(), created.ID)
		past := time.Now().Add(-time.Hour)
		tok.ExpiresAt = &past
		_ = s.pats.Create(context.Background(), tok) // memory store upserts by ID
		if _, err := s.identityFromPAT(context.Background(), plaintext); err == nil {
			t.Fatal("expired PAT still authenticates")
		}
	})

	t.Run("platform max TTL clamps", func(t *testing.T) {
		s.cfg.PATMaxTTL = 24 * time.Hour
		created, _ := createPAT(t, s, ctx, `{"name":"clamped"}`)
		if created.ExpiresAt == nil || time.Until(*created.ExpiresAt) > 25*time.Hour {
			t.Fatalf("ExpiresAt = %v, want clamped to ~24h", created.ExpiresAt)
		}
		s.cfg.PATMaxTTL = 0
	})

	t.Run("team pin requires membership", func(t *testing.T) {
		w := newErrorRecorder()
		s.handleCreatePAT(w, orgReq(ctx, "POST", "/api/me/tokens", `{"name":"pinned","team_id":"ghost"}`, ""))
		if w.Code != http.StatusForbidden {
			t.Fatalf("pin to non-member team status = %d, want 403", w.Code)
		}
	})

	t.Run("team pin refuses a team that does not exist", func(t *testing.T) {
		// A super-admin passes the membership gate for ANY string — the
		// existence gate is what stops a slug-shaped pin minted 201 and
		// then unable to authenticate ("token team unavailable" forever).
		w := newErrorRecorder()
		admin := auth.WithIdentity(context.Background(), withLiveSession(t, s, auth.Identity{UserID: "admin", IsSuperAdmin: true}))
		s.handleCreatePAT(w, orgReq(admin, "POST", "/api/me/tokens", `{"name":"slug","team_id":"pic-graal"}`, ""))
		if w.Code != http.StatusBadRequest {
			t.Fatalf("mint for a non-existent team status = %d, want 400", w.Code)
		}
		if !strings.Contains(w.Diagnostic(t), "unknown team") {
			t.Fatalf("the refusal names the unknown team: %s", w.Diagnostic(t))
		}
	})

	t.Run("a store outage is not read as an unknown team", func(t *testing.T) {
		key := make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			t.Fatalf("rand: %v", err)
		}
		signer, err := auth.NewJWTSigner(base64.RawStdEncoding.EncodeToString(key), 15*time.Minute)
		if err != nil {
			t.Fatalf("signer: %v", err)
		}
		ids := identity.NewMemoryStore()
		if _, err := ids.CreateUser(context.Background(), identity.User{ID: "admin", Email: "admin@x", Status: identity.UserStatusActive, IsSuperAdmin: true}); err != nil {
			t.Fatal(err)
		}
		svc, err := auth.NewService(auth.Config{
			Store:      outageStore{Store: ids, err: errors.New("store unavailable")},
			Sessions:   auth.NewMemorySessionStore(),
			Signer:     signer,
			SignupMode: auth.SignupOpen,
			RefreshTTL: time.Hour,
		})
		if err != nil {
			t.Fatalf("auth service: %v", err)
		}
		s2 := New(Config{}, iterlog.New(iterlog.LevelError, nil))
		s2.authSvc = svc
		w := newErrorRecorder()
		admin := auth.WithIdentity(context.Background(), withLiveSession(t, s2, auth.Identity{UserID: "admin", IsSuperAdmin: true}))
		s2.handleCreatePAT(w, orgReq(admin, "POST", "/api/me/tokens", `{"name":"outage","team_id":"t1"}`, ""))
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("a store outage must read 5xx, not the client-fault 400: status=%d body=%s", w.Code, w.Diagnostic(t))
		}
		if !strings.Contains(w.Diagnostic(t), "check team") {
			t.Fatalf("the 500 carries the cause: %s", w.Diagnostic(t))
		}
	})

	t.Run("team pin states the team's org", func(t *testing.T) {
		if _, err := s.authStore().CreateTeam(context.Background(), identity.Team{
			ID: "t2", Name: "t2", Slug: "t2-slug", OrgID: "org-9", CreatedAt: time.Now(),
		}); err != nil {
			t.Fatal(err)
		}
		if err := s.authStore().UpsertMembership(context.Background(), identity.Membership{
			UserID: "u1", TeamID: "t2", Role: identity.RoleMember,
		}); err != nil {
			t.Fatal(err)
		}
		w := newErrorRecorder()
		s.handleCreatePAT(w, orgReq(ctx, "POST", "/api/me/tokens", `{"name":"org-stated","team_id":"t2"}`, ""))
		if w.Code != http.StatusCreated {
			t.Fatalf("create status = %d body=%s", w.Code, w.Diagnostic(t))
		}
		var resp struct {
			OrgID string `json:"org_id"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		// The server owns the team→org fact; clients (teams switch) align
		// their org scope on this instead of re-deriving it client-side.
		if resp.OrgID != "org-9" {
			t.Fatalf("org_id = %q, want org-9", resp.OrgID)
		}
	})

	t.Run("membership removal kills the PAT", func(t *testing.T) {
		_, plaintext := createPAT(t, s, ctx, `{"name":"member-bound"}`)
		if err := s.authStore().DeleteMembership(context.Background(), "u1", "t1"); err != nil {
			t.Fatal(err)
		}
		if _, err := s.identityFromPAT(context.Background(), plaintext); err == nil {
			t.Fatal("PAT survives membership removal")
		}
	})
}

func TestW3001FinalRevocationSurvivesASecondDisable(t *testing.T) {
	s, ctx := newPATTestServer(t)
	if err := s.authStore().UpsertMembership(ctx, identity.Membership{UserID: "u1", TeamID: "t1", Role: identity.RoleOwner}); err != nil {
		t.Fatal(err)
	}
	create := func() (string, string) {
		row, material := createPAT(t, s, ctx, `{"name":"final","team_id":"t1"}`)
		if row.TeamID != "t1" {
			t.Fatal("not pinned")
		}
		return row.ID, material
	}
	act := func(id string, fn http.HandlerFunc, want int) {
		t.Helper()
		w := httptest.NewRecorder()
		r := orgReq(ctx, "POST", "/api/me/tokens/"+id, "", "")
		r.SetPathValue("token_id", id)
		fn(w, r)
		if w.Code != want {
			t.Fatalf("status=%d, want %d", w.Code, want)
		}
	}
	row := func(id string) pat.Token {
		v, err := s.pats.Get(ctx, id)
		if err != nil {
			t.Fatal("missing row")
		}
		return v
	}
	id, bearer := create()
	act(id, s.handleDisablePAT, http.StatusOK)
	act(id, s.handleRevokePAT, http.StatusNoContent)
	revoked := row(id)
	act(id, s.handleEnablePAT, http.StatusConflict)
	if _, err := s.identityFromPAT(ctx, bearer); err == nil {
		t.Fatal("revoked credential authenticates")
	}
	act(id, s.handleRevokePAT, http.StatusNoContent)
	if !reflect.DeepEqual(revoked, row(id)) {
		t.Fatal("repeated revocation changed the row")
	}
	act(id, s.handleDisablePAT, http.StatusConflict)
	if !reflect.DeepEqual(revoked, row(id)) {
		t.Fatal("disable changed a revoked row")
	}
	second, _ := create()
	act(second, s.handleDisablePAT, http.StatusOK)
	disabled := row(second)
	act(second, s.handleDisablePAT, http.StatusOK)
	if !reflect.DeepEqual(disabled, row(second)) {
		t.Fatal("repeated disable changed the row")
	}
}

func TestPATGatewayProvision(t *testing.T) {
	gatewayScenario(t, func(f *gatewayFixture) {
		const issue = "/api/me/gateway-provision-tokens"
		const target = "/api/teams/tx/gateway/keys/provision"
		const body = `{"name":"provision","team_id":"tx","expires_in_days":1}`
		call := func(bearer, method, path, body string, status int) *httptest.ResponseRecorder {
			f.Helper()
			w := f.ask(bearer, method, path, body)
			if w.Code != status {
				f.Fatalf("%s %s: got %d, want %d", method, path, w.Code, status)
			}
			return w
		}
		admin := f.bearers["teamadmin"]
		call(f.bearers["member"], "POST", issue, body, 403)
		call(f.bearers["orggateway"], "POST", issue, body, 403)
		call(admin, "POST", issue, `{"name":"unpinned"}`, 400)
		call(admin, "POST", "/api/me/tokens", `{"name":"ignored","team_id":"tx","gateway_provision":true}`, 400)
		ordinary := policyResult[patCreatedView](f.T, call(admin, "POST", "/api/me/tokens", body, 201))
		if ordinary.PAT.GatewayProvision {
			f.Fatal("ordinary PAT acquired provisioning")
		}
		call(ordinary.Token, "POST", issue, body, 403)
		call(ordinary.Token, "POST", target, "{}", 403)
		renewed := policyResult[patRegeneratedView](f.T, call(admin, "POST", "/api/me/tokens/"+ordinary.PAT.ID+"/regenerate", "", 201))
		if renewed.PAT.GatewayProvision {
			f.Fatal("regeneration added provisioning")
		}
		call(renewed.Token, "POST", target, "{}", 403)
		dedicated := policyResult[patCreatedView](f.T, call(admin, "POST", issue, body, 201))
		if !dedicated.PAT.GatewayProvision || dedicated.PAT.TeamID != "tx" {
			f.Fatal("missing provisioning scope in receipt")
		}
		var list struct {
			Tokens []pat.Token `json:"tokens"`
		}
		if err := json.Unmarshal(call(admin, "GET", "/api/me/tokens", "", 200).Body.Bytes(), &list); err != nil {
			f.Fatal(err)
		}
		found := false
		for _, item := range list.Tokens {
			if item.ID == dedicated.PAT.ID {
				found = item.GatewayProvision
			}
		}
		if !found {
			f.Fatal("dedicated credential is not marked in the PAT list")
		}
		row, err := f.b.pats.Get(f.Context(), dedicated.PAT.ID)
		if err != nil || !row.GatewayProvision || row.TokenHash == auth.HashRefreshToken(dedicated.Token) {
			f.Fatal("dedicated PAT missing scope or readable as an ordinary PAT on rollback")
		}
		id, err := f.b.identityFromPAT(f.Context(), dedicated.Token)
		if err != nil || !id.GatewayProvision || id.TeamPin != "tx" || id.Credential != auth.CredentialPAT {
			f.Fatalf("dedicated PAT identity: %v", err)
		}
		call(dedicated.Token, "GET", "/api/me/tokens", "", 403)
		call(dedicated.Token, "POST", "/api/teams/tx/gateway/keys", "{}", 403)
		call(dedicated.Token, "POST", issue, body, 403)
		call(dedicated.Token, "POST", target, "{}", 400)
		base := "/api/me/tokens/" + dedicated.PAT.ID
		call(admin, "POST", base+"/regenerate", "", 409)
		call(admin, "POST", base+"/disable", "", 200)
		call(dedicated.Token, "POST", target, "{}", 401)
		call(admin, "POST", base+"/enable", "", 200)
		call(dedicated.Token, "POST", target, "{}", 400)
		call(dedicated.Token, "GET", "/api/me/tokens", "", 403)
		seedTeamGrant(f.T, f.a, f.ids["teamadmin"], "tx", identity.RoleMember)
		call(dedicated.Token, "POST", target, "{}", 403)
	})
}
