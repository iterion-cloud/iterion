package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/audit"
	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/idpbind"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/auth/orgsso"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// trustIdP publishes one discovery document, over TLS and in plaintext. Its
// servers run outside the scenario's bubble and keep no connection: a
// goroutine waiting on the network never lets synctest.Wait return.
type trustIdP struct {
	*httptest.Server
	plain       *httptest.Server
	discoveries atomic.Int32

	mu sync.Mutex
	// doc overrides the document's fields; "" removes one.
	doc map[string]string
	// redirect sends the discovery elsewhere; status answers it instead.
	redirect string
	status   int
}

func newTrustIdP(t testing.TB) *trustIdP {
	t.Helper()
	p := &trustIdP{}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/.well-known/openid-configuration" {
			http.NotFound(w, r)
			return
		}
		p.discoveries.Add(1)
		p.mu.Lock()
		defer p.mu.Unlock()
		switch {
		case p.redirect != "":
			http.Redirect(w, r, p.redirect, http.StatusFound)
			return
		case p.status != 0:
			w.WriteHeader(p.status)
			return
		}
		doc := map[string]string{"issuer": p.URL, "authorization_endpoint": p.URL + "/authorize", "token_endpoint": p.URL + "/token", "userinfo_endpoint": p.URL + "/userinfo", "jwks_uri": p.URL + "/jwks"}
		maps.Copy(doc, p.doc)
		_ = json.NewEncoder(w).Encode(doc)
	})
	p.Server, p.plain = httptest.NewTLSServer(handler), httptest.NewServer(handler)
	t.Cleanup(p.Close)
	t.Cleanup(p.plain.Close)
	p.Client().Transport.(*http.Transport).DisableKeepAlives = true
	return p
}

func (p *trustIdP) publish(edit func(*trustIdP)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	edit(p)
}

// trustRoutes is org ox's OIDC provider p, whose trust record the migration
// left off, on two pods that read the trust step armed.
type trustRoutes struct {
	*policyFixture
	idp *trustIdP
	key mfa.ProviderKey
}

const orgTrust = "/api/orgs/ox/sso/providers/p/trust"

func trustRoute(t *testing.T, name string, run func(*trustRoutes)) {
	t.Helper()
	idp := newTrustIdP(t)
	policyScenario(t, name, true, "", func(f *policyFixture) {
		w := &trustRoutes{policyFixture: f, idp: idp}
		w.armIdPTrust()
		w.provider("p", w.idp.URL)
		w.key = mfa.OrgKey("ox", (orgsso.OrgSSOProvider{ID: "p"}).OIDCSlug())
		if err := w.a.authSvc.EnsureTrustRecord(w.Context(), w.key); err != nil {
			f.Fatal(err)
		}
		for _, s := range []*Server{w.a, w.b} {
			s.orgSSO, s.orgOIDCHTTP = w.providers, w.idp.Client()
			s.registerOrgSSORoutes()
			s.authSvc.SetTrustAudit(TrustAuditWriter(f.audit, f.Logf))
		}
		run(w)
	})
}

// provider creates an org provider row of ox and names it in the catalog.
func (w *trustRoutes) provider(id, issuer string) {
	w.Helper()
	team, err := w.a.firstTeamInOrg(w.Context(), "ox")
	if err != nil {
		w.Fatal(err)
	}
	row := orgsso.OrgSSOProvider{ID: id, TenantID: team, Kind: orgsso.KindOIDC, Enabled: true, IssuerURL: issuer, ClientID: "app", DefaultRole: identity.RoleMember, CreatedAt: time.Now()}
	if err := w.providers.Create(w.Context(), row); err != nil {
		w.Fatal(err)
	}
	w.evidence.Catalog = append(w.evidence.Catalog, auth.ProviderFact{ID: id, TeamID: team, Kind: orgsso.KindOIDC, DefaultRole: row.DefaultRole})
}

func trustBodyOf(on bool, amr, family string, revision int64) string {
	return fmt.Sprintf(`{"idp_satisfies_mfa":%t,"required_amr":%s,"issuer_family":%q,"if_revision":%d}`, on, amr, family, revision)
}

const pinnedKey = `[["pin","hwk"]]`

