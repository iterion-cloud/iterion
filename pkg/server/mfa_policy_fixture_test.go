package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/iterion-cloud/iterion/pkg/audit"
	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/orgsso"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/mfatest"
	"github.com/iterion-cloud/iterion/pkg/pat"
	"github.com/iterion-cloud/iterion/pkg/secrets"
)

const (
	policyPlatform    = "/api/admin/mfa/policy"
	policyMe          = "/api/me/mfa/policy"
	policyX           = "/api/teams/tx/mfa/policy"
	policyY           = "/api/teams/ty/mfa/policy"
	policyOrg         = "/api/orgs/oy/mfa/policy"
	policyReadX       = "/api/teams/tx/members"
	policyReadY       = "/api/teams/ty/members"
	policyOrgRequire  = `{"roles":{"org:member":{"required":true,"minimum":"aal2"}}}`
	policyRequire     = `{"roles":{"team:member":{"required":true,"minimum":"aal2"}}}`
	policyWithdraw    = `{"roles":{"team:member":{"required":true,"minimum":"aal2"}},"totp_algorithms":["SHA512"]}`
	policyMemberEmail = "mfa-member@example.test"
)

type policyFixture struct {
	users *identity.MemoryStore
	*testing.T
	a, b          *Server
	admin, member auth.LoginResult
	audit         *audit.MemoryStore
	claim, armed  time.Time
	known         bool
	providers     orgsso.Store
	evidence      auth.MemoryEvidence
}

func policyWitness(t *testing.T, name string, run func(*policyFixture)) {
	t.Helper()
	policyScenario(t, name, true, "", run)
}

func policyScenario(t *testing.T, name string, records bool, declared string, run func(*policyFixture), configure ...func(*auth.Config)) {
	t.Helper()
	policyScenarioOn(t, name, records, declared, nil, run, configure...)
}

// policyScenarioOn is policyScenario over a factor store the caller wraps,
// for scenarios that inject store failures.
func policyScenarioOn(t *testing.T, name string, records bool, declared string, factors func(*mfa.MemoryStore) mfa.Store, run func(*policyFixture), configure ...func(*auth.Config)) {
	t.Helper()
	t.Run(name, func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := &policyFixture{T: t, users: identity.NewMemoryStore(), known: true, providers: orgsso.NewMemoryStore(), audit: audit.NewMemoryStore()}
			var id auth.Identity
			pats := pat.NewMemoryStore()
			f.a, f.b, id, _ = platformTestPods(t, declared, pats, platformTestConfig{users: f.users, authOnly: true, providers: f.providers, evidence: &f.evidence, configure: configure, factors: factors})
			var err error
			ctx := t.Context()
			f.member, err = f.a.authSvc.Register(ctx, policyMemberEmail, fixturePassword, "Member", "", "ua", "ip")
			if err != nil {
				t.Fatal(err)
			}
			f.admin, err = f.b.authSvc.Login(ctx, fixtureEmail, fixturePassword, "ua", "ip")
			if err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"x", "y"} {
				seedOrg(t, f.a, "o"+name, "org-"+name)
				seedTeamInOrg(t, f.a, "t"+name, "o"+name)
				seedTeamGrant(t, f.a, f.member.User.ID, "t"+name, identity.RoleMember)
				seedTeamGrant(t, f.a, id.UserID, "t"+name, identity.RoleAdmin)
				seedOrgRow(t, f.a, f.member.User.ID, "o"+name, identity.OrgRoleMember)
				seedOrgRow(t, f.a, id.UserID, "o"+name, identity.OrgRoleAdmin)
			}
			keys := secrets.NewMemoryApiKeyStore()
			for _, s := range []*Server{f.a, f.b} {
				s.auditStore, s.apiKeys, s.pats = f.audit, keys, pats
				s.registerBYOKRoutes()
				s.wirePATState()
				s.registerPATRoutes()
				s.authSvc.SetEnforcementObserver(func() (time.Time, time.Time, bool) { return f.claim, f.armed, f.known })
				if records {
					f.armRecords(s)
				}
			}
			run(f)
		})
	})
}

func (f *policyFixture) armRecords(s *Server) {
	f.Helper()
	if err := s.authSvc.ArmRecords(f.Context(), time.Now(), map[string]bool{f.admin.User.ID: true}); err != nil {
		f.Fatal(err)
	}
}

func (f *policyFixture) arm() {
	f.claim, f.armed = time.Now(), time.Now()
}

