package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/botsource"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/forge"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/llmroute"
	"github.com/iterion-cloud/iterion/pkg/store"
)

func workspaceEditFixture(t *testing.T) (*botSetupFixture, workspaceConfiguration, auth.Identity) {
	t.Helper()
	f, _ := configurationFixture(t)
	ri, err := f.s.forgeIntegrations.Get(t.Context(), "one")
	if err != nil {
		t.Fatal(err)
	}
	ri.LaunchVars = mustConfig(t, f, "wh-one").OperatorLaunchVars
	if err = f.s.forgeIntegrations.Update(t.Context(), ri); err != nil {
		t.Fatal(err)
	}
	admin := auth.Identity{UserID: "workspace-admin", TeamID: "t1", Role: identity.RoleAdmin}
	out, code, body := workspaceConfigGet(t, f, admin, "target=one")
	if code != 200 || out.Edit == nil {
		t.Fatalf("edit unavailable %d: %s", code, body)
	}
	return f, out, admin
}
func workspacePreview(t *testing.T, f *botSetupFixture, id auth.Identity, target string, p workspaceEditProposal) *httptest.ResponseRecorder {
	t.Helper()
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/api/teams/t1/bots/reviewer/workspace/configuration/preview?target="+target, strings.NewReader(string(b))).WithContext(auth.WithIdentity(context.Background(), id))
	r.SetPathValue("id", "t1")
	r.SetPathValue("bot_id", "reviewer")
	w := httptest.NewRecorder()
	f.s.handleBotWorkspaceConfiguration(w, r)
	return w
}
func TestWorkspaceEdit_PreviewIsPureAndExactlyScoped(t *testing.T) {
	f, base, admin := workspaceEditFixture(t)
	before := mustConfig(t, f, "wh-one")
	req := workspaceEditProposal{Expected: base.Edit.Expected, LaunchVars: map[string]string{"mode": "proposed", "empty": ""}}
	w := workspacePreview(t, f, admin, "one", req)
	if w.Code != 200 {
		t.Fatalf("preview %d: %s", w.Code, w.Body.String())
	}
	var out workspaceConfiguration
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if !out.Preview || out.Funding == nil {
		t.Fatal("not a hypothetical funding observation")
	}
	for _, row := range out.Settings {
		if row.Name == "mode" && (row.Value == nil || *row.Value != "proposed") {
			t.Fatal("proposed override not applied")
		}
	}
	if !reflect.DeepEqual(before, mustConfig(t, f, "wh-one")) {
		t.Fatal("preview persisted webhook")
	}
	if strings.Contains(w.Body.String(), "pin-one") || strings.Contains(w.Body.String(), "NEVER-EXPOSE") {
		t.Fatal("credential metadata leaked")
	}
	for _, target := range []string{"two", "none", "all"} {
		if got := workspacePreview(t, f, admin, target, req); got.Code == 200 {
			t.Fatalf("wrong context %s admitted", target)
		}
	}
	if got := workspacePreview(t, f, f.viewer, "one", req); got.Code != 403 {
		t.Fatalf("viewer preview HTTP%d", got.Code)
	}
	if out, _, _ := workspaceConfigGet(t, f, f.viewer, "target=one"); out.Edit != nil {
		t.Fatal("viewer received edit controls")
	}
}
func TestWorkspaceEdit_RefusesStaleAndInvalidProposals(t *testing.T) {
	for _, which := range []string{"integration", "webhook", "routing"} {
		t.Run(which, func(t *testing.T) {
			f, base, admin := workspaceEditFixture(t)
			p := workspaceEditProposal{Expected: base.Edit.Expected, LaunchVars: map[string]string{"mode": "proposed"}}
			switch which {
			case "integration":
				ri, _ := f.s.forgeIntegrations.Get(t.Context(), "one")
				ri.LaunchVars = map[string]string{"mode": "newer"}
				if err := f.s.forgeIntegrations.Update(t.Context(), ri); err != nil {
					t.Fatal(err)
				}
			case "webhook":
				cfg := mustConfig(t, f, "wh-one")
				cfg.Name = "newer"
				if err := f.hooks.Update(t.Context(), cfg); err != nil {
					t.Fatal(err)
				}
			case "routing":
				p.Routing = json.RawMessage(`{"not_a_route":true}`)
			}
			got := workspacePreview(t, f, admin, "one", p)
			want := 409
			if which == "routing" {
				want = 400
			}
			if got.Code != want {
				t.Fatalf("HTTP%d want%d: %s", got.Code, want, got.Body.String())
			}
		})
	}
}
func TestWorkspaceEdit_ApprovalPreservesReviewedRevision(t *testing.T) {
	s, _, done := newApprovalTestServer(t)
	defer done()
	res := seedIntegration(t, s, firstConnID(t, s), "group/api", `,"launch_vars":{"gate_context":"baseline"}`)
	ri, _ := s.forgeIntegrations.Get(t.Context(), res.IntegrationID)
	cfg, _ := s.webhookConfigs.Get(t.Context(), res.WebhookID)
	expected := forge.ProvisionExpectation{IntegrationID: ri.ID, Version: ri.Version, WebhookID: cfg.ID, WebhookVersion: cfg.Version}
	b, _ := json.Marshal(expected)
	pending := parkUpdate(t, s, res.IntegrationID, `{"expected":`+string(b)+`,"auto_fix_on_gate_failure":true,"launch_vars":{"gate_context":"reviewed-old"}}`)
	w := httptest.NewRecorder()
	r := forgeReq(orgAdminCtx(), "PATCH", "/api/teams/t1/forge/repo-bots/"+ri.ID, `{"launch_vars":{"gate_context":"concurrent-new"}}`, "t1")
	r.SetPathValue("integration_id", ri.ID)
	s.handleUpdateForgeRepoBots(w, r)
	if w.Code != 200 {
		t.Fatalf("concurrent write %d", w.Code)
	}
	rec, err := s.provisionApprovals.Get(t.Context(), pending)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Expected == nil || *rec.Expected != expected {
		t.Fatal("approval lost expected revisions")
	}
	w = httptest.NewRecorder()
	r = forgeReq(orgAdminCtx(), "POST", "/api/orgs/o1/provision-approvals/"+pending+"/approve", "", "t1")
	r.SetPathValue("id", "o1")
	r.SetPathValue("approval_id", pending)
	s.handleApproveProvision(w, r)
	if w.Code != http.StatusConflict {
		t.Fatalf("stale approve HTTP%d: %s", w.Code, w.Body.String())
	}
	after, _ := s.forgeIntegrations.Get(t.Context(), ri.ID)
	if after.LaunchVars["gate_context"] != "concurrent-new" {
		t.Fatal("stale approval overwrote newer setting")
	}
}