// put submits a trust body as ox's admin and checks its status.
func (w *trustRoutes) put(path, body string, status int, headers ...string) *httptest.ResponseRecorder {
	w.Helper()
	return w.do(w.a, w.admin.AccessToken, "PUT", path, body, status, headers...)
}

func (w *trustRoutes) read(path string) auth.ProviderTrustView {
	w.Helper()
	return policyResult[auth.ProviderTrustView](w.T, w.do(w.b, w.admin.AccessToken, "GET", path, "", 200))
}

// on turns the flag on through the route.
func (w *trustRoutes) on() auth.ProviderTrustView {
	w.Helper()
	v := policyResult[auth.ProviderTrustView](w.T, w.put(orgTrust, trustBodyOf(true, pinnedKey, "", w.read(orgTrust).Revision), 200))
	if v.State != auth.ProviderTrustOn {
		w.Fatalf("a flag just set reads %+v", v)
	}
	return v
}

// audited is the tenant's one row of action.
func (w *trustRoutes) audited(tenant, action string, count int) audit.Event {
	w.Helper()
	var found []audit.Event
	for _, row := range w.auditRows(tenant) {
		if row.Action == action {
			found = append(found, row)
		}
	}
	if len(found) != count {
		w.Fatalf("%d audit rows %s: %+v, want %d", len(found), action, found, count)
	}
	if count == 0 {
		return audit.Event{}
	}
	return found[0]
}

func (w *trustRoutes) warned(v auth.ProviderTrustView, want ...string) {
	w.Helper()
	if got := strings.Join(v.Warnings, ","); got != strings.Join(want, ",") {
		w.Fatalf("warnings %q, want %q", got, strings.Join(want, ","))
	}
}

