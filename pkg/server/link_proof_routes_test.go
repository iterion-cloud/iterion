package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/deeplink"
	"github.com/iterion-cloud/iterion/pkg/internal/mfatest"
)

const linkProofs = "/api/me/mfa/link-proofs"

// genericReauth is the deployment's generic connector, answering what the
// test signed in.
type genericReauth struct{ reauthConnector }

func (*genericReauth) Name() string { return oidc.GenericSlug }

// protectedMember is a member whose link to the flagged deployment provider
// alone protects the account, and the connector that signs it in.
type protectedMember struct {
	*trustRoutes
	idp *genericReauth
}

func protectedRoute(t *testing.T, name string, run func(*protectedMember)) {
	t.Helper()
	trustRoute(t, name, func(w *trustRoutes) {
		w.deployment(w.idp.URL)
		w.put(deploymentTrust, trustBodyOf(true, `[]`, "", 0), 200)
		m := &protectedMember{w, &genericReauth{}}
		m.offers(m.idp)
		m.idp.ext = oidc.ExternalUser{Provider: oidc.GenericSlug, Subject: "member", Email: policyMemberEmail}
		start := w.do(w.a, w.member.AccessToken, "GET", "/api/me/sso/sso/link/start?format=json", "", 200)
		if loc := m.back(start, w.member.AccessToken, "code=example"); !strings.Contains(loc, "sso_linked=") {
			w.Fatalf("the link answered %s", loc)
		}
		m.signsIn("hwk")
		run(m)
	})
}

func (m *protectedMember) offers(connectors ...oidc.Connector) {
	states := oidc.NewMemoryStateStore(time.Minute)
	for _, s := range []*Server{m.a, m.b} {
		s.oidcRegistry, s.oidcStates = oidc.NewRegistry(), states
		for _, c := range connectors {
			s.oidcRegistry.Register(c)
		}
	}
}

// signsIn makes the provider answer a sign-in of now by the methods amr.
func (m *protectedMember) signsIn(amr ...string) {
	rec := m.trustRecord(mfa.DeploymentKey(oidc.GenericSlug))
	m.idp.ext.AuthTime = time.Now()
	m.idp.ext.Proof = &oidc.IDProof{Subject: "member", Issuer: rec.Binding.Issuer, Binding: rec.Binding, AMR: amr, ExchangeHTTPS: true,
		Key:        oidc.VerifiedKey{Alg: "PS384", RSABits: 3072, KeyID: "k", Use: "sig", JWKSURL: rec.Binding.JWKS},
		Generation: oidc.TrustGeneration{Key: string(mfa.DeploymentKey(oidc.GenericSlug)), Epoch: rec.Epoch}}
}

// back is the provider's redirect to the callback with query, in the
// browser that started the flow and holds access; "" is one that holds no
// cookie. It answers where the callback sends it.
func (m *protectedMember) back(start *httptest.ResponseRecorder, access, query string) string {
	m.Helper()
	uri, err := url.Parse(policyResult[linkAuthorization](m.T, start).URL)
	if err != nil || uri.Query().Get("state") == "" {
		m.Fatal("missing authorization handoff")
	}
	r := httptest.NewRequestWithContext(m.Context(), "GET", "/api/auth/oidc/sso/callback?"+query+"&state="+url.QueryEscape(uri.Query().Get("state")), nil)
	if access != "" {
		r.AddCookie(start.Result().Cookies()[0])
		r.AddCookie(&http.Cookie{Name: authCookieName, Value: access})
	}
	w := httptest.NewRecorder()
	m.a.authMiddleware(m.a.mux).ServeHTTP(w, r)
	if w.Code != http.StatusFound {
		m.Fatalf("the callback answered %d %s", w.Code, w.Body.String())
	}
	for _, c := range w.Result().Cookies() {
		if c.Name == authCookieName {
			m.Fatal("a link's proof replaced the session")
		}
	}
	return w.Header().Get("Location")
}

