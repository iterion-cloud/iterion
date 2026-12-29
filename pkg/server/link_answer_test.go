package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/mfaclient"
	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/desktopsso"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
)

func mailResetWithLinkedIdentity(t *testing.T) (*Server, *Server, auth.Identity) {
	t.Helper()
	return linkedIdentityPods(t, platformTestConfig{})
}
func linkedIdentityPods(t *testing.T, options platformTestConfig) (*Server, *Server, auth.Identity) {
	t.Helper()
	a, b, id, _ := platformTestPods(t, "", nil, options)
	ctx := t.Context()
	ext := oidc.ExternalUser{Provider: "testsso", Subject: "synthetic", Email: fixtureEmail}
	reg := oidc.NewRegistry()
	reg.Register(stubSSO{ext: ext})
	states := oidc.NewMemoryStateStore(time.Minute)
	for _, pod := range []*Server{a, b} {
		pod.oidcRegistry, pod.oidcStates = reg, states
	}
	_, err := a.authSvc.ConnectExternal(ctx, ext, id.UserID, id.SessionLineage, id.SessionGeneration)
	if err != nil {
		t.Fatal(err)
	}
	u, err := a.authStore().GetUser(ctx, id.UserID)
	if err != nil {
		t.Fatal(err)
	}
	p := u.Provenance.Clone()
	p.Sticky = true
	p.Password.Anchors = mfa.Anchors{mfa.Mail}
	_, err = b.authStore().PatchUser(ctx, id.UserID, identity.UserPatch{Provenance: p})
	if err != nil {
		t.Fatal(err)
	}
	return a, b, id
}

func TestMailResetBrowserLinkAnswer(t *testing.T) {
	a, b, _ := mailResetWithLinkedIdentity(t)
	ctx := t.Context()
	_, err := a.authSvc.Login(ctx, fixtureEmail, fixturePassword, "ua", "ip")
	var c *auth.ChallengeError
	if !errors.As(err, &c) || len(c.Prompt.Factors) != 1 || c.Prompt.Factors[0].Kind != mfa.KindLink {
		t.Fatal("missing independent primary")
	}
	browserLinkAnswer(t, a, b, c.Prompt.Ticket, c.Prompt.Factors[0].ID, nil, false)
}

func browserLinkAnswer(t *testing.T, a, b *Server, ticket, factor string, beforeCallback func(), refused bool) func(*http.Request) {
	t.Helper()
	ctx := t.Context()
	body, err := json.Marshal(verifyFactorRequest{Next: "/studio/account?tab=security", Ticket: ticket, Method: mfa.KindLink, FactorID: factor})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/auth/mfa/verify", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	a.handleVerifyFactor(w, req)
	var start struct {
		URL string `json:"authorize_url"`
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &start) != nil || strings.Contains(start.URL, ticket) {
		t.Fatalf("invalid OIDC start, status %d", w.Code)
	}
	target, err := url.Parse(start.URL)
	if err != nil || target.Query().Get("state") == "" {
		t.Fatal("missing state")
	}
	cookies := w.Result().Cookies()
	if len(cookies) != 1 || !cookies[0].HttpOnly || cookies[0].Name != a.authCookieWriteName(oidcAgentBindingCookie) {
		t.Fatal("expected browser binding only")
	}
	callback := func() *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/auth/oidc/testsso/callback?code=synthetic&"+target.RawQuery, nil)
		r.SetPathValue("provider", "testsso")
		r.AddCookie(cookies[0])
		got := httptest.NewRecorder()
		b.handleOIDCCallback(got, r)
		return got
	}
	if beforeCallback != nil {
		beforeCallback()
	}
	if refused {
		reply := callback()
		loc, err := url.Parse(reply.Header().Get("Location"))
		if err != nil || reply.Code != http.StatusFound || loc.Query().Get("sso_error") != ssoErrLoginFailed {
			t.Fatalf("expected refused link callback, HTTP %d", reply.Code)
		}
		for _, cookie := range reply.Result().Cookies() {
			if cookie.Value != "" {
				t.Fatal("refused callback issued a cookie")
			}
		}
		return nil
	}
	reply := callback()
	if reply.Code != http.StatusFound || len(reply.Result().Cookies()) < 3 {
		t.Fatalf("no session on second pod, status %d", reply.Code)
	}
	if reply.Header().Get("Location") != "/studio/account?tab=security" {
		t.Error("linked sign-in lost the browser destination")
	}
	if len(callback().Result().Cookies()) != 0 {
		t.Fatal("consumed state issued a cookie")
	}
	return func(req *http.Request) {
		for _, cookie := range reply.Result().Cookies() {
			if cookie.Name == b.authCookieWriteName(authCookieName) {
				req.AddCookie(cookie)
			}
		}
	}
}