// TestOrgProviderTrustRoute drives the trust of an org's provider through
// the mounted route, over a discovery the provider publishes.
func TestOrgProviderTrustRoute(t *testing.T) {
	trustRoute(t, "FlagOn", func(w *trustRoutes) {
		before := w.read(orgTrust)
		if before.State != auth.ProviderTrustOff || before.IdPSatisfiesMFA || before.Issuer != "" || !before.Armed || before.Refused || before.RequiredAMR == nil || before.Key != w.key {
			w.Fatalf("read %+v before any act", before)
		}
		const act = "6a1d6e522ad74f8c9a1e0a4f6f0b7a11"
		body := trustBodyOf(true, pinnedKey, "", before.Revision)
		got := policyResult[auth.ProviderTrustView](w.T, w.put(orgTrust, body, 200, "Idempotency-Key", act))
		if got.State != auth.ProviderTrustOn || !got.IdPSatisfiesMFA || got.Revision != before.Revision+1 || got.Issuer != idpbind.Issuer(w.idp.URL) || got.JWKSURI != idpbind.Canonical(w.idp.URL+"/jwks") ||
			got.EffectiveFamily != mfa.FamilyGeneric || got.IssuerFamily != "" || got.LastEnabled == nil || fmt.Sprint(got.RequiredAMR) != "[[hwk pin]]" {
			w.Fatalf("answered %+v", got)
		}
		w.warned(got, auth.TrustWarnNoSignIn)
		if other := w.read(orgTrust); other.State != auth.ProviderTrustOn || other.Revision != got.Revision {
			w.Fatalf("the other pod reads %+v", other)
		}
		row := w.audited("ox", "org_sso.trust_changed", 1)
		if b, a := row.Meta["before"].(map[string]any), row.Meta["after"].(map[string]any); row.TargetID != "p" || row.ActorID != w.admin.User.ID || row.Meta["act_id"] != act ||
			b["idp_satisfies_mfa"] != false || a["idp_satisfies_mfa"] != true || a["required_amr_sets"] != 1 || row.Meta["plaintext_binding"] != nil {
			w.Fatalf("audited %+v", row)
		}
		// The answer was lost and the client submits again: the act answers
		// from its receipt, on the other pod too, and discovers nothing.
		seen := w.idp.discoveries.Load()
		receipt := policyResult[ActReceipt](w.T, w.do(w.b, w.admin.AccessToken, "PUT", orgTrust, body, 200, "Idempotency-Key", act))
		if !receipt.Done || receipt.ActID != act || w.idp.discoveries.Load() != seen {
			w.Fatalf("replayed %+v after %d discoveries, %d before", receipt, w.idp.discoveries.Load(), seen)
		}
		// Another act over the revision that act moved is refused for good.
		w.code(w.put(orgTrust, body, 409), "provider_changed")
		if w.idp.discoveries.Load() != seen {
			w.Fatal("a body over a stale revision made a discovery")
		}
		// The same key names that act alone.
		w.provider("q", w.idp.URL)
		for _, other := range []struct{ path, body string }{
			{orgTrust, trustBodyOf(false, pinnedKey, "", before.Revision)},
			{orgTrust, trustBodyOf(true, `[["fido"]]`, "", before.Revision)},
			{orgTrust, trustBodyOf(true, pinnedKey, "okta", before.Revision)},
			{orgTrust, trustBodyOf(true, pinnedKey, "", got.Revision)},
			{strings.Replace(orgTrust, "/p/", "/q/", 1), body},
		} {
			w.code(w.put(other.path, other.body, 422, "Idempotency-Key", act), "idempotency_key_mismatch")
		}
		w.audited("ox", "org_sso.trust_changed", 1)
	})
	trustRoute(t, "Repeated", func(w *trustRoutes) {
		on := w.on()
		got := policyResult[auth.ProviderTrustView](w.T, w.put(orgTrust, trustBodyOf(true, `[["hwk","pin"],["pin","hwk"]]`, "", on.Revision), 200))
		if got.Revision != on.Revision || got.State != auth.ProviderTrustOn {
			w.Fatalf("a body that changes nothing left %+v", got)
		}
		w.audited("ox", "org_sso.trust_changed", 1)
	})
	trustRoute(t, "InertSet", func(w *trustRoutes) {
		got := policyResult[auth.ProviderTrustView](w.T, w.put(orgTrust, trustBodyOf(true, `[["mfa"],["pin","hwk"]]`, "", 0), 200))
		w.warned(got, "required_amr_set_inert:1", auth.TrustWarnNoSignIn)
		if fmt.Sprint(got.RequiredAMR) != "[[hwk pin] [mfa]]" {
			w.Fatalf("the warning's index names no set of %v", got.RequiredAMR)
		}
		w.warned(w.read(orgTrust), "required_amr_set_inert:1", auth.TrustWarnNoSignIn)
	})
	trustRoute(t, "DeclaredFamily", func(w *trustRoutes) {
		// fido stands alone at Entra ID, never at a generic issuer.
		got := policyResult[auth.ProviderTrustView](w.T, w.put(orgTrust, trustBodyOf(true, `[["fido"]]`, "entra", 0), 200))
		w.warned(got, auth.TrustWarnNoSignIn)
		if got.IssuerFamily != mfa.FamilyEntra || got.EffectiveFamily != mfa.FamilyEntra {
			w.Fatalf("answered %+v", got)
		}
	})
	trustRoute(t, "VoidedThenRestated", func(w *trustRoutes) {
		on := w.on()
		w.reconfigure(func(row *orgsso.OrgSSOProvider) { row.ClientID = "rotated" })
		if got := w.read(orgTrust); got.State != auth.ProviderTrustVoidPending || !got.IdPSatisfiesMFA || got.Revision != on.Revision {
			w.Fatalf("a flag on another configuration reads %+v", got)
		}
		got := policyResult[auth.ProviderTrustView](w.T, w.put(orgTrust, trustBodyOf(true, pinnedKey, "", on.Revision), 200))
		w.warned(got, auth.TrustWarnNoSignIn, auth.TrustWarnVoided)
		if got.State != auth.ProviderTrustOn || got.Epoch != on.Epoch+1 || got.LastVoided == nil {
			w.Fatalf("restated over a void: %+v", got)
		}
		w.audited("ox", "org_sso.trust_voided", 1)
	})
	trustRoute(t, "Rebound", func(w *trustRoutes) {
		off := policyResult[auth.ProviderTrustView](w.T, w.put(orgTrust, trustBodyOf(false, pinnedKey, "", 0), 200))
		w.warned(off)
		w.reconfigure(func(row *orgsso.OrgSSOProvider) { row.ClientID = "rotated" })
		got := policyResult[auth.ProviderTrustView](w.T, w.put(orgTrust, trustBodyOf(true, pinnedKey, "", off.Revision), 200))
		w.warned(got, auth.TrustWarnNoSignIn, auth.TrustWarnRebound)
		if got.State != auth.ProviderTrustOn || got.Epoch != off.Epoch+1 || got.LastVoided != nil {
			w.Fatalf("set over a rebind: %+v", got)
		}
		w.audited("ox", "org_sso.trust_rebound", 1)
	})
	trustRoute(t, "Readers", func(w *trustRoutes) {
		w.do(w.a, w.member.AccessToken, "GET", orgTrust, "", 403)
		w.do(w.a, w.admin.AccessToken, "GET", "/api/orgs/ox/sso/providers/none/trust", "", 404)
		w.code(w.do(w.a, w.admin.AccessToken, "GET", orgTrust, "", 409, expectedActorHeader, w.member.User.ID), "session_changed")
	})
	trustRoute(t, "Disabled", func(w *trustRoutes) {
		// Trust is set on the configuration, whether or not anyone may sign in.
		w.reconfigure(func(row *orgsso.OrgSSOProvider) { row.Enabled = false })
		w.on()
	})
}