// owed is the one need the first enrolment's refusal names.
func (m *protectedMember) owed() auth.LinkProofNeed {
	m.Helper()
	w := m.do(m.a, m.member.AccessToken, "POST", stepUpBegin, "", 403)
	refusal := policyResult[linkProofRequired](m.T, w)
	if len(refusal.Missing) != 1 {
		m.Fatalf("refused with %+v", refusal)
	}
	want := auth.LinkProofNeed{Purpose: mfa.ForFirstEnrolment, Target: m.member.User.ID, LinkID: refusal.Missing[0].LinkID, Provider: "sso", By: auth.LinkProofAsked}
	if refusal.ErrorCode != "link_proof_required" || refusal.Error == "" || refusal.Missing[0] != want || want.LinkID == "" || w.Header().Get("Cache-Control") != "no-store" {
		m.Fatalf("refused with %+v", refusal)
	}
	return refusal.Missing[0]
}

func (m *protectedMember) listed(want ...string) {
	m.Helper()
	got := policyResult[linkProofsResponse](m.T, m.do(m.b, m.member.AccessToken, "GET", linkProofs+"?purpose=first_enrolment&target="+m.member.User.ID, "", 200))
	if len(got.Owed) != len(want) {
		m.Fatalf("listed %+v", got.Owed)
	}
	for i, by := range want {
		if got.Owed[i].SatisfiedBy != by {
			m.Fatalf("listed %+v, want it satisfied by %q", got.Owed[i], by)
		}
	}
}

func (m *protectedMember) asks(query, next string, need auth.LinkProofNeed) *httptest.ResponseRecorder {
	m.Helper()
	body, err := json.Marshal(linkProofRequest{Purpose: need.Purpose, Target: need.Target, LinkID: need.LinkID, Next: next})
	if err != nil {
		m.Fatal(err)
	}
	return m.do(m.b, m.member.AccessToken, "POST", linkProofs+query, string(body), 200)
}

func (m *protectedMember) returns(loc, path string, want ...string) {
	m.Helper()
	u, err := url.Parse(loc)
	if err != nil || (u.Scheme+"://"+u.Host+u.Path != path && u.Path != path) {
		m.Fatalf("returned to %s, want %s", loc, path)
	}
	for i := 0; i < len(want); i += 2 {
		if u.Query().Get(want[i]) != want[i+1] {
			m.Fatalf("returned to %s, want %s=%s", loc, want[i], want[i+1])
		}
	}
}

