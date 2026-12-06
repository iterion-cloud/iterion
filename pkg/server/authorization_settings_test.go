package server

import (
	"context"
	"encoding/json"
	"github.com/SocialGouv/iterion/pkg/auth"
	"github.com/SocialGouv/iterion/pkg/authz"
	"github.com/SocialGouv/iterion/pkg/botsource"
	"github.com/SocialGouv/iterion/pkg/identity"
	"github.com/SocialGouv/iterion/pkg/platformcfg"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAuthorizationSettingsCASAndLiveBotDecision(t *testing.T) {
	s, editor, _ := newBotSourceTestServer(t)
	s.cfg.AuthorizationSettings = platformcfg.NewMemoryStore[authz.Settings]()
	put := func(body string) int {
		r := httptest.NewRequest(http.MethodPut, "/api/admin/settings/authorization", strings.NewReader(body))
		r = r.WithContext(auth.WithIdentity(r.Context(), auth.Identity{UserID: "root", IsSuperAdmin: true}))
		w := httptest.NewRecorder()
		s.handleAuthorizationSettings(w, r)
		return w.Code
	}
	if got := put(`{"overrides":{}}`); got != 400 {
		t.Fatalf("missing CAS: %d", got)
	}
	body := `{"expected_updated_at":"0001-01-01T00:00:00Z","overrides":{"config_editor":["bot.read"]}}`
	if got := put(`{"expected_updated_at":"0001-01-01T00:00:00Z","overrides":{},"grantable":true}`); got != 400 {
		t.Fatalf("unknown settings field: %d", got)
	}
	if got := put(`{"expected_updated_at":"0001-01-01T00:00:00Z","overrides":{"member":null}}`); got != 400 {
		t.Fatalf("ambiguous null override: %d", got)
	}
	if got := put(body); got != 200 {
		t.Fatalf("create settings: %d", got)
	}
	if got := put(body); got != 409 {
		t.Fatalf("stale policy write: %d", got)
	}
	obj := botsource.BotSource{ID: "b", TenantID: "t1"}
	if s.botDecision(context.Background(), editor, authz.BotUpdate, obj).Allowed {
		t.Fatal("configured role bypassed through legacy")
	}
	obj.Access.OwnerID = editor.UserID
	if !s.botDecision(context.Background(), editor, authz.BotUpdate, obj).Allowed {
		t.Fatal("ownership lost")
	}
	r := httptest.NewRequest(http.MethodGet, "/api/admin/settings/authorization", nil)
	w := httptest.NewRecorder()
	s.handleAuthorizationSettings(w, r)
	var view authorizationSettingsView
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &view) != nil || view.Stored == nil || len(view.Configurable) == 0 {
		t.Fatal("missing effective matrix")
	}
}

func TestAuthorizationCuratorDefaultsReachObjectRoutes(t *testing.T) {
	s, _, _ := newBotSourceTestServer(t)
	ctx := context.Background()
	id := seedTeamMember(t, s, ctx, "curator-global", identity.RoleConfigCurator)
	st := platformcfg.NewMemoryStore[authz.Settings]()
	s.cfg.AuthorizationSettings = st
	if err := st.Put(ctx, authz.Settings{Overrides: map[string][]authz.Action{"config_curator": {authz.BotRead, authz.BotSourceRead, authz.BotUpdate, authz.BotCreate}}}); err != nil {
		t.Fatal(err)
	}
	decision := s.botDecision(ctx, id, authz.BotUpdate, botsource.BotSource{ID: "owned", TenantID: "t1", Access: authz.Access{OwnerID: "another-user"}})
	w := httptest.NewRecorder()
	req := httptest.NewRequest("PUT", "/api/teams/t1/bot-sources/owned", nil)
	_, admitted := s.stampAuthedContext(w, req, id)
	t.Logf("configured config_curator update decision=%+v middleware_admitted=%v HTTP=%d", decision, admitted, w.Code)
	if !decision.Allowed || !admitted {
		t.Fatal("configured role was stopped before object authorization")
	}
}
func TestAuthorizationOrphanTeamAdminCannotManageObjects(t *testing.T) {
	s, _, _ := newBotSourceTestServer(t)
	ctx := context.Background()
	seedOrg(t, s, "org-access-review", "access-review")
	team, err := s.authStore().GetTeam(ctx, "t1")
	if err != nil {
		t.Fatal(err)
	}
	team.OrgID = "org-access-review"
	if err = s.authStore().UpdateTeam(ctx, team); err != nil {
		t.Fatal(err)
	}
	id := seedTeamMember(t, s, ctx, "orphan-admin", identity.RoleAdmin)
	principal := s.botPrincipal(ctx, id, "t1")
	decision := s.botDecision(ctx, id, authz.BotShare, botsource.BotSource{ID: "owned", TenantID: "t1", Access: authz.Access{OwnerID: "another-user"}})
	_, orgerr := s.authStore().GetOrgMembership(ctx, id.UserID, team.OrgID)
	t.Logf("orgMembershipErr=%v principal=%+v share=%+v", orgerr, principal, decision)
	if orgerr == nil || principal.Administrator || decision.Allowed {
		t.Fatal("team admin crossed missing organization standing")
	}
}
