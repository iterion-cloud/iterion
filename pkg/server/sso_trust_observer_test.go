package server

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/iterion-cloud/iterion/pkg/audit"
	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/idpbind"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/auth/orgsso"
	"github.com/iterion-cloud/iterion/pkg/cloud/metrics"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
	"github.com/iterion-cloud/iterion/pkg/internal/mongotest"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	dto "github.com/prometheus/client_model/go"
)

// standTrustOn writes key's record standing on b, as a flag-on would.
func (f *policyFixture) standTrustOn(key mfa.ProviderKey, b idpbind.Binding) {
	f.Helper()
	standTrustRecord(f, f.evidence.Trust(), key, b)
}

// standTrustRecord makes key's record in store stand on b.
func standTrustRecord(t testing.TB, store mfa.TrustStore, key mfa.ProviderKey, b idpbind.Binding) {
	t.Helper()
	err := credentialtx.SharedMemory().Run(t.Context(), func(tx context.Context) error {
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
		t.Fatalf("stand trust record %s: %v", key, err)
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
		f.a.authSvc.SetTrustAudit(TrustAuditWriter(f.audit, f.Logf))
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
		f.a.authSvc.SetTrustAudit(TrustAuditWriter(f.audit, f.Logf))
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
	policyScenario(t, "MissingTeamFailsItsFence", true, "", func(f *policyFixture) {
		f.a.cfg.Metrics = metrics.New()
		row := orgsso.OrgSSOProvider{ID: "lost", TenantID: "no-such-team", Kind: orgsso.KindOIDC, Enabled: true, IssuerURL: issuer, ClientID: "app"}
		obs := f.a.orgTrustObserver(row, nil)
		if _, err := obs.Fence(f.Context(), row.OIDCSlug()); err == nil {
			f.Fatal("a provider whose team is gone was fenced")
		}
		var m dto.Metric
		if err := f.a.cfg.Metrics.IdPTrustObservationFailuresTotal.WithLabelValues(string(TrustObserverFence)).Write(&m); err != nil || m.GetCounter().GetValue() != 1 {
			f.Fatalf("fence failures counted %v (%v), want 1", m.GetCounter().GetValue(), err)
		}
	})
	policyScenario(t, "NoRecordsObservesNothing", false, "", func(f *policyFixture) {
		if obs := DeploymentTrustObserver(newTestServiceWithoutRecords(f), "sso", nil); obs != oidc.NoDiscoveryObserver {
			f.Fatalf("a service without records got observer %T", obs)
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
		f.a.authSvc.SetTrustAudit(TrustAuditWriter(f.audit, f.Logf))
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
		// An off record on which a setting stands, bound to a JWKS the
		// provider no longer publishes: the discovery rebinds it, a write
		// that voids nothing.
		err = credentialtx.SharedMemory().Run(f.Context(), func(tx context.Context) error {
			store := f.evidence.Trust()
			rec, err := store.Get(tx, trustKey)
			if err != nil {
				return err
			}
			next := rec
			next.Binding, next.RequiredAMR = trustTestBinding(f, idp.URL, idp.URL+"/older-jwks"), [][]string{{"mfa"}}
			_, err = store.Put(tx, next, rec.Revision, rec.LinkSeq, mfa.TrustCauseRequiredAMR, time.Now().UTC())
			return err
		})
		if err != nil {
			f.Fatal(err)
		}
		w = f.do(f.a, f.admin.AccessToken, http.MethodPost, "/api/orgs/ox/sso/providers/p/test", "", http.StatusOK)
		got.Voided = false
		if err = json.Unmarshal(w.Body.Bytes(), &got); err != nil || !got.OK || got.Voided {
			f.Fatalf("test after a rebind answered %s (%v), want ok without trust_voided", w.Body.String(), err)
		}
		if rec := f.trustRecord(trustKey); len(rec.RequiredAMR) != 0 || rec.Binding.JWKS != idpbind.Canonical(idp.URL+"/jwks") {
			f.Fatalf("record %+v, want rebound onto the published JWKS, its setting cleared", rec)
		}
	})
}

// newTestServiceWithoutRecords is an auth service whose records are
// disabled.
func newTestServiceWithoutRecords(f *policyFixture) *auth.Service {
	f.Helper()
	svc, err := auth.NewService(auth.Config{Store: f.users, Sessions: auth.NewMemorySessionStore(), Signer: mustSigner(f.T), SignupMode: auth.SignupOpen, RefreshTTL: time.Hour})
	if err != nil {
		f.Fatal(err)
	}
	if svc.RecordsEnabled() {
		f.Fatal("fixture has records")
	}
	return svc
}

// TestTrustAuditEventActions: a void is audited trust_voided, a rebind
// trust_rebound, each under its provider's scope; the void an account's act
// committed is told from an observer's.
func TestTrustAuditEventActions(t *testing.T) {
	void := auth.TrustObservation{Outcome: mfa.BindingOutcome{Kind: mfa.OutcomeVoid, Cause: mfa.CauseJWKSMoved}}
	rebind := auth.TrustObservation{Outcome: mfa.BindingOutcome{Kind: mfa.OutcomeRebind, Cause: mfa.CauseJWKSMoved}}
	written := void
	written.ByWriter = true
	org := mfa.OrgKey("ox", (orgsso.OrgSSOProvider{ID: "p"}).OIDCSlug())
	for _, tc := range []struct {
		key                    mfa.ProviderKey
		got                    auth.TrustObservation
		action, tenant, target string
		scope                  audit.Scope
	}{
		{org, void, "org_sso.trust_voided", "ox", "p", audit.ScopeTenant},
		{org, rebind, "org_sso.trust_rebound", "ox", "p", audit.ScopeTenant},
		{mfa.DeploymentKey("sso"), void, "sso.trust_voided", "", "sso", audit.ScopePlatform},
		{mfa.DeploymentKey("sso"), rebind, "sso.trust_rebound", "", "sso", audit.ScopePlatform},
		{org, written, "org_sso.trust_voided", "ox", "p", audit.ScopeTenant},
		{mfa.DeploymentKey("sso"), written, "sso.trust_voided", "", "sso", audit.ScopePlatform},
	} {
		e := TrustAuditEvent(tc.key, tc.got)
		if e.Action != tc.action || e.TenantID != tc.tenant || e.TargetID != tc.target || e.Scope != tc.scope || e.Meta["cause"] != string(mfa.CauseJWKSMoved) {
			t.Errorf("%s %v: event %+v, want %s on %s/%s", tc.key, tc.got.Outcome.Kind, e, tc.action, tc.tenant, tc.target)
		}
		if by, said := e.Meta["observed_by"]; said != tc.got.ByWriter || said && by != "writer" {
			t.Errorf("%s %v, by a writer %v: observed_by %v", tc.key, tc.got.Outcome.Kind, tc.got.ByWriter, by)
		}
	}
}

// TestTrustAuditWriterNeedsAStore: a process without an audit store says so
// (auth.NoTrustAudit); a missing one is not taken for that choice.
func TestTrustAuditWriterNeedsAStore(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("a trust audit writer was built on no store")
		}
	}()
	TrustAuditWriter(nil, nil)
}

// TestTrustAuditWriterOutsideMongo: a store that takes no part in the
// write's transaction gets its row once the transaction committed, never
// for an aborted or a retried attempt.
func TestTrustAuditWriterOutsideMongo(t *testing.T) {
	store := audit.NewMemoryStore()
	write := TrustAuditWriter(store, t.Logf)
	key := mfa.DeploymentKey("sso")
	got := auth.TrustObservation{Outcome: mfa.BindingOutcome{Kind: mfa.OutcomeVoid, Cause: mfa.CauseConfigMoved}}
	rows := func() int {
		all, err := store.ListPlatform(t.Context(), audit.Page{Limit: 100})
		if err != nil {
			t.Fatal(err)
		}
		return len(all)
	}
	aborted := errors.New("the act aborts after the row")
	err := credentialtx.SharedMemory().Run(t.Context(), func(tx context.Context) error {
		if err := write(tx, key, got); err != nil {
			return err
		}
		return aborted
	})
	if !errors.Is(err, aborted) || rows() != 0 {
		t.Fatalf("an aborted write left %d audit rows (%v), want none", rows(), err)
	}
	attempts := 0
	err = credentialtx.Retry(t.Context(), 5*time.Second, func(attempt context.Context) error {
		return credentialtx.SharedMemory().Run(attempt, func(tx context.Context) error {
			attempts++
			if err := write(tx, key, got); err != nil {
				return err
			}
			if attempts == 1 {
				return credentialtx.ErrConflict
			}
			return nil
		})
	})
	if err != nil || attempts != 2 || rows() != 1 {
		t.Fatalf("a write committed on its second attempt left %d audit rows after %d attempts (%v), want one", rows(), attempts, err)
	}
}

// TestTrustAuditWriterJoinsTheMongoTransaction: on Mongo the audit row is
// written in the trust write's transaction: an aborted attempt leaves no
// row, a committed one its single row.
func TestTrustAuditWriterJoinsTheMongoTransaction(t *testing.T) {
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("ITERION_TEST_MONGO_URI not set; the Mongo audit row's transaction unverified")
	}
	client, err := mongo.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatal(err)
	}
	db := client.Database("iterion_trust_audit_" + bson.NewObjectID().Hex())
	t.Cleanup(func() {
		teardown, cancel := mongotest.TeardownCtx()
		defer cancel()
		_ = db.Drop(teardown)
		_ = client.Disconnect(teardown)
	})
	store := audit.NewMongoStore(db)
	write := TrustAuditWriter(store, t.Logf)
	key := mfa.DeploymentKey("sso")
	got := auth.TrustObservation{Outcome: mfa.BindingOutcome{Kind: mfa.OutcomeVoid, Cause: mfa.CauseConfigMoved}}
	rows := func() int {
		all, err := store.ListPlatform(t.Context(), audit.Page{Limit: 100})
		if err != nil {
			t.Fatal(err)
		}
		return len(all)
	}
	runner := credentialtx.NewMongo(db)
	aborted := errors.New("the act aborts after the row")
	err = runner.Run(t.Context(), func(tx context.Context) error {
		if err := write(tx, key, got); err != nil {
			return err
		}
		return aborted
	})
	if !errors.Is(err, aborted) || rows() != 0 {
		t.Fatalf("an aborted trust write left %d audit rows (%v), want none: the row is outside the transaction", rows(), err)
	}
	if err = runner.Run(t.Context(), func(tx context.Context) error { return write(tx, key, got) }); err != nil || rows() != 1 {
		t.Fatalf("a committed trust write left %d audit rows (%v), want one", rows(), err)
	}
}