// armIdPTrust reads mfa-idp-trust-armed armed on both pods through its
// predecessors (D-31): enforcement and step-up read armed first, or the
// pods answer the unknown state, on which a refusal could pass vacuously.
func (f *policyFixture) armIdPTrust() {
	f.Helper()
	if f.armed.IsZero() {
		f.arm()
	}
	for _, s := range []*Server{f.a, f.b} {
		s.authSvc.SetStepUpObserver(func() (time.Time, time.Time, bool) { return f.claim, f.armed, f.known })
		s.authSvc.SetIdPTrustObserver(func() (time.Time, time.Time, bool) {
			at := time.Now().Add(-time.Minute)
			return at, at, true
		})
	}
}

func (f *policyFixture) do(s *Server, access, method, path, body string, status int, headers ...string) *httptest.ResponseRecorder {
	f.Helper()
	r := httptest.NewRequestWithContext(f.Context(), method, path, bytes.NewBufferString(body))
	if access != "" {
		r.Header.Set("Authorization", "Bearer "+access)
	}
	for i := 0; i < len(headers); i += 2 {
		r.Header.Add(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	s.authMiddleware(s.mux).ServeHTTP(w, r)
	if w.Code != status {
		var failure struct {
			Code string `json:"error_code"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &failure)
		f.Fatalf("%s %s returned %d (%s), want %d", method, path, w.Code, failure.Code, status)
	}
	if s.requestPolicy(r).policyEndpoint && w.Header().Get("Cache-Control") != "no-store" {
		f.Fatal("policy response allowed caching")
	}
	return w
}

func policyResult[T any](t *testing.T, w *httptest.ResponseRecorder) T {
	t.Helper()
	var response T
	if json.Unmarshal(w.Body.Bytes(), &response) != nil {
		t.Fatal("missing or malformed response")
	}
	return response
}

func (f *policyFixture) code(w *httptest.ResponseRecorder, want string) {
	f.Helper()
	if got := policyResult[struct {
		Code string `json:"error_code"`
	}](f.T, w).Code; got != want {
		f.Fatalf("error code %q, want %q", got, want)
	}
}

func (f *policyFixture) get(path string) mfa.PolicyView {
	f.Helper()
	return policyResult[mfa.PolicyView](f.T, f.do(f.b, f.admin.AccessToken, "GET", path, "", 200))
}

func policyBody(revision int64, raw string) string {
	return fmt.Sprintf(`{"revision":%d,"policy":%s}`, revision, raw)
}

func (f *policyFixture) put(path, raw string) mfa.PolicyView {
	f.Helper()
	old := f.get(path)
	w := f.do(f.a, f.admin.AccessToken, "PUT", path, policyBody(old.Revision, raw), 200)
	result := policyResult[mfa.PolicyView](f.T, w)
	if result.Revision != old.Revision+1 || result.Scope != old.Scope || result.Armed != !f.armed.IsZero() {
		f.Fatal("policy did not advance on the requested scope")
	}
	return result
}

type policyAnswers struct {
	totp     func() string
	recovery string
}

func (f *policyFixture) enroll(legacy bool) policyAnswers {
	f.Helper()
	var answers policyAnswers
	f.member, answers = f.firstEnrollment(f.b, f.member, legacy)
	return answers
}

func (f *policyFixture) enrollAccount(login auth.LoginResult, legacy bool) auth.LoginResult {
	f.Helper()
	return f.enrollThrough(f.b, login, legacy)
}

func (f *policyFixture) enrollThrough(finish *Server, login auth.LoginResult, legacy bool) auth.LoginResult {
	f.Helper()
	current, _ := f.firstEnrollment(finish, login, legacy)
	return current
}

func (f *policyFixture) firstEnrollment(finish *Server, login auth.LoginResult, legacy bool) (auth.LoginResult, policyAnswers) {
	f.Helper()
	result, generate := f.addTOTP(finish, login, legacy, mfa.TransportClassical)
	if result.Session == nil || len(result.Codes) < 2 {
		f.Fatal("first enrollment missing session or recovery batch")
	}
	return *result.Session, policyAnswers{totp: generate, recovery: result.Codes[0]}
}

func (f *policyFixture) addTOTP(finish *Server, login auth.LoginResult, legacy bool, transport mfa.Transport) (auth.FactorResult, func() string) {
	f.Helper()
	ctx := f.Context()
	id, err := f.a.signer.Verify(login.AccessToken)
	if err != nil {
		f.Fatal("invalid fixture login")
	}
	e, err := f.a.authSvc.BeginTOTP(ctx, id, transport)
	if err != nil {
		f.Fatal(err)
	}
	code := mfatest.Code
	if legacy {
		code = mfatest.LegacyCode
	}
	generate := func() string { return code(f.T, e.URI, time.Now()) }
	result, err := finish.authSvc.FinishTOTP(ctx, id, e.ID, e.Ticket, generate(), transport, "ua", "ip")
	if err != nil || result.Downgraded != legacy {
		f.Fatalf("enrollment failed, status %v", err)
	}
	return result, generate
}

// Pin the next password login as well as the requests used to set up the scenario.
func (f *policyFixture) selectTeam(team string) {
	f.Helper()
	f.do(f.b, f.member.AccessToken, "POST", "/api/auth/me/team/"+team, "", 200)
	user, err := f.a.authStore().GetUser(f.Context(), f.member.User.ID)
	if err != nil || user.DefaultTeamID != team {
		f.Fatal("sign-in would land in the wrong team")
	}
}

// Verify the actual challenge across pods. An empty method expects the
// password alone to finish sign-in, even for a restricted outcome.
func (f *policyFixture) signIn(team string, method mfa.Kind, code string, restricted bool) auth.LoginResult {
	f.Helper()
	res, err := f.a.authSvc.Login(f.Context(), policyMemberEmail, fixturePassword, "ua", "ip")
	if method != "" {
		res = f.answer(res, err, method, code)
	} else if err != nil {
		f.Fatal(err)
	}
	if res.User.ID != f.member.User.ID || res.AccessToken == "" || res.ActiveTeamID != team || res.Restricted != restricted {
		f.Fatalf("sign-in at %s returned team %q, restricted=%t, want restricted=%t", team, res.ActiveTeamID, res.Restricted, restricted)
	}
	return res
}

func (f *policyFixture) pending(initial auth.LoginResult, err error) mfa.Prompt {
	f.Helper()
	if initial.AccessToken != "" || initial.RefreshToken != "" {
		f.Fatal("issued credentials before the challenge was answered")
	}
	var ch *auth.ChallengeError
	if !errors.As(err, &ch) || ch.Prompt.Ticket == "" || len(ch.Prompt.Factors) == 0 {
		f.Fatal("missing second-factor challenge")
	}
	return ch.Prompt
}

func (f *policyFixture) answer(initial auth.LoginResult, err error, method mfa.Kind, code string) auth.LoginResult {
	f.Helper()
	prompt := f.pending(initial, err)
	result, err := f.b.authSvc.VerifySecondFactor(f.Context(), prompt.Ticket, method, "", code, "ua", "ip")
	if err != nil {
		f.Fatal(err)
	}
	return result
}

// A recovery code is itself a held factor under Rule 11. Remove the batch
// through the owner API for fixtures that require TOTP to be the only one.
func (f *policyFixture) withoutRecovery() {
	f.Helper()
	rows := policyResult[factorListResponse](f.T, f.do(f.a, f.member.AccessToken, "GET", "/api/me/mfa", "", 200)).Factors
	for _, row := range rows {
		if row.Method == mfa.KindRecovery {
			f.do(f.b, f.member.AccessToken, "DELETE", "/api/me/mfa/factors/"+row.ID, "", 200)
			return
		}
	}
	f.Fatal("enrollment did not create a recovery batch")
}

func (f *policyFixture) challenge() {
	f.Helper()
	f.pending(f.b.authSvc.Login(f.Context(), policyMemberEmail, fixturePassword, "ua", "ip"))
}

func (f *policyFixture) mint(access, team string) patCreatedView {
	f.Helper()
	body := fmt.Sprintf(`{"name":"fixture","team_id":%q}`, team)
	w := f.do(f.a, access, http.MethodPost, "/api/me/tokens", body, 201)
	v := policyResult[patCreatedView](f.T, w)
	if v.PAT.TeamID != team || v.PAT.ID == "" || v.Token == "" {
		f.Fatal("wrong pin or missing credential")
	}
	return v
}

func (f *policyFixture) access(key, path string, status int) {
	f.Helper()
	w := f.do(f.b, key, http.MethodGet, path, "", status)
	if status == 403 {
		f.code(w, "mfa_pat_refused")
	}
}

func (f *policyFixture) auditCount(action, target string, count int) {
	f.Helper()
	synctest.Wait()
	rows, err := f.audit.ListPlatform(f.Context(), audit.Page{Action: action, TargetID: target})
	if err != nil || len(rows) != count {
		f.Fatalf("audit %s got %d events, want %d", action, len(rows), count)
	}
}
