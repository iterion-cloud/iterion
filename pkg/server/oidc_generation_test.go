package server

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/desktopsso"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/auth/orgsso"
	"github.com/iterion-cloud/iterion/pkg/cloud/metrics"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
	dto "github.com/prometheus/client_model/go"
)

func TestOIDCCallbackEvidenceGeneration(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 3072)
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"Browser", "Desktop"} {
		for _, window := range []string{"BeforeFence", "DuringVerify", "AfterVerify", "FlagToggle"} {
			t.Run("LinkAnswer/"+mode+"/"+window, func(t *testing.T) {
				idp := newGenerationProvider(t, key, window)
				w244LinkAnswer(t, mode, false, idp)
			})
			t.Run("SignIn/"+mode+"/"+window, func(t *testing.T) {
				directSignIn(t, mode, newGenerationProvider(t, key, window))
			})
			t.Run("StepUp/"+mode+"/"+window, func(t *testing.T) {
				stepUp(t, mode, newGenerationProvider(t, key, window))
			})
		}
	}
}

// TestProviderOfATeamWithoutOrg: a team may hold a provider and no
// organisation. Its members sign in and nothing of it is observed. As soon as
// the team has an organisation, the provider's trust record is read and the
// provider's discovery is fetched again, to be compared with it.
func TestProviderOfATeamWithoutOrg(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 3072)
	if err != nil {
		t.Fatal(err)
	}
	idp := newGenerationProvider(t, key, "")
	rows := orgsso.NewMemoryStore()
	evidence := &auth.MemoryEvidence{}
	a, _, _, _ := platformTestPods(t, "", nil, platformTestConfig{authOnly: true, providers: rows, evidence: evidence, factors: func(m *mfa.MemoryStore) mfa.Store {
		evidence.TrustRecords = mfa.NewMemoryTrustStore(nil, m)
		return m
	}})
	a.orgSSO, a.cfg.Metrics = rows, metrics.New()
	ctx := t.Context()
	team := identity.Team{ID: "legacy", Slug: "legacy", Name: "legacy", CreatedAt: time.Now()}
	if team, err = a.authStore().CreateTeam(ctx, team); err != nil {
		t.Fatal(err)
	}
	row := orgsso.OrgSSOProvider{ID: "p", TenantID: team.ID, Kind: orgsso.KindOIDC, Enabled: true, IssuerURL: idp.URL, ClientID: "client", DefaultRole: identity.RoleMember}
	if err := rows.Create(ctx, row); err != nil {
		t.Fatal(err)
	}
	evidence.Catalog = append(evidence.Catalog, auth.ProviderFact{ID: row.ID, TeamID: team.ID, Kind: orgsso.KindOIDC})
	var wrote []auth.TrustObservation
	obs := a.orgTrustObserver(row, func(got auth.TrustObservation) { wrote = append(wrote, got) })
	discoveries := &discoveryCounter{RoundTripper: idp.Client().Transport}
	conn := oidc.NewGenericConnectorWithSlug(row.OIDCSlug(), row.IssuerURL, row.ClientID, "fixture", "Fixture", nil, &http.Client{Transport: discoveries}, true, obs)
	signIn := func(want string) {
		t.Helper()
		ext, err := conn.ExchangeCode(ctx, "code", "https://app/cb", "verifier")
		if err != nil {
			t.Fatalf("exchange: %v", err)
		}
		if ext.Proof == nil || ext.Proof.Generation.Key != want {
			t.Fatalf("verified under %+v, want the record %q", ext.Proof, want)
		}
		ext.Email = "member@legacy.example" // the provider's own address names a fixture account
		if _, err := a.authSvc.LoginWithExternalForOrg(ctx, ext, team.ID, row.ID, "ua", "ip"); err != nil {
			t.Fatalf("sign-in: %v", err)
		}
	}
	signIn("")
	var m dto.Metric
	for _, step := range []TrustObserverStep{TrustObserverFence, TrustObserverObserve} {
		if err := a.cfg.Metrics.IdPTrustObservationFailuresTotal.WithLabelValues(string(step)).Write(&m); err != nil || m.GetCounter().GetValue() != 0 {
			t.Errorf("%s failures counted %v (%v), want none", step, m.GetCounter().GetValue(), err)
		}
	}
	if len(wrote) != 0 {
		t.Errorf("observed %+v, want nothing", wrote)
	}

	org, err := a.authStore().CreateOrg(ctx, identity.Org{ID: "adopted", Slug: "adopted", Name: "adopted", CreatedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	team.OrgID = org.ID
	if err := a.authStore().UpdateTeam(ctx, team); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		signIn(string(mfa.OrgKey(org.ID, row.OIDCSlug())))
	}
	if n := discoveries.Load(); n != 2 {
		t.Errorf("%d discoveries: want one without a record, and one more, then cached, under it", n)
	}
}

