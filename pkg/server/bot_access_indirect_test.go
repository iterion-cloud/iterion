package server

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/SocialGouv/iterion/pkg/auth"
	"github.com/SocialGouv/iterion/pkg/authz"
	"github.com/SocialGouv/iterion/pkg/botsource"
	"github.com/SocialGouv/iterion/pkg/identity"
	"github.com/SocialGouv/iterion/pkg/store"
)

func TestBotObjectAliasCannotBeHijacked(t *testing.T) {
	s, alice, _ := newBotSourceTestServer(t)
	ctx := context.Background()
	bob := seedTeamMember(t, s, ctx, "bob-author", identity.RoleConfigEditor)
	victim, err := s.botSources.Create(store.WithTenant(ctx, "t1"), botsource.BotSource{TenantID: "t1", Slug: "owned_bot", CreatedBy: alice.UserID, Files: map[string]string{botsource.MainBotFile: testBotMain}})
	if err != nil {
		t.Fatal(err)
	}
	before, exists, err := s.resolveBotTier(ctx, "t1", "owned-bot", "")
	if err != nil || !exists || before.row.ID != victim.ID {
		t.Fatalf("fixture alias did not resolve victim: %v", err)
	}
	if s.botDecision(ctx, bob, authz.BotUpdate, victim).Allowed {
		t.Fatal("fixture Bob already has edit authority")
	}
	body, _ := json.Marshal(botSourcePutReq{Files: map[string]string{botsource.MainBotFile: strings.ReplaceAll(testBotMain, "printf ok", "printf hijacked")}})
	r := httptest.NewRequest("PUT", "/api/teams/t1/bot-sources/owned-bot", strings.NewReader(string(body))).WithContext(auth.WithIdentity(ctx, bob))
	r.SetPathValue("id", "t1")
	r.SetPathValue("slug", "owned-bot")
	w := httptest.NewRecorder()
	s.handlePutBotSource(w, r)
	after, exists, err := s.resolveBotTier(ctx, "t1", "owned-bot", "")

	if (w.Code != 403 && w.Code != 409) || err != nil || !exists || after.row.ID != victim.ID {
		t.Fatal("unauthorized peer changed the implementation of an existing alias")
	}
}
func TestBotObjectValidationDoesNotReadUnsharedPrompt(t *testing.T) {
	s, alice, bob := newBotSourceTestServer(t)
	ctx := context.Background()
	bs, err := s.botSources.Create(store.WithTenant(ctx, "t1"), botsource.BotSource{TenantID: "t1", Slug: "private", CreatedBy: alice.UserID, Files: map[string]string{botsource.MainBotFile: botSourceMainWithExternalPrompt, "prompts/mission.md": "Confidential internal guidance {{vars.private_project_codename}}"}})
	if err != nil {
		t.Fatal(err)
	}
	if s.botDecision(ctx, bob, authz.BotSourceRead, bs).Allowed {
		t.Fatal("fixture source is not private")
	}
	doc := botSourceDoc(t, botSourceMainWithExternalPrompt, "main.bot")
	body := `{"document":` + doc + `,"path":"botsource://t1/private/main.bot"}`
	r := httptest.NewRequest("POST", "/api/validate", strings.NewReader(body)).WithContext(auth.WithIdentity(ctx, bob))
	w := httptest.NewRecorder()
	s.handleValidate(w, r)

	if strings.Contains(w.Body.String(), "private_project_codename") {
		t.Fatal("unshared prompt content leaked via validation diagnostics")
	}
	ownerReq := httptest.NewRequest("POST", "/api/validate", strings.NewReader(body)).WithContext(auth.WithIdentity(ctx, alice))
	ownerOut := httptest.NewRecorder()
	s.handleValidate(ownerOut, ownerReq)
	if !strings.Contains(ownerOut.Body.String(), "private_project_codename") {
		t.Fatal("owner validation no longer sees its own prompts")
	}

}