// reconfigure edits provider p's row beside the routes.
func (w *trustRoutes) reconfigure(edit func(*orgsso.OrgSSOProvider)) {
	w.Helper()
	row, err := w.providers.Get(w.Context(), "p")
	if err != nil {
		w.Fatal(err)
	}
	edit(&row)
	if err := w.providers.Update(w.Context(), row); err != nil {
		w.Fatal(err)
	}
}

// refusingTransport answers no request.
type refusingTransport struct{}

func (refusingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("no route to this host")
}

// TestOrgProviderTrustRefusals: each refusal of an org provider's trust PUT
// answers its status and its published code, and leaves the record alone.
func TestOrgProviderTrustRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		prepare func(*trustRoutes)
		path    string
		body    string
		actor   func(*trustRoutes) string
		status  int
		code    string
		check   func(*trustRoutes, map[string]any)
	}{
		"NotArmed": {status: 403, code: "idp_trust_not_armed", prepare: func(w *trustRoutes) {
			w.a.authSvc.SetIdPTrustObserver(func() (time.Time, time.Time, bool) { return time.Time{}, time.Time{}, true })
			if view := policyResult[auth.ProviderTrustView](w.T, w.do(w.a, w.admin.AccessToken, "GET", orgTrust, "", 200)); view.Armed {
				w.Fatal("a server that refuses the flag says it admits it")
			}
		}},
		"IfRevision":    {status: 409, code: "provider_changed", body: trustBodyOf(true, pinnedKey, "", 4)},
		"IssuerFamily":  {status: 400, code: "invalid_issuer_family", body: trustBodyOf(true, pinnedKey, "ping", 0)},
		"NoJWKS":        {status: 400, code: "flag_needs_jwks", prepare: publish(func(p *trustIdP) { p.doc = map[string]string{"jwks_uri": ""} })},
		"PlainTokenURL": {status: 400, code: "flag_needs_https", prepare: publish(func(p *trustIdP) { p.doc = map[string]string{"token_endpoint": "http://idp.example/token"} })},
		"PlainRedirect": {status: 400, code: "flag_needs_https", prepare: publish(func(p *trustIdP) { p.redirect = "http://idp.example/moved" }),
			check: says("a redirect from https to plaintext is refused")},
		"DiscoveryDown": {status: 400, code: "flag_needs_discovery", prepare: publish(func(p *trustIdP) { p.status = 502 }), check: says("discovery 502")},
		"GoogleIssuer": {status: 400, code: "flag_refused_provider", path: "/api/orgs/ox/sso/providers/g/trust", prepare: func(w *trustRoutes) {
			w.provider("g", "https://accounts.google.com")
			w.a.orgOIDCHTTP = &http.Client{Transport: refusingTransport{}}
		}},
		"GitHubGate": {status: 400, code: "flag_refused_provider", path: "/api/orgs/ox/sso/providers/gate/trust", body: trustBodyOf(false, "[]", "", 0), prepare: func(w *trustRoutes) {
			team, err := w.a.firstTeamInOrg(w.Context(), "ox")
			if err == nil {
				err = w.providers.Create(w.Context(), orgsso.OrgSSOProvider{ID: "gate", TenantID: team, Kind: orgsso.KindGitHub, Enabled: true, CreatedAt: time.Now()})
			}
			if err != nil {
				w.Fatal(err)
			}
			if view := w.read("/api/orgs/ox/sso/providers/gate/trust"); !view.Refused || view.State != auth.ProviderTrustOff {
				w.Fatalf("a GitHub gate reads %+v", view)
			}
		}, check: func(w *trustRoutes, _ map[string]any) {
			if rec := w.trustRecord(mfa.OrgKey("ox", (orgsso.OrgSSOProvider{ID: "gate"}).OIDCSlug())); rec.Exists() {
				w.Fatalf("a GitHub gate got the trust record %+v", rec)
			}
		}},
		"AnchoredGrant": {status: 403, code: "step_up_required", prepare: func(w *trustRoutes) {
			anchors := mfa.Anchors{mfa.ProviderAnchor("ox", "oidc-org-q")}
			if err := w.users.UpsertOrgMembership(w.Context(), identity.OrgMembership{UserID: w.admin.User.ID, OrgID: "ox", Role: identity.OrgRoleAdmin, JoinedAt: time.Now(),
				Provenance: identity.NewGrantProvenance(string(identity.OrgRoleAdmin), time.Now(), anchors)}); err != nil {
				w.Fatal(err)
			}
		}, check: func(w *trustRoutes, body map[string]any) {
			if body["required_actor"] != "super_admin" || body["reason"] != "tainted_grant" || body["challenge"] != nil || !strings.Contains(fmt.Sprint(body["required_proof"]), "platform administrator") {
				w.Fatalf("answered %v", body)
			}
		}},
		"AccessToken": {status: 403, code: "mfa_pat_refused", actor: func(w *trustRoutes) string { return w.mint(w.admin.AccessToken, "tx").Token }},
		"Member":      {status: 403, actor: func(w *trustRoutes) string { return w.member.AccessToken }},
		"NoProvider":  {status: 404, path: "/api/orgs/ox/sso/providers/none/trust"},
		// The provider of another org is no provider of this one.
		"OtherOrg": {status: 404, path: "/api/orgs/oy/sso/providers/p/trust"},
	} {
		trustRoute(t, name, func(w *trustRoutes) {
			access, path, body := w.admin.AccessToken, orgTrust, trustBodyOf(true, pinnedKey, "", 0)
			if tc.prepare != nil {
				tc.prepare(w)
			}
			if tc.actor != nil {
				access = tc.actor(w)
			}
			if tc.path != "" {
				path = tc.path
			}
			if tc.body != "" {
				body = tc.body
			}
			before := w.trustRecord(w.key)
			got := policyResult[map[string]any](w.T, w.do(w.a, access, "PUT", path, body, tc.status))
			if code, _ := got["error_code"].(string); code != tc.code {
				w.Fatalf("answered %v, want %q", got, tc.code)
			}
			if tc.check != nil {
				tc.check(w, got)
			}
			if after := w.trustRecord(w.key); after.Revision != before.Revision || after.Stood() {
				w.Fatalf("a refused act wrote %+v", after)
			}
			w.audited("ox", "org_sso.trust_changed", 0)
		})
	}
}