// TestLinkProofRoutes: a refused enrolment names the link's proof it owes,
// the provider gives it in the browser that asked, and the enrolment then
// goes through.
func TestLinkProofRoutes(t *testing.T) {
	protectedRoute(t, "Browser", func(m *protectedMember) {
		need := m.owed()
		m.listed("")
		start := m.asks("", "/account?tab=security", need)
		if m.idp.age != 15*time.Minute || start.Header().Get("Cache-Control") != "no-store" {
			m.Fatalf("the provider is asked for a sign-in of %s", m.idp.age)
		}
		m.returns(m.back(start, m.member.AccessToken, "code=example"), "/account", "tab", "security", "link_proof", "done")
		m.listed("receipt")
		if row := m.audited("", "mfa.link_proof_given", 1); row.TargetID != m.member.User.ID || row.Meta["provider"] != "sso" || row.Meta["purpose"] != "first_enrolment" {
			m.Fatalf("audited %+v", row)
		}
		m.returns(m.back(start, m.member.AccessToken, "code=example"), "/login", "sso_error", ssoErrStateExpired)
		m.enrols(m.member.AccessToken)
	})
	protectedRoute(t, "Refused", func(m *protectedMember) {
		need := m.owed()
		m.signsIn("pwd")
		m.returns(m.back(m.asks("", "", need), m.member.AccessToken, "code=example"), deeplink.Path("/account"), "link_proof_error", ssoErrProofRejected)
		m.returns(m.back(m.asks("", "/account?tab=security", need), m.member.AccessToken, "error=access_denied"), "/account", "tab", "security", "link_proof_error", ssoErrProviderReturned, "sso_provider", m.idp.Display())
		// Another session's browser: no exchange is made.
		m.signsIn("hwk")
		before := m.idp.exchanges
		m.returns(m.back(m.asks("", "", need), m.admin.AccessToken, "code=example"), deeplink.Path("/account"), "link_proof_error", ssoErrStateExpired)
		m.returns(m.back(m.asks("", "", need), "", "code=example"), "/login", "sso_error", ssoErrAgentBinding)
		if m.idp.exchanges != before {
			m.Fatal("the provider's code was exchanged for another session")
		}
		m.listed("")
		m.owed()
		m.audited("", "mfa.link_proof_given", 0)
	})
	// A native client's return would let whoever signs in at the provider
	// prove for the session that asked. The start refuses it, and so does
	// the callback of a flow that some other start wrote.
	protectedRoute(t, "Desktop", func(m *protectedMember) {
		const loopback = "http://127.0.0.1:41234/callback"
		need := m.owed()
		body, err := json.Marshal(linkProofRequest{Purpose: need.Purpose, Target: need.Target, LinkID: need.LinkID})
		if err != nil {
			m.Fatal(err)
		}
		for _, next := range []string{loopback, "https://unrelated.example/"} {
			m.do(m.a, m.member.AccessToken, "POST", linkProofs+"?desktop=1&next="+url.QueryEscape(next), string(body), 400)
		}
		m.signsIn("hwk")
		start := m.asks("", "", need)
		uri, err := url.Parse(policyResult[linkAuthorization](m.T, start).URL)
		if err != nil {
			m.Fatal(err)
		}
		pending, err := m.a.oidcStates.Take(m.Context(), uri.Query().Get("state"))
		if err != nil {
			m.Fatal(err)
		}
		pending.Desktop, pending.DesktopRedirect, pending.AgentBinding = true, loopback, ""
		if err := m.a.oidcStates.Put(m.Context(), pending); err != nil {
			m.Fatal(err)
		}
		before := m.idp.exchanges
		m.returns(m.back(start, "", "code=example"), loopback, "sso_error", ssoErrStateExpired)
		if m.idp.exchanges != before {
			m.Fatal("the provider was asked for the identity of a refused return")
		}
		m.listed("")
	})
	protectedRoute(t, "ProviderNotOffered", func(m *protectedMember) {
		need := m.owed()
		m.offers()
		m.code(m.do(m.a, m.member.AccessToken, "POST", stepUpBegin, "", 403), "admin_reset_required")
		body, err := json.Marshal(linkProofRequest{Purpose: need.Purpose, Target: need.Target, LinkID: need.LinkID})
		if err != nil {
			m.Fatal(err)
		}
		refusal := policyResult[linkProofRequired](m.T, m.do(m.b, m.member.AccessToken, "POST", linkProofs, string(body), 403))
		if len(refusal.Missing) != 1 || refusal.Missing[0].By != auth.LinkProofNever {
			m.Fatalf("refused with %+v", refusal)
		}
	})
	protectedRoute(t, "Unlink", func(m *protectedMember) {
		w := m.do(m.a, m.member.AccessToken, "DELETE", "/api/me/sso/links/sso/member", "", 403)
		if got := policyResult[linkProofRequired](m.T, w); len(got.Missing) != 1 || got.Missing[0].Purpose != mfa.ForUnlink || got.Missing[0].Target != "sso" || w.Header().Get("Cache-Control") != "no-store" {
			m.Fatalf("refused with %+v %v", got, w.Header())
		}
	})
	protectedRoute(t, "Requests", func(m *protectedMember) {
		need := m.owed()
		body, err := json.Marshal(linkProofRequest{Purpose: need.Purpose, Target: need.Target, LinkID: need.LinkID})
		if err != nil {
			m.Fatal(err)
		}
		m.do(m.a, "", "GET", linkProofs+"?purpose=unlink&target=sso", "", 401)
		m.do(m.a, "", "POST", linkProofs, "{}", 401)
		m.do(m.a, m.member.AccessToken, "POST", linkProofs, "{", 400)
		m.do(m.a, m.member.AccessToken, "POST", linkProofs, "{}", 403)
		m.do(m.a, m.member.AccessToken, "POST", linkProofs, string(body), 403, "Origin", "https://unrelated.example")
		m.do(m.a, m.member.AccessToken, "POST", linkProofs, string(body), 200)
		m.do(m.a, m.member.AccessToken, "GET", linkProofs, "", 403)
	})
}

