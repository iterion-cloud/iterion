package server

// Doors of ADR-191 slice 4 (webhooks, schedules, shares, bindings, plugin
// sources, policies): the receipt protocol of each write door and the
// standing re-read at the write. Local synthetic memory stores, two
// in-process pods. Every assertion states the behaviour ADR-191 §3/§8 and
// plan §4 require, so a defect shows as a failing assertion with the
// observed status.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/botsource"
	"github.com/iterion-cloud/iterion/pkg/cloudsched"
	"github.com/iterion-cloud/iterion/pkg/configshare"
	"github.com/iterion-cloud/iterion/pkg/forge"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
	"github.com/iterion-cloud/iterion/pkg/pluginsource"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/webhooks"
)

const (
	doorKey1 = "0123456789abcdef0123456789abcdef"
	doorKey2 = "0123456789abcdef0123456789abcdee"
	doorKey3 = "0123456789abcdef0123456789abcded"
	doorKey4 = "0123456789abcdef0123456789abcdec"
)

// doorWebhookStore wraps the memory config store so a test can run a change
// through the OTHER pod between a handler's pre-door read and its door.
type doorWebhookStore struct {
	webhooks.ConfigStore
	mu          sync.Mutex
	afterRead   func()
	inTx        func()
	afterCommit func()
	reads       int
}

func (h *doorWebhookStore) Get(ctx context.Context, id string) (webhooks.Config, error) {
	c, err := h.ConfigStore.Get(ctx, id)
	if !credentialtx.InTransaction(ctx) {
		h.mu.Lock()
		h.reads++
		hook := h.afterRead
		h.afterRead = nil
		h.mu.Unlock()
		if hook != nil {
			hook()
		}
	}
	return c, err
}

func (h *doorWebhookStore) arm(fn func()) {
	h.mu.Lock()
	h.afterRead = fn
	h.mu.Unlock()
}

type doorDoors struct {
	hooks    *doorWebhookStore
	sched    *cloudsched.MemoryStore
	plugins  *pluginsource.MemoryStore
	boards   *forge.MemoryBoardBindingStore
	shares   *configshare.MemoryStore
	bindings *secrets.MemoryBotSecretBindingStore
	owner    auth.LoginResult
	adminID  string
	memberID string
}

func doorMount(f *policyFixture) *doorDoors {
	f.Helper()
	d := &doorDoors{
		hooks:    &doorWebhookStore{ConfigStore: webhooks.NewMemoryConfigStore()},
		sched:    cloudsched.NewMemoryStore(),
		plugins:  pluginsource.NewMemoryStore(),
		boards:   forge.NewMemoryBoardBindingStore(),
		shares:   configshare.NewMemoryStore(),
		bindings: secrets.NewMemoryBotSecretBindingStore(),
	}
	d.owner = f.newOwner("ox", "tx")
	d.adminID, d.memberID = f.admin.User.ID, f.member.User.ID
	for _, s := range []*Server{f.a, f.b} {
		s.webhookConfigs = d.hooks
		s.webhookDeliveries = webhooks.NewMemoryDeliveryStore()
		s.registerWebhookRoutes()
		s.cfg.ScheduledBots = d.sched
		s.registerScheduleRoutes()
		s.pluginSources = d.plugins
		s.registerPluginSourceRoutes()
		s.boardBindings = d.boards
		s.registerBoardBindingRoutes()
		s.configShares = d.shares
		s.configShareSvc = configshare.NewService(d.shares)
		s.registerConfigShareAdminRoutes()
		s.botBindings = d.bindings
		s.registerBotBindingRoutes()
	}
	return d
}