func publish(edit func(*trustIdP)) func(*trustRoutes) {
	return func(w *trustRoutes) { w.idp.publish(edit) }
}

func says(text string) func(*trustRoutes, map[string]any) {
	return func(w *trustRoutes, body map[string]any) {
		w.Helper()
		if !strings.Contains(fmt.Sprint(body["error"]), text) {
			w.Fatalf("answered %v, want the cause %q", body, text)
		}
	}
}

// TestTrustBodyStrict: a trust body names each setting once, or it is
// refused: a missing one would withdraw what nobody asked to withdraw.
func TestTrustBodyStrict(t *testing.T) {
	trustRoute(t, "Bodies", func(w *trustRoutes) {
		on := w.on()
		full := map[string]string{"idp_satisfies_mfa": "true", "required_amr": pinnedKey, "issuer_family": `""`, "if_revision": fmt.Sprint(on.Revision)}
		render := func(fields map[string]string) string {
			var parts []string
			for name, raw := range fields {
				parts = append(parts, fmt.Sprintf("%q:%s", name, raw))
			}
			return "{" + strings.Join(parts, ",") + "}"
		}
		w.put(orgTrust, render(full), 200)
		bodies := map[string]string{"empty": "", "not JSON": "{", "a list": "[]", "null": "null", "trailing": render(full) + "{}"}
		for name := range full {
			for how, raw := range map[string]string{"absent": "", "null": "null"} {
				edited := maps.Clone(full)
				if delete(edited, name); raw != "" {
					edited[name] = raw
				}
				bodies[name+" "+how] = render(edited)
			}
			other := maps.Clone(full)
			delete(other, name)
			other[strings.ToUpper(name)] = full[name]
			bodies[name+" in capitals"] = render(other)
			bodies[name+" twice"] = strings.TrimSuffix(render(full), "}") + fmt.Sprintf(",%q:%s}", name, full[name])
		}
		for name, raw := range map[string]string{"idp_satisfies_mfa": `"true"`, "required_amr": `["hwk"]`, "issuer_family": "3", "if_revision": "-1", "epoch": "2"} {
			edited := maps.Clone(full)
			edited[name] = raw
			bodies[name+" as "+raw] = render(edited)
		}
		for name, body := range bodies {
			r := w.put(orgTrust, body, 400)
			if got := policyResult[map[string]any](w.T, r); got["error_code"] != "trust_settings_invalid" {
				w.Errorf("%s: %s answered %v", name, body, got)
			}
		}
		w.put(orgTrust, trustBodyOf(true, `[["`+strings.Repeat("x", maxTrustBodyBytes)+`"]]`, "", on.Revision), http.StatusRequestEntityTooLarge)
		if after := w.trustRecord(w.key); after.Revision != on.Revision {
			w.Fatalf("a refused body wrote %+v", after)
		}
	})
}