// discoveryCounter counts the discovery documents fetched through it.
type discoveryCounter struct {
	http.RoundTripper
	atomic.Int32
}

func (c *discoveryCounter) RoundTrip(r *http.Request) (*http.Response, error) {
	if strings.HasSuffix(r.URL.Path, "/.well-known/openid-configuration") {
		c.Add(1)
	}
	return c.RoundTripper.RoundTrip(r)
}

type generationProvider struct {
	*httptest.Server
	window string
	hook   atomic.Pointer[func() error]
	calls  atomic.Int32
	hint   atomic.Pointer[mfa.LinkEvidence]
}

func newGenerationProvider(t *testing.T, key *rsa.PrivateKey, window string) *generationProvider {
	t.Helper()
	p := &generationProvider{window: window}
	mux := http.NewServeMux()
	p.Server = httptest.NewTLSServer(mux)
	t.Cleanup(p.Close)
	now := time.Now()
	assertion := jwt.NewWithClaims(jwt.SigningMethodPS384, jwt.MapClaims{"iss": p.URL, "aud": "client", "sub": "synthetic", "iat": now.Unix(), "exp": now.Add(time.Hour).Unix(), "auth_time": now.Unix(), "amr": []string{"fido", "mfa"}, "acr": "callback"})
	assertion.Header["kid"] = "test"
	signed, err := assertion.SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	encode := base64.RawURLEncoding.EncodeToString
	serve := func(path string, data any) {
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			if path == "/jwks" && window == "DuringVerify" || path == "/userinfo" && (window == "AfterVerify" || window == "FlagToggle") {
				if err := p.change(); err != nil {
					t.Errorf("trust change during %s: %v", path, err)
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
			}
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(data); err != nil {
				t.Errorf("encode %s: %v", path, err)
			}
		})
	}
	serve("/.well-known/openid-configuration", map[string]string{"issuer": p.URL, "authorization_endpoint": p.URL + "/authorize", "token_endpoint": p.URL + "/token", "userinfo_endpoint": p.URL + "/userinfo", "jwks_uri": p.URL + "/jwks"})
	serve("/token", map[string]string{"access_token": "fixture", "token_type": "Bearer", "id_token": signed})
	serve("/jwks", map[string]any{"keys": []map[string]string{{"kty": "RSA", "kid": "test", "alg": "PS384", "use": "sig", "n": encode(key.N.Bytes()), "e": encode(big.NewInt(int64(key.E)).Bytes())}}})
	serve("/userinfo", map[string]any{"sub": "synthetic", "email": fixtureEmail, "email_verified": true})
	return p
}

func (p *generationProvider) change() error {
	p.calls.Add(1)
	return (*p.hook.Load())()
}

// beforeCallback is the change that lands before the callback reads the
// generation, nil when the provider's own handlers trigger it.
func (p *generationProvider) beforeCallback(t *testing.T) func() {
	if p.window != "BeforeFence" {
		return nil
	}
	return func() {
		if err := p.change(); err != nil {
			t.Fatal(err)
		}
	}
}

