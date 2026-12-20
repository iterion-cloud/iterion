package server

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/audit"
	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/connection"
	"github.com/iterion-cloud/iterion/pkg/forge"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/secrets"
)

const forgeRepoPath = "/api/teams/tx/forge/repos"

// forgeEffectTransport answers the synthetic calls a connection, an avatar
// and a repository creation make. uncertain drops the reply of the effect.
// during runs once, at the start of a preparation call: the namespace
// lookup of GitLab, the per-call token mint of a GitHub App.
type forgeEffectTransport struct {
	creates, uploads, lookups, mints int
	bot, uncertain                   bool
	during                           func(preparation string)
}

func (x *forgeEffectTransport) prepare(name string) {
	if x.during != nil {
		hook := x.during
		x.during = nil
		hook(name)
	}
}

func (x *forgeEffectTransport) roundTrip(r *http.Request) (*http.Response, error) {
	if r.Body != nil {
		defer r.Body.Close()
	}
	if r.URL.Host != "gitlab.example.test" && r.URL.Host != "api.github.com" {
		return nil, fmt.Errorf("non-fixture destination")
	}
	var data string
	status := 200
	switch r.Method + " " + r.URL.Path {
	case "GET /api/v4/personal_access_tokens/self":
		data = fmt.Sprintf(`{"scopes":["api"],"active":true,"revoked":false,"expires_at":%q}`, time.Now().AddDate(0, 6, 0).Format("2006-01-02"))
	case "GET /api/v4/user":
		data = fmt.Sprintf(`{"id":575,"username":"group_1026_bot_aa","bot":%t,"avatar_url":""}`, x.bot)
	case "PUT /api/v4/user/avatar":
		x.uploads++
		if x.uncertain {
			return nil, fmt.Errorf("no reply")
		}
		data = `{"avatar_url":"https://gitlab.example.test/uploads/avatar.png"}`
	case "GET /api/v4/groups/team":
		x.lookups++
		x.prepare("lookup")
		data = `{"id":123}`
	case "POST /api/v4/projects":
		x.creates++
		if x.uncertain {
			return nil, fmt.Errorf("no reply")
		}
		status, data = 201, `{"id":87,"name":"one","path_with_namespace":"team/one"}`
	case "POST /app/installations/42/access_tokens":
		x.mints++
		x.prepare("mint")
		data = fmt.Sprintf(`{"token":"synthetic","expires_at":%q}`, time.Now().UTC().Add(time.Hour).Format(time.RFC3339))
	case "POST /orgs/team/repos":
		x.creates++
		status, data = 201, `{"full_name":"team/one"}`
	default:
		return nil, fmt.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
	}
	return &http.Response{Request: r, StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(data))}, nil
}

// forgeEffectAdmin makes the administrator a mere member of the team, so an
// operation by that account takes the platform override, and arms the
// account's second factor. The member owns the team.
func forgeEffectAdmin(f *policyFixture) *flowFixture {
	q := newFlowFixture(f, false, false)
	seedForgeEffectAdmin(f)
	return q
}

func seedForgeEffectAdmin(f *policyFixture) {
	seedOrgRow(f.T, f.a, f.admin.User.ID, "ox", identity.OrgRoleMember)
	seedTeamGrant(f.T, f.a, f.admin.User.ID, "tx", identity.RoleMember)
	f.admin = f.enrollAccount(f.admin, false)
}

func forgeEffectWitness(t *testing.T, run func(q *flowFixture)) {
	t.Helper()
	t.Run("memory", func(t *testing.T) {
		policyWitness(t, "case", func(f *policyFixture) { run(forgeEffectAdmin(f)) })
	})
	t.Run("mongo", func(t *testing.T) {
		q, _ := stepUpMongoForge(t, identity.RoleOwner, false)
		seedForgeEffectAdmin(q.policyFixture)
		run(q)
	})
}