func TestWorkspaceEdit_ModelRoleInventory(t *testing.T) {
	f, _ := configurationFixture(t)
	ctx := store.WithTenant(t.Context(), "t1")
	bs, err := f.s.botSources.GetBySlug(ctx, "t1", "reviewer")
	if err != nil {
		t.Fatal(err)
	}
	bs.Files[botsource.MainBotFile] = `prompt ask:
  Inspect and decide.

schema answer:
  ok: bool

agent talk:
  model: "anthropic/claude-sonnet-4-6"
  output: answer
  user: ask

judge evaluate:
  model: "anthropic/claude-sonnet-4-6"
  output: answer
  user: ask

router choose:
  mode: llm
  model: "anthropic/claude-sonnet-4-6"
  user: ask

router deterministic:
  mode: condition

supervisor watch:
  watches: [talk]
  model: "anthropic/claude-sonnet-4-6"
  system: ask

workflow main:
  entry: talk
  talk -> evaluate
  evaluate -> choose
  choose -> deterministic
  choose -> done
  deterministic -> done
`
	if _, err = f.s.botSources.Update(ctx, bs); err != nil {
		t.Fatal(err)
	}
	wf, err := f.s.compileSetupWorkflow(ctx, "t1", "reviewer")
	if err != nil {
		t.Fatal(err)
	}
	r, ok := wf.Nodes["choose"].(*ir.RouterNode)
	if !ok || r.RouterMode != ir.RouterLLM {
		t.Fatal("fixture did not compile LLM router")
	}
	admin := auth.Identity{UserID: "workspace-admin", TeamID: "t1", Role: identity.RoleAdmin}
	out, code, body := workspaceConfigGet(t, f, admin, "target=one")
	if code != 200 {
		t.Fatalf("HTTP%d: %s", code, body)
	}
	roles := map[string]bool{}
	for _, role := range out.ModelRoles {
		roles[role.Selector] = true
		sel, err := llmroute.ParseSelector(role.Selector)
		if err != nil {
			t.Fatal(err)
		}
		if sel.Bot != "reviewer" {
			t.Fatalf("cross-bot role: %+v", role)
		}
		if err := llmroute.Validate(llmroute.Policy{Overrides: []llmroute.Override{{Selector: role.Selector, Model: "anthropic/claude-sonnet-4-6"}}}); err != nil {
			t.Fatal(err)
		}
	}
	for _, want := range []string{"reviewer/talk", "reviewer/evaluate", "reviewer/choose", "reviewer/supervisor:watch"} {
		if !roles[want] {
			t.Errorf("missing LLM role %s; returned=%+v", want, out.ModelRoles)
		}
	}
	if roles["reviewer/deterministic"] {
		t.Error("non-LLM router included")
	}
	viewer, code, _ := workspaceConfigGet(t, f, f.viewer, "target=one")
	if code != 200 || len(viewer.ModelRoles) > 0 {
		t.Errorf("viewer received source roles: HTTP%d %+v", code, viewer.ModelRoles)
	}
}