const deploymentTrust = "/api/admin/sso/providers/sso/trust"

// deployment configures both pods with Google and the generic connector.
func (w *trustRoutes) deployment(issuer string) {
	w.Helper()
	w.deploymentAs(issuer, "app")
}

func (w *trustRoutes) deploymentAs(issuer, client string) {
	w.Helper()
	b, err := oidc.ConfigBinding(issuer, client)
	if err != nil {
		w.Fatal(err)
	}
	for _, s := range []*Server{w.a, w.b} {
		s.oidcRegistry = oidc.NewRegistry()
		s.oidcRegistry.Register(oidc.NewGenericConnectorWithSlug(oidc.GenericSlug, issuer, client, "secret", "Corp", nil, w.idp.Client(), false, oidc.NoDiscoveryObserver))
		s.oidcRegistry.Register(oidc.NewGoogleConnector("app", "secret", "Google"))
		s.authSvc.SetDeploymentBindings(map[string]idpbind.Binding{oidc.GenericSlug: b})
	}
	if err := w.a.authSvc.EnsureTrustRecord(w.Context(), mfa.DeploymentKey(oidc.GenericSlug)); err != nil {
		w.Fatal(err)
	}
}

func (w *trustRoutes) deployments() []deploymentProviderView {
	w.Helper()
	var list []deploymentProviderView
	for range 8 { // the registry has no order of its own
		list = policyResult[deploymentProvidersResponse](w.T, w.do(w.b, w.admin.AccessToken, "GET", "/api/admin/sso/providers", "", 200)).Providers
		if len(list) != 2 || list[0].Provider != "google" {
			w.Fatalf("listed %+v", list)
		}
	}
	return list
}

