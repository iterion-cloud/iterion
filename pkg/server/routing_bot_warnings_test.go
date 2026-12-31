package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/botsource"
	"github.com/iterion-cloud/iterion/pkg/llmroute"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/platformcfg"
	"github.com/iterion-cloud/iterion/pkg/store"
)

func seedRoutingFork(t *testing.T, s *Server, team, slug, name string) {
	t.Helper()
	_, err := s.botSources.Create(store.WithTenant(context.Background(), team), botsource.BotSource{
		TenantID: team, Slug: slug,
		Files: map[string]string{botsource.MainBotFile: screenProbeBot, "manifest.yaml": "name: " + name + "\nschema_version: 1\n"},
	})
	if err != nil {
		t.Fatal(err)
	}
}

// A suggestion is transient. It must neither change a selector nor turn a
// successful write into a refusal.
func routingWriteWarnings(t *testing.T, w *httptest.ResponseRecorder, status int, selector string) {
	t.Helper()
	if w.Code != status {
		t.Fatalf("write status = %d, want %d", w.Code, status)
	}
	var reply struct {
		Warnings []string `json:"warnings"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil {
		t.Fatal(err)
	}
	if len(reply.Warnings) != 1 || !strings.Contains(reply.Warnings[0], selector) ||
		!strings.Contains(reply.Warnings[0], `did you mean "review-pr"?`) {
		t.Errorf("warnings = %q, want only %q suggesting review-pr", reply.Warnings, selector)
	}
}

func TestRoutingBotTenantWrites(t *testing.T) {
	s := newOrgTestServer(t)
	s.routingPolicyStoreFor, _ = routingPolicyStores()
	seedRoutingPolicyWorld(t, s)
	s.botSources = botsource.NewMemoryStore()
	seedRoutingFork(t, s, "team1", "review-pr", "Team Review")
	seedRoutingFork(t, s, "team2", "fork", "review-pr")
	seedRoutingFork(t, s, "team1", "team-only", "team-only")
	seedRoutingFork(t, s, "team2", "org-only", "org-only")

	// team2 is a member of org1, team1 is outside it. Each sees only
	// its own bots, including the second spelling supplied by a fork.
	for _, tc := range []struct{ url, user, typo, exact, outside string }{
		{"/api/teams/team1/routing-policy", "u-teamadmin", "Review-PR", "Team Review", "Org-Only"},
		{"/api/teams/team1/routing-policy", "u-teamadmin", "review_pr", "Team Review", "Org-Only"},
		{"/api/orgs/org1/routing-policy", "u-orgadmin", "review_pr", "fork", "Team-Only"},
	} {
		body := `{"routing":{"overrides":[
			{"selector":"` + tc.typo + `/work","effort":"low"},
			{"selector":"review-pr/work","effort":"low"},
			{"selector":"` + tc.exact + `/work","effort":"low"},
			{"selector":"` + tc.outside + `/work","effort":"low"},
			{"selector":"*/work","effort":"low"}
		]}}`
		ctx := asUser(tc.user)
		routingWriteWarnings(t, putRoute(s, ctx, tc.url, body), http.StatusOK, tc.typo+"/work")
		var view routingPolicyView
		if err := json.Unmarshal(getRoute(s, ctx, tc.url).Body.Bytes(), &view); err != nil {
			t.Fatal(err)
		}
		if view.Policy == nil || len(view.Policy.Overrides) != 5 || view.Policy.Overrides[0].Selector != tc.typo+"/work" {
			t.Errorf("%s did not store the submitted cells verbatim", tc.url)
		}
	}
}

func TestRoutingBotPlatformWrite(t *testing.T) {
	st := platformcfg.NewMemoryStore[platformcfg.PlatformCredentials]()
	s := New(Config{SkipProjectRegistration: true, PlatformCredentialsSettings: st}, iterlog.New(iterlog.LevelError, nil))
	t.Cleanup(s.hub.Stop)
	seedBakedBot(t, s, "review-pr", "1.0.0")
	w := httptest.NewRecorder()
	req := httptest.NewRequest("PUT", "/api/admin/settings/platform-credentials",
		strings.NewReader(`{"routing":{"overrides":[{"selector":"review_pr/work","effort":"low"}]}}`))
	s.handleAdminPutPlatformCredentials(w, req.WithContext(superAdminCtx()))
	routingWriteWarnings(t, w, http.StatusOK, "review_pr/work")
}

// A spelling still in the listing can be shadowed at launch. Conversely
// a canonical catalog id survives a non-canonical platform spelling.
func TestRoutingBotShadowedSpellings(t *testing.T) {
	for _, tc := range []struct {
		tier, baked, stored, asked, served string
	}{
		{botsource.PlatformTenantID, "review_pr", "review-pr", "review_pr", "review-pr"},
		{botsource.PlatformTenantID, "review-pr", "review_pr", "review-pr", "review-pr"},
		{botsource.PlatformTenantID, "review_pr_pool", "review-pr_pool", "review-pr-pool", "review_pr_pool"},
		{"team1", "review-pr", "review_pr", "review-pr", "review_pr"},
	} {
		s := newOrgTestServer(t)
		s.botSources = botsource.NewMemoryStore()
		seedBakedBot(t, s, tc.baked, "1.0.0")
		seedRoutingFork(t, s, tc.tier, tc.stored, "the-override")
		s.platformBots = s.newPlatformBotsResolver()
		ctx := t.Context()
		lb, err := s.resolveBotSource(ctx, "team1", tc.asked)
		if err != nil {
			t.Fatal(err)
		}
		lb.Cleanup()
		if lb.BotID != tc.served {
			t.Fatalf("launch of %q serves %q, want %q", tc.asked, lb.BotID, tc.served)
		}
		policy := &llmroute.Policy{Overrides: []llmroute.Override{{Selector: tc.baked + "/work", Effort: "low"}}}
		got := s.routingSpellingWarnings(ctx, policy, "team", "team1")
		if tc.served == tc.baked && len(got) != 0 || tc.served != tc.baked && (len(got) != 1 || !strings.Contains(got[0], `did you mean "`+tc.served+`"?`)) {
			t.Errorf("%s serves %q for %q, got %v", tc.tier, tc.served, tc.baked, got)
		}
	}
}

func TestRoutingBotIntegrationWarning(t *testing.T) {
	policy := &llmroute.Policy{Overrides: []llmroute.Override{{Selector: "review_pr/work", Effort: "low"}}}
	bots := []llmroute.BotIdentity{{ID: "fork", Name: "review-pr"}}
	warnings := unreachedBotCellWarnings(policy, bots, []string{"host"})
	if len(warnings) != 1 || !strings.Contains(warnings[0], `did you mean "review-pr"?`) ||
		!strings.Contains(warnings[0], `unless a subbot child of "host"`) {
		t.Errorf("want one suggestion preserving the child caveat, got %q", warnings)
	}
	bots = append(bots, llmroute.BotIdentity{ID: "review_pr"})
	if got := unreachedBotCellWarnings(policy, bots, nil); len(got) != 0 {
		t.Errorf("exact match on another enabled bot warned: %q", got)
	}
}

func TestRoutingBotScheduleWrites(t *testing.T) {
	s := newScheduleTestServer(t)
	ctx := liveSuperAdminCtx(t, s)
	s.botSources = botsource.NewMemoryStore()
	seedRoutingFork(t, s, "t1", "fork", "review-pr")
	seedRoutingFork(t, s, "t1", "other-bot", "other-bot")
	const path = "/api/teams/t1/schedules"
	const create = `{"bot_id":"fork","cron":"*/5 * * * *","routing":{"overrides":[
		{"selector":"Review-PR/work","effort":"low"},{"selector":"Other-Bot/work","effort":"low"}]}}`
	w := httptest.NewRecorder()
	s.handleCreateSchedule(w, scheduleReq(ctx, "POST", path, create, "t1", ""))
	routingWriteWarnings(t, w, http.StatusCreated, "Review-PR/work")
	var row struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &row); err != nil || row.ID == "" {
		t.Fatalf("missing schedule id: %v", err)
	}
	const patch = `{"routing":{"overrides":[
		{"selector":"review_pr/work","effort":"low"},{"selector":"Other-Bot/work","effort":"low"}]}}`
	w = httptest.NewRecorder()
	s.handleUpdateSchedule(w, scheduleReq(ctx, "PATCH", path+"/"+row.ID, patch, "t1", row.ID))
	routingWriteWarnings(t, w, http.StatusOK, "review_pr/work")
}
