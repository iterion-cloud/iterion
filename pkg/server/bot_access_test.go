package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/SocialGouv/iterion/pkg/auth"
	"github.com/SocialGouv/iterion/pkg/authz"
	"github.com/SocialGouv/iterion/pkg/botsource"
	"github.com/SocialGouv/iterion/pkg/identity"
	"github.com/SocialGouv/iterion/pkg/store"
)

func TestBotObjectAccessLifecycle(t *testing.T) {
	s, alice, bob := newBotSourceTestServer(t)
	ctx := context.Background()
	carol := seedTeamMember(t, s, ctx, "carol", identity.RoleConfigEditor)
	tenant := store.WithTenant(ctx, "t1")
	bs, err := s.botSources.Create(tenant, botsource.BotSource{TenantID: "t1", Slug: "owned", CreatedBy: alice.UserID, Files: map[string]string{botsource.MainBotFile: testBotMain}})
	if err != nil {
		t.Fatal(err)
	}
	req := func(id auth.Identity, method, body string) *http.Request {
		r := httptest.NewRequest(method, "/api/teams/t1/bot-sources/owned/access", strings.NewReader(body)).WithContext(auth.WithIdentity(ctx, id))
		r.SetPathValue("id", "t1")
		r.SetPathValue("slug", "owned")
		return r
	}
	if s.botDecision(ctx, carol, authz.BotUpdate, bs).Allowed {
		t.Fatal("global config editor edits a peer's object")
	}
	if s.botDecision(ctx, bob, authz.BotSourceRead, bs).Allowed {
		t.Fatal("viewer reads source by default")
	}
	w := httptest.NewRecorder()
	s.handleBotAccess(w, req(alice, "GET", ""))
	if w.Code != 200 {
		t.Fatalf("owner access=%d %s", w.Code, w.Body.String())
	}
	body, _ := json.Marshal(map[string]any{"id": bs.ID, "version": bs.Version, "access": authz.Access{OwnerID: alice.UserID, Grants: []authz.Grant{{UserID: bob.UserID, Actions: []authz.Action{authz.BotUpdate}}}}})
	w = httptest.NewRecorder()
	s.handleBotAccess(w, req(alice, "PUT", string(body)))
	if w.Code != 200 {
		t.Fatalf("share=%d %s", w.Code, w.Body.String())
	}
	bs, err = s.botSources.Get(tenant, bs.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !s.botDecision(ctx, bob, authz.BotUpdate, bs).Allowed || !s.botDecision(ctx, bob, authz.BotSourceRead, bs).Allowed {
		t.Fatal("delegate cannot edit/read")
	}
	w = httptest.NewRecorder()
	s.handleBotAccess(w, req(bob, "PUT", string(body)))
	if w.Code != 403 {
		t.Fatalf("delegate reshared: %d", w.Code)
	}
	w = httptest.NewRecorder()
	s.handleBotAccess(w, req(alice, "PUT", string(body)))
	if w.Code != 409 {
		t.Fatalf("stale ACL=%d", w.Code)
	}
	pinned := bob
	pinned.TeamPin = "another-team"
	if s.botDecision(ctx, pinned, authz.BotUpdate, bs).Allowed {
		t.Fatal("ACL crossed token pin")
	}
	if err := s.authStore().DeleteMembership(ctx, bob.UserID, "t1"); err != nil {
		t.Fatal(err)
	}
	if s.botDecision(ctx, bob, authz.BotUpdate, bs).Allowed {
		t.Fatal("removed member retained rights through JWT")
	}
	// The read guard must consult LIVE access, not an old resolved snapshot.
	old := bs
	bs, err = s.botSources.UpdateAccess(tenant, bs.ID, bs.Version, authz.Access{OwnerID: carol.UserID}, alice.UserID)
	if err != nil {
		t.Fatal(err)
	}
	if s.botLaunchSourceReadable(req(alice, "GET", ""), alice, botTierHit{origin: "team", row: old}) {
		t.Fatal("historical snapshot retained old owner's source read")
	}
	if !s.botDecision(ctx, carol, authz.BotShare, bs).Allowed {
		t.Fatal("ownership transfer failed")
	}
	w = httptest.NewRecorder()
	s.handleGetBotSource(w, req(alice, "GET", ""))
	if w.Code != 403 {
		t.Fatalf("old owner reads transferred source: %d", w.Code)
	}
}

func TestMemberCreatesOwnedBotButCannotShadow(t *testing.T) {
	s, _, _ := newBotSourceTestServer(t)
	ctx := context.Background()
	member := seedTeamMember(t, s, ctx, "maker", identity.RoleMember)
	if !s.canCreateBotSource(ctx, member, "t1", "fresh") {
		t.Fatal("member cannot create fresh bot")
	}
	_, err := s.botSources.Create(store.WithTenant(ctx, botsource.PlatformTenantID), botsource.BotSource{TenantID: botsource.PlatformTenantID, Slug: "review-pr", Files: map[string]string{botsource.MainBotFile: testBotMain}})
	if err != nil {
		t.Fatal(err)
	}
	for _, slug := range []string{"review-pr", "review_pr"} {
		if s.canCreateBotSource(ctx, member, "t1", slug) {
			t.Fatalf("member shadowed %q", slug)
		}
	}
	body, _ := json.Marshal(botSourcePutReq{Files: map[string]string{botsource.MainBotFile: testBotMain}})
	r := httptest.NewRequest("PUT", "/api/teams/t1/bot-sources/fresh", strings.NewReader(string(body))).WithContext(auth.WithIdentity(ctx, member))
	r.SetPathValue("id", "t1")
	r.SetPathValue("slug", "fresh")
	w := httptest.NewRecorder()
	s.handlePutBotSource(w, r)
	if w.Code != 200 {
		t.Fatalf("member create=%d %s", w.Code, w.Body.String())
	}
	bs, err := s.botSources.GetBySlug(store.WithTenant(ctx, "t1"), "t1", "fresh")
	if err != nil {
		t.Fatal(err)
	}
	if bs.Access.OwnerID != member.UserID {
		t.Fatal("creator does not own new bot")
	}
}

func TestBotObjectUnknownActionHasNoCompatibilityBypass(t *testing.T) {
	s, editor, _ := newBotSourceTestServer(t)
	for _, tc := range []struct {
		id  auth.Identity
		row botsource.BotSource
	}{
		{editor, botsource.BotSource{ID: "legacy", TenantID: "t1"}},
		{auth.Identity{UserID: "platform-admin", IsSuperAdmin: true}, botsource.BotSource{ID: "platform", TenantID: botsource.PlatformTenantID}},
	} {
		if s.botDecision(t.Context(), tc.id, "bot.unknown", tc.row).Allowed {
			t.Fatal("compatibility exception accepted unknown action")
		}
	}
}