// forgeEffectPost posts with an explicit request id and reports the answer.
func forgeEffectPost(q *flowFixture, s *Server, access, path, body, key string) *httptest.ResponseRecorder {
	q.Helper()
	return (&provisionFixture{policyFixture: q.policyFixture}).call(s, access, "POST", path, body, key)
}

// install points both replicas at the transport and creates a personal
// access connection owned by the team owner.
func (x *forgeEffectTransport) install(q *flowFixture) string {
	q.Helper()
	for _, s := range []*Server{q.a, q.b} {
		s.forgeHTTPClient().Transport = roundTripFunc(x.roundTrip)
		s.cfg.DisableForgeBrandAvatar = true
	}
	body := `{"provider":"gitlab","mode":"pat","forge_base_url":"` + forgeStarterBase + `","pat":"glpat-synthetic"}`
	q.do(q.a, q.member.AccessToken, "POST", forgeStarterPath, body, 200)
	rows := q.rows()
	if len(rows) != 1 {
		q.Fatal("connection not persisted")
	}
	return rows[0].ID
}

func forgeEffectKey(digit string) string { return strings.Repeat(digit, 32) }

// An act id admitted to a dispatch belongs to it. When the administrator
// is granted the team grant after an uncertain creation, the same intent
// on the team path is refused instead of creating a second repository. A
// fresh request id is a new intent under the authority held now.
func TestForgeEffectTakenActNeverTakesTeamPath(t *testing.T) {
	for _, grant := range []string{"grant row", "role request"} {
		t.Run(grant, func(t *testing.T) {
			forgeEffectWitness(t, func(q *flowFixture) {
				x := &forgeEffectTransport{uncertain: true}
				id := x.install(q)
				body := fmt.Sprintf(`{"owner":"team","name":"one","connection_id":%q}`, id)
				key := forgeEffectKey("a")
				q.do(q.a, q.admin.AccessToken, "POST", forgeRepoPath, body, http.StatusBadGateway, "Idempotency-Key", key)
				if x.creates != 1 {
					q.Fatalf("initial sends %d, want 1", x.creates)
				}
				switch grant {
				case "grant row":
					seedTeamGrant(q.T, q.b, q.admin.User.ID, "tx", identity.RoleAdmin)
				case "role request":
					q.do(q.b, q.member.AccessToken, "PATCH", "/api/teams/tx/members/"+q.admin.User.ID, `{"role":"admin"}`, 200)
				}
				res := forgeEffectPost(q, q.b, q.admin.AccessToken, forgeRepoPath, body, key)
				if res.Code != http.StatusConflict || x.creates != 1 {
					q.Fatalf("retry after the grant: status %d with %d creations, want 409 and 1", res.Code, x.creates)
				}
				x.uncertain = false
				q.do(q.b, q.admin.AccessToken, "POST", forgeRepoPath, body, 200, "Idempotency-Key", forgeEffectKey("b"))
				if x.creates != 2 {
					q.Fatalf("a fresh request on the team path was refused: %d creations", x.creates)
				}
			})
		})
	}
}

