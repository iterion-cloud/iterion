package server

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/iterion-cloud/iterion/pkg/audit"
	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/idpbind"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/auth/orgsso"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
	"github.com/iterion-cloud/iterion/pkg/secrets"
)

// standTrustOn writes key's record standing on b, as a flag-on would.
func (f *policyFixture) standTrustOn(key mfa.ProviderKey, b idpbind.Binding) {
	f.Helper()
	err := credentialtx.SharedMemory().Run(f.Context(), func(tx context.Context) error {
		store := f.evidence.Trust()
		rec, err := store.EnsureOff(tx, key, time.Now().UTC())
		if err != nil {
			return err
		}
		next := rec
		next.Enabled, next.Binding = true, b
		_, err = store.Put(tx, next, rec.Revision, rec.LinkSeq, mfa.TrustCauseFlagOn, time.Now().UTC())
		return err
	})
	if err != nil {
		f.Fatalf("stand trust record %s: %v", key, err)
	}
}

func (f *policyFixture) trustRecord(key mfa.ProviderKey) mfa.ProviderTrust {
	f.Helper()
	rec, err := f.evidence.Trust().Get(f.Context(), key)
	if err != nil {
		f.Fatal(err)
	}
	return rec
}

func trustTestBinding(t testing.TB, issuer, jwks string) idpbind.Binding {
	t.Helper()
	b, err := oidc.ConfigBinding(issuer, "app")
	if err != nil {
		t.Fatal(err)
	}
	b.JWKS, b.JWKSObserved = idpbind.Canonical(jwks), true
	return b
}

// auditRows lists the rows f's audit store holds under tenant ("" for the
// platform rows).
func (f *policyFixture) auditRows(tenant string) []audit.Event {
	f.Helper()
	synctest.Wait()
	var rows []audit.Event
	var err error
	if tenant == "" {
		rows, err = f.audit.ListPlatform(f.Context(), audit.Page{Limit: 100})
	} else {
		rows, err = f.audit.ListByTenant(f.Context(), tenant, audit.Page{Limit: 100})
	}
	if err != nil {
		f.Fatal(err)
	}
	return rows
}

func rowWithAction(rows []audit.Event, action string) (audit.Event, bool) {
	for _, r := range rows {
		if r.Action == action {
			return r, true
		}
	}
	return audit.Event{}, false
}

// observerFailures records a trust observer's failures.
type observerFailures struct {
	mu    sync.Mutex
	steps []TrustObserverStep
}

func (o *observerFailures) record(step TrustObserverStep, _ error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.steps = append(o.steps, step)
}