func TestDeploymentProviderTrustRoute(t *testing.T) {
	trustRoute(t, "FlagOn", func(w *trustRoutes) {
		w.deployment(w.idp.URL)
		list := w.deployments()
		if len(list) != 2 || list[0].Provider != "google" || !list[0].Trust.Refused || list[1].Provider != "sso" || list[1].DisplayName != "Corp" || list[1].Trust.Refused || list[1].Trust.State != auth.ProviderTrustOff {
			w.Fatalf("listed %+v", list)
		}
		const act = "6a1d6e522ad74f8c9a1e0a4f6f0b7a12"
		body := trustBodyOf(true, pinnedKey, "", list[1].Trust.Revision)
		got := policyResult[auth.ProviderTrustView](w.T, w.put(deploymentTrust, body, 200, "Idempotency-Key", act))
		w.warned(got, auth.TrustWarnNoSignIn)
		if got.State != auth.ProviderTrustOn || got.Key != mfa.DeploymentKey("sso") || w.deployments()[1].Trust.State != auth.ProviderTrustOn {
			w.Fatalf("answered %+v", got)
		}
		if receipt := policyResult[ActReceipt](w.T, w.do(w.b, w.admin.AccessToken, "PUT", deploymentTrust, body, 200, "Idempotency-Key", act)); !receipt.Done {
			w.Fatalf("replayed %+v", receipt)
		}
		if row := w.audited("", "sso.trust_changed", 1); row.Scope != audit.ScopePlatform || row.TargetID != "sso" || row.Meta["act_id"] != act {
			w.Fatalf("audited %+v", row)
		}
		w.audited("ox", "org_sso.trust_changed", 0)
	})
	trustRoute(t, "Refusals", func(w *trustRoutes) {
		on := trustBodyOf(true, pinnedKey, "", 0)
		// No registry at all, then one without the provider.
		w.code(w.put(deploymentTrust, on, 404), "unknown_provider")
		w.deployment(w.idp.URL)
		w.code(w.put("/api/admin/sso/providers/github/trust", on, 404), "unknown_provider")
		w.code(w.put("/api/admin/sso/providers/google/trust", on, 400), "flag_refused_provider")
		w.code(w.put(deploymentTrust, "{}", 400), "trust_settings_invalid")
		w.code(w.put(deploymentTrust, trustBodyOf(true, pinnedKey, "", 7), 409), "provider_changed")
		w.do(w.a, w.member.AccessToken, "PUT", deploymentTrust, on, 403)
		w.do(w.a, w.member.AccessToken, "GET", "/api/admin/sso/providers", "", 403)
		w.a.authSvc.SetIdPTrustObserver(func() (time.Time, time.Time, bool) { return time.Time{}, time.Time{}, true })
		w.code(w.put(deploymentTrust, on, 403), "idp_trust_not_armed")
		if rec := w.trustRecord(mfa.DeploymentKey("sso")); rec.Revision != 0 {
			w.Fatalf("a refused act wrote %+v", rec)
		}
		w.audited("", "sso.trust_changed", 0)
	})
	trustRoute(t, "Plaintext", func(w *trustRoutes) {
		plain := w.idp.plain
		w.idp.publish(func(p *trustIdP) {
			p.doc = map[string]string{"issuer": plain.URL, "authorization_endpoint": plain.URL + "/authorize", "token_endpoint": plain.URL + "/token", "userinfo_endpoint": plain.URL + "/userinfo", "jwks_uri": plain.URL + "/jwks"}
		})
		w.deployment(plain.URL)
		on := trustBodyOf(true, pinnedKey, "", 0)
		w.code(w.put(deploymentTrust, on, 400), "flag_needs_https")
		w.a.authSvc.AllowPlaintextTrust(true)
		w.warned(policyResult[auth.ProviderTrustView](w.T, w.put(deploymentTrust, on, 200)), auth.TrustWarnNotHTTPS, auth.TrustWarnNoSignIn)
		if row := w.audited("", "sso.trust_changed", 1); row.Meta["plaintext_binding"] != true {
			w.Fatalf("audited %+v", row)
		}
		// Pod b does not vouch for the path: the flag stands and counts for nothing there.
		w.warned(w.deployments()[1].Trust, auth.TrustWarnPlaintextInert, auth.TrustWarnNoSignIn)
	})
}