func TestMailResetNativeLinkAnswer(t *testing.T) {
	a, b, id := mailResetWithLinkedIdentity(t)
	nativeLinkAnswer(t, a, b, id, nil, false, false)
}

func nativeLinkAnswer(t *testing.T, a, b *Server, id auth.Identity, beforeCallback func(), refused, restricted bool) func(*http.Request) {
	t.Helper()
	shared := desktopsso.NewMemoryStore(time.Minute)
	a.desktopTickets, b.desktopTickets = shared, shared
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	// Login and exchange go to one replica. The simulated system browser
	// returns the provider's state to another, with no browser session.
	api := httptest.NewServer(a.authMiddleware(a.mux))
	defer api.Close()
	hc := api.Client()
	form, _ := json.Marshal(map[string]string{"email": fixtureEmail, "password": fixturePassword})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, api.URL+"/api/auth/login", bytes.NewReader(form))
	if err != nil {
		t.Fatal("login request")
	}
	req.Header.Set("Content-Type", "application/json")
	login, err := hc.Do(req)
	if err != nil {
		t.Fatal("login failed")
	}
	var challengeBody bytes.Buffer
	_, err = challengeBody.ReadFrom(login.Body)
	login.Body.Close()
	if err != nil {
		t.Fatal("could not read login result")
	}
	challenge, err := mfaclient.Required(login.StatusCode, challengeBody.Bytes())
	if err != nil || challenge == nil || len(challenge.Factors) != 1 || challenge.Factors[0].Kind != "link" {
		t.Fatalf("no native linked identity choice, HTTP %d", login.StatusCode)
	}
	if _, err = challenge.Answer(0, "unexpected"); err == nil {
		t.Fatal("link choice accepted a code")
	}
	open := func(link string) error {
		target, err := url.Parse(link)
		if err != nil || target.Query().Get("state") == "" || strings.Contains(link, challenge.Ticket) {
			t.Fatal("wrong authorization URL")
		}
		callback := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/auth/oidc/testsso/callback?code=synthetic&"+target.RawQuery, nil)
		callback.SetPathValue("provider", "testsso")
		recorder := httptest.NewRecorder()
		if beforeCallback != nil {
			beforeCallback()
		}
		b.handleOIDCCallback(recorder, callback)
		if recorder.Code != http.StatusFound || len(recorder.Result().Cookies()) != 0 {
			t.Fatal("expected a redirect without a browser session")
		}
		loc, err := url.Parse(recorder.Header().Get("Location"))
		if err != nil || loc.Scheme != "http" || loc.Hostname() != "127.0.0.1" || loc.Query().Get("ticket") == "" || len(loc.Query()) != 1 {
			t.Fatal("expected a loopback ticket")
		}
		r, err := http.NewRequestWithContext(ctx, http.MethodGet, loc.String(), nil)
		if err != nil {
			t.Fatal("invalid loopback request")
		}
		out, err := hc.Do(r)
		if err != nil {
			t.Fatal("loopback failed")
		}
		out.Body.Close()
		if out.StatusCode != http.StatusOK {
			t.Fatal("loopback refused the ticket")
		}
		return nil
	}
	ticket, err := challenge.LinkTicket(ctx, hc, api.URL+mfaclient.VerifyPath, 0, open)
	if err != nil {
		t.Fatal("native SSO failed")
	}
	exchange := func() *httptest.ResponseRecorder {
		payload, _ := json.Marshal(desktopExchangeReq{Ticket: ticket})
		r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/auth/desktop/exchange", bytes.NewReader(payload))
		r.Header.Set("Content-Type", "application/json")
		recorder := httptest.NewRecorder()
		a.authMiddleware(a.mux).ServeHTTP(recorder, r)
		return recorder
	}
	out := exchange()
	if refused {
		if out.Code != http.StatusUnauthorized || !strings.Contains(out.Body.String(), "mfa_invalid") {
			t.Fatalf("expected expired link challenge, HTTP %d", out.Code)
		}
		return nil
	}
	var session AuthSessionResponse
	if out.Code != http.StatusOK || json.Unmarshal(out.Body.Bytes(), &session) != nil || session.User.ID != id.UserID || session.AccessToken == "" || session.Restricted != restricted {
		t.Fatalf("no native login on the original user, HTTP %d", out.Code)
	}
	if again := exchange(); again.Code != http.StatusUnauthorized {
		t.Fatalf("expected single-use exchange, HTTP %d", again.Code)
	}
	return func(req *http.Request) { req.Header.Set("Authorization", "Bearer "+session.AccessToken) }
}