// TestSSOTrustObserver: a connector's observer fences each discovery with
// the provider's trust generation, hands the observation to the auth
// service, and audits each void under the provider's scope.
func TestSSOTrustObserver(t *testing.T) {
	const issuer = "https://p.example.test"
	policyScenario(t, "OrgVoidAudited", true, "", func(f *policyFixture) {
		row := orgsso.OrgSSOProvider{ID: "p", TenantID: "tx", Kind: orgsso.KindOIDC, Enabled: true, IssuerURL: issuer, ClientID: "app"}
		if err := f.providers.Create(f.Context(), row); err != nil {
			f.Fatal(err)
		}
		f.a.orgSSO = f.providers
		f.a.authSvc.SetTrustAudit(TrustAuditWriter(f.audit))
		key := mfa.OrgKey("ox", row.OIDCSlug())
		f.standTrustOn(key, trustTestBinding(f, issuer, issuer+"/jwks"))
		var wrote []auth.TrustObservation
		obs := f.a.orgTrustObserver(row, func(got auth.TrustObservation) { wrote = append(wrote, got) })
		fence, err := obs.Fence(f.Context(), row.OIDCSlug())
		if err != nil {
			f.Fatal(err)
		}
		if err = obs.Observe(f.Context(), fence, oidc.Observation{Binding: trustTestBinding(f, issuer, issuer+"/rotated")}); err != nil {
			f.Fatal(err)
		}
		if rec := f.trustRecord(key); rec.Stood() || rec.Voids != 1 {
			f.Fatalf("record %+v, want voided once", rec)
		}
		if len(wrote) != 1 || wrote[0].Outcome.Kind != mfa.OutcomeVoid {
			f.Fatalf("writes handed on %+v, want the one void", wrote)
		}
		row0, ok := rowWithAction(f.auditRows("ox"), "org_sso.trust_voided")
		if !ok || row0.Scope != audit.ScopeTenant || row0.TargetID != "p" || row0.ActorKind != "system" || row0.Meta["cause"] != string(mfa.CauseJWKSMoved) {
			f.Fatalf("org audit row %+v (found %v), want org_sso.trust_voided on provider p, cause jwks_moved", row0, ok)
		}
		before, _ := row0.Meta["before"].(map[string]any)
		after, _ := row0.Meta["after"].(map[string]any)
		if before["standing"] != true || after["standing"] != false {
			f.Fatalf("audit states before %v after %v, want standing then not", before, after)
		}
		if _, leaked := rowWithAction(f.auditRows(""), "sso.trust_voided"); leaked {
			f.Fatal("an org provider's void was audited on the platform")
		}
	})
	policyScenario(t, "DeploymentVoidAudited", true, "", func(f *policyFixture) {
		key := mfa.DeploymentKey("sso")
		f.standTrustOn(key, trustTestBinding(f, issuer, issuer+"/jwks"))
		f.a.authSvc.SetTrustAudit(TrustAuditWriter(f.audit))
		var failures observerFailures
		obs := DeploymentTrustObserver(f.a.authSvc, "sso", failures.record)
		fence, err := obs.Fence(f.Context(), "sso")
		if err != nil {
			f.Fatal(err)
		}
		if err = obs.Observe(f.Context(), fence, oidc.Observation{Binding: trustTestBinding(f, "https://other.example.test", "https://other.example.test/jwks")}); err != nil {
			f.Fatal(err)
		}
		rows := f.auditRows("")
		row, ok := rowWithAction(rows, "sso.trust_voided")
		if !ok || len(rows) != 1 || row.Scope != audit.ScopePlatform || row.TargetID != "sso" || row.Meta["cause"] != string(mfa.CauseConfigMoved) || row.ID == "" {
			f.Fatalf("audit rows %+v, want one platform sso.trust_voided, cause config_moved", rows)
		}
		if len(failures.steps) != 0 {
			f.Fatalf("failures %v, want none", failures.steps)
		}
	})
	policyScenario(t, "FenceOfAnotherSlugRefused", true, "", func(f *policyFixture) {
		var failures observerFailures
		obs := DeploymentTrustObserver(f.a.authSvc, "sso", failures.record)
		if _, err := obs.Fence(f.Context(), "google"); err == nil {
			f.Fatal("the sso observer fenced another connector")
		}
		if len(failures.steps) != 1 || failures.steps[0] != TrustObserverFence {
			f.Fatalf("failures %v, want the fence's", failures.steps)
		}
	})
	policyScenario(t, "TeamWithoutOrgFailsItsFence", true, "", func(f *policyFixture) {
		row := orgsso.OrgSSOProvider{ID: "lost", TenantID: "no-such-team", Kind: orgsso.KindOIDC, Enabled: true, IssuerURL: issuer, ClientID: "app"}
		obs := f.a.orgTrustObserver(row, nil)
		if _, err := obs.Fence(f.Context(), row.OIDCSlug()); err == nil {
			f.Fatal("a provider whose team has no org was fenced")
		}
	})
	policyScenario(t, "ObserveFailureNotAcknowledged", true, "", func(f *policyFixture) {
		var failures observerFailures
		obs := DeploymentTrustObserver(f.a.authSvc, "sso", failures.record)
		err := obs.Observe(f.Context(), oidc.Fence{Key: "platform:google"}, oidc.Observation{})
		if err == nil || len(failures.steps) != 1 || failures.steps[0] != TrustObserverObserve {
			f.Fatalf("observe %v, failures %v; want the refusal reported", err, failures.steps)
		}
	})
}

