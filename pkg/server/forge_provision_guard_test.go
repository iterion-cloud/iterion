package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/cloudsched"
	"github.com/iterion-cloud/iterion/pkg/connection"
	"github.com/iterion-cloud/iterion/pkg/dispatcher/native"
	"github.com/iterion-cloud/iterion/pkg/forge"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/trigger"
	"github.com/iterion-cloud/iterion/pkg/webhooks"
)

const provisionPath = "/api/teams/tx/forge/repo-bots"
const provisionBody = `{"connection_id":"c","repo":"group/api","bot_ids":["review-pr"]}`

type provisionFixture struct {
	*policyFixture
	scenario string
	trace    []string
	at       func(string)
	delivery string
}

func (q *provisionFixture) calls(name string) int {
	n := 0
	for _, s := range q.trace {
		if s == name {
			n++
		}
	}
	return n
}

// Drive the real GitLab client. Only record method names and counters.
func (q *provisionFixture) roundTrip(r *http.Request) (*http.Response, error) {
	if r.Body != nil {
		defer r.Body.Close()
	}
	if r.URL.Host != "gitlab.example.test" || credentialtx.InTransaction(r.Context()) {
		q.Fatal("unexpected external call")
	}
	var op string
	body := "{}"
	status := http.StatusOK
	switch r.Method + " " + r.URL.Path {
	case "POST /api/v4/projects/group/api/access_tokens":
		op = "mint"
		status = 201
		body = `{"id":58,"user_id":575,"name":"iterion-bot","token":"synthetic","scopes":["api"],"access_level":30,"expires_at":"2031-02-02"}`
	case "GET /api/v4/user":
		op = "identity"
		body = `{"id":575,"username":"project_194_bot_test","bot":true}`
	case "GET /api/v4/projects/group/api/hooks":
		op = "probe"
		body = "[]"
		if q.delivery != "" {
			response, _ := json.Marshal([]any{map[string]any{"id": 9, "url": q.delivery}})
			body = string(response)
		}
	case "POST /api/v4/projects/group/api/hooks":
		op = "create"
		if q.scenario == "lostReply" {
			var hook struct{ URL string }
			if json.NewDecoder(r.Body).Decode(&hook) != nil || hook.URL == "" {
				q.Fatal("missing hook target")
			}
			q.delivery = hook.URL
			status = 503
		}
		body = `{"id":9}`
	case "PUT /api/v4/projects/group/api/hooks/9":
		op = "update"
		var native struct {
			Issues bool `json:"issues_events"`
		}
		if json.NewDecoder(r.Body).Decode(&native) != nil {
			q.Fatal("hook payload")
		}
		if !native.Issues {
			op = "restore"
		}
		body = `{"id":9}`
	case "DELETE /api/v4/projects/group/api/hooks/9":
		op = "delete"
	case "DELETE /api/v4/projects/group/api/access_tokens/58", "DELETE /api/v4/personal_access_tokens/self":
		op = "revoke"
	case "PUT /api/v4/user/avatar":
		op = "avatar"
		if q.scenario == "unknown" {
			status = 503
		}
	default:
		return nil, errors.New("unexpected synthetic forge request")
	}
	q.trace = append(q.trace, op)
	if q.at != nil {
		q.at(op)
	}
	return &http.Response{Request: r, StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
}

func (q *provisionFixture) seed(db *mongo.Database, project bool) {
	q.Helper()
	ctx := q.Context()
	seedTeamGrant(q.T, q.a, q.member.User.ID, "tx", identity.RoleAdmin)
	a, b := q.a, q.b
	var schedules cloudsched.Store = cloudsched.NewMemoryStore()
	var subs trigger.SubscriptionStore = trigger.NewMemorySubscriptionStore()
	a.webhookConfigs = webhooks.NewMemoryConfigStore()
	a.forgeIntegrations = forge.NewMemoryRepoIntegrationStore()
	a.provisionApprovals = forge.NewMemoryProvisionApprovalStore()
	a.forgeConnections = connection.NewMemoryForgeStore()
	a.genericSecrets = secrets.NewMemoryGenericSecretStore()
	a.botBindings = secrets.NewMemoryBotSecretBindingStore()
	if db != nil {
		schedules = cloudsched.NewMongoStore(db)
		subs = trigger.NewMongoSubscriptionStore(db)
		a.webhookConfigs = webhooks.NewMongoStores(db).Configs
		a.forgeIntegrations = forge.NewMongoRepoIntegrationStore(db)
		a.provisionApprovals = forge.NewMongoProvisionApprovalStore(db)
		a.forgeConnections = connection.NewMongoForgeStore(db)
		a.genericSecrets = secrets.NewMongoGenericSecretStore(db)
		a.botBindings = secrets.NewMongoBotSecretBindingStore(db)
		if webhooks.EnsureSchema(ctx, db) != nil || cloudsched.EnsureSchema(ctx, db) != nil {
			q.Fatal("schema setup")
		}
		for _, st := range []any{subs, a.forgeIntegrations, a.provisionApprovals, a.forgeConnections, a.genericSecrets, a.botBindings} {
			if err := st.(interface{ EnsureSchema(context.Context) error }).EnsureSchema(ctx); err != nil {
				q.Fatal("participant schema setup")
			}
		}
	}
	b.forgeIntegrations, b.forgeConnections, b.provisionApprovals = a.forgeIntegrations, a.forgeConnections, a.provisionApprovals
	b.webhookConfigs, b.genericSecrets, b.botBindings = a.webhookConfigs, a.genericSecrets, a.botBindings
	for _, s := range []*Server{a, b} {
		s.forgeOrchestrator = &forge.Orchestrator{
			Connections: s.forgeConnections, Integrations: s.forgeIntegrations, Webhooks: s.webhookConfigs,
			Secrets: s.pinSweepingSecrets(), Bindings: s.botBindings, Sealer: s.sealer, Bots: testForgeBotLookup,
			AdminFor: s.forgeAdminFor, AdminForToken: s.forgeAdminForToken, ApproveTeamTokenMint: s.approveTeamTokenMint,
			BotAvatar: []byte("synthetic"), Schedules: schedules, Subscriptions: s.forgeSubscriptionProjector(subs),
			PublicURL: "https://iterion.example.test",
		}
		s.cfg.CloudBoardFor = func(string) native.BoardStore { q.Fatal("unexpected board access"); return nil }
		s.registerBoardForgeRoutes()
		s.registerForgeRoutes()
		s.registerForgeApprovalRoutes()
		s.registerForgeRoutingRoutes()
		s.registerForgeProvisioningRoutes()
		s.forgeHTTPClient().Transport = roundTripFunc(q.roundTrip)
	}
	sealed, err := connection.SealForgeOAuthTokens(a.sealer, "c", "synthetic", "fixture", time.Now().Add(time.Hour))
	if err != nil {
		q.Fatal("connection fixture")
	}
	c := forge.Connection{ID: "c", TenantID: "tx", Provider: forge.ProviderGitLab, Kind: forge.KindOAuthApp,
		ForgeBaseURL: "https://gitlab.example.test", AccountLogin: "alice", Status: forge.StatusActive, SealedPayload: sealed, CreatedAt: time.Now()}
	if project {
		c.BotIdentity = connection.BotIdentityProjectToken
	}
	if err := a.forgeConnections.Create(ctx, c); err != nil {
		q.Fatal("create connection")
	}
}

func (q *provisionFixture) call(s *Server, access, method, path, body string, key ...string) *httptest.ResponseRecorder {
	q.Helper()
	r := httptest.NewRequestWithContext(q.Context(), method, path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+access)
	if len(key) > 0 {
		r.Header.Set("Idempotency-Key", key[0])
	}
	w := httptest.NewRecorder()
	s.authMiddleware(s.mux).ServeHTTP(w, r)
	return w
}
func (q *provisionFixture) active() (forge.RepoIntegration, error) {
	return q.b.forgeIntegrations.GetByConnRepo(store.WithTenant(q.Context(), "tx"), "tx", "c", "group/api")
}

func (q *provisionFixture) signOut(uid string) {
	q.Helper()
	if err := q.b.authSvc.RevokeUserSessions(q.Context(), uid); err != nil {
		q.Fatal("revoke")
	}
}

// The store first stages the write, then rejects the transaction. This
// catches a participant that did not join the standing transaction.
type refuseProvision struct {
	forge.RepoIntegrationStore
	reserve bool
	refused bool
}

func (s *refuseProvision) Create(ctx context.Context, ri forge.RepoIntegration) error {
	if err := s.RepoIntegrationStore.Create(ctx, ri); err != nil {
		return err
	}
	if s.reserve {
		s.refused = true
		return forge.ErrIntegrationConflict
	}
	return nil
}

func (s *refuseProvision) Update(ctx context.Context, ri forge.RepoIntegration) error {
	if err := s.RepoIntegrationStore.Update(ctx, ri); err != nil {
		return err
	}
	if !s.reserve && !ri.ProvisionPending && ri.WebhookID != "" {
		s.refused = true
		return forge.ErrIntegrationConflict
	}
	return nil
}

// A second service can activate a different epoch once cleanup commits
// and before the original disconnect commits its connection deletion.
type replaceRetirement struct {
	forge.RepoIntegrationStore
	replace func()
}

func (s replaceRetirement) Update(ctx context.Context, ri forge.RepoIntegration) error {
	if err := s.RepoIntegrationStore.Update(ctx, ri); err != nil {
		return err
	}
	if ri.Retired && ri.RetireCleanupComplete {
		s.replace()
	}
	return nil
}

func (q *provisionFixture) run(db *mongo.Database) {
	project := strings.HasPrefix(q.scenario, "avatar") || q.scenario == "unknown" || q.scenario == "mint" || q.scenario == "identity" || q.scenario == "beforePublish" || q.scenario == "approveBot" || q.scenario == "rollbackBot"
	q.seed(db, project)
	ctx := store.WithTenant(q.Context(), "tx")
	access := q.member.AccessToken
	enable := func() *httptest.ResponseRecorder { return q.call(q.a, access, "POST", provisionPath, provisionBody) }
	revoke := func(op string) {
		if op == q.scenario {
			q.signOut(q.member.User.ID)
		}
	}
	switch q.scenario {
	case "rollbackReserve", "rollbackActivation", "rollbackBot":
		failing := &refuseProvision{RepoIntegrationStore: q.a.forgeIntegrations, reserve: q.scenario == "rollbackReserve"}
		q.a.forgeOrchestrator.Integrations = failing
		w := enable()
		if !failing.refused || w.Code < 400 {
			q.Fatalf("missing rollback, status %d", w.Code)
		}
		if _, err := q.active(); !errors.Is(err, forge.ErrIntegrationNotFound) {
			q.Fatal("escaped integration write")
		}
		bindings, err := q.b.botBindings.ListByTenantBot(ctx, "tx", "review-pr")
		if err != nil || len(bindings) != 0 {
			q.Fatal("escaped binding")
		}
		if failing.reserve {
			_, e := q.b.forgeIntegrations.GetProvisionByConnRepo(ctx, "tx", "c", "group/api")
			c, e2 := q.b.forgeConnections.Get(ctx, "tx", "c")
			if !errors.Is(e, forge.ErrIntegrationNotFound) || e2 != nil || c.ManagedSecretID != "" || len(q.trace) != 0 {
				q.Fatal("escaped reservation")
			}
		} else if q.calls("create") != 1 || q.calls("delete") != 1 {
			q.Fatal("hook left behind")
		}
		if project && (q.calls("avatar") != 0 || q.calls("revoke") != 1) {
			q.Fatal("bot published after abort")
		}
		if failing.reserve || project {
			rows, e := q.b.genericSecrets.ListByTeam(ctx, "tx", q.member.User.ID)
			if e != nil || len(rows) != 0 {
				q.Fatal("escaped secret")
			}
		}
	case "mint", "identity", "probe", "create", "beforePublish", "moved", "lostReply", "approvalRequired":
		q.at = func(op string) {
			revoke(op)
			if op == "create" && q.scenario == "approvalRequired" {
				require := true
				if _, err := q.b.authStore().PatchOrg(ctx, "ox", identity.OrgPatch{RequireProvisionApproval: &require}); err != nil {
					q.Fatal("approval setup")
				}
			}
			if op == "create" && (q.scenario == "beforePublish" || q.scenario == "lostReply") {
				q.signOut(q.member.User.ID)
			}
			if op == "create" && q.scenario == "moved" {
				c, e := q.b.forgeConnections.Get(ctx, "tx", "c")
				if e != nil {
					q.Fatal("connection missing")
				}
				c.AccountLogin = "replacement"
				if q.b.forgeConnections.Update(ctx, c) != nil {
					q.Fatal("connection replacement")
				}
			}
		}
		w := enable()
		if w.Code < 400 || strings.Contains(w.Body.String(), "integration_id") {
			q.Fatalf("lost authority published status %d", w.Code)
		}
		if _, err := q.active(); !errors.Is(err, forge.ErrIntegrationNotFound) {
			q.Fatal("activated refused request")
		}
		if q.scenario == "mint" || q.scenario == "identity" || q.scenario == "probe" {
			if q.scenario == "mint" && q.calls("identity") != 0 {
				q.Fatal("used the bot after loss of standing")
			}
			if q.calls(q.scenario) != 1 || q.calls("create") != 0 {
				q.Fatal("hook dispatched after loss of standing")
			}
		} else if q.calls("create") != 1 || q.calls("delete") != 1 {
			q.Fatalf("lost hook was not compensated, status %d, events %v", w.Code, q.trace)
		}
		if project && (q.calls("revoke") != 1 || q.calls("avatar") != 0) {
			q.Fatalf("lost bot was not compensated %v", q.trace)
		}
		if bindings, err := q.b.botBindings.ListByTenantBot(ctx, "tx", "review-pr"); err != nil || len(bindings) != 0 {
			q.Fatal("published refused binding")
		}
	case "avatar", "avatarReuse", "unknown", "avatarDisabled", "avatarMoved":
		if q.scenario == "avatarDisabled" {
			q.a.forgeOrchestrator.BotAvatar = nil
		}
		q.at = func(op string) {
			if op != "avatar" {
				return
			}
			ri, err := q.active()
			if err != nil || ri.ProjectBot == nil {
				q.Fatal("avatar before publication")
			}
			revoke(op)
			if q.scenario == "avatarMoved" {
				ri.ProjectBot.UserID = "other"
				if q.b.forgeIntegrations.Update(ctx, ri) != nil {
					q.Fatal("bot replacement")
				}
			}
		}
		w := enable()
		ri, err := q.active()
		if err != nil || ri.ProjectBot == nil {
			q.Fatalf("missing bot, status %d, events %v", w.Code, q.trace)
		}
		if q.scenario == "avatarDisabled" {
			if q.calls("avatar") != 0 || w.Code != 200 {
				q.Fatal("branding opt-out")
			}
			return
		}
		if q.calls("avatar") != 1 {
			q.Fatalf("wrong avatar sends %v", q.trace)
		}
		if q.scenario == "avatarMoved" {
			if w.Code < 400 || ri.ProjectBot.UserID != "other" || ri.ProjectBot.AvatarAppliedAt != nil {
				q.Fatal("overwrote a new bot")
			}
			return
		}
		if q.scenario == "avatar" {
			if w.Code < 400 || strings.Contains(w.Body.String(), "integration_id") || ri.ProjectBot.AvatarAppliedAt == nil {
				q.Fatal("post-send authority loss disclosed a result or lost bookkeeping")
			}
			return
		}
		if w.Code != 200 || (ri.ProjectBot.AvatarAppliedAt == nil) != (q.scenario == "unknown") {
			q.Fatalf("avatar outcome %d", w.Code)
		}
		again := q.call(q.b, access, "POST", provisionPath, provisionBody, w.Header().Get("Idempotency-Key"))
		if again.Code >= 400 || strings.Contains(again.Body.String(), "integration_id") || q.calls("avatar") != 1 {
			q.Fatal("activation replay repeated its effect or disclosed its result")
		}
		changed := strings.Replace(provisionBody, "review-pr", "label-bot", 1)
		if retry := q.call(q.b, access, "POST", provisionPath, changed, w.Header().Get("Idempotency-Key")); retry.Code < 400 || q.calls("avatar") != 1 || q.calls("update") != 0 {
			q.Fatal("changed public intent accepted")
		}
		if enable().Code != 200 || q.calls("avatar") != 1 {
			q.Fatal("reuse branded an old bot")
		}
	case "approval", "approveBot", "rejected", "approveLost", "changedApproval", "reject":
		require := true
		if _, err := q.b.authStore().PatchOrg(ctx, "ox", identity.OrgPatch{RequireProvisionApproval: &require}); err != nil {
			q.Fatal("approval setup")
		}
		w := enable()
		if w.Code != 202 || len(q.trace) != 0 {
			q.Fatalf("request not parked, status %d", w.Code)
		}
		list, err := q.a.provisionApprovals.ListByOrg(ctx, "ox")
		if err != nil || len(list) != 1 {
			q.Fatal("missing request")
		}
		path := "/api/orgs/ox/provision-approvals/" + list[0].ID + "/"
		if q.scenario == "reject" {
			if q.call(q.b, q.admin.AccessToken, "POST", path+"reject", "").Code != 204 {
				q.Fatal("refusal")
			}
		} else {
			q.at = func(op string) {
				if op != "create" {
					return
				}
				switch q.scenario {
				case "rejected":
					if q.call(q.b, q.admin.AccessToken, "POST", path+"reject", "").Code != 204 {
						q.Fatal("concurrent refusal")
					}
				case "changedApproval":
					replacement := list[0]
					replacement.BotIDs = []string{"label-bot"}
					if q.b.provisionApprovals.Delete(ctx, replacement.ID) != nil || q.b.provisionApprovals.Create(ctx, replacement) != nil {
						q.Fatal("approval replacement")
					}
				case "approveLost":
					q.signOut(q.admin.User.ID)
				}
			}
			ans := q.call(q.a, q.admin.AccessToken, "POST", path+"approve", "")
			if q.scenario == "approval" || q.scenario == "approveBot" {
				if ans.Code != 200 || q.calls("create") != 1 || (q.calls("avatar") == 1) != project {
					q.Fatalf("approve status %d, events %v", ans.Code, q.trace)
				}
			} else if ans.Code < 400 || q.calls("delete") != 1 {
				q.Fatalf("approval race, status %d, events %v", ans.Code, q.trace)
			}
		}
		list, err = q.b.provisionApprovals.ListByOrg(ctx, "ox")
		if err != nil || (len(list) == 1) != (q.scenario == "approveLost" || q.scenario == "changedApproval") {
			q.Fatal("approval consumption")
		}
		if _, err := q.active(); (err == nil) != (q.scenario == "approval" || q.scenario == "approveBot") {
			q.Fatal("wrong execution of pending approval")
		}
	default:
		w := enable()
		ri, err := q.active()
		if w.Code != 200 || err != nil {
			q.Fatalf("enable status %d, events %v", w.Code, q.trace)
		}
		path := provisionPath + "/" + ri.ID
		switch q.scenario {
		case "update":
			q.at = func(op string) {
				if op == "update" {
					cfg, e := q.b.webhookConfigs.Get(ctx, ri.WebhookID)
					if e != nil || len(cfg.BotIDs) != 1 {
						q.Fatal("live config changed before publication")
					}
				}
				revoke(op)
			}
			w = q.call(q.a, access, "PATCH", path, `{"bot_ids":["review-pr","label-bot"]}`)
			current, e := q.active()
			cfg, e2 := q.a.webhookConfigs.Get(ctx, ri.WebhookID)
			if w.Code < 400 || e != nil || e2 != nil || current.ProvisionPending || len(current.BotIDs) != 1 || len(cfg.BotIDs) != 1 || q.calls("update") != 1 || q.calls("restore") != 1 || q.calls("delete") != 0 {
				q.Fatalf("update compensation status %d, events %v", w.Code, q.trace)
			}
		case "board":
			boardPath := "/api/teams/tx/forge/integrations/" + ri.ID
			const syncOn = `{"sync_issues_enabled":true}`
			w = q.call(q.a, access, "PATCH", boardPath, syncOn)
			live, err := q.active()
			if w.Code != 200 || err != nil || !live.SyncIssuesEnabled || live.Version != ri.Version+1 {
				q.Fatalf("sync toggle status %d", w.Code)
			}
			key := w.Header().Get("Idempotency-Key")
			again := q.call(q.b, access, "PATCH", boardPath, syncOn, key)
			conflict := q.call(q.b, access, "PATCH", boardPath, `{"sync_issues_enabled":false}`, key)
			still, err := q.active()
			if err != nil || again.Code >= 400 || conflict.Code < 400 || !still.SyncIssuesEnabled || still.Version != live.Version {
				q.Fatal("sync toggle replay changed the integration")
			}
		case "project":
			w = q.call(q.b, access, "PATCH", path, `{"hold_labels":["hold"]}`)
			if w.Code != 200 || q.calls("create") != 1 {
				q.Fatalf("settings status %d", w.Code)
			}
			w = q.call(q.a, access, "PUT", path+"/routing", `{"lane":"issues","mode":"legacy"}`)
			if w.Code != 200 {
				q.Fatalf("routing status %d", w.Code)
			}
			w = q.call(q.b, access, "POST", path+"/subscriptions/sync", "")
			if w.Code != 200 {
				q.Fatalf("projection status %d", w.Code)
			}
		case "disable", "disconnect", "duringCleanup", "successor", "afterCleanup":
			replaced := false
			if q.scenario == "afterCleanup" {
				q.a.forgeOrchestrator.Integrations = replaceRetirement{q.a.forgeIntegrations, func() {
					epoch, err := q.b.forgeIntegrations.GetProvision(ctx, ri.ID)
					if err != nil || !epoch.Retired || !epoch.RetireCleanupComplete {
						q.Fatal("cleanup not committed")
					}
					epoch.Retired, epoch.RetireCleanupComplete = false, false
					epoch.WebhookID, epoch.HookID = "replacement", "replacement"
					if q.b.forgeIntegrations.Update(ctx, epoch) != nil {
						q.Fatal("successor update")
					}
					replaced = true
				}}
			}
			q.at = func(op string) {
				if op != "delete" {
					return
				}
				before, e := q.b.forgeIntegrations.GetProvision(ctx, ri.ID)
				if e != nil || !before.Retired || before.RetireCleanupComplete {
					q.Fatal("remote delete before retirement")
				}
				if q.scenario == "duringCleanup" {
					q.signOut(q.member.User.ID)
				}
				if q.scenario == "successor" {
					before.Retired = false
					before.HookID = "replacement"
					if q.b.forgeIntegrations.Update(ctx, before) != nil {
						q.Fatal("new epoch")
					}
				}
			}
			if q.scenario != "disable" {
				path = "/api/teams/tx/forge/connections/c"
			}
			w = q.call(q.a, access, "DELETE", path, "")
			_, e := q.b.forgeConnections.Get(ctx, "tx", "c")
			if q.scenario == "afterCleanup" && !replaced {
				q.Fatal("missing successor")
			}
			if q.calls("delete") != 1 || errors.Is(e, forge.ErrConnectionNotFound) != (q.scenario == "disconnect") {
				q.Fatalf("unfenced delete status %d", w.Code)
			}
			if (w.Code == 204) != (q.scenario == "disable" || q.scenario == "disconnect") {
				q.Fatalf("retirement status %d", w.Code)
			}
		}
	}
}

var provisionScenarios = []string{
	"rollbackReserve", "rollbackActivation", "rollbackBot",
	"mint", "identity", "probe", "create", "lostReply", "beforePublish", "moved", "update",
	"avatar", "avatarReuse", "avatarDisabled", "avatarMoved", "unknown",
	"approval", "approveBot", "rejected", "approveLost", "changedApproval", "approvalRequired", "reject",
	"board", "project", "disable", "disconnect", "duringCleanup", "successor", "afterCleanup",
}

func TestForgeProvisionStanding(t *testing.T) {
	for _, name := range provisionScenarios {
		policyWitness(t, name, func(f *policyFixture) { q := provisionFixture{policyFixture: f, scenario: name}; q.run(nil) })
	}
}

func TestForgeProvisionStepUp(t *testing.T) {
	policyWitness(t, "stale", func(f *policyFixture) {
		q := provisionFixture{policyFixture: f}
		q.seed(nil, false)
		access := q.member.AccessToken
		q.put(policyX, `{"categories":{"credentials":{"max_age_seconds":1}}}`)
		q.arm()
		for _, s := range []*Server{q.a, q.b} {
			s.authSvc.SetStepUpObserver(func() (time.Time, time.Time, bool) { return q.claim, q.armed, q.known })
		}
		if w := q.call(q.a, access, "POST", provisionPath, provisionBody); w.Code != 200 {
			q.Fatalf("initial enable status %d", w.Code)
		}
		ri, err := q.active()
		if err != nil {
			q.Fatal("missing integration")
		}
		require := true
		if _, err := q.b.authStore().PatchOrg(q.Context(), "ox", identity.OrgPatch{RequireProvisionApproval: &require}); err != nil {
			q.Fatal("gate setup")
		}
		if w := q.call(q.a, access, "POST", provisionPath, provisionBody); w.Code != 202 {
			q.Fatalf("request status %d", w.Code)
		}
		list, err := q.b.provisionApprovals.ListByOrg(q.Context(), "ox")
		if err != nil || len(list) != 1 {
			q.Fatal("missing approval")
		}
		time.Sleep(5*time.Minute + time.Second)
		path := provisionPath + "/" + ri.ID
		approval := "/api/orgs/ox/provision-approvals/" + list[0].ID + "/"
		for _, req := range []struct {
			method, path, body string
			org                bool
		}{
			{"POST", provisionPath, provisionBody, false},
			{"PATCH", path, `{"hold_labels":["hold"]}`, false},
			{"PUT", path + "/routing", `{"lane":"issues","mode":"legacy"}`, false},
			{"POST", path + "/subscriptions/sync", "", false},
			{"PATCH", "/api/teams/tx/forge/integrations/" + ri.ID, `{"sync_issues_enabled":true}`, false},
			{"POST", approval + "approve", "", true},
			{"POST", approval + "reject", "", true},
			{"DELETE", path, "", false},
			{"DELETE", "/api/teams/tx/forge/connections/c", "", false},
		} {
			login := access
			if req.org {
				login = q.admin.AccessToken
			}
			w := q.call(q.b, login, req.method, req.path, req.body)
			if w.Code != 403 {
				q.Fatalf("outdated request returned %d, want 403", w.Code)
			}
			prompt := policyResult[stepUpResponse](q.T, w)
			if prompt.ErrorCode != "step_up_required" || prompt.Scope != mfa.ScopeForTeam("ox", "tx") || prompt.Category != mfa.Credentials {
				q.Fatal("wrong credential prompt")
			}
		}
		if ri2, e := q.active(); e != nil || ri2.Version != ri.Version || q.calls("delete") != 0 || q.calls("create") != 1 {
			q.Fatal("stale request changed the integration")
		}
	})
}

func TestMongoForgeProvisionStanding(t *testing.T) {
	uri := matrixMongoURI(t)
	for _, name := range provisionScenarios {
		t.Run(name, func(t *testing.T) {
			client, err := mongo.Connect(options.Client().ApplyURI(uri))
			if err != nil {
				t.Fatal("mongo test connection")
			}
			db := client.Database("iterion_provision_" + uuid.NewString())
			t.Cleanup(func() {
				cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				if db.Drop(cleanup) != nil || client.Disconnect(cleanup) != nil {
					t.Error("mongo test cleanup")
				}
			})
			f := mongoProvisionPods(t, db)
			q := provisionFixture{policyFixture: f, scenario: name}
			q.run(db)
		})
	}
}

func mongoProvisionPods(t *testing.T, db *mongo.Database) *policyFixture {
	t.Helper()
	ring, err := secrets.NewKeyRingSealer(map[string][]byte{"fixture": make([]byte, 32)}, "fixture")
	if err != nil {
		t.Fatal("test sealer")
	}
	signer := mustSigner(t)
	ctx := t.Context()
	pod := func() *Server {
		users, sessions := identity.NewMongoStore(db), auth.NewMongoSessionStore(db)
		factors, acts := mfa.NewMongoStore(db), auth.NewMongoCredentialActs(db, ring, steadyActBudget, 0)
		for _, ensure := range []func(context.Context) error{users.EnsureSchema, sessions.EnsureSchema, factors.EnsureSchema, acts.EnsureSchema} {
			if ensure(ctx) != nil {
				t.Fatal("profile test schema")
			}
		}
		records, e := auth.NewRecords(factors, ring, acts, auth.Backfill{DB: db, Sessions: sessions, Timeout: steadyActBudget}, mfa.Options{})
		if e != nil {
			t.Fatal("records")
		}
		svc, e := auth.NewService(auth.Config{Store: users, Sessions: sessions, Signer: signer, SignupMode: auth.SignupOpen, Records: records, RefreshTTL: time.Hour})
		if e != nil {
			t.Fatal("service")
		}
		return &Server{mux: newRecordingMux(), authSvc: svc, signer: signer, sealer: ring, logger: iterlog.Nop()}
	}
	f := &policyFixture{T: t, a: pod(), b: pod(), known: true}
	register := func(email string) auth.LoginResult {
		member, e := f.a.authSvc.Register(ctx, email, fixturePassword, "Member", "", "ua", "ip")
		if e != nil {
			t.Fatal("register")
		}
		return member
	}
	f.member = register(policyMemberEmail)
	f.admin = register(fixtureEmail)
	seedOrg(t, f.a, "ox", "org-x")
	seedTeamInOrg(t, f.a, "tx", "ox")
	seedOrgRow(t, f.a, f.member.User.ID, "ox", identity.OrgRoleMember)
	seedOrgRow(t, f.a, f.admin.User.ID, "ox", identity.OrgRoleAdmin)
	armed := time.Now().UTC().Truncate(time.Millisecond)
	observe := func() (time.Time, time.Time, bool) { return armed, armed, true }
	for _, s := range []*Server{f.a, f.b} {
		if e := s.authSvc.ArmRecords(ctx, armed, map[string]bool{}); e != nil {
			t.Fatalf("test arming failed (%T)", e)
		}
		s.authSvc.SetEnforcementObserver(observe)
		s.authSvc.SetStepUpObserver(observe)
	}
	return f
}