// Object permissions must reach all affordances, including ordinary members
// who have no global editing capability, and read-only source recipients.
func TestBotObjectPermissionProjections(t *testing.T) {
	f, editable, _ := workspaceEditFixture(t)
	ctx := store.WithTenant(t.Context(), "t1")
	owner := seedTeamMember(t, f.s, ctx, "bot-member-owner", identity.RoleMember)
	bs, err := f.s.botSources.GetBySlug(ctx, "t1", "reviewer")
	if err != nil {
		t.Fatal(err)
	}
	bs, err = f.s.botSources.UpdateAccess(ctx, bs.ID, bs.Version, authz.Access{OwnerID: owner.UserID,
		Grants: []authz.Grant{{UserID: f.viewer.UserID, Actions: []authz.Action{authz.BotSourceRead}}}}, owner.UserID)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		id         auth.Identity
		edit, read bool
	}{
		{owner, true, true}, {f.viewer, false, true},
		{auth.Identity{UserID: "ed", TeamID: "t1", Role: identity.RoleConfigEditor}, false, false},
	} {
		callerCtx := auth.WithIdentity(ctx, tc.id)
		edit, read := f.s.botSourcePermissions(callerCtx, "t1", "reviewer")
		if edit != tc.edit || read != tc.read {
			t.Fatalf("projection for %s: edit=%v read=%v", tc.id.UserID, edit, read)
		}
		// The registry response is what the studio actually receives.
		id := tc.id
		id.TeamID = "t1"
		r := httptest.NewRequest("GET", "/api/v1/bots/reviewer", nil).WithContext(auth.WithIdentity(ctx, id))
		r.SetPathValue("name", "reviewer")
		w := httptest.NewRecorder()
		f.s.handleBotsGet(w, r)
		var entry botEntryView
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &entry) != nil || entry.Editable != tc.edit || entry.SourceReadable != tc.read {
			t.Fatalf("registry projection for %s: %d %s", id.UserID, w.Code, w.Body.String())
		}
	}
	for _, id := range []auth.Identity{owner, f.viewer} {
		setup, w := f.setup(t, id, "reviewer")
		if w.Code != 200 || setup.Viewer.CanEditBots != (id.UserID == owner.UserID) {
			t.Fatalf("setup projection for %s: %d", id.UserID, w.Code)
		}
		config, code, _ := workspaceConfigGet(t, f, id, "target=one")
		if code != 200 || !config.DefaultsVisible {
			t.Fatalf("source reader defaults for %s: %d", id.UserID, code)
		}
		// Bot ownership/source sharing does not confer authority over the
		// repository installation added by the concurrent workspace editor.
		if config.CanManage || config.Edit != nil {
			t.Fatalf("source reader %s received installation edit authority", id.UserID)
		}
		proposal := workspaceEditProposal{Expected: editable.Edit.Expected}
		if preview := workspacePreview(t, f, id, "one", proposal); preview.Code != 403 {
			t.Fatalf("source reader %s previewed installation edits: %d", id.UserID, preview.Code)
		}
	}
	// Revoking the grant must change both the source response and the UI fact.
	_, err = f.s.botSources.UpdateAccess(ctx, bs.ID, bs.Version, authz.Access{OwnerID: owner.UserID}, owner.UserID)
	if err != nil {
		t.Fatal(err)
	}
	config, code, body := workspaceConfigGet(t, f, f.viewer, "target=one")
	if code != 200 || config.DefaultsVisible || strings.Contains(body, "private-source-value") {
		t.Fatalf("revoked source grant retained defaults: %d", code)
	}
}

func TestBotObjectListHonorsAnOffLadderGrant(t *testing.T) {
	s, owner, _ := newBotSourceTestServer(t)
	ctx := store.WithTenant(t.Context(), "t1")
	reader := seedTeamMember(t, s, ctx, "scoped-reader", identity.RoleConfigCurator)
	for _, slug := range []string{"shared", "unshared"} {
		bs, err := s.botSources.Create(ctx, botsource.BotSource{TenantID: "t1", Slug: slug, CreatedBy: owner.UserID, Files: map[string]string{botsource.MainBotFile: testBotMain}})
		if err != nil {
			t.Fatal(err)
		}
		if slug == "shared" {
			_, err = s.botSources.UpdateAccess(ctx, bs.ID, bs.Version, authz.Access{OwnerID: owner.UserID, Grants: []authz.Grant{{UserID: reader.UserID, Actions: []authz.Action{authz.BotUpdate}}}}, owner.UserID)
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	r := httptest.NewRequest("GET", "/api/teams/t1/bot-sources", nil).WithContext(auth.WithIdentity(ctx, reader))
	r.SetPathValue("id", "t1")
	w := httptest.NewRecorder()
	s.handleListBotSources(w, r)
	var out botSourceListView
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &out) != nil || len(out.BotSources) != 1 || out.BotSources[0].Slug != "shared" {
		t.Fatalf("scoped listing: %d %s", w.Code, w.Body.String())
	}
	if out.BotSources[0].Files != nil || len(out.BotSources[0].Access.Grants) != 0 {
		t.Fatal("metadata listing disclosed files or grants")
	}
}