func (p *generationProvider) install(t *testing.T, a, b *Server, store mfa.TrustStore, record mfa.ProviderTrust, refresh func() error) {
	t.Helper()
	ctx := t.Context()
	for _, pod := range []*Server{a, b} {
		pod.authSvc.SetTrustAudit(auth.NoTrustAudit)
		reg := oidc.NewRegistry()
		reg.Register(oidc.NewGenericConnectorWithSlug("testsso", p.URL, "client", "fixture", "Fixture", nil, p.Client(), true, DeploymentTrustObserver(pod.authSvc, "testsso", nil)))
		pod.oidcRegistry = reg
	}
	// Pod A commits the change while pod B is inside ExchangeCode.
	change := func() error {
		key := record.Key
		if p.window != "FlagToggle" {
			moved := record.Binding
			moved.JWKS = p.URL + "/other"
			for _, binding := range []oidc.Binding{moved, record.Binding} {
				fence, err := a.authSvc.TrustFence(ctx, key)
				if err != nil {
					return err
				}
				if _, err = a.authSvc.ObserveDiscovery(ctx, key, fence, oidc.Observation{Binding: binding, EndpointsHTTPS: true}); err != nil {
					return err
				}
			}
		}
		for _, enable := range []bool{false, true} {
			if !enable && p.window != "FlagToggle" {
				continue
			}
			err := credentialtx.SharedMemory().Run(ctx, func(tx context.Context) error {
				r, err := store.Get(tx, key)
				if err != nil {
					return err
				}
				now := time.Now().UTC()
				r.Enabled = enable
				cause := mfa.TrustCauseFlagOff
				if enable {
					cause = mfa.TrustCauseFlagOn
					r.RequiredAMR, r.Family, r.LastEnabled = record.RequiredAMR, record.Family, now
				} else {
					r.LastDisabled = now
				}
				_, err = store.Put(tx, r, r.Revision, r.LinkSeq, cause, now)
				return err
			})
			if err != nil {
				return err
			}
		}
		if p.window != "FlagToggle" {
			return refresh()
		}
		return nil
	}
	p.hook.Store(&change)
}

const loopbackReturn = "http://127.0.0.1:1/desktop-callback"

// serve sends one request through a pod's public routes.
func (f *linkedMember) serve(t *testing.T, pod *Server, method, path, body string, authorize func(*http.Request), cookies ...*http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	if authorize != nil {
		authorize(r)
	}
	for _, c := range cookies {
		r.AddCookie(c)
	}
	w := httptest.NewRecorder()
	pod.authMiddleware(pod.mux).ServeHTTP(w, r)
	return w
}

// providerReturns follows an authorization to the other pod's callback,
// after the change a window places before it.
func (f *linkedMember) providerReturns(t *testing.T, idp *generationProvider, start *httptest.ResponseRecorder, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	var to linkAuthorization
	if start.Code != http.StatusOK || json.Unmarshal(start.Body.Bytes(), &to) != nil {
		t.Fatalf("no authorization handoff, HTTP %d", start.Code)
	}
	target, err := url.Parse(to.URL)
	if err != nil || target.Query().Get("state") == "" {
		t.Fatal("missing state")
	}
	if change := idp.beforeCallback(t); change != nil {
		change()
	}
	return f.serve(t, f.b, http.MethodGet, "/api/auth/oidc/testsso/callback?code=synthetic&state="+url.QueryEscape(target.Query().Get("state")), "", nil, append(cookies, start.Result().Cookies()...)...)
}

// redeemed completes a native return on the first pod. The system browser
// holds a ticket and no session.
func (f *linkedMember) redeemed(t *testing.T, reply *httptest.ResponseRecorder, before int) *httptest.ResponseRecorder {
	t.Helper()
	loc, err := url.Parse(reply.Header().Get("Location"))
	if err != nil || reply.Code != http.StatusFound || loc.Query().Get("ticket") == "" || len(reply.Result().Cookies()) != 0 || len(f.sessions.snapshot()) != before {
		t.Fatalf("expected a loopback ticket alone, HTTP %d", reply.Code)
	}
	body, err := json.Marshal(desktopExchangeReq{Ticket: loc.Query().Get("ticket")})
	if err != nil {
		t.Fatal(err)
	}
	return f.serve(t, f.a, http.MethodPost, "/api/auth/desktop/exchange", string(body), nil)
}

// issued returns the one session the judged callback opened, its credential
// and the pod that did not issue it.
func (f *linkedMember) issued(t *testing.T, mode string, reply *httptest.ResponseRecorder, before int, restricted bool) (lineage string, authorize func(*http.Request), peer *Server) {
	t.Helper()
	created := f.sessions.snapshot()[before:]
	if len(created) != 1 {
		t.Fatalf("sessions created: %d, HTTP %d", len(created), reply.Code)
	}
	if mode == "Desktop" {
		var session AuthSessionResponse
		if reply.Code != http.StatusOK || json.Unmarshal(reply.Body.Bytes(), &session) != nil || session.AccessToken == "" || session.Restricted != restricted {
			t.Fatalf("native exchange HTTP %d, restricted=%t want %t", reply.Code, session.Restricted, restricted)
		}
		return created[0], bearerOf(session.AccessToken), f.b
	}
	for _, c := range reply.Result().Cookies() {
		if c.Name == f.b.authCookieWriteName(authCookieName) && c.Value != "" && reply.Code == http.StatusFound {
			return created[0], func(r *http.Request) { r.AddCookie(c) }, f.a
		}
	}
	t.Fatalf("no browser session, HTTP %d", reply.Code)
	return "", nil, nil
}