type linkSessionWitness struct {
	auth.SessionStore
	mu       sync.Mutex
	lineages []string
}

func (s *linkSessionWitness) CreateSession(ctx context.Context, row auth.Session) error {
	if err := s.SessionStore.CreateSession(ctx, row); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lineages = append(s.lineages, row.LineageID)
	return nil
}
func (s *linkSessionWitness) snapshot() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.lineages...)
}

func TestW244LinkAnswer(t *testing.T) {
	for _, mode := range []string{"Browser", "Desktop"} {
		t.Run(mode, func(t *testing.T) { w244LinkAnswer(t, mode, false, nil) })
		t.Run("FlagOffBeforeCallback/"+mode, func(t *testing.T) { w244LinkAnswer(t, mode, true, nil) })
	}
}

// linkedMember is a team member whose rule asks AAL2 and whose only proof
// of it is a trusted provider's link, served by two pods.
type linkedMember struct {
	a, b     *Server
	store    *mfa.MemoryStore
	trust    mfa.TrustStore
	sessions *linkSessionWitness
	id       auth.Identity
	scope    mfa.Scope
	link     string
	record   mfa.ProviderTrust
	ext      oidc.ExternalUser
	// hint is the current observation, the one no crossed callback moves.
	hint mfa.LinkEvidence
	acr  string
}