// TestSSOTrustObserverStaleNotAFailure: an observation fenced before a
// write is returned unacknowledged, without counting as a failure.
func TestSSOTrustObserverStaleNotAFailure(t *testing.T) {
	policyScenario(t, "Stale", true, "", func(f *policyFixture) {
		key := mfa.DeploymentKey("sso")
		f.standTrustOn(key, trustTestBinding(f, "https://p.example.test", "https://p.example.test/jwks"))
		var failures observerFailures
		obs := DeploymentTrustObserver(f.a.authSvc, "sso", failures.record)
		fence, err := obs.Fence(f.Context(), "sso")
		if err != nil {
			f.Fatal(err)
		}
		f.standTrustOn(mfa.DeploymentKey("sso"), trustTestBinding(f, "https://p.example.test", "https://p.example.test/jwks"))
		err = obs.Observe(f.Context(), fence, oidc.Observation{Binding: trustTestBinding(f, "https://p.example.test", "https://p.example.test/rotated")})
		if !errors.Is(err, auth.ErrObservationStale) || len(failures.steps) != 0 {
			f.Fatalf("observe %v, failures %v; want the stale refusal, uncounted", err, failures.steps)
		}
	})
}

// TestOrgSSOTestRouteAnswersTrustVoided: the provider test route's
// discovery is observed as any other, and the answer says when it voided
// the provider's trust flag.
func TestOrgSSOTestRouteAnswersTrustVoided(t *testing.T) {
	policyScenario(t, "Voided", true, "", func(f *policyFixture) {
		var idp *httptest.Server
		idp = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/.well-known/openid-configuration" {
				http.NotFound(w, r)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{
				"issuer": idp.URL, "authorization_endpoint": idp.URL + "/authorize", "token_endpoint": idp.URL + "/token",
				"userinfo_endpoint": idp.URL + "/userinfo", "jwks_uri": idp.URL + "/jwks",
			})
		}))
		defer idp.Close()
		key := make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			f.Fatal(err)
		}
		sealer, err := secrets.NewAESGCMSealer(key)
		if err != nil {
			f.Fatal(err)
		}
		sealed, err := orgsso.SealClientSecret(sealer, "p", "s3cret")
		if err != nil {
			f.Fatal(err)
		}
		primary, err := f.a.firstTeamInOrg(f.Context(), "ox")
		if err != nil {
			f.Fatal(err)
		}
		row := orgsso.OrgSSOProvider{ID: "p", TenantID: primary, Kind: orgsso.KindOIDC, Enabled: true, IssuerURL: idp.URL, ClientID: "app", SealedSecret: sealed}
		if err = f.providers.Create(f.Context(), row); err != nil {
			f.Fatal(err)
		}
		f.a.orgSSO, f.a.sealer = f.providers, sealer
		f.a.registerOrgSSORoutes()
		trustKey := mfa.OrgKey("ox", row.OIDCSlug())
		f.standTrustOn(trustKey, trustTestBinding(f, idp.URL, idp.URL+"/old-jwks"))
		w := f.do(f.a, f.admin.AccessToken, http.MethodPost, "/api/orgs/ox/sso/providers/p/test", "", http.StatusOK)
		var got struct {
			OK     bool   `json:"ok"`
			Voided bool   `json:"trust_voided"`
			Error  string `json:"error"`
		}
		if err = json.Unmarshal(w.Body.Bytes(), &got); err != nil || !got.OK || !got.Voided {
			f.Fatalf("test route answered %s (%v), want ok with trust_voided", w.Body.String(), err)
		}
		if rec := f.trustRecord(trustKey); rec.Stood() {
			f.Fatalf("record %+v, want voided by the test route's discovery", rec)
		}
		w = f.do(f.a, f.admin.AccessToken, http.MethodPost, "/api/orgs/ox/sso/providers/p/test", "", http.StatusOK)
		got.Voided = false
		if err = json.Unmarshal(w.Body.Bytes(), &got); err != nil || !got.OK || got.Voided {
			f.Fatalf("second test answered %s (%v), want ok without trust_voided: nothing stands", w.Body.String(), errors.Join(err))
		}
	})
}