// An avatar application writes its own connection. The retry of that act
// reads the receipt: the applied upload answers its phase, an uncertain one
// stays held, and a changed intent is still refused. No replay discloses
// the connection.
func TestForgeEffectAvatarReplayKeepsItsReceipt(t *testing.T) {
	for _, test := range []string{"applied", "uncertain"} {
		t.Run(test, func(t *testing.T) {
			forgeEffectWitness(t, func(q *flowFixture) {
				x := &forgeEffectTransport{bot: true, uncertain: test == "uncertain"}
				id := x.install(q)
				for _, s := range []*Server{q.a, q.b} {
					s.cfg.DisableForgeBrandAvatar = false
				}
				key, path := forgeEffectKey("b"), forgeStarterPath+"/"+id+"/avatar"
				first, second, phase := 200, 200, "complete"
				if test == "uncertain" {
					first, second, phase = http.StatusBadGateway, http.StatusConflict, "uncertain"
				}
				q.do(q.a, q.admin.AccessToken, "POST", path, "{}", first, "Idempotency-Key", key)
				if x.uploads != 1 {
					q.Fatalf("initial uploads %d, want 1", x.uploads)
				}
				res := forgeEffectPost(q, q.b, q.admin.AccessToken, path, "{}", key)
				if res.Code != second || x.uploads != 1 {
					q.Fatalf("retry: status %d with %d uploads, want %d and 1", res.Code, x.uploads, second)
				}
				if !strings.Contains(res.Body.String(), `"dispatch":"`+phase+`"`) || strings.Contains(res.Body.String(), "account_login") {
					q.Fatalf("the retry is not a bare receipt: %s", res.Body.String())
				}
				if res := forgeEffectPost(q, q.b, q.admin.AccessToken, path, `{"variant":"circle"}`, key); res.Code != http.StatusUnprocessableEntity || x.uploads != 1 {
					q.Fatalf("changed intent: status %d with %d uploads, want 422 and 1", res.Code, x.uploads)
				}
			})
		})
	}
}