func newLinkedMember(t *testing.T, idp *generationProvider) *linkedMember {
	t.Helper()
	sessions := &linkSessionWitness{}
	ctx := t.Context()
	var store *mfa.MemoryStore
	evidence := &auth.MemoryEvidence{}
	a, b, _, demote := platformTestPods(t, "", nil, platformTestConfig{authOnly: true, configure: []func(*auth.Config){func(c *auth.Config) { sessions.SessionStore = c.Sessions; c.Sessions = sessions }}, evidence: evidence, factors: func(m *mfa.MemoryStore) mfa.Store {
		store = m
		evidence.TrustRecords = mfa.NewMemoryTrustStore(nil, m)
		return m
	}})
	demote()
	ctxUser, err := a.authStore().GetUserByEmail(ctx, fixtureEmail)
	if err != nil {
		t.Fatal(err)
	}
	team, err := a.authStore().CreateTeam(ctx, identity.Team{ID: "w244", Slug: "w244", Name: "W244"})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.authStore().UpsertMembership(ctx, identity.Membership{UserID: ctxUser.ID, TeamID: team.ID, Role: identity.RoleMember, JoinedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	p := ctxUser.Provenance.Clone()
	p.Password.Anchors = mfa.Anchors{}
	if _, err := a.authStore().PatchUser(ctx, ctxUser.ID, identity.UserPatch{DefaultTeamID: &team.ID, Provenance: p}); err != nil {
		t.Fatal(err)
	}
	id := auth.Identity{UserID: ctxUser.ID, TeamID: team.ID, Role: identity.RoleMember}
	ext := oidc.ExternalUser{Provider: "testsso", Subject: "synthetic", Email: fixtureEmail}
	// W244 starts with a proven, session-written link, not a legacy connection.
	linkRow := identity.OIDCLink{UserID: id.UserID, Provider: ext.Provider, ProviderUserID: ext.Subject, CreatedAt: time.Now().UTC()}
	linkRow.Provenance = linkRow.BindLink(mfa.Credential{Version: 1, SessionWritten: true, Anchors: mfa.Anchors{}}, linkRow.CreatedAt)
	if err := a.authStore().UpsertOIDCLink(ctx, linkRow); err != nil {
		t.Fatal(err)
	}
	issuer := "https://idp.example"
	if idp != nil {
		issuer = idp.URL
	}
	binding, err := oidc.ConfigBinding(issuer, "client")
	if err != nil {
		t.Fatal(err)
	}
	binding.JWKS, binding.JWKSObserved = issuer+"/jwks", true
	now := time.Now().UTC().Truncate(time.Millisecond)
	key := mfa.DeploymentKey(ext.Provider)
	scope := mfa.ScopeForTeam(id.OrgID, id.TeamID)
	var record mfa.ProviderTrust
	err = credentialtx.SharedMemory().Run(ctx, func(tx context.Context) error {
		r, err := evidence.TrustRecords.EnsureOff(tx, key, now)
		if err != nil {
			return err
		}
		r.Binding, r.Enabled, r.RequiredAMR, r.LastEnabled, r.Family = binding, true, [][]string{{"fido"}}, now, mfa.FamilyEntra
		r.Stamp = mfa.FactorStamp{WrittenAt: now, Steps: mfa.WriterSteps()}
		record, err = evidence.TrustRecords.Put(tx, r, r.Revision, r.LinkSeq, mfa.TrustCauseFlagOn, now)
		if err != nil {
			return err
		}
		required := true
		rule := mfa.PolicySpec{Roles: map[string]mfa.RoleRule{"team:" + string(id.Role): {Required: &required, Minimum: mfa.AAL2}}}
		return store.CommitPolicy(tx, mfa.Revision{Key: scope.PolicyKey(), Scope: scope, At: now, Policy: rule, Revision: 1})
	})
	if err != nil {
		t.Fatal(err)
	}
	ext.Proof = &oidc.IDProof{Subject: ext.Subject, Issuer: binding.Issuer, Binding: binding, ExchangeHTTPS: true, AMR: []string{"fido", "mfa"}, Generation: oidc.TrustGeneration{Key: string(key), Epoch: record.Epoch}, Key: oidc.VerifiedKey{Alg: "PS384", RSABits: 3072, Use: "sig", JWKSURL: binding.JWKS}}
	// Distinguish the fresh answer from the hint used to offer the link.
	answer := ext
	assertion := *ext.Proof
	assertion.ACR = "callback"
	answer.Proof = &assertion
	reg := oidc.NewRegistry()
	reg.Register(stubSSO{ext: answer})
	states := oidc.NewMemoryStateStore(time.Minute)
	armed := now
	observe := func() (time.Time, time.Time, bool) { return armed, armed, true }
	for _, pod := range []*Server{a, b} {
		pod.oidcRegistry, pod.oidcStates = reg, states
		svc := pod.authSvc
		if err := svc.ArmRecords(ctx, armed, map[string]bool{}); err != nil {
			t.Fatal(err)
		}
		svc.SetEnforcementObserver(observe)
		svc.SetStepUpObserver(observe)
		svc.SetDeploymentBindings(map[string]oidc.Binding{ext.Provider: binding.Config()})
	}
	if _, err := a.authSvc.LoginWithExternal(ctx, ext, "ua", "ip"); err != nil {
		t.Fatal(err)
	}
	link := identity.LinkCredentialID(ext.Provider, ext.Subject)
	rows, err := store.LinkEvidence(ctx, id.UserID)
	if err != nil || rows[link].Evidence.TrustKey != key {
		t.Fatal("missing opening hint")
	}
	f := &linkedMember{a: a, b: b, store: store, trust: evidence.TrustRecords, sessions: sessions, id: id, scope: scope, link: link, record: record, ext: ext, hint: rows[link], acr: assertion.ACR}
	if idp != nil {
		// Keep the link answerable independently of the callback being judged.
		idp.install(t, a, b, evidence.TrustRecords, record, func() error { return f.observeAgain(ctx, idp) })
	}
	return f
}

// observeAgain signs in once more at the generation in force, without a
// session, and keeps the hint it leaves.
func (f *linkedMember) observeAgain(ctx context.Context, idp *generationProvider) error {
	fresh := f.ext
	proof := *f.ext.Proof
	fence, err := f.a.authSvc.TrustFence(ctx, f.record.Key)
	if err != nil {
		return err
	}
	proof.Generation = oidc.TrustGeneration{Key: fence.Key, Epoch: fence.Epoch}
	proof.ACR = "independent"
	fresh.Proof = &proof
	if _, err = f.a.authSvc.LoginWithExternalDesktop(ctx, fresh, "ua", "ip"); err != nil {
		return err
	}
	updated, err := f.store.LinkEvidence(ctx, f.id.UserID)
	if err != nil {
		return err
	}
	hint := updated[f.link]
	idp.hint.Store(&hint)
	return nil
}

// crossedTheChange reports whether idp moved the generation after the
// callback had read it.
func crossedTheChange(idp *generationProvider) bool {
	return idp != nil && (idp.window == "DuringVerify" || idp.window == "AfterVerify")
}

// settled checks the trust change happened once and returns the generation
// the judged callback must carry.
func (f *linkedMember) settled(t *testing.T, idp *generationProvider) int64 {
	t.Helper()
	epoch := f.record.Epoch
	if idp == nil {
		return epoch
	}
	if idp.window != "FlagToggle" {
		epoch += 2
		hint := idp.hint.Load()
		if hint == nil || hint.Evidence.Epoch != epoch || hint.Evidence.ACR != "independent" {
			t.Fatal("independent login did not restore the hint")
		}
		f.hint = *hint
	}
	current, err := f.trust.Get(t.Context(), f.record.Key)
	if err != nil || idp.calls.Load() != 1 || current.Epoch != epoch || current.Binding != f.record.Binding || !current.Stood() {
		t.Fatalf("trust change not observed: calls=%d epoch=%d want %d err=%v", idp.calls.Load(), current.Epoch, epoch, err)
	}
	if crossedTheChange(idp) {
		return f.record.Epoch
	}
	return epoch
}

func (f *linkedMember) hintUntouched(t *testing.T) {
	t.Helper()
	after, err := f.store.LinkEvidence(t.Context(), f.id.UserID)
	row := after[f.link]
	if err != nil || row.Version != f.hint.Version || !row.FirstSeen.Equal(f.hint.FirstSeen) || !row.Evidence.VerifiedAt.Equal(f.hint.Evidence.VerifiedAt) || !mfa.SameEvidenceContent(row.Evidence, f.hint.Evidence) {
		t.Fatal("the callback changed the current hint")
	}
}

// proofsOf reads the proofs the session row carries, never the token's.
func (f *linkedMember) proofsOf(t *testing.T, lineage string) []mfa.Proof {
	t.Helper()
	row, found, err := f.sessions.LiveLineageSession(t.Context(), f.id.UserID, lineage)
	if err != nil || !found || row.Assurance == nil || row.Assurance.MarkedRestricted {
		t.Fatal("missing session or unexpected mark restriction")
	}
	return row.Assurance.Proofs
}

func (f *linkedMember) callbackProof(p mfa.Proof, epoch int64) bool {
	return p.FactorID == f.link && p.IdP != nil && p.IdP.Epoch == epoch && p.IdP.ACR == f.acr && !p.IdP.Projected
}

// reachesTeam presents the issued credential, not a fixture identity, to
// peer. A restricted session stops before the team handler.
func (f *linkedMember) reachesTeam(t *testing.T, peer *Server, lineage string, authorize func(*http.Request), restricted bool) {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/runs?team_id="+url.QueryEscape(f.id.TeamID), nil)
	authorize(req)
	w := httptest.NewRecorder()
	reached := false
	peer.authMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		actor, ok := auth.FromContext(r.Context())
		if !ok || actor.UserID != f.id.UserID || actor.SessionLineage != lineage || actor.TeamID != f.id.TeamID {
			t.Fatal("issued session did not reach its team")
		}
		target, scoped, ok := peer.resolveTenantScope(w, r)
		if !ok || target != f.id.TeamID {
			t.Fatal("unexpected team scope")
		}
		_, v, err := peer.authSvc.StandingAt(scoped, actor, f.scope, "")
		if err != nil || v.Restricted() {
			t.Fatalf("unexpected team standing: %v", err)
		}
		reached = true
		w.WriteHeader(http.StatusNoContent)
	})).ServeHTTP(w, req)
	if restricted {
		if reached || w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "restricted_session") {
			t.Fatalf("expected restricted_session before team handler, HTTP %d", w.Code)
		}
		return
	}
	if !reached || w.Code != http.StatusNoContent {
		t.Fatalf("team request refused: HTTP %d", w.Code)
	}
}