// TestOrgProviderEditTrust: the routes that write a provider's row leave
// its trust settings to their own route, and move the record with the row.
func TestOrgProviderEditTrust(t *testing.T) {
	const providers = "/api/orgs/ox/sso/providers"
	edit := func(w *trustRoutes, client, name string) string {
		return fmt.Sprintf(`{"kind":"oidc","enabled":true,"display_name":%q,"issuer_url":%q,"client_id":%q,"default_role":"member"}`, name, w.idp.URL, client)
	}
	trustRoute(t, "UseTrustRoute", func(w *trustRoutes) {
		for field, raw := range map[string]string{"idp_satisfies_mfa": "false", "required_amr": "[]", "issuer_family": `""`} {
			body := strings.TrimSuffix(edit(w, "app", "Renamed"), "}") + fmt.Sprintf(",%q:%s}", field, raw)
			w.code(w.do(w.a, w.admin.AccessToken, "PATCH", providers+"/p", body, 400), "use_trust_route")
			w.code(w.do(w.a, w.admin.AccessToken, "POST", providers, body, 400), "use_trust_route")
		}
		if row, err := w.providers.Get(w.Context(), "p"); err != nil || row.DisplayName != "" {
			w.Fatalf("a refused edit wrote %+v, %v", row, err)
		}
	})
	trustRoute(t, "Repointed", func(w *trustRoutes) {
		off := policyResult[auth.ProviderTrustView](w.T, w.put(orgTrust, trustBodyOf(false, pinnedKey, "okta", 0), 200))
		w.do(w.a, w.admin.AccessToken, "PATCH", providers+"/p", edit(w, "app", "Renamed"), 200)
		if got := w.read(orgTrust); got.Revision != off.Revision || got.Epoch != off.Epoch {
			w.Fatalf("a renamed provider's trust reads %+v, was %+v", got, off)
		}
		w.do(w.a, w.admin.AccessToken, "PATCH", providers+"/p", edit(w, "rotated", "Renamed"), 200)
		if got := w.read(orgTrust); got.Epoch != off.Epoch+1 || len(got.RequiredAMR) != 0 || got.IssuerFamily != "" || got.JWKSURI != "" {
			w.Fatalf("a re-pointed provider's trust reads %+v", got)
		}
		if row := w.audited("ox", "org_sso.trust_rebound", 1); row.Meta["cause"] != string(mfa.CauseConfigMoved) {
			w.Fatalf("audited %+v", row)
		}
	})
	for name, tc := range map[string]struct {
		method string
		move   func(orgsso.Store) error
		status int
	}{
		"DeleteRaced":  {"DELETE", func(s orgsso.Store) error { return renameProvider(s, "p") }, 409},
		"DeletedTwice": {"DELETE", func(s orgsso.Store) error { return s.Delete(context.Background(), "p") }, 404},
		"EditRaced":    {"PATCH", func(s orgsso.Store) error { return renameProvider(s, "p") }, 409},
		"EditDeleted":  {"PATCH", func(s orgsso.Store) error { return s.Delete(context.Background(), "p") }, 404},
	} {
		trustRoute(t, name, func(w *trustRoutes) {
			moving := &movedProviders{Store: w.providers, move: tc.move}
			w.a.orgSSO = moving
			w.do(w.a, w.admin.AccessToken, tc.method, providers+"/p", edit(w, "app", "Renamed"), tc.status)
			if moving.err != nil || moving.move != nil {
				w.Fatalf("the row was not moved under the act: %v", moving.err)
			}
		})
	}
}

func renameProvider(s orgsso.Store, id string) error {
	row, err := s.Get(context.Background(), id)
	if err != nil {
		return err
	}
	row.DisplayName = "Moved"
	return s.Update(context.Background(), row)
}

// movedProviders lets another writer move a row right after its first read.
type movedProviders struct {
	orgsso.Store
	move func(orgsso.Store) error
	err  error
}

func (m *movedProviders) Get(ctx context.Context, id string) (orgsso.OrgSSOProvider, error) {
	row, err := m.Store.Get(ctx, id)
	if move := m.move; move != nil {
		m.move = nil
		m.err = move(m.Store)
	}
	return row, err
}

// TestReopenRefusals: a class reopened for one provider answers its own
// codes on the policy route, never mfa_policy_invalid.
func TestReopenRefusals(t *testing.T) {
	reopen := func(key mfa.ProviderKey, issuer string, epoch int64) string {
		return policyBody(0, fmt.Sprintf(`{"provider_classes":[{"key":%q,"issuer":%q,"epoch":%d,"classes":["legacy"]}]}`, key, issuer, epoch))
	}
	trustRoute(t, "Codes", func(w *trustRoutes) {
		w.code(w.put(policyPlatform, reopen("platform:google", "https://accounts.google.com", 0), 400), "reopen_refused_provider")
		w.code(w.put(policyPlatform, reopen(w.key, w.idp.URL, 0), 409), "provider_rebound")
		on := w.on()
		w.a.authSvc.SetIdPTrustObserver(func() (time.Time, time.Time, bool) { return time.Time{}, time.Time{}, true })
		w.code(w.put(policyPlatform, reopen(w.key, on.Issuer, on.Epoch), 403), "idp_trust_not_armed")
		w.armIdPTrust()
		w.put(policyPlatform, reopen(w.key, on.Issuer, on.Epoch), 200)
	})
}
