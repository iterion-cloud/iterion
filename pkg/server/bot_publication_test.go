package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"mime/multipart"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/botsource"
	"github.com/iterion-cloud/iterion/pkg/bundle"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/store"
)

const botPath = "/api/teams/tx/bot-sources/"

func configureBotEditors(f *policyFixture) {
	f.Helper()
	st := botsource.NewMemoryStore()
	for _, s := range []*Server{f.a, f.b} {
		s.botSources = st
		s.platformBots = s.newPlatformBotsResolver()
		s.cfg.Mode = "cloud"
		s.cfg.Bots.Paths = []string{catalogWithCredBot(f.T)}
		s.registerBotSourceRoutes()
		s.registerAdminBotRoutes()
		s.mux.HandleFunc("POST /api/v1/bots", s.handleBotCreate)
		s.mux.HandleFunc("POST /api/v1/assistant/authoring/commit", s.handleAuthoringCommit)
		s.authSvc.SetStepUpObserver(func() (time.Time, time.Time, bool) { return f.claim, f.armed, f.known })
	}
	seedTeamGrant(f.T, f.a, f.member.User.ID, "tx", identity.RoleConfigEditor)
}

func botFixtureRow(t *testing.T, s *Server, tenant, slug string, files map[string]string) botsource.BotSource {
	t.Helper()
	row, err := s.botSources.Create(store.WithTenant(t.Context(), tenant), botsource.BotSource{TenantID: tenant, Slug: slug, Files: files})
	if err != nil {
		t.Fatalf("cannot create test bot (%T)", err)
	}
	return row
}

func botPayload(t *testing.T, input any) string {
	t.Helper()
	b, err := json.Marshal(input)
	if err != nil {
		t.Fatal("encoding bot payload")
	}
	return string(b)
}