// enrols adds access's first authenticator, begun on one pod and finished on
// the other.
func (w *trustRoutes) enrols(access string) {
	w.Helper()
	e := policyResult[beginFactorResponse](w.T, w.do(w.a, access, "POST", stepUpBegin, "", 200))
	body, err := json.Marshal(enrollFactorRequest{ID: e.ID, Ticket: e.Ticket, Code: mfatest.Code(w.T, e.URI, time.Now())})
	if err != nil {
		w.Fatal(err)
	}
	w.do(w.b, access, "POST", "/api/me/mfa/totp/finish", string(body), 200)
}

// TestW705RecoveryOverHTTP: an account whose links cannot give the proofs its
// first enrolment owes takes the administrator's reset, whose temporary
// password proves the enrolment instead (ADR-191 §4).
func TestW705RecoveryOverHTTP(t *testing.T) {
	trustRoute(t, "ProviderDisabled", func(w *trustRoutes) {
		w.sealed()
		w.on()
		w.connects(w.member)
		// A disabled provider signs nobody in, and its flag still protects.
		w.do(w.a, w.admin.AccessToken, "PATCH", orgProvider, `{"kind":"oidc","enabled":false,"issuer_url":"`+w.idp.URL+`","client_id":"app","default_role":"member"}`, 200)
		if v := w.read(orgTrust); v.State != auth.ProviderTrustOn {
			w.Fatalf("the disabled provider's trust reads %+v", v)
		}
		query := linkProofs + "?purpose=first_enrolment&target=" + w.member.User.ID
		if got := policyResult[linkProofsResponse](w.T, w.do(w.b, w.member.AccessToken, "GET", query, "", 200)); len(got.Owed) != 1 || got.Owed[0].By != auth.LinkProofNever {
			w.Fatalf("listed %+v", got.Owed)
		}
		w.code(w.do(w.a, w.member.AccessToken, "POST", stepUpBegin, "", 403), "admin_reset_required")
		w.reset()
	})
	protectedRoute(t, "CarriedProofCrossed", func(m *protectedMember) {
		// The proof that opened the session stops describing the provider
		// once it was re-pointed and returned: the enrolment owes a new one,
		// which the same session gives.
		login, err := m.a.authSvc.LoginWithExternal(m.Context(), m.idp.ext, "ua", "ip")
		if err != nil {
			m.Fatal(err)
		}
		m.member = login
		m.listed("session")
		for _, client := range []string{"rotated", "app"} {
			m.deploymentAs(m.trustRoutes.idp.URL, client)
			m.put(deploymentTrust, trustBodyOf(true, "[]", "", m.trustRecord(mfa.DeploymentKey(oidc.GenericSlug)).Revision), 200)
		}
		m.offers(m.idp)
		need := m.owed()
		m.listed("")
		m.signsIn("hwk")
		m.returns(m.back(m.asks("", "", need), m.member.AccessToken, "code=example"), deeplink.Path("/account"), "link_proof", "done")
		m.listed("receipt")
		m.enrols(m.member.AccessToken)
	})
}

// reset is the administrator's reset of the member, who signs in with the
// temporary password, sets its own, and enrols in that session.
func (w *trustRoutes) reset() {
	w.Helper()
	answer := policyResult[adminResetPasswordResponse](w.T, w.do(w.a, w.admin.AccessToken, "POST", "/api/admin/users/"+w.member.User.ID+"/reset-password", "", 200))
	login, err := w.b.authSvc.ChangePasswordPending(w.Context(), policyMemberEmail, answer.TempPassword, "the member's own passphrase", "ua", "ip")
	if err != nil {
		w.Fatal(err)
	}
	if got := policyResult[linkProofsResponse](w.T, w.do(w.b, login.AccessToken, "GET", linkProofs+"?purpose=first_enrolment&target="+w.member.User.ID, "", 200)); got.Owed == nil || len(got.Owed) != 0 {
		w.Fatalf("a designated password still owes %+v", got.Owed)
	}
	w.enrols(login.AccessToken)
}