// A repository creation is prepared inside its send: a namespace lookup on
// GitLab, a per-call token mint on a GitHub App. The preparation is the
// slow step, so the authority and the target are read again right before
// the creation request, on the platform override and on the team grant
// alike. Creation has no inverse: a refusal there sends nothing.
func TestForgeRepoCreateRechecksAfterPreparation(t *testing.T) {
	type lane struct{ name, provider string }
	lanes := []lane{{"gitlab", "gitlab"}, {"github app", "github"}}
	const key = "cccccccccccccccccccccccccccccccc"
	for _, authority := range []string{"platform override", "team grant"} {
		for _, l := range lanes {
			t.Run(authority+" "+l.name, func(t *testing.T) {
				t.Run("session ends during preparation", func(t *testing.T) {
					forgeEffectWitness(t, func(q *flowFixture) {
						x := &forgeEffectTransport{}
						who := q.member
						if authority == "platform override" {
							who = q.admin
						}
						x.during = func(string) {
							if err := q.b.authSvc.Logout(q.Context(), who.RefreshToken); err != nil {
								q.Fatal("logout failed")
							}
						}
						body := forgeRepoRequest(q, x, l.provider)
						res := forgeEffectPost(q, q.a, who.AccessToken, forgeRepoPath, body, key)
						if res.Code != http.StatusUnauthorized || x.creates != 0 || x.lookups+x.mints != 1 {
							q.Fatalf("status %d with %d creations after %d preparations, want 401, 0 and 1: %s", res.Code, x.creates, x.lookups+x.mints, res.Body.String())
						}
					})
				})
				t.Run("nothing changes", func(t *testing.T) {
					forgeEffectWitness(t, func(q *flowFixture) {
						x := &forgeEffectTransport{}
						who := q.member
						if authority == "platform override" {
							who = q.admin
						}
						body := forgeRepoRequest(q, x, l.provider)
						res := forgeEffectPost(q, q.a, who.AccessToken, forgeRepoPath, body, key)
						if res.Code != 200 || x.creates != 1 || strings.Contains(res.Body.String(), `"dispatch"`) {
							q.Fatalf("legitimate creation: status %d, %d creations, body %s", res.Code, x.creates, res.Body.String())
						}
					})
				})
			})
		}
	}
	t.Run("platform override gitlab target replaced during preparation", func(t *testing.T) {
		forgeEffectWitness(t, func(q *flowFixture) {
			x := &forgeEffectTransport{}
			x.during = func(string) {
				row := q.rows()[0]
				row.AccountLogin = "replacement"
				if err := q.a.forgeConnections.Update(q.Context(), row); err != nil {
					q.Fatal("cannot replace the account")
				}
			}
			// The Mongo pods carry no audit store; give them one to read the
			// detached cancellation line back.
			if q.audit == nil {
				store := audit.NewMemoryStore()
				q.audit = store
				q.a.auditStore, q.b.auditStore = store, store
			}
			body := forgeRepoRequest(q, x, "gitlab")
			res := forgeEffectPost(q, q.a, q.admin.AccessToken, forgeRepoPath, body, key)
			if res.Code != http.StatusConflict || x.creates != 0 {
				q.Fatalf("status %d with %d creations, want 409 and 0", res.Code, x.creates)
			}
			// Nothing was sent, so the act was cancelled, not left uncertain.
			// The audit insert is detached (best-effort): wait for the line
			// instead of racing it.
			var cancelled, uncertain []audit.Event
			var err error
			deadline := time.Now().Add(2 * time.Second)
			for {
				cancelled, err = q.audit.ListPlatform(q.Context(), audit.Page{Action: "forge.dispatch.cancelled"})
				uncertain, _ = q.audit.ListPlatform(q.Context(), audit.Page{Action: "forge.dispatch.uncertain"})
				if err != nil || len(cancelled) > 0 || time.Now().After(deadline) {
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
			if err != nil || len(cancelled) != 1 || len(uncertain) != 0 {
				q.Fatalf("a refused unsent creation left %d cancelled and %d uncertain records, %v", len(cancelled), len(uncertain), err)
			}
		})
	})
	// The team grant has no starter: the grant itself is read again before
	// the creation request.
	t.Run("team grant gitlab grant withdrawn during preparation", func(t *testing.T) {
		forgeEffectWitness(t, func(q *flowFixture) {
			seedTeamGrant(q.T, q.a, q.admin.User.ID, "tx", identity.RoleAdmin)
			x := &forgeEffectTransport{}
			x.during = func(string) {
				q.do(q.b, q.member.AccessToken, "PATCH", "/api/teams/tx/members/"+q.admin.User.ID, `{"role":"member"}`, 200)
			}
			body := forgeRepoRequest(q, x, "gitlab")
			res := forgeEffectPost(q, q.a, q.admin.AccessToken, forgeRepoPath, body, key)
			if res.Code != http.StatusForbidden || x.creates != 0 {
				q.Fatalf("status %d with %d creations, want 403 and 0: %s", res.Code, x.creates, res.Body.String())
			}
		})
	})
}

// forgeRepoRequest installs the transport and prepares the connection the
// creation targets: a personal access connection for GitLab, an
// application connection for a GitHub App.
func forgeRepoRequest(q *flowFixture, x *forgeEffectTransport, provider string) string {
	q.Helper()
	if provider == "gitlab" {
		id := x.install(q)
		return fmt.Sprintf(`{"owner":"team","name":"one","connection_id":%q}`, id)
	}
	for _, s := range []*Server{q.a, q.b} {
		s.forgeHTTPClient().Transport = roundTripFunc(x.roundTrip)
		s.forgeGitHubApp = ForgeGitHubAppConfig{AppID: 42, PrivateKey: testAppKeyPEM(q.T), AppSlug: "example"}
	}
	q.a.genericSecrets = secrets.NewMemoryGenericSecretStore()
	q.b.genericSecrets = q.a.genericSecrets
	c := forge.Connection{ID: "fresh", TenantID: "tx", Provider: forge.ProviderGitHub, Kind: forge.KindGitHubApp, Status: forge.StatusActive, AccountLogin: "example[bot]", InstallationAccount: "team", InstallationID: 42, AppSlug: "example"}
	if err := q.b.forgeConnections.Create(q.Context(), c); err != nil {
		q.Fatal("application connection fixture")
	}
	return `{"name":"one","owner":"team","connection_id":"fresh"}`
}

// The team-grant path of the repository-creation guard reads the target
// connection and the team grant again and the standing of the session
// last: a session ended while the grant is read still refuses the
// creation, and so does a connection removed during preparation.
func TestForgeRepoCreateTeamTargetDeletedDuringPreparation(t *testing.T) {
	forgeEffectWitness(t, func(q *flowFixture) {
		x := &forgeEffectTransport{}
		id := x.install(q)
		x.during = func(string) {
			if err := q.a.forgeConnections.Delete(q.Context(), "tx", id); err != nil {
				q.Fatalf("delete the connection: %v", err)
			}
		}
		body := fmt.Sprintf(`{"owner":"team","name":"one","connection_id":%q}`, id)
		res := forgeEffectPost(q, q.a, q.member.AccessToken, forgeRepoPath, body, forgeEffectKey("c"))
		if res.Code != http.StatusConflict || x.creates != 0 {
			q.Fatalf("status %d with %d creations, want 409 and 0: %s", res.Code, x.creates, res.Body.String())
		}
	})
}

type forgeGuardHookStore struct {
	*identity.MemoryStore
	mu   *sync.Mutex
	arm  *func(userID, teamID string)
	uid  string
	once bool
}

func (h *forgeGuardHookStore) GetMembership(ctx context.Context, userID, teamID string) (identity.Membership, error) {
	h.mu.Lock()
	var fn func(userID, teamID string)
	run := false
	if h.arm != nil && *h.arm != nil && !h.once && userID == h.uid && teamID == "tx" {
		fn = *h.arm
		h.once = true
		run = true
	}
	h.mu.Unlock()
	if run {
		fn(userID, teamID)
	}
	return h.MemoryStore.GetMembership(ctx, userID, teamID)
}

func TestForgeRepoCreateGuardReadsStandingLast(t *testing.T) {
	var mu sync.Mutex
	var arm func(userID, teamID string)
	var setUID string
	var wrappers []*forgeGuardHookStore
	configure := func(c *auth.Config) {
		base, ok := c.Store.(*identity.MemoryStore)
		if !ok {
			t.Fatal("unexpected store")
		}
		h := &forgeGuardHookStore{MemoryStore: base, mu: &mu, arm: &arm, uid: setUID}
		wrappers = append(wrappers, h)
		c.Store = h
	}
	policyScenario(t, "repo-guard-team-race", true, "", func(f *policyFixture) {
		seedTeamGrant(f.T, f.a, f.member.User.ID, "tx", identity.RoleAdmin)
		mu.Lock()
		setUID = f.member.User.ID
		for _, h := range wrappers {
			h.uid = setUID
		}
		mu.Unlock()
		conn := forge.Connection{ID: "c1", TenantID: "tx"}
		f.a.forgeConnections = connection.NewMemoryForgeStore()
		if err := f.a.forgeConnections.Create(f.Context(), conn); err != nil {
			f.Fatal("connection fixture")
		}
		actor, err := f.a.signer.Verify(f.member.AccessToken)
		if err != nil {
			f.Fatal("missing actor")
		}
		if err := f.a.repoCreateGuard(nil, actor, conn, "tx")(f.Context()); err != nil {
			f.Fatalf("control: guard refused while the session stands: %v", err)
		}
		mu.Lock()
		for _, h := range wrappers {
			h.once = false
		}
		arm = func(userID, teamID string) {
			if err := f.b.authSvc.Logout(f.Context(), f.member.RefreshToken); err != nil {
				t.Errorf("logout during grant read: %v", err)
			}
		}
		mu.Unlock()
		err = f.a.repoCreateGuard(nil, actor, conn, "tx")(f.Context())
		mu.Lock()
		arm = nil
		mu.Unlock()
		if _, serr := f.a.authSvc.AdmissionStanding(f.Context(), actor); serr == nil {
			f.Fatal("fixture: the session still stands after the logout")
		}
		if err == nil {
			f.Fatal("the session was logged out during the team grant read, yet the guard admitted the creation")
		}
	}, configure)
}
