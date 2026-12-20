package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/connection"
	"github.com/iterion-cloud/iterion/pkg/forge"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
)

const forgeStarterBase = "https://gitlab.example.test"
const forgeStarterPath = "/api/teams/tx/forge/connections"

type flowFixture struct {
	*policyFixture
	exchanges atomic.Int32
	exchanged func()
	answers   policyAnswers
}

func newFlowFixture(f *policyFixture, org, automation bool) *flowFixture {
	f.Helper()
	if org {
		seedOrgRow(f.T, f.a, f.member.User.ID, "ox", identity.OrgRoleAdmin)
	} else {
		seedTeamGrant(f.T, f.a, f.member.User.ID, "tx", identity.RoleOwner)
	}
	if !automation {
		f.put(policyPlatform, `{"categories":{"account_security":{"max_age_seconds":1}}}`)
	}
	if automation {
		f.put(policyPlatform, `{"categories":{"credentials":{"max_age_seconds":0}}}`)
	}
	q := &flowFixture{policyFixture: f, answers: f.enroll(false)}
	f.arm()
	states := newForgeStateStore(10 * time.Minute)
	connections := connection.NewMemoryForgeStore()
	apps := forge.NewMemoryOAuthAppStore()
	for _, s := range []*Server{f.a, f.b} {
		s.authSvc.SetStepUpObserver(func() (time.Time, time.Time, bool) { return f.claim, f.armed, f.known })
		s.forgeStates, s.forgeConnections, s.forgeOAuthApps = states, connections, apps
		s.cfg.PublicURL = "https://iterion.example.test"
		s.registerForgeRoutes()
		s.registerForgeOAuthAppRoutes()
		s.forgeHTTPClient().Transport = roundTripFunc(q.roundTrip)
	}
	sealed, err := forge.SealOAuthAppSecret(f.a.sealer, "app", "fixture")
	if err != nil {
		f.Fatal("application fixture")
	}
	app := forge.ForgeOAuthApp{ID: "app", TenantID: "tx", Provider: forge.ProviderGitLab, ForgeBaseURL: forgeStarterBase, ClientID: "fixture", SealedSecret: sealed, CreatedAt: time.Now(), UpdatedAt: time.Now()}
	if err := apps.Create(f.Context(), app); err != nil {
		f.Fatal("store fixture")
	}
	return q
}