// doorSend drives one request through the pod's real middleware chain and
// returns the recorder without judging it.
func doorSend(f *policyFixture, s *Server, access, method, path, body string, headers ...string) *httptest.ResponseRecorder {
	f.Helper()
	r := httptest.NewRequestWithContext(f.Context(), method, path, strings.NewReader(body))
	if access != "" {
		r.Header.Set("Authorization", "Bearer "+access)
	}
	for i := 0; i < len(headers); i += 2 {
		r.Header.Add(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	s.authMiddleware(s.mux).ServeHTTP(w, r)
	return w
}

func doorKey(k string) []string { return []string{"Idempotency-Key", k} }

func doorExpect(f *policyFixture, name string, w *httptest.ResponseRecorder, want int) {
	f.Helper()
	if w.Code != want {
		f.Errorf("DOOR %s: status %d, want %d; body=%q", name, w.Code, want, w.Body.String())
	}
}

func doorCode(w *httptest.ResponseRecorder) string {
	var failure struct {
		Code string `json:"error_code"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &failure)
	return failure.Code
}

func doorWebhookID(f *policyFixture, w *httptest.ResponseRecorder) string {
	f.Helper()
	var out struct {
		Config webhooks.Config `json:"config"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || out.Config.ID == "" {
		f.Fatalf("webhook create answer is not a config: %v %s", err, w.Body.String())
	}
	return out.Config.ID
}

func doorWebhooks(f *policyFixture, d *doorDoors, team string) []webhooks.Config {
	f.Helper()
	rows, err := d.hooks.ListByTenant(f.Context(), team)
	if err != nil {
		f.Fatal(err)
	}
	return rows
}

func doorSchedules(f *policyFixture, d *doorDoors, team string) []cloudsched.ScheduledBot {
	f.Helper()
	rows, err := d.sched.ListByTenant(f.Context(), team)
	if err != nil {
		f.Fatal(err)
	}
	return rows
}

// doorTeamAdmin gives the ordinary member the team's admin grant, so a door is
// exercised by a principal whose ONLY authority is that team grant.
func doorTeamAdmin(f *policyFixture) {
	f.Helper()
	seedTeamGrant(f.T, f.a, f.member.User.ID, "tx", identity.RoleAdmin)
}

// TestDoorReceipts drives the receipt protocol of the doors: a replay
// of a committed request answers only the receipt (200, done), a request
// that presents a committed id with OTHER public inputs is refused with
// 422 idempotency_key_mismatch (ADR-191 §8, W2604, W2803).
func TestDoorReceipts(t *testing.T) {
	policyWitness(t, "webhook", func(f *policyFixture) {
		d := doorMount(f)
		doorTeamAdmin(f)
		access := f.member.AccessToken
		const list = "/api/teams/tx/webhooks"
		w := doorSend(f, f.a, access, "POST", list, `{"name":"w","provider":"gitlab","bot_ids":["b"]}`, doorKey(doorKey1)...)
		doorExpect(f, "create", w, 201)
		id := doorWebhookID(f, w)
		// An identical create under the same id answers done, mints nothing.
		w = doorSend(f, f.b, access, "POST", list, `{"name":"w","provider":"gitlab","bot_ids":["b"]}`, doorKey(doorKey1)...)
		doorExpect(f, "create-replay", w, 200)
		if len(doorWebhooks(f, d, "tx")) != 1 {
			f.Error("DOOR create-replay: a second webhook exists")
		}
		// A create that differs in a public input the digest leaves out.
		w = doorSend(f, f.a, access, "POST", list, `{"name":"w","provider":"gitlab","bot_ids":["b"],"project_allowlist":["other/*"],"monthly_call_limit":1}`, doorKey(doorKey1)...)
		doorExpect(f, "create-mismatch", w, 422)
		if w.Code == 422 && doorCode(w) != "idempotency_key_mismatch" {
			f.Errorf("DOOR create-mismatch: code %q", doorCode(w))
		}
		path := list + "/" + id
		// Update: same id, another unbound public input.
		w = doorSend(f, f.a, access, "PATCH", path, `{"name":"renamed"}`, doorKey(doorKey4)...)
		doorExpect(f, "update", w, 200)
		w = doorSend(f, f.a, access, "PATCH", path, `{"name":"renamed","project_allowlist":["other/*"],"sign_mode":"hmac"}`, doorKey(doorKey4)...)
		doorExpect(f, "update-mismatch", w, 422)
		// Delete replays as a receipt, including after the row is gone.
		w = doorSend(f, f.a, access, "DELETE", path, "", doorKey(doorKey2)...)
		doorExpect(f, "delete", w, 204)
		w = doorSend(f, f.b, access, "DELETE", path, "", doorKey(doorKey2)...)
		doorExpect(f, "delete-replay", w, 200)
		if rows := doorWebhooks(f, d, "tx"); len(rows) != 0 {
			f.Errorf("DOOR delete-replay: %d rows survived the delete", len(rows))
		}
	})
	policyWitness(t, "webhook-novalue", func(f *policyFixture) {
		doorMount(f)
		doorTeamAdmin(f)
		access := f.member.AccessToken
		const list = "/api/teams/tx/webhooks"
		// No key sent: the server draws one and names it; a client that
		// lost the answer presents that id.
		w := doorSend(f, f.a, access, "POST", list, `{"name":"w","provider":"gitlab","bot_ids":["b"]}`)
		doorExpect(f, "create", w, 201)
		id := doorWebhookID(f, w)
		w = doorSend(f, f.a, access, "DELETE", list+"/"+id, "")
		doorExpect(f, "delete", w, 204)
		drawn := w.Header().Get("Idempotency-Key")
		if drawn == "" {
			f.Fatal("DOOR the delete answer names no id")
		}
		w = doorSend(f, f.b, access, "DELETE", list+"/"+id, "", doorKey(drawn)...)
		doorExpect(f, "delete-replay-drawn-id", w, 200)
		// Rotate and update of a row a committed delete removed: the retry
		// of an identical committed request is a receipt, not a 404.
		w = doorSend(f, f.a, access, "POST", list, `{"name":"w2","provider":"gitlab","bot_ids":["b"]}`, doorKey(doorKey1)...)
		doorExpect(f, "create", w, 201)
		id = doorWebhookID(f, w)
		w = doorSend(f, f.a, access, "PATCH", list+"/"+id, `{"name":"renamed"}`, doorKey(doorKey4)...)
		doorExpect(f, "update", w, 200)
		w = doorSend(f, f.a, access, "DELETE", list+"/"+id, "", doorKey(doorKey2)...)
		doorExpect(f, "delete", w, 204)
		w = doorSend(f, f.a, access, "PATCH", list+"/"+id, `{"name":"renamed"}`, doorKey(doorKey4)...)
		doorExpect(f, "update-replay-after-delete", w, 200)
	})
	policyWitness(t, "webhook-rotate", func(f *policyFixture) {
		d := doorMount(f)
		doorTeamAdmin(f)
		access := f.member.AccessToken
		const list = "/api/teams/tx/webhooks"
		w := doorSend(f, f.a, access, "POST", list, `{"name":"w","provider":"gitlab","bot_ids":["b"]}`, doorKey(doorKey1)...)
		doorExpect(f, "create", w, 201)
		id := doorWebhookID(f, w)
		// Rotate: the first answer carries the one-time token; a replay
		// carries the receipt alone and never a second rotation.
		w = doorSend(f, f.a, access, "POST", list+"/"+id+"/rotate", "", doorKey(doorKey3)...)
		doorExpect(f, "rotate", w, 200)
		before := doorWebhooks(f, d, "tx")[0]
		w = doorSend(f, f.b, access, "POST", list+"/"+id+"/rotate", "", doorKey(doorKey3)...)
		doorExpect(f, "rotate-replay", w, 200)
		if strings.Contains(w.Body.String(), `"token"`) {
			f.Error("DOOR rotate-replay: the replay answered a token")
		}
		if after := doorWebhooks(f, d, "tx")[0]; after.TokenHash != before.TokenHash || after.Version != before.Version {
			f.Error("DOOR rotate-replay: the replay rotated the token")
		}
	})
	policyWitness(t, "plugin-source", func(f *policyFixture) {
		d := doorMount(f)
		doorTeamAdmin(f)
		access := f.member.AccessToken
		const list = "/api/teams/tx/plugin-sources"
		w := doorSend(f, f.a, access, "POST", list, `{"name":"p","git_url":"https://github.com/o/r","ref":"main"}`, doorKey(doorKey1)...)
		doorExpect(f, "create", w, 200)
		rows, err := d.plugins.ListByTenant(f.Context(), "tx")
		if err != nil || len(rows) != 1 {
			f.Fatalf("plugin source not stored: %v %d %s", err, len(rows), w.Body.String())
		}
		w = doorSend(f, f.a, access, "DELETE", list+"/"+rows[0].ID, "", doorKey(doorKey2)...)
		doorExpect(f, "delete", w, 200)
		w = doorSend(f, f.b, access, "DELETE", list+"/"+rows[0].ID, "", doorKey(doorKey2)...)
		doorExpect(f, "delete-replay", w, 200)
	})
	policyWitness(t, "schedule", func(f *policyFixture) {
		d := doorMount(f)
		doorTeamAdmin(f)
		access := f.member.AccessToken
		const list = "/api/teams/tx/schedules"
		first := `{"bot_id":"b","cron":"*/5 * * * *"}`
		w := doorSend(f, f.a, access, "POST", list, first, doorKey(doorKey1)...)
		doorExpect(f, "create", w, 201)
		rows := doorSchedules(f, d, "tx")
		if len(rows) != 1 {
			f.Fatalf("schedule not stored: %d %s", len(rows), w.Body.String())
		}
		// Same id, same bot and cron, another pool, another pin set and
		// another launch variable: other public inputs than the first.
		other := `{"bot_id":"b","cron":"*/5 * * * *","vars":{"model":"other"},"disabled":true}`
		w = doorSend(f, f.a, access, "POST", list, other, doorKey(doorKey1)...)
		doorExpect(f, "create-mismatch", w, 422)
		path := list + "/" + rows[0].ID
		w = doorSend(f, f.a, access, "PATCH", path, `{"disabled":true}`, doorKey(doorKey4)...)
		doorExpect(f, "update", w, 200)
		w = doorSend(f, f.a, access, "PATCH", path, `{"cron":"0 * * * *"}`, doorKey(doorKey4)...)
		doorExpect(f, "update-mismatch", w, 422)
		if got := doorSchedules(f, d, "tx")[0].Cron; got != "*/5 * * * *" {
			f.Errorf("DOOR schedule update-mismatch: cron moved to %q", got)
		}
		w = doorSend(f, f.a, access, "DELETE", path, "", doorKey(doorKey2)...)
		doorExpect(f, "delete", w, 204)
		w = doorSend(f, f.b, access, "DELETE", path, "", doorKey(doorKey2)...)
		doorExpect(f, "delete-replay", w, 200)
	})
	policyWitness(t, "board-binding", func(f *policyFixture) {
		d := doorMount(f)
		doorTeamAdmin(f)
		access := f.member.AccessToken
		const path = "/api/teams/tx/board-binding"
		// No binding: the delete is refused, and nothing is acknowledged.
		w := doorSend(f, f.a, access, "DELETE", path, "", doorKey(doorKey2)...)
		doorExpect(f, "delete-absent", w, 404)
		if err := d.boards.Upsert(f.Context(), forge.BoardBinding{TenantID: "tx", Provider: forge.ProviderGitHub, ConnectionID: "c", Owner: "o", Number: 1, ProjectID: "p1"}); err != nil {
			f.Fatal(err)
		}
		// The same id after a refused answer: the refusal committed no
		// receipt, so this is the first execution of the act.
		w = doorSend(f, f.a, access, "DELETE", path, "", doorKey(doorKey2)...)
		doorExpect(f, "delete", w, 204)
		w = doorSend(f, f.b, access, "DELETE", path, "", doorKey(doorKey2)...)
		doorExpect(f, "delete-replay", w, 200)
		if err := d.boards.Upsert(f.Context(), forge.BoardBinding{TenantID: "tx", Provider: forge.ProviderGitHub, ConnectionID: "c2", Owner: "o", Number: 2, ProjectID: "p2"}); err != nil {
			f.Fatal(err)
		}
		// A later binding under another admin must survive the replay.
		w = doorSend(f, f.a, access, "DELETE", path, "", doorKey(doorKey2)...)
		doorExpect(f, "delete-replay-later-row", w, 200)
		if _, err := d.boards.GetByTenant(f.Context(), "tx"); err != nil {
			f.Errorf("DOOR delete-replay-later-row: the later binding is gone: %v", err)
		}
	})
}

// TestDoorStandingAtTheWrite changes the actor's grant or lineage through pod B
// between pod A's pre-door read and its door. The door re-reads the standing
// in its transaction and writes nothing (ADR-191 §3, The standing at the
// write; plan §4 "Read again inside each attempt on the primary").
func TestDoorStandingAtTheWrite(t *testing.T) {
	for _, act := range []string{"update", "delete"} {
		policyWitness(t, "demote/"+act, func(f *policyFixture) {
			d := doorMount(f)
			doorTeamAdmin(f)
			access := f.member.AccessToken
			const list = "/api/teams/tx/webhooks"
			w := doorSend(f, f.a, access, "POST", list, `{"name":"w","provider":"gitlab","bot_ids":["b"]}`, doorKey(doorKey1)...)
			doorExpect(f, "create", w, 201)
			id := doorWebhookID(f, w)
			path := list + "/" + id
			var status int
			if act == "update" {
				status = 403
			}
			d.hooks.arm(func() {
				f.do(f.b, d.owner.AccessToken, "PATCH", "/api/teams/tx/members/"+d.memberID, `{"role":"member"}`, 200)
			})
			method, body := "DELETE", ""
			if act == "update" {
				method, body = "PATCH", `{"name":"renamed"}`
			}
			w = doorSend(f, f.a, access, method, path, body, doorKey(doorKey2)...)
			if status == 0 {
				status = 403
			}
			doorExpect(f, act+"-after-demotion", w, status)
			rows := doorWebhooks(f, d, "tx")
			if len(rows) != 1 || act == "update" && rows[0].Name != "w" {
				f.Errorf("DOOR %s-after-demotion: the refused write landed: %+v", act, rows)
			}
			// The refused attempt left no receipt: once the grant is back,
			// the same id executes the act.
			f.do(f.b, d.owner.AccessToken, "PATCH", "/api/teams/tx/members/"+d.memberID, `{"role":"admin"}`, 200)
			w = doorSend(f, f.a, access, method, path, body, doorKey(doorKey2)...)
			if act == "update" {
				doorExpect(f, act+"-after-restore", w, 200)
				if rows = doorWebhooks(f, d, "tx"); len(rows) != 1 || rows[0].Name != "renamed" {
					f.Errorf("DOOR %s-after-restore: not applied: %+v", act, rows)
				}
			} else {
				doorExpect(f, act+"-after-restore", w, 204)
			}
		})
	}
	policyWitness(t, "logout/delete", func(f *policyFixture) {
		d := doorMount(f)
		doorTeamAdmin(f)
		access := f.member.AccessToken
		const list = "/api/teams/tx/webhooks"
		w := doorSend(f, f.a, access, "POST", list, `{"name":"w","provider":"gitlab","bot_ids":["b"]}`, doorKey(doorKey1)...)
		doorExpect(f, "create", w, 201)
		id := doorWebhookID(f, w)
		d.hooks.arm(func() {
			f.do(f.b, access, "POST", "/api/me/sessions/revoke-all", "", 204)
		})
		w = doorSend(f, f.a, access, "DELETE", list+"/"+id, "", doorKey(doorKey2)...)
		doorExpect(f, "delete-after-logout", w, 401)
		if rows := doorWebhooks(f, d, "tx"); len(rows) != 1 {
			f.Errorf("DOOR delete-after-logout: %d rows", len(rows))
		}
	})
	// A super-admin whose scoped grant moves between the read and the door
	// is not silently re-judged on the platform branch under the SAME
	// starter: that write is refused, and a new request is judged there.
	policyWitness(t, "superadmin/fallback", func(f *policyFixture) {
		d := doorMount(f)
		access := f.admin.AccessToken
		const list = "/api/teams/tx/webhooks"
		w := doorSend(f, f.a, access, "POST", list, `{"name":"w","provider":"gitlab","bot_ids":["b"]}`, doorKey(doorKey1)...)
		doorExpect(f, "create", w, 201)
		id := doorWebhookID(f, w)
		path := list + "/" + id
		d.hooks.arm(func() {
			f.do(f.b, d.owner.AccessToken, "PATCH", "/api/teams/tx/members/"+d.adminID, `{"role":"member"}`, 200)
		})
		w = doorSend(f, f.a, access, "DELETE", path, "", doorKey(doorKey2)...)
		doorExpect(f, "delete-after-demotion", w, 403)
		if rows := doorWebhooks(f, d, "tx"); len(rows) != 1 {
			f.Errorf("DOOR superadmin delete-after-demotion: %d rows", len(rows))
		}
	})
}

func (h *doorWebhookStore) Create(ctx context.Context, c webhooks.Config) error {
	if credentialtx.InTransaction(ctx) {
		h.mu.Lock()
		hook := h.inTx
		h.inTx = nil
		h.mu.Unlock()
		if hook != nil {
			hook()
		}
	}
	return h.ConfigStore.Create(ctx, c)
}

func (h *doorWebhookStore) Update(ctx context.Context, c webhooks.Config) error {
	if err := h.ConfigStore.Update(ctx, c); err != nil {
		return err
	}
	if credentialtx.InTransaction(ctx) {
		h.mu.Lock()
		hook := h.afterCommit
		h.afterCommit = nil
		h.mu.Unlock()
		if hook != nil {
			credentialtx.AfterCommit(ctx, hook)
		}
	}
	return nil
}

func (h *doorWebhookStore) armAfterCommit(fn func()) {
	h.mu.Lock()
	h.afterCommit = fn
	h.mu.Unlock()
}

func (h *doorWebhookStore) armInTx(fn func()) {
	h.mu.Lock()
	h.inTx = fn
	h.mu.Unlock()
}

// TestDoorReceiptsAcrossDoors covers the remaining door families: the config editor's
// conditional write, the two policy writers, the config share, and the
// observer becoming unavailable between admission and commit.
func TestDoorReceiptsAcrossDoors(t *testing.T) {
	policyWitness(t, "bot-binding", func(f *policyFixture) {
		d := doorMount(f)
		doorTeamAdmin(f)
		access := f.member.AccessToken
		binding := secrets.BotSecretBinding{ID: "bd1", TenantID: "tx", BotID: "b", Kind: secrets.BindingKindSecret, SecretID: "s1", SecretNameForWorkflow: "TOKEN"}
		if err := binding.Validate(); err != nil {
			f.Fatal(err)
		}
		if err := d.bindings.Create(store.WithTenant(f.Context(), "tx"), binding); err != nil {
			f.Fatal(err)
		}
		const path = "/api/teams/tx/bots/b/bindings/bd1"
		w := doorSend(f, f.a, access, "DELETE", path, "", doorKey(doorKey2)...)
		doorExpect(f, "delete", w, 204)
		w = doorSend(f, f.b, access, "DELETE", path, "", doorKey(doorKey2)...)
		doorExpect(f, "delete-replay", w, 200)
	})
	// The one-time answer of a mint is withheld when the actor's grant is
	// withdrawn after the commit and before the disclosure (ADR-191 §3:
	// check authority again before disclosing a result).
	policyWitness(t, "rotate/disclosure", func(f *policyFixture) {
		d := doorMount(f)
		doorTeamAdmin(f)
		access := f.member.AccessToken
		const list = "/api/teams/tx/webhooks"
		w := doorSend(f, f.a, access, "POST", list, `{"name":"w","provider":"gitlab","bot_ids":["b"]}`, doorKey(doorKey1)...)
		doorExpect(f, "create", w, 201)
		id := doorWebhookID(f, w)
		before := doorWebhooks(f, d, "tx")[0].TokenHash
		d.hooks.armAfterCommit(func() {
			f.do(f.b, d.owner.AccessToken, "PATCH", "/api/teams/tx/members/"+d.memberID, `{"role":"member"}`, 200)
		})
		w = doorSend(f, f.a, access, "POST", list+"/"+id+"/rotate", "", doorKey(doorKey3)...)
		doorExpect(f, "rotate-withdrawn", w, 403)
		if strings.Contains(w.Body.String(), `"token"`) || strings.Contains(w.Body.String(), "iwh_") {
			f.Error("DOOR rotate-withdrawn: the one-time token was disclosed after the grant was withdrawn")
		}
		// The rotation itself committed under the authority that admitted it.
		if after := doorWebhooks(f, d, "tx")[0].TokenHash; after == before {
			f.Error("DOOR rotate-withdrawn: expected the committed rotation")
		}
	})

	policyWitness(t, "config-editor/patch", func(f *policyFixture) {
		ctx := f.Context()
		seedOrg(f.T, f.a, "oz", "org-z")
		seedTeamInOrg(f.T, f.a, "tz", "oz")
		f.put(policyPlatform, `{"grace_seconds":3600}`)
		armStoredRoutes(f)
		shares := configshare.NewMemoryStore()
		sh := &configshare.Share{ID: "sh", TenantID: "tz", BotID: "feed", RepoURL: "https://github.com/o/r", RepoRef: "main", ConfigPath: "settings.json", Category: "a11y", Enabled: true, AllowedPaths: []string{"categories.a11y.editorial"}}
		if err := shares.Create(ctx, sh); err != nil {
			f.Fatal(err)
		}
		file := &conditionalShareFile{file: forge.FileRef{Content: []byte(`{"categories":{"a11y":{"editorial":"original"}}}`), SHA: "old"}}
		f.a.configShares = shares
		f.a.configShareSvc = configshare.NewService(shares)
		f.a.configShareFC = func(context.Context, *configshare.Share) (forge.FileClient, error) { return file, nil }
		f.a.registerConfigEditorRoutes()
		const path = "/api/teams/tz/config-editor/shares/sh/config"
		first := `{"patch":{"categories":{"a11y":{"editorial":"first"}}},"sha":"old"}`
		w := doorSend(f, f.a, f.admin.AccessToken, "PATCH", path, first, doorKey(doorKey1)...)
		doorExpect(f, "edit", w, 200)
		if file.writes != 1 {
			f.Errorf("DOOR edit: writes=%d", file.writes)
		}
		// The same id under ANOTHER patch: the patch is the public input of
		// this operation, so this is a mismatched reuse.
		w = doorSend(f, f.a, f.admin.AccessToken, "PATCH", path, `{"patch":{"categories":{"a11y":{"editorial":"SECOND"}}},"sha":"old"}`, doorKey(doorKey1)...)
		doorExpect(f, "edit-mismatch", w, 422)
		if file.writes != 1 {
			f.Errorf("DOOR edit-mismatch: the second patch reached the file (writes=%d)", file.writes)
		}
		w = doorSend(f, f.a, f.admin.AccessToken, "PATCH", path, first, doorKey(doorKey1)...)
		doorExpect(f, "edit-replay", w, 200)
	})
	policyWitness(t, "routing-policy", func(f *policyFixture) {
		doorTeamAdmin(f)
		access := f.member.AccessToken
		factory, _ := routingPolicyStores()
		for _, s := range []*Server{f.a, f.b} {
			s.routingPolicyStoreFor = factory
			s.registerRoutingPolicyRoutes()
		}
		const path = "/api/teams/tx/routing-policy"
		w := doorSend(f, f.a, access, "PUT", path, `{"routing": {"pair_order": ["claw+zai_key"]}}`, doorKey(doorKey1)...)
		doorExpect(f, "put", w, 200)
		w = doorSend(f, f.b, access, "GET", path, "")
		doorExpect(f, "get", w, 200)
		var view routingPolicyView
		if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil || view.UpdatedAt == nil {
			f.Fatalf("DOOR routing-policy: no CAS stamp in %s", w.Body.String())
		}
		// The Studio writer carries the stamp its read answered.
		stamp := view.UpdatedAt.Format(time.RFC3339Nano)
		body := fmt.Sprintf(`{"routing": {"pair_order": ["claw+zai_key","claude_code+anthropic_key"]}, "expected_updated_at": %q}`, stamp)
		w = doorSend(f, f.a, access, "PUT", path, body, doorKey(doorKey2)...)
		doorExpect(f, "put-cas", w, 200)
		// The answer was lost: the SAME request under the same id.
		w = doorSend(f, f.b, access, "PUT", path, body, doorKey(doorKey2)...)
		doorExpect(f, "put-cas-replay", w, 200)
		if w.Code != 200 && w.Code != 422 {
			f.Errorf("DOOR routing-policy put-cas-replay: %s", w.Body.String())
		}
		// Another policy under the committed id is a mismatched reuse.
		other := fmt.Sprintf(`{"routing": {"pair_order": ["claw+anthropic_key"]}, "expected_updated_at": %q}`, stamp)
		w = doorSend(f, f.a, access, "PUT", path, other, doorKey(doorKey2)...)
		doorExpect(f, "put-cas-mismatch", w, 422)
	})
	policyWitness(t, "run-policy", func(f *policyFixture) {
		doorTeamAdmin(f)
		access := f.member.AccessToken
		storeFor, _ := runPolicyStores()
		for _, s := range []*Server{f.a, f.b} {
			s.runPolicyStoreFor = storeFor
			s.registerRunPolicyRoutes()
		}
		const path = "/api/teams/tx/run-policy"
		w := doorSend(f, f.a, access, "GET", path, "")
		var view runPolicyView
		_ = json.Unmarshal(w.Body.Bytes(), &view)
		if view.UpdatedAt != nil {
			f.Fatal("DOOR run-policy: a fresh fixture already holds a policy")
		}
		const body = `{"policy":{"human_pause_warm":"30s"}}`
		w = doorSend(f, f.a, access, "PUT", path, body, doorKey(doorKey1)...)
		doorExpect(f, "put", w, 200)
		w = doorSend(f, f.b, access, "PUT", path, body, doorKey(doorKey1)...)
		doorExpect(f, "put-replay", w, 200)
		w = doorSend(f, f.a, access, "PUT", path, `{"policy":{"human_pause_warm":"60s"}}`, doorKey(doorKey1)...)
		doorExpect(f, "put-mismatch", w, 422)
	})
	policyWitness(t, "config-share", func(f *policyFixture) {
		d := doorMount(f)
		doorTeamAdmin(f)
		access := f.member.AccessToken
		const list = "/api/teams/tx/config-shares"
		first := `{"bot_id":"feed","repo_url":"https://github.com/o/r","repo_ref":"main","config_path":"settings.json","allowed_paths":["categories.a11y.editorial"],"never_expires":true}`
		w := doorSend(f, f.a, access, "POST", list, first, doorKey(doorKey1)...)
		doorExpect(f, "create", w, 201)
		if w.Code != 201 {
			f.Errorf("DOOR config-share create: %s", w.Body.String())
			return
		}
		// The same id, a bounded lifetime instead of an unbounded one: the
		// share's lifetime is a public input of its creation.
		other := `{"bot_id":"feed","repo_url":"https://github.com/o/r","repo_ref":"main","config_path":"settings.json","allowed_paths":["categories.a11y.editorial"],"expires_days":1}`
		w = doorSend(f, f.a, access, "POST", list, other, doorKey(doorKey1)...)
		doorExpect(f, "create-mismatch", w, 422)
		rows, err := d.shares.ListByTenant(f.Context(), "tx")
		if err != nil || len(rows) != 1 {
			f.Fatalf("DOOR config-share: %d rows (%v)", len(rows), err)
		}
		if !rows[0].ExpiresAt.IsZero() {
			f.Errorf("DOOR config-share: the first share is not unbounded: %v", rows[0].ExpiresAt)
		}
		w = doorSend(f, f.a, access, "DELETE", list+"/"+rows[0].ID, "", doorKey(doorKey2)...)
		doorExpect(f, "delete", w, 204)
		w = doorSend(f, f.b, access, "DELETE", list+"/"+rows[0].ID, "", doorKey(doorKey2)...)
		doorExpect(f, "delete-replay", w, 200)
	})
	policyWitness(t, "observer/unknown-inside-door", func(f *policyFixture) {
		d := doorMount(f)
		doorTeamAdmin(f)
		access := f.member.AccessToken
		const list = "/api/teams/tx/webhooks"
		fired := false
		d.hooks.armInTx(func() {
			fired = true
			f.known = false
		})
		w := doorSend(f, f.a, access, "POST", list, `{"name":"w","provider":"gitlab","bot_ids":["b"]}`, doorKey(doorKey1)...)
		f.known = true
		doorExpect(f, "create-unknown", w, 503)
		if !fired {
			f.Error("DOOR observer: the hook did not run inside the door")
		}
		if rows := doorWebhooks(f, d, "tx"); len(rows) != 0 {
			f.Errorf("DOOR observer: the write landed across an unknown observer: %+v", rows)
		}
		// No receipt was committed across the unknown state: the same id
		// executes the act once the observation is back.
		w = doorSend(f, f.a, access, "POST", list, `{"name":"w","provider":"gitlab","bot_ids":["b"]}`, doorKey(doorKey1)...)
		doorExpect(f, "create-after-known", w, 201)
	})
}

// doorDone asserts the shape of a safe replay: 200 with the receipt alone.
func doorDone(f *policyFixture, name string, w *httptest.ResponseRecorder) {
	f.Helper()
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"done":true`) {
		f.Errorf("DOOR %s: status %d body %q, want 200 with the receipt alone", name, w.Code, w.Body.String())
	}
}

func doorStamp(f *policyFixture, path string) string {
	f.Helper()
	w := doorSend(f, f.b, f.member.AccessToken, "GET", path, "")
	doorExpect(f, "get "+path, w, 200)
	var view struct {
		UpdatedAt *time.Time `json:"updated_at"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil || view.UpdatedAt == nil {
		f.Fatalf("DOOR %s: no CAS stamp in %s", path, w.Body.String())
	}
	return view.UpdatedAt.Format(time.RFC3339Nano)
}

// TestDoorReceiptOrders drives the orders a receipt must survive: a retry of a
// committed request after time passed and after another writer's edit, a
// retry under a lost grant, and a token whose row is revoked between the
// handler's read and its door.
func TestDoorReceiptOrders(t *testing.T) {
	policyWitness(t, "routing-policy/cas-replay", func(f *policyFixture) {
		doorTeamAdmin(f)
		access := f.member.AccessToken
		factory, _ := routingPolicyStores()
		for _, s := range []*Server{f.a, f.b} {
			s.routingPolicyStoreFor = factory
			s.registerRoutingPolicyRoutes()
		}
		const path = "/api/teams/tx/routing-policy"
		w := doorSend(f, f.a, access, "PUT", path, `{"routing": {"pair_order": ["claw+zai_key"]}}`, doorKey(doorKey1)...)
		doorExpect(f, "put", w, 200)
		first := doorStamp(f, path)
		time.Sleep(2 * time.Second)
		// The Studio writer carries the stamp its read answered.
		body := `{"routing": {"pair_order": ["claw+zai_key","claude_code+anthropic_key"]}, "expected_updated_at": "` + first + `"}`
		w = doorSend(f, f.a, access, "PUT", path, body, doorKey(doorKey2)...)
		doorExpect(f, "put-cas", w, 200)
		if second := doorStamp(f, path); second == first {
			f.Fatal("DOOR routing-policy: the CAS write did not move the stamp")
		}
		time.Sleep(2 * time.Second)
		// The answer was lost: the SAME request under the same id.
		w = doorSend(f, f.b, access, "PUT", path, body, doorKey(doorKey2)...)
		doorDone(f, "put-cas-replay", w)
		// Another policy under the committed id is a mismatched reuse.
		other := `{"routing": {"pair_order": ["claw+anthropic_key"]}, "expected_updated_at": "` + first + `"}`
		w = doorSend(f, f.a, access, "PUT", path, other, doorKey(doorKey2)...)
		doorExpect(f, "put-cas-mismatch", w, 422)
	})
	policyWitness(t, "run-policy/cas-replay", func(f *policyFixture) {
		doorTeamAdmin(f)
		access := f.member.AccessToken
		storeFor, _ := runPolicyStores()
		for _, s := range []*Server{f.a, f.b} {
			s.runPolicyStoreFor = storeFor
			s.registerRunPolicyRoutes()
		}
		const path = "/api/teams/tx/run-policy"
		w := doorSend(f, f.a, access, "PUT", path, `{"policy":{"human_pause_warm":"30s"}}`, doorKey(doorKey1)...)
		doorExpect(f, "put", w, 200)
		first := doorStamp(f, path)
		time.Sleep(2 * time.Second)
		body := `{"policy":{"human_pause_warm":"45s"}, "expected_updated_at": "` + first + `"}`
		w = doorSend(f, f.a, access, "PUT", path, body, doorKey(doorKey2)...)
		doorExpect(f, "put-cas", w, 200)
		time.Sleep(2 * time.Second)
		w = doorSend(f, f.b, access, "PUT", path, body, doorKey(doorKey2)...)
		doorDone(f, "put-cas-replay", w)
	})
	policyWitness(t, "webhook/update-replay-after-later-edit", func(f *policyFixture) {
		d := doorMount(f)
		doorTeamAdmin(f)
		access := f.member.AccessToken
		const list = "/api/teams/tx/webhooks"
		w := doorSend(f, f.a, access, "POST", list, `{"name":"w","provider":"gitlab","bot_ids":["b"]}`, doorKey(doorKey1)...)
		doorExpect(f, "create", w, 201)
		path := list + "/" + doorWebhookID(f, w)
		w = doorSend(f, f.a, access, "PATCH", path, `{"name":"renamed"}`, doorKey(doorKey4)...)
		doorExpect(f, "update", w, 200)
		// Another administrator edits a field the receipt's binding reads
		// from the STORED row, not from the request.
		w = doorSend(f, f.b, d.owner.AccessToken, "PATCH", path, `{"enabled":false}`, doorKey(doorKey3)...)
		doorExpect(f, "other-update", w, 200)
		// The first writer's answer was lost: the same request, same id.
		w = doorSend(f, f.a, access, "PATCH", path, `{"name":"renamed"}`, doorKey(doorKey4)...)
		doorDone(f, "update-replay", w)
		rows := doorWebhooks(f, d, "tx")
		if len(rows) != 1 || rows[0].Name != "renamed" || rows[0].Enabled {
			f.Errorf("DOOR update-replay: row is %+v", rows)
		}
	})
	policyWitness(t, "superadmin/fresh-request", func(f *policyFixture) {
		d := doorMount(f)
		access := f.admin.AccessToken
		const list = "/api/teams/tx/webhooks"
		w := doorSend(f, f.a, access, "POST", list, `{"name":"w","provider":"gitlab","bot_ids":["b"]}`, doorKey(doorKey1)...)
		doorExpect(f, "create", w, 201)
		path := list + "/" + doorWebhookID(f, w)
		d.hooks.arm(func() {
			f.do(f.b, d.owner.AccessToken, "PATCH", "/api/teams/tx/members/"+d.adminID, `{"role":"member"}`, 200)
		})
		w = doorSend(f, f.a, access, "DELETE", path, "", doorKey(doorKey2)...)
		doorExpect(f, "bound-request-refused", w, 403)
		if rows := doorWebhooks(f, d, "tx"); len(rows) != 1 {
			f.Errorf("DOOR superadmin: the refused request deleted the row")
		}
		// A NEW request is judged where the authority now is: the platform
		// branch, held dormant here, admits it without a local grant.
		w = doorSend(f, f.a, access, "DELETE", path, "", doorKey(doorKey3)...)
		doorExpect(f, "fresh-request", w, 204)
	})
	policyWitness(t, "pat/revoked-between-read-and-door", func(f *policyFixture) {
		d := doorMount(f)
		access := f.admin.AccessToken
		token := f.mint(access, "tx")
		const list = "/api/teams/tx/webhooks"
		w := doorSend(f, f.a, access, "POST", list, `{"name":"w","provider":"gitlab","bot_ids":["b"]}`, doorKey(doorKey1)...)
		doorExpect(f, "create", w, 201)
		path := list + "/" + doorWebhookID(f, w)
		d.hooks.arm(func() {
			revoked := doorSend(f, f.b, access, "DELETE", "/api/me/tokens/"+token.PAT.ID, "")
			if revoked.Code != http.StatusNoContent && revoked.Code != http.StatusOK {
				f.Errorf("DOOR pat: revocation answered %d %s", revoked.Code, revoked.Body.String())
			}
		})
		w = doorSend(f, f.a, token.Token, "DELETE", path, "", doorKey(doorKey2)...)
		// A revoked personal access token is answered 401 (authError).
		doorExpect(f, "delete-with-revoked-row", w, 401)
		if rows := doorWebhooks(f, d, "tx"); len(rows) != 1 {
			f.Errorf("DOOR pat: a revoked token deleted the row")
		}
	})
	policyWitness(t, "replay/under-a-lost-grant", func(f *policyFixture) {
		d := doorMount(f)
		doorTeamAdmin(f)
		access := f.member.AccessToken
		const list = "/api/teams/tx/webhooks"
		w := doorSend(f, f.a, access, "POST", list, `{"name":"w","provider":"gitlab","bot_ids":["b"]}`, doorKey(doorKey1)...)
		doorExpect(f, "create", w, 201)
		path := list + "/" + doorWebhookID(f, w)
		w = doorSend(f, f.a, access, "DELETE", path, "", doorKey(doorKey2)...)
		doorExpect(f, "delete", w, 204)
		f.do(f.b, d.owner.AccessToken, "PATCH", "/api/teams/tx/members/"+d.memberID, `{"role":"member"}`, 200)
		// The receipt is answered only to a caller who still stands.
		w = doorSend(f, f.a, access, "DELETE", path, "", doorKey(doorKey2)...)
		if strings.Contains(w.Body.String(), `"done":true`) {
			f.Errorf("DOOR replay-under-lost-grant: a receipt was disclosed: %d %s", w.Code, w.Body.String())
		}
		doorExpect(f, "replay-under-lost-grant", w, 403)
	})
}

// doorImport posts a .botz archive to the import route of slug through the
// pod's real middleware chain (so the request carries its act id).
func doorImport(f *policyFixture, s *Server, access, key, slug string, fields map[string]string, archive []byte) *httptest.ResponseRecorder {
	f.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, err := mw.CreateFormFile("file", slug+".botz")
	if err != nil {
		f.Fatal(err)
	}
	if _, err = part.Write(archive); err != nil {
		f.Fatal(err)
	}
	for k, v := range fields {
		if err = mw.WriteField(k, v); err != nil {
			f.Fatal(err)
		}
	}
	if err = mw.Close(); err != nil {
		f.Fatal(err)
	}
	r := httptest.NewRequestWithContext(f.Context(), "POST", "/api/teams/tx/bot-sources/"+slug+"/import", &body)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	r.Header.Set("Authorization", "Bearer "+access)
	if key != "" {
		r.Header.Set("Idempotency-Key", key)
	}
	w := httptest.NewRecorder()
	s.authMiddleware(s.mux).ServeHTTP(w, r)
	return w
}

// TestBotSourceImportReceipt checks the import's receipt: the handler
// probes the history under one operation and its write records another, so
// a retry of a committed import meets the stored row's own refusal first.
func TestBotSourceImportReceipt(t *testing.T) {
	policyWitness(t, "import", func(f *policyFixture) {
		doorTeamAdmin(f)
		access := f.member.AccessToken
		sources := botsource.NewMemoryStore()
		for _, s := range []*Server{f.a, f.b} {
			s.botSources = sources
			s.registerBotSourceRoutes()
		}
		archive := zipArchive(f.T, map[string][]byte{
			botsource.MainBotFile: []byte(testBotMain),
			"prompts/help.md":     []byte("# help\n"),
		})
		// A creation.
		w := doorImport(f, f.a, access, doorKey1, "imported", nil, archive)
		doorExpect(f, "import", w, 200)
		row, err := sources.GetBySlug(store.WithTenant(f.Context(), "tx"), "tx", "imported")
		if err != nil {
			f.Fatalf("DOOR import: not stored: %v %s", err, w.Body.String())
		}
		// The answer was lost: the same archive under the same id.
		w = doorImport(f, f.b, access, doorKey1, "imported", nil, archive)
		doorDone(f, "import-replay", w)
		if got, err := sources.GetBySlug(store.WithTenant(f.Context(), "tx"), "tx", "imported"); err != nil || got.Version != row.Version {
			f.Errorf("DOOR import-replay: the row moved: %+v %v", got, err)
		}
		// A replace pinned to the version and identity this client read.
		other := zipArchive(f.T, map[string][]byte{
			botsource.MainBotFile: []byte(testBotMain),
			"prompts/help.md":     []byte("# help again\n"),
		})
		pin := map[string]string{"replace": "true", "version": "1", "id": row.ID}
		w = doorImport(f, f.a, access, doorKey2, "imported", pin, other)
		doorExpect(f, "import-replace", w, 200)
		if got, err := sources.GetBySlug(store.WithTenant(f.Context(), "tx"), "tx", "imported"); err != nil || got.Version != 2 {
			f.Fatalf("DOOR import-replace: not replaced: %+v %v", got, err)
		}
		// The answer was lost: the identical request under the same id.
		w = doorImport(f, f.b, access, doorKey2, "imported", pin, other)
		doorDone(f, "import-replace-replay", w)
	})
}