// Use the actual route, editor grant and destination. The same full
// session may still edit text when it owes a new proof for credentials.
func TestBotPublicationActions(t *testing.T) {
	policyWitness(t, "Delta", func(f *policyFixture) {
		configureBotEditors(f)
		f.put(policyX, `{"categories":{"credentials":{"max_age_seconds":1}}}`)
		f.arm()
		base := credBundle(credBotMain, credBotManifest)
		routed := credBundle(credBotMain, credBotManifest+"routing:\n  strict: true\n")
		bs := botFixtureRow(f.T, f.a, "tx", "source", base)
		botFixtureRow(f.T, f.a, botsource.PlatformTenantID, "source", routed)
		botFixtureRow(f.T, f.a, botsource.PlatformTenantID, "shadow", routed)
		access := f.member.AccessToken
		time.Sleep(5*time.Minute + time.Second)
		view := policyResult[botSourceView](f.T, f.do(f.a, access, "PUT", botPath+"source", putBundleBody(f.T, bs, credBundle(strings.Replace(credBotMain, "review.", "check.", 1), credBotManifest)), 200))
		if view.Version != 2 || view.ID != bs.ID {
			f.Fatal("content edit lost its row")
		}
		bs = view.BotSource
		check := func(method, path, body string, headers ...string) {
			f.Helper()
			denied := f.do(f.b, access, method, path, body, 403, headers...)
			reply := policyResult[stepUpResponse](f.T, denied)
			if reply.ErrorCode != "step_up_required" || reply.Scope != mfa.ScopeForTeam("ox", "tx") || reply.Category != mfa.Credentials || reply.Challenge == nil {
				f.Fatalf("wrong bot credential challenge for %s", path)
			}
		}
		check("PUT", botPath+"source", putBundleBody(f.T, bs, routed))
		file := botSourceFilePutReq{Version: bs.Version, ID: bs.ID, Content: routed[bundle.ManifestFile], StoredSHA256: contentSHA256(credBotManifest)}
		check("PUT", botPath+"source/files/"+bundle.ManifestFile, botPayload(f.T, file))
		check("DELETE", botPath+"source/files/"+bundle.ManifestFile, "")
		check("DELETE", botPath+"source", "")
		check("PUT", botPath+"new", putBundleBody(f.T, botsource.BotSource{}, routed))
		check("PUT", botPath+"shadow", putBundleBody(f.T, botsource.BotSource{}, map[string]string{botsource.MainBotFile: credBotMain}))
		check("POST", botPath+"copied/fork", `{"from":"catbot"}`)
		// The scaffold uses the active tenant, which the scope header can
		// select only with a membership on the team role ladder.
		seedTeamGrant(f.T, f.a, f.member.User.ID, "tx", identity.RoleAdmin)
		check("POST", "/api/v1/bots", `{"slug":"scaffold","instructions":"Review.","model":"openai/gpt-5.5"}`, tenantScopeHeader, "tx")
		author := authoringChangeRequest{EditorPath: "botsource://tx/source/main.bot", Version: bs.Version,
			Changes: []authoringFileChange{{Scope: bundle.AuthoringScopeBundle, Path: botsource.MainBotFile, ExpectedSHA256: contentSHA256(bs.Files[botsource.MainBotFile]),
				Replacements: []authoringReplacement{{Before: bs.Files[botsource.MainBotFile], After: withAgentLine("  model: \"openai/gpt-5.5\"\n")}}}}}
		check("POST", "/api/v1/assistant/authoring/commit", botPayload(f.T, author))
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		part, err := mw.CreateFormFile("file", "copy.botz")
		if err != nil {
			f.Fatal("missing archive part")
		}
		_, err = part.Write(zipArchive(f.T, map[string][]byte{botsource.MainBotFile: []byte(credBotMain), bundle.ManifestFile: []byte(credBotManifest)}))
		if err != nil || mw.Close() != nil {
			f.Fatal("archive encoding failed")
		}
		check("POST", botPath+"archive/import", body.String(), "Content-Type", mw.FormDataContentType())
		rows, err := f.a.botSources.ListByTenant(store.WithTenant(f.Context(), "tx"), "tx")
		if err != nil || len(rows) != 1 || rows[0].ID != bs.ID || rows[0].Version != 2 {
			f.Fatal("refusal changed the publication")
		}
		fresh, err := f.a.authSvc.Login(f.Context(), policyMemberEmail, fixturePassword, "ua", "ip")
		if err != nil {
			f.Fatal("cannot obtain fresh control")
		}
		f.do(f.b, fresh.AccessToken, "POST", "/api/v1/assistant/authoring/commit", botPayload(f.T, author), 200)
		row, err := f.a.botSources.Get(store.WithTenant(f.Context(), "tx"), bs.ID)
		if err != nil || row.Version != 3 || !strings.Contains(row.Files[botsource.MainBotFile], "gpt-5.5") {
			f.Fatal("assistant change absent")
		}
	})
	policyWitness(t, "Spellings", func(f *policyFixture) {
		configureBotEditors(f)
		f.put(policyX, `{"categories":{"credentials":{"max_age_seconds":1}}}`)
		f.arm()
		base := credBundle(credBotMain, credBotManifest)
		routed := credBundle(credBotMain, credBotManifest+"routing:\n  strict: true\n")
		botFixtureRow(f.T, f.a, "tx", "team-name", base)
		botFixtureRow(f.T, f.a, "tx", "team_name", routed)
		botFixtureRow(f.T, f.a, "tx", "platform-name", base)
		botFixtureRow(f.T, f.a, botsource.PlatformTenantID, "platform-name", base)
		botFixtureRow(f.T, f.a, botsource.PlatformTenantID, "platform_name", routed)
		botFixtureRow(f.T, f.a, "tx", "unchanged-name", base)
		botFixtureRow(f.T, f.a, "tx", "unchanged_name", base)
		time.Sleep(5*time.Minute + time.Second)
		access := f.member.AccessToken
		for _, path := range []string{"team-name", "platform-name"} {
			reply := policyResult[stepUpResponse](f.T, f.do(f.b, access, "DELETE", botPath+path, "", 403))
			if reply.ErrorCode != "step_up_required" || reply.Category != mfa.Credentials {
				f.Fatal("missed credentials on alternate spelling")
			}
		}
		f.do(f.b, access, "DELETE", botPath+"unchanged-name", "", 200)
	})
	policyWitness(t, "Replay", func(f *policyFixture) {
		configureBotEditors(f)
		f.arm()
		access := f.member.AccessToken
		path := botPath + "queued"
		del := func(method, body string) {
			f.Helper()
			w := f.do(f.a, access, method, path, body, 200)
			act := w.Header().Get("Idempotency-Key")
			if act == "" {
				f.Fatal("missing act")
			}
			again := f.do(f.b, access, method, path, body, 200, "Idempotency-Key", act)
			done := policyResult[map[string]any](f.T, again)
			if len(done) != 2 || done["done"] != true || done["act_id"] != act {
				f.Fatal("replay disclosed bot content")
			}
			f.do(f.b, access, method, path+"-other", body, 422, "Idempotency-Key", act)
			if method == "PUT" {
				other := strings.Replace(body, "review.", "review twice.", 1)
				if other == body {
					f.Fatal("fixture had no distinct update")
				}
				f.do(f.b, access, method, path, other, 422, "Idempotency-Key", act)
			}
		}
		del("PUT", putBundleBody(f.T, botsource.BotSource{}, credBundle(credBotMain, credBotManifest)))
		ctx := store.WithTenant(f.Context(), "tx")
		bs, err := f.a.botSources.GetBySlug(ctx, "tx", "queued")
		if err != nil || bs.Version != 1 {
			f.Fatal("creation repeated")
		}
		del("PUT", putBundleBody(f.T, bs, credBundle(credBotMain, credBotManifest+"routing:\n  strict: true\n")))
		bs, err = f.b.botSources.GetBySlug(ctx, "tx", "queued")
		if err != nil || bs.Version != 2 {
			f.Fatal("update repeated")
		}
		del("DELETE", "")
		if _, err = f.a.botSources.Get(ctx, bs.ID); !errors.Is(err, botsource.ErrNotFound) {
			f.Fatal("removal absent")
		}
	})
	policyWitness(t, "Platform", func(f *policyFixture) {
		configureBotEditors(f)
		f.put(policyPlatform, `{"roles":{"super_admin":{"required":false}},"categories":{"platform":{"max_age_seconds":300}}}`)
		seedOrg(f.T, f.b, "o3", "third")
		seedTeamInOrg(f.T, f.b, "t3", "o3")
		f.arm()
		time.Sleep(5*time.Minute + time.Second)
		body := putBundleBody(f.T, botsource.BotSource{}, map[string]string{botsource.MainBotFile: testBotMain})
		access := f.admin.AccessToken
		f.do(f.a, access, "PUT", botPath+"editor", body, 200)
		for _, path := range []string{"/api/teams/t3/bot-sources/editor", "/api/admin/bots/editor"} {
			w := f.do(f.b, access, "PUT", path, body, 403)
			reply := policyResult[stepUpResponse](f.T, w)
			if reply.Scope != mfa.PlatformScope() || reply.Category != mfa.Platform || reply.Challenge == nil {
				f.Fatal("ordinary override escaped platform step-up")
			}
		}
	})
}