func (q *flowFixture) roundTrip(r *http.Request) (*http.Response, error) {
	if r.Body != nil {
		defer r.Body.Close()
	}
	if r.URL.Host != "gitlab.example.test" {
		return nil, fmt.Errorf("unexpected destination")
	}
	var body string
	switch r.Method + " " + r.URL.Path {
	case "POST /oauth/token":
		q.exchanges.Add(1)
		if q.exchanged != nil {
			q.exchanged()
		}
		body = `{"access_token":"synthetic","refresh_token":"synthetic","expires_in":3600,"token_type":"Bearer"}`
	case "GET /api/v4/user":
		body = `{"id":7,"username":"botuser"}`
	default:
		return nil, fmt.Errorf("unexpected forge method or route")
	}
	return &http.Response{Request: r, StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
}

type callbackRequest struct{ state, cookie string }

func (q *flowFixture) start(access string) callbackRequest {
	q.Helper()
	res := q.do(q.a, access, "POST", forgeStarterPath, `{"provider":"gitlab","mode":"oauth","forge_base_url":"`+forgeStarterBase+`"}`, 200)
	return q.fromStart(res)
}
func (q *flowFixture) fromStart(res *httptest.ResponseRecorder) callbackRequest {
	q.Helper()
	u, err := url.Parse(policyResult[forgeConnectResp](q.T, res).AuthorizeURL)
	if err != nil || !strings.HasPrefix(u.Query().Get("state"), forgeStateV1) {
		q.Fatal("missing bound flow")
	}
	for _, c := range res.Result().Cookies() {
		if strings.HasSuffix(c.Name, forgeAgentBindingCookie) {
			return callbackRequest{u.Query().Get("state"), c.Name + "=" + c.Value}
		}
	}
	q.Fatal("missing browser binding")
	return callbackRequest{}
}
func (q *flowFixture) callback(p callbackRequest) *httptest.ResponseRecorder {
	r := httptest.NewRequestWithContext(q.Context(), "GET", "/api/forge/oauth/callback?code=fixture&state="+url.QueryEscape(p.state), nil)
	r.Header.Set("Cookie", p.cookie)
	w := httptest.NewRecorder()
	q.b.authMiddleware(q.b.mux).ServeHTTP(w, r)
	return w
}
func (q *flowFixture) rows() []forge.Connection {
	q.Helper()
	rows, err := q.a.forgeConnections.ListByTenant(store.WithTenant(q.Context(), "tx"), "tx")
	if err != nil {
		q.Fatal("connection read failed")
	}
	return rows
}
func (q *flowFixture) complete(p callbackRequest, want int) {
	q.Helper()
	before := len(q.rows())
	calls := q.exchanges.Load()
	w := q.callback(p)
	if w.Code != want {
		q.Fatalf("callback result %d, want %d", w.Code, want)
	}
	rows := q.rows()
	if want == 302 {
		if len(rows) != before+1 || q.exchanges.Load() != calls+1 || w.Header().Get("Location") == "" {
			q.Fatal("standing callback did not publish once")
		}
		for _, c := range rows {
			if c.CreatedBy != q.member.User.ID || c.TenantID != "tx" || c.OAuthAppID != "app" {
				q.Fatal("wrong actor or target")
			}
		}
	} else if len(rows) != before || w.Header().Get("Location") != "" {
		q.Fatal("denied callback wrote or disclosed a connection")
	} else if q.exchanged == nil && q.exchanges.Load() != calls {
		q.Fatal("refusal happened after exchange")
	}
	if q.callback(p).Code != 400 {
		q.Fatal("callback reused")
	}
}

func (q *flowFixture) setStatus(status identity.UserStatus) {
	q.Helper()
	if _, err := q.b.authStore().PatchUser(q.Context(), q.member.User.ID, identity.UserPatch{Status: &status}); err != nil {
		q.Fatal("status update")
	}
}

func TestForgeStarter(t *testing.T) {
	for _, name := range []string{"W2404/EndedStarter/Logout", "W2404/EndedStarter/Password", "W2406/DemotedStarter", "W2501/SignOut", "W2602/HarmlessTouches", "W2605/OwnerStatus", "W2606/ReplacedLineage", "W3000/ScopedVersion", "W3004/PersonalStarter", "RoleBack", "StatusBack", "AppChanged", "SameMillisecond", "BeforeCommit", "EditedDuringExchange", "Refresh", "Expired", "WrongPurpose", "Unversioned"} {
		policyWitness(t, name, func(f *policyFixture) {
			personal := strings.HasPrefix(name, "W3004") || name == "RoleBack" || name == "StatusBack"
			q := newFlowFixture(f, strings.HasPrefix(name, "W2404") || strings.HasPrefix(name, "W2606"), personal)
			access := f.member.AccessToken
			if personal {
				access = f.mint(access, "tx").Token
			}
			if name == "Expired" {
				time.Sleep(14 * time.Minute)
			}
			q.complete(q.start(access), 302)
			flow := q.start(access)
			switch name {
			case "W2404/EndedStarter/Logout", "W2501/SignOut":
				f.do(f.b, access, "POST", "/api/me/sessions/revoke-all", "", 204)
			case "W2404/EndedStarter/Password":
				f.do(f.b, access, "POST", "/api/me/password", fmt.Sprintf(`{"current_password":%q,"new_password":%q}`, fixturePassword, fixturePassword+"changed"), 200)
			case "W2406/DemotedStarter":
				owner := f.newOwner("ox", "tx")
				f.do(f.b, owner.AccessToken, "PATCH", "/api/teams/tx/members/"+f.member.User.ID, `{"role":"member"}`, 200)
				f.do(f.a, access, "GET", policyMe, "", 200)
			case "W2602/HarmlessTouches":
				f.do(f.b, access, "POST", "/api/teams/tx/invitations", `{"email":"new@example.test","role":"member"}`, 200)
				q.complete(flow, 302)
				return
			case "W2605/OwnerStatus":
				f.do(f.b, f.admin.AccessToken, "PATCH", "/api/admin/users/"+f.member.User.ID, `{"status":"pending_password_change"}`, 200)
			case "W2606/ReplacedLineage":
				second := q.start(access)
				time.Sleep(6 * time.Minute)
				challenge := policyResult[stepUpResponse](f.T, f.do(f.a, access, "POST", stepUpBegin, "", 403)).Challenge
				if challenge == nil {
					f.Fatal("new proof challenge")
				}
				answer := f.do(f.b, access, "POST", stepUpVerify, stepBody(f.T, *challenge, mfa.KindTOTP, q.answers.totp()), 200)
				q.complete(second, 403)
				q.complete(q.start(policyResult[AuthSessionResponse](f.T, answer).AccessToken), 302)
			case "W3000/ScopedVersion":
				other := f.newOwner("oy", "ty")
				pin := f.mint(other.AccessToken, "ty").Token
				for _, role := range []string{"admin", "member", "admin"} {
					f.do(f.b, pin, "PATCH", "/api/orgs/oy/members/"+f.member.User.ID, `{"role":"`+role+`"}`, 200)
					if got, ok := orgRowRole(f.T, f.a, f.member.User.ID, "oy"); !ok || string(got) != role {
						f.Fatal("unrelated role did not change")
					}
					q.complete(flow, 302)
					flow = q.start(access)
				}
				owner := f.newOwner("ox", "tx")
				f.do(f.b, owner.AccessToken, "PATCH", "/api/orgs/ox/members/"+f.member.User.ID, `{"role":"admin"}`, 200)
			case "W3004/PersonalStarter":
				if err := f.b.authSvc.Logout(f.Context(), f.member.RefreshToken); err != nil {
					f.Fatal("browser logout")
				}
				q.complete(flow, 302)
				f.do(f.b, access, "POST", "/api/teams/tx/invitations", `{"email":"new@example.test","role":"member"}`, 200)
				flow = q.start(access)
				f.do(f.b, f.admin.AccessToken, "PATCH", "/api/admin/users/"+f.member.User.ID, `{"status":"pending_password_change"}`, 200)
			case "RoleBack":
				for _, v := range []bool{true, false} {
					if _, err := q.b.authStore().PatchUser(q.Context(), q.member.User.ID, identity.UserPatch{IsSuperAdmin: &v}); err != nil {
						f.Fatal("role update")
					}
				}
			case "StatusBack":
				q.setStatus(identity.UserStatusPendingPasswordChange)
				q.setStatus(identity.UserStatusActive)
			case "AppChanged", "SameMillisecond":
				tx := store.WithTenant(f.Context(), "tx")
				app, err := f.b.forgeOAuthApps.Get(tx, "app")
				if err != nil {
					f.Fatal("read application")
				}
				if name == "AppChanged" {
					app.ClientID = "changed"
				} else {
					app.SealedSecret, err = forge.SealOAuthAppSecret(f.b.sealer, app.ID, "replacement")
					if err != nil {
						f.Fatal("application replacement")
					}
				}
				if err := f.b.forgeOAuthApps.Update(tx, app); err != nil {
					f.Fatal("app update")
				}
			case "Refresh", "Expired":
				if _, err := f.b.authSvc.Refresh(f.Context(), f.member.RefreshToken, "ua", "ip"); err != nil {
					f.Fatal("refresh")
				}
				if name == "Refresh" {
					q.complete(flow, 302)
					return
				}
				time.Sleep(2 * time.Minute)
			case "WrongPurpose", "Unversioned":
				p, ok := f.a.forgeStates.take(flow.state)
				if !ok {
					f.Fatal("pending")
				}
				if name == "WrongPurpose" {
					p.Purpose = forgeManifest
					p.Origin.Starter.Action.Target = p.resource()
				} else {
					p.Origin = nil
				}
				if err := f.a.forgeStates.put(p); err != nil {
					f.Fatal("put")
				}
			case "EditedDuringExchange":
				q.exchanged = func() {
					tx := store.WithTenant(f.Context(), "tx")
					app, err := f.b.forgeOAuthApps.Get(tx, "app")
					if err != nil {
						f.Fatal("application read")
					}
					if err := f.b.forgeOAuthApps.Update(tx, app); err != nil {
						f.Fatal("application update")
					}
				}
				w := q.callback(flow)
				if w.Code < 400 || len(q.rows()) != 1 || q.exchanges.Load() != 2 {
					f.Fatal("target changed after exchange")
				}
				return
			case "BeforeCommit":
				q.exchanged = func() { q.setStatus(identity.UserStatusPendingPasswordChange) }
				w := q.callback(flow)
				if w.Code < 400 || len(q.rows()) != 1 || q.exchanges.Load() != 2 {
					f.Fatal("authority changed after exchange")
				}
				return
			}
			q.complete(flow, 403)
		})
	}
}

// Issuing and consuming on separate pods also exercises the serialization
// used for a single-use state, including explicit zero grant versions.
func TestForgeFlowState(t *testing.T) {
	_, client := newTestRedis(t)
	valkey := newValkeyForgeStateStore(client, 10*time.Minute)
	memory := newForgeStateStore(10 * time.Minute)
	for name, states := range map[string]forgeStateBackend{"memory": memory, "valkey": valkey} {
		t.Run(name, func(t *testing.T) {
			p := forgePending{State: forgeStateV1 + name, IssuedAt: time.Now(), Origin: &forgeFlowOrigin{Starter: auth.Starter{Version: 1, Action: mfa.Action{ExcludeProviders: []string{"original"}}}}}
			if err := states.put(p); err != nil {
				t.Fatal("put")
			}
			p.Origin.Starter.Action.ExcludeProviders[0] = "changed"
			p.Origin.Starter.Version = 0
			take := func() bool {
				row, ok := states.take(p.State)
				if ok && (row.Origin == nil || row.Origin.Starter.Version != 1 || row.Origin.Starter.Action.ExcludeProviders[0] != "original") {
					t.Error("shared reference or lost origin")
				}
				return ok
			}
			done := make(chan bool, 1)
			go func() { done <- take() }()
			if take() == <-done {
				t.Fatal("state must be consumed exactly once")
			}
			p.IssuedAt = time.Now().Add(time.Hour)
			if err := states.put(p); err != nil {
				t.Fatal("future put")
			}
			if _, ok := states.take(p.State); ok {
				t.Fatal("future state accepted")
			}
			p.IssuedAt = time.Now().Add(-10 * time.Minute)
			if err := states.put(p); err != nil {
				t.Fatal("expired put")
			}
			if _, ok := states.take(p.State); ok {
				t.Fatal("expired grant survived")
			}
		})
	}
	raw, err := json.Marshal(forgeFlowOrigin{Starter: auth.Starter{Version: 1}})
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"TeamVersion", "AuthorityVersion", "OrgVersion", "Generation", "StandingStamp"} {
		var got forgeFlowOrigin
		changed := strings.Replace(string(raw), `"`+key+`":0,`, "", 1)
		if changed == string(raw) {
			changed = strings.Replace(string(raw), `,"`+key+`":0`, "", 1)
		}
		if changed == string(raw) || json.Unmarshal([]byte(changed), &got) == nil {
			t.Fatal("missing explicit zero accepted")
		}
	}
}