func w244LinkAnswer(t *testing.T, mode string, off bool, idp *generationProvider) {
	f := newLinkedMember(t, idp)
	ctx := t.Context()
	before := len(f.sessions.snapshot())
	var beforeCallback func()
	if off {
		beforeCallback = func() {
			err := credentialtx.SharedMemory().Run(ctx, func(tx context.Context) error {
				current, err := f.trust.Get(tx, f.record.Key)
				if err != nil {
					return err
				}
				current.Enabled = false
				current.LastDisabled = time.Now().UTC()
				_, err = f.trust.Put(tx, current, current.Revision, current.LinkSeq, mfa.TrustCauseFlagOff, current.LastDisabled)
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	if idp != nil {
		beforeCallback = idp.beforeCallback(t)
	}
	crossed := crossedTheChange(idp)
	var authorize func(*http.Request)
	if mode == "Desktop" {
		authorize = nativeLinkAnswer(t, f.a, f.b, f.id, beforeCallback, off, crossed)
	} else {
		form, err := json.Marshal(map[string]string{"email": fixtureEmail, "password": fixturePassword})
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/auth/login", bytes.NewReader(form))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		f.a.handleLogin(w, req)
		c, err := mfaclient.Required(w.Code, w.Body.Bytes())
		if err != nil || w.Code != http.StatusForbidden || c == nil || len(c.Factors) != 1 || c.Factors[0].ID != f.link || c.Factors[0].Kind != "link" {
			t.Fatalf("expected the link alone, status %d", w.Code)
		}
		authorize = browserLinkAnswer(t, f.a, f.b, c.Ticket, f.link, beforeCallback, off)
	}
	created := f.sessions.snapshot()[before:]
	epoch := f.settled(t, idp)
	if off {
		if len(created) != 0 {
			t.Fatal("refused callback created a session")
		}
		f.hintUntouched(t)
		login, err := f.a.authSvc.Login(ctx, fixtureEmail, fixturePassword, "ua", "ip")
		if err != nil || login.Restricted {
			t.Fatalf("password opening after flag off: %v", err)
		}
		return
	}
	if len(created) != 1 {
		t.Fatalf("sessions created: %d", len(created))
	}
	if crossed {
		f.hintUntouched(t)
	}
	proofs := f.proofsOf(t, created[0])
	if len(proofs) != 2 || proofs[0].Method != mfa.KindPassword || proofs[0].Challenge != proofs[1].Challenge || !f.callbackProof(proofs[1], epoch) {
		t.Fatal("session does not carry the password and link evidence together")
	}
	peer := f.a
	if mode == "Desktop" {
		peer = f.b
	}
	f.reachesTeam(t, peer, created[0], authorize, crossed)
}