func bearerOf(token string) func(*http.Request) {
	return func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+token) }
}

func (f *linkedMember) nativeReturn(mode, path, sep string) string {
	if mode != "Desktop" {
		return path
	}
	shared := desktopsso.NewMemoryStore(time.Minute)
	f.a.desktopTickets, f.b.desktopTickets = shared, shared
	return path + sep + "desktop=1&next=" + url.QueryEscape(loopbackReturn)
}

// directSignIn opens with the provider alone: only evidence of the
// generation in force lets that one answer meet the team's AAL2.
func directSignIn(t *testing.T, mode string, idp *generationProvider) {
	f := newLinkedMember(t, idp)
	before := len(f.sessions.snapshot())
	start := f.nativeReturn(mode, "/api/auth/oidc/testsso/start?format=json", "&")
	reply := f.providerReturns(t, idp, f.serve(t, f.a, http.MethodGet, start, "", nil))
	if mode == "Desktop" {
		reply = f.redeemed(t, reply, before)
	}
	crossed, epoch := crossedTheChange(idp), f.settled(t, idp)
	lineage, authorize, peer := f.issued(t, mode, reply, before, crossed)
	if crossed {
		f.hintUntouched(t)
	}
	if proofs := f.proofsOf(t, lineage); len(proofs) != 1 || !proofs[0].Opening || !f.callbackProof(proofs[0], epoch) {
		t.Fatal("the opening does not carry the callback's evidence at its own generation")
	}
	f.reachesTeam(t, peer, lineage, authorize, crossed)
}

// stepUp proves the link again from a session whose opening has aged. A
// crossed answer is fresh, so it replaces the session, and it raises
// nothing: the team still refuses.
func stepUp(t *testing.T, mode string, idp *generationProvider) {
	f := newLinkedMember(t, idp)
	aged := f.ext
	aged.AuthTime = time.Now().Add(-16 * time.Minute)
	login, err := f.a.authSvc.LoginWithExternal(t.Context(), aged, "ua", "ip")
	if err != nil {
		t.Fatal(err)
	}
	opened := f.sessions.snapshot()
	before, bearer := len(opened), bearerOf(login.AccessToken)
	f.reachesTeam(t, f.b, opened[before-1], bearer, false)
	asked := f.serve(t, f.a, http.MethodPost, stepUpBegin, "", bearer)
	var prompt stepUpResponse
	if err := json.Unmarshal(asked.Body.Bytes(), &prompt); err != nil || asked.Code != http.StatusForbidden || prompt.ErrorCode != "step_up_required" || prompt.Challenge == nil {
		t.Fatalf("the aged opening asked no step-up, HTTP %d", asked.Code)
	}
	var session []*http.Cookie
	if mode == "Browser" {
		session = append(session, &http.Cookie{Name: f.b.authCookieWriteName(authCookieName), Value: login.AccessToken})
	}
	start := f.serve(t, f.a, http.MethodPost, f.nativeReturn(mode, stepUpVerify, "?"), stepBody(t, *prompt.Challenge, mfa.KindLink, ""), bearer)
	reply := f.providerReturns(t, idp, start, session...)
	if mode == "Desktop" {
		reply = f.redeemed(t, reply, before)
	}
	crossed, epoch := crossedTheChange(idp), f.settled(t, idp)
	lineage, authorize, peer := f.issued(t, mode, reply, before, crossed)
	if crossed {
		f.hintUntouched(t)
	}
	proofs := f.proofsOf(t, lineage)
	if len(proofs) != 2 || !proofs[0].Opening || proofs[0].IdP == nil || proofs[0].IdP.Epoch != f.record.Epoch || proofs[1].Opening || !f.callbackProof(proofs[1], epoch) {
		t.Fatal("the step-up does not carry the callback's evidence at its own generation")
	}
	f.reachesTeam(t, peer, lineage, authorize, crossed)
}