func TestForgeReauthorizationStanding(t *testing.T) {
	for _, name := range []string{"Standing", "Replaced", "MissingCredential", "Revoked"} {
		policyWitness(t, name, func(f *policyFixture) {
			q := newFlowFixture(f, false, false)
			access := f.member.AccessToken
			q.complete(q.start(access), 302)
			before := q.rows()[0]
			tx := store.WithTenant(f.Context(), "tx")
			if name == "MissingCredential" {
				before.ManagedSecretID = "missing"
				f.b.genericSecrets = secrets.NewMemoryGenericSecretStore()
				if err := f.a.forgeConnections.Update(tx, before); err != nil {
					f.Fatal(err)
				}
				before = q.rows()[0]
			}
			p := q.fromStart(f.do(f.a, access, "POST", forgeStarterPath+"/"+before.ID+"/reauthorize", "{}", 200))
			switch name {
			case "Revoked":
				q.setStatus(identity.UserStatusDisabled)
			case "Replaced":
				before.SealedPayload = []byte("substitute")
				if err := f.a.forgeConnections.Update(tx, before); err != nil {
					f.Fatal(err)
				}
				before = q.rows()[0]
			}
			w := q.callback(p)
			after := q.rows()
			if len(after) != 1 || after[0].ID != before.ID {
				f.Fatal("wrong connection count or id")
			}
			if name == "Standing" {
				if w.Code != 302 || sameForgeTarget(before, after[0]) {
					f.Fatal("no credential replacement")
				}
				return
			}
			if w.Code < 400 || !sameForgeTarget(before, after[0]) {
				f.Fatal("failed replacement was published")
			}
			if name != "MissingCredential" && q.exchanges.Load() != 1 {
				f.Fatal("exchanged a no longer authorized grant")
			}
		})
	}
}

