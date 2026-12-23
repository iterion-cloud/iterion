package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/forge"
	"github.com/iterion-cloud/iterion/pkg/webhooks"
)

func assertListedIssueTriggers(t *testing.T, s *Server, wantLabels []string, wantOnOpen bool, wantOnEnable ...string) {
	t.Helper()
	w := httptest.NewRecorder()
	s.handleListForgeRepoBots(w, forgeReq(superAdminCtx(), "GET", "/api/teams/t1/forge/repo-bots", "", "t1"))
	if w.Code != http.StatusOK {
		t.Fatalf("list: status %d", w.Code)
	}
	var list struct {
		Integrations []struct {
			Labels   []string `json:"label_allowlist"`
			OnEnable []string `json:"label_allowlist_on_enable"`
			OnOpen   bool     `json:"auto_implement_on_open"`
		} `json:"integrations"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Integrations) != 1 {
		t.Fatalf("got %d integrations, want 1", len(list.Integrations))
	}
	got := list.Integrations[0]
	if !slices.Equal(got.OnEnable, wantOnEnable) {
		t.Fatalf("listed on-enable fallback %v, want %v", got.OnEnable, wantOnEnable)
	}
	if !slices.Equal(got.Labels, wantLabels) || got.OnOpen != wantOnOpen {
		t.Fatalf("listed labels %v, on open %t; want %v, %t", got.Labels, got.OnOpen, wantLabels, wantOnOpen)
	}
}

func TestForgeRepoBots_ListsWebhookIssueTriggers(t *testing.T) {
	srv := newMockGitLab().server()
	defer srv.Close()
	s := newForgeTestServer(t)
	res := seedRoutedIntegration(t, s, srv.URL, nil)
	patch := func(body string) {
		t.Helper()
		w := httptest.NewRecorder()
		r := forgeReq(liveSuperAdminCtx(t, s), "PATCH", "/api/teams/t1/webhooks/"+res.WebhookID, body, "t1")
		r.SetPathValue("webhook_id", res.WebhookID)
		s.handleUpdateWebhook(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("patch webhook: status %d", w.Code)
		}
	}

	patch(`{"label_allowlist":["ship-it","*urgent"],"auto_implement_on_open":true}`)
	assertListedIssueTriggers(t, s, []string{"ship-it", "*urgent"}, true)
	ri, err := s.forgeIntegrations.Get(t.Context(), res.IntegrationID)
	if err != nil || len(ri.LabelAllowlist) != 0 {
		t.Fatalf("reading the webhook-only filter must leave the integration alone: %v, %v", ri.LabelAllowlist, err)
	}

	// A later webhook edit also wins over a populated integration. Clearing
	// via [] must never resurrect the integration's old value in the editor.
	if w := patchRepoBots(t, s, ri.ID, `{"label_allowlist":["old"]}`); w.Code != http.StatusOK {
		t.Fatalf("patch integration: status %d", w.Code)
	}
	patch(`{"label_allowlist":["new"]}`)
	assertListedIssueTriggers(t, s, []string{"new"}, true)
	patch(`{"label_allowlist":[],"auto_implement_on_open":false}`)
	assertListedIssueTriggers(t, s, nil, false)
}

func TestForgeRepoBots_ListsOnlyTheLinkedWebhook(t *testing.T) {
	stored := []string{"stored"}
	for _, tc := range []struct {
		name     string
		cfg      webhooks.Config
		want     []string
		open     bool
		fallback []string
	}{
		{"legacy nil filter", webhooks.Config{ID: "hook", TenantID: "t1", AutoImplementOnOpen: true}, nil, true, stored},
		{"explicit clear", webhooks.Config{ID: "hook", TenantID: "t1", LabelAllowlist: []string{}}, nil, false, nil},
		{"different hook", webhooks.Config{ID: "other", TenantID: "t1", AutoImplementOnOpen: true}, stored, false, nil},
		{"different team", webhooks.Config{ID: "hook", TenantID: "t2", AutoImplementOnOpen: true}, stored, false, nil},
		{"different installation", webhooks.Config{ID: "hook", TenantID: "t1", ProvisionIntegrationID: "other", AutoImplementOnOpen: true}, stored, false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newForgeTestServer(t)
			ri := forge.RepoIntegration{ID: "repo", TenantID: "t1", WebhookID: "hook", LabelAllowlist: stored}
			if err := s.forgeIntegrations.Create(t.Context(), ri); err != nil {
				t.Fatal(err)
			}
			if err := s.webhookConfigs.Create(t.Context(), tc.cfg); err != nil {
				t.Fatal(err)
			}
			assertListedIssueTriggers(t, s, tc.want, tc.open, tc.fallback...)
		})
	}
}

type unavailableIssueTriggerConfigs struct{ webhooks.ConfigStore }

func (unavailableIssueTriggerConfigs) ListByTenant(context.Context, string) ([]webhooks.Config, error) {
	return nil, context.DeadlineExceeded
}

func TestForgeRepoBots_FailedWebhookReadDoesNotReportAnEmptyFilter(t *testing.T) {
	s := newForgeTestServer(t)
	s.webhookConfigs = unavailableIssueTriggerConfigs{}
	if err := s.forgeIntegrations.Create(t.Context(), forge.RepoIntegration{ID: "repo", TenantID: "t1", WebhookID: "hook"}); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	s.handleListForgeRepoBots(w, forgeReq(superAdminCtx(), "GET", "/api/teams/t1/forge/repo-bots", "", "t1"))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("list with unreadable webhooks: status %d, want 503", w.Code)
	}
}

// TestForgeRepoBots_LabelAllowlistSurvivesABotSetUpdate pins the INGRESS for the
// issue-lane narrowing. The studio's Integrations tab PATCHes bot_ids and
// nothing else, which re-provisions the repo — so an allowlist that lived only
// on the webhook config was wiped by a bot toggle, and the failure is
// fail-open: every label dispatches the implementer again, with no error to
// notice. The field is operator-owned on the integration, so an absent one
// keeps the stored set and an explicit one replaces it.
func TestForgeRepoBots_LabelAllowlistSurvivesABotSetUpdate(t *testing.T) {
	gl := newMockGitLab()
	srv := gl.server()
	defer srv.Close()

	s := newForgeTestServer(t)
	ctx := superAdminCtx()

	w := httptest.NewRecorder()
	s.handleConnectForge(w, forgeReq(ctx, "POST", "/api/teams/t1/forge/connections",
		`{"provider":"gitlab","mode":"pat","forge_base_url":"`+srv.URL+`","pat":"glpat-token"}`, "t1"))
	if w.Code != http.StatusOK {
		t.Fatalf("connect: code=%d body=%s", w.Code, w.Body.String())
	}
	var connResp forgeConnectResp
	if err := json.Unmarshal(w.Body.Bytes(), &connResp); err != nil {
		t.Fatal(err)
	}

	// Enable with the narrowing: only `implement` dispatches the implementer.
	w = httptest.NewRecorder()
	s.handleEnableForgeRepoBots(w, forgeReq(ctx, "POST", "/api/teams/t1/forge/repo-bots",
		`{"connection_id":"`+connResp.Connection.ID+`","repo":"group/api","bot_ids":["review-pr"],"label_allowlist":["implement"]}`, "t1"))
	if w.Code != http.StatusOK {
		t.Fatalf("enable: code=%d body=%s", w.Code, w.Body.String())
	}
	var res forge.ProvisionResult
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	cfg, err := s.webhookConfigs.Get(context.Background(), res.WebhookID)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(cfg.LabelAllowlist, []string{"implement"}) {
		t.Fatalf("label_allowlist did not reach the webhook config: %v", cfg.LabelAllowlist)
	}

	// The studio's gesture: PATCH the bot set, saying nothing about labels.
	patch := forgeReq(ctx, "PATCH", "/api/teams/t1/forge/repo-bots/"+res.IntegrationID,
		`{"bot_ids":["review-pr"]}`, "t1")
	patch.SetPathValue("integration_id", res.IntegrationID)
	w = httptest.NewRecorder()
	s.handleUpdateForgeRepoBots(w, patch)
	if w.Code != http.StatusOK {
		t.Fatalf("update: code=%d body=%s", w.Code, w.Body.String())
	}
	cfg, err = s.webhookConfigs.Get(context.Background(), res.WebhookID)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(cfg.LabelAllowlist, []string{"implement"}) {
		t.Errorf("a bot-set update widened the issue lane back to any label: %v", cfg.LabelAllowlist)
	}

	// An explicit list replaces it — the operator still owns the field.
	patch = forgeReq(ctx, "PATCH", "/api/teams/t1/forge/repo-bots/"+res.IntegrationID,
		`{"bot_ids":["review-pr"],"label_allowlist":["ship-it"]}`, "t1")
	patch.SetPathValue("integration_id", res.IntegrationID)
	w = httptest.NewRecorder()
	s.handleUpdateForgeRepoBots(w, patch)
	if w.Code != http.StatusOK {
		t.Fatalf("update with allowlist: code=%d body=%s", w.Code, w.Body.String())
	}
	integ, err := s.forgeIntegrations.Get(context.Background(), res.IntegrationID)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(integ.LabelAllowlist, []string{"ship-it"}) {
		t.Errorf("explicit label_allowlist not applied: %v", integ.LabelAllowlist)
	}
}