type uncertainAppStore struct{ forge.OAuthAppStore }

func (uncertainAppStore) Create(context.Context, forge.ForgeOAuthApp) error {
	return auth.ErrCredentialNotDurable
}

func TestForgeAppStanding(t *testing.T) {
	for _, name := range []string{"Success", "Revoked", "Unknown", "MissingID", "Duplicate"} {
		policyWitness(t, name, func(f *policyFixture) {
			q := newFlowFixture(f, false, false)
			server := f.a
			if name != "Duplicate" {
				server.forgeOAuthApps = forge.NewMemoryOAuthAppStore()
			}
			if name == "Unknown" {
				server.forgeOAuthApps = uncertainAppStore{server.forgeOAuthApps}
			}
			var calls []string
			server.forgeHTTPClient().Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Body != nil {
					defer r.Body.Close()
				}
				if r.URL.Host != "gitlab.example.test" {
					return nil, fmt.Errorf("wrong instance")
				}
				calls = append(calls, r.Method+" "+r.URL.Path)
				body := ""
				id := 97
				if r.Method == "POST" {
					if name == "Revoked" || name == "MissingID" {
						q.setStatus(identity.UserStatusDisabled)
					}
					if name == "MissingID" {
						id = 0
					}
					body = fmt.Sprintf(`{"application_id":"created","secret":"synthetic","id":%d}`, id)
				}
				return &http.Response{Request: r, StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			req := func() int {
				r := httptest.NewRequestWithContext(f.Context(), "POST", "/api/teams/tx/forge/oauth-apps", strings.NewReader(`{"provider":"gitlab","mode":"auto","admin_token":"fixture","forge_base_url":"`+forgeStarterBase+`"}`))
				r.Header.Set("Authorization", "Bearer "+f.member.AccessToken)
				r.Header.Set("Idempotency-Key", "00000000000000000000000000000024")
				w := httptest.NewRecorder()
				server.authMiddleware(server.mux).ServeHTTP(w, r)
				return w.Code
			}
			code := req()
			if len(calls) == 0 || calls[0] != "POST /api/v4/applications" {
				f.Fatal("missing creation")
			}
			if name == "Success" {
				if code != 200 || req() != 200 || len(calls) != 1 {
					f.Fatal("creation replay")
				}
				return
			}
			if code < 400 {
				f.Fatal("creation survived rejection")
			}
			if name == "Revoked" || name == "Duplicate" {
				if len(calls) != 2 || calls[1] != "DELETE /api/v4/applications/97" {
					f.Fatal("did not compensate exactly the new app")
				}
			} else if len(calls) != 1 {
				f.Fatal("compensated without a confirmed refusal or valid id")
			}
			rows, err := server.forgeOAuthApps.ListByTenant(store.WithTenant(f.Context(), "tx"), "tx")
			if err != nil || name != "Duplicate" && len(rows) != 0 || name == "Duplicate" && len(rows) != 1 {
				f.Fatal("wrong publication")
			}
		})
	}
}
