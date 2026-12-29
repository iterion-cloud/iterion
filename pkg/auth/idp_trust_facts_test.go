package auth

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/idpbind"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/orgsso"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// idpTrustUser registers an account with a link to the deployment
// connector sso and returns it after a first read, which records the
// link in its manifest.
func idpTrustUser(t *testing.T, f *observeFixture, email string) identity.User {
	t.Helper()
	if _, err := f.a.Register(t.Context(), email, "synthetic fixture only", "U", "", "ua", "ip"); err != nil {
		t.Fatal(err)
	}
	u, err := f.a.store.GetUserByEmail(t.Context(), email)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.a.store.UpsertOIDCLink(t.Context(), identity.OIDCLink{UserID: u.ID, Provider: "sso", ProviderUserID: "subject-" + u.ID, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.a.facts(t.Context(), u); err != nil {
		t.Fatal(err)
	}
	return u
}

// flagDeployment flags the sso record on the observed binding b, written
// by a writer this binary knows.
func flagDeployment(t *testing.T, f *observeFixture, b idpbind.Binding) mfa.ProviderTrust {
	t.Helper()
	return f.put(t, mfa.DeploymentKey("sso"), mfa.TrustCauseFlagOn, func(r *mfa.ProviderTrust) {
		r.Binding = b
		r.Enabled, r.RequiredAMR, r.LastEnabled = true, [][]string{{"fido"}}, time.Now().UTC()
		r.Stamp = mfa.FactorStamp{WrittenAt: time.Now().UTC().Add(-time.Minute), Steps: mfa.WriterSteps()}
	})
}

func (f *observeFixture) linkTrust(t *testing.T, u identity.User, id string) (mfa.IdPTrust, bool) {
	t.Helper()
	_, a, err := f.a.facts(t.Context(), u)
	if err != nil {
		t.Fatal(err)
	}
	lt, ok := a.IdPTrust[id]
	return lt, ok
}

// TestIdPTrustFacts: a link's IdPTrust is its provider's record read now,
// assessed against the provider's live configuration (liveConfig).
func TestIdPTrustFacts(t *testing.T) {
	b := observedBinding(t, observeIssuer, observeIssuer+"/jwks")
	link := func(u identity.User) string { return identity.LinkCredentialID("sso", "subject-"+u.ID) }
	t.Run("OnFlagged", func(t *testing.T) {
		f := newObserveFixture(t)
		f.a.SetDeploymentBindings(map[string]idpbind.Binding{"sso": b.Config()})
		u := idpTrustUser(t, f, "on@example.org")
		rec := flagDeployment(t, f, b)
		lt, ok := f.linkTrust(t, u, link(u))
		if !ok || !lt.Flagged || !lt.OnHistory || !lt.Assessable || lt.Key != mfa.DeploymentKey("sso") ||
			lt.Binding != b.Digest() || lt.Issuer != b.Issuer || lt.Epoch != rec.Epoch || lt.ChangeSeq != rec.ChangeSeq {
			t.Fatalf("IdPTrust %+v (present %t), want the flagged record %+v", lt, ok, rec)
		}
	})
	t.Run("VoidPendingNotFlagged", func(t *testing.T) {
		f := newObserveFixture(t)
		f.a.SetDeploymentBindings(map[string]idpbind.Binding{"sso": configBinding(t, "https://moved.example")})
		u := idpTrustUser(t, f, "void@example.org")
		flagDeployment(t, f, b)
		if lt, _ := f.linkTrust(t, u, link(u)); lt.Flagged || !lt.OnHistory {
			t.Fatalf("a flag the live configuration no longer confirms: %+v", lt)
		}
	})
	t.Run("NoLiveConfiguration", func(t *testing.T) {
		f := newObserveFixture(t)
		u := idpTrustUser(t, f, "nolive@example.org")
		flagDeployment(t, f, b)
		if lt, _ := f.linkTrust(t, u, link(u)); lt.Flagged {
			t.Fatalf("a deployment key with no binding recorded assesses on: %+v", lt)
		}
	})
	t.Run("AbsentNoOnHistory", func(t *testing.T) {
		f := newObserveFixture(t)
		u := idpTrustUser(t, f, "absent@example.org")
		lt, ok := f.linkTrust(t, u, link(u))
		if !ok || lt.Flagged || lt.OnHistory {
			t.Fatalf("a never-flagged record: %+v (present %t)", lt, ok)
		}
	})
	t.Run("W192/UnknownAnchor", func(t *testing.T) {
		// A link to an org provider the evidence cannot resolve (deleted,
		// or its team in no org) is anchored "unknown:<slug>": its account
		// still evaluates, signs in, and its link is never flagged.
		f := newObserveFixture(t)
		const email, pw = "unknown-anchor@example.org", "synthetic fixture only"
		if _, err := f.a.Register(t.Context(), email, pw, "U", "", "ua", "ip"); err != nil {
			t.Fatal(err)
		}
		u, err := f.a.store.GetUserByEmail(t.Context(), email)
		if err != nil {
			t.Fatal(err)
		}
		slug := (orgsso.OrgSSOProvider{ID: "gone"}).OIDCSlug()
		if err := f.a.store.UpsertOIDCLink(t.Context(), identity.OIDCLink{UserID: u.ID, Provider: slug, ProviderUserID: "subject", CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		_, a, err := f.a.facts(t.Context(), u)
		if err != nil {
			t.Fatalf("facts of an account with an unknown-anchored link: %v", err)
		}
		lt, ok := a.IdPTrust[identity.LinkCredentialID(slug, "subject")]
		if !ok || lt.Flagged || lt.Key != mfa.ProviderKey("unknown:"+slug) {
			t.Fatalf("IdPTrust %+v (present %t), want the unknown key, not flagged", lt, ok)
		}
		if _, err := f.a.Login(t.Context(), email, pw, "ua", "ip"); err != nil {
			t.Fatalf("password sign-in: %v", err)
		}
	})
	t.Run("GoneLinkOnHistory", func(t *testing.T) {
		f := newObserveFixture(t)
		u := idpTrustUser(t, f, "gone@example.org")
		flagDeployment(t, f, b)
		if err := f.a.store.DeleteOIDCLink(t.Context(), "sso", "subject-"+u.ID); err != nil {
			t.Fatal(err)
		}
		lt, ok := f.linkTrust(t, u, link(u))
		if !ok || !lt.OnHistory {
			t.Fatalf("a gone link's trust %+v (present %t), want its on-history", lt, ok)
		}
	})
}

// TestLiveConfig: an org provider's row and a deployment connector's
// recorded binding are the live configuration; an absent row, a GitHub
// team gate and an unrecorded connector confirm nothing.
func TestLiveConfig(t *testing.T) {
	f := newObserveFixture(t)
	live, err := f.a.liveConfig(t.Context(), f.org)
	if err != nil || live.Row != mfa.RowPresent || live.Binding != configBinding(t, observeIssuer) || !live.Authoritative {
		t.Fatalf("org row: %+v, %v", live, err)
	}
	if live, err := f.a.liveConfig(t.Context(), mfa.OrgKey("org-1", (orgsso.OrgSSOProvider{ID: "missing"}).OIDCSlug())); err != nil || live != (mfa.Live{Row: mfa.RowAbsent, Authoritative: true}) {
		t.Fatalf("absent row: %+v, %v", live, err)
	}
	gh := orgsso.OrgSSOProvider{ID: "gh1", TenantID: "team-1", Kind: orgsso.KindGitHub, Enabled: true}
	if err := f.rows.Create(t.Context(), gh); err != nil {
		t.Fatal(err)
	}
	if live, err := f.a.liveConfig(t.Context(), mfa.OrgKey("org-1", gh.OIDCSlug())); err != nil || live != (mfa.Live{Row: mfa.RowGitHub, Authoritative: true}) {
		t.Fatalf("GitHub row: %+v, %v", live, err)
	}
	if live, err := f.a.liveConfig(t.Context(), mfa.DeploymentKey("sso")); err != nil || live != (mfa.Live{}) {
		t.Fatalf("unrecorded connector: %+v, %v", live, err)
	}
	bindings := map[string]idpbind.Binding{"sso": configBinding(t, observeIssuer)}
	f.a.SetDeploymentBindings(bindings)
	bindings["sso"] = idpbind.Binding{}
	if live, err := f.a.liveConfig(t.Context(), mfa.DeploymentKey("sso")); err != nil || live != (mfa.Live{Binding: configBinding(t, observeIssuer), Row: mfa.RowPresent, Authoritative: true}) {
		t.Fatalf("recorded connector: %+v, %v (the caller's map must be copied)", live, err)
	}
	for _, key := range []mfa.ProviderKey{"nonsense", mfa.ProviderKey("unknown:" + (orgsso.OrgSSOProvider{ID: "gone"}).OIDCSlug())} {
		if live, err := f.a.liveConfig(t.Context(), key); err != nil || live != (mfa.Live{}) {
			t.Fatalf("a key naming no provider: %+v, %v; want no configuration and no error", live, err)
		}
	}
	// A row of a kind this binary does not know, and one no binding is built
	// on, are read by a binary that cannot say what they are.
	for id, row := range map[string]orgsso.OrgSSOProvider{
		"unknown-kind": {Kind: "later", TenantID: "team-1"},
		"unbound":      {Kind: orgsso.KindOIDC, TenantID: "team-1", IssuerURL: "https://idé.example"},
	} {
		f.a.orgSSO = oneRow{f.rows, row}
		if live, err := f.a.liveConfig(t.Context(), mfa.OrgKey("org-1", (orgsso.OrgSSOProvider{ID: id}).OIDCSlug())); err != nil || live.Authoritative {
			t.Fatalf("%s row: %+v, %v; want it to void nothing", id, live, err)
		}
	}
	// An offline process judges with what it reads and never voids.
	f.a.orgSSO, f.a.offline = f.rows, true
	for _, key := range []mfa.ProviderKey{f.org, mfa.OrgKey("org-1", gh.OIDCSlug()), mfa.OrgKey("org-1", (orgsso.OrgSSOProvider{ID: "missing"}).OIDCSlug()), mfa.DeploymentKey("sso")} {
		if live, err := f.a.liveConfig(t.Context(), key); err != nil || live.Row == 0 || live.Authoritative {
			t.Fatalf("%s offline: %+v, %v", key, live, err)
		}
	}
}

// oneRow answers every read with row.
type oneRow struct {
	orgsso.Store
	row orgsso.OrgSSOProvider
}

func (s oneRow) Get(context.Context, string) (orgsso.OrgSSOProvider, error) { return s.row, nil }

// TestDiscoveryVoidAdmissionNeverVoids: an evaluation's read of a link's
// trust (facts) judges a flag its live configuration no longer confirms
// as not flagged and writes nothing: only a discovery, a boot comparison
// or an authoritative writer voids.
func TestDiscoveryVoidAdmissionNeverVoids(t *testing.T) {
	f := newObserveFixture(t)
	f.a.SetDeploymentBindings(map[string]idpbind.Binding{"sso": configBinding(t, "https://moved.example")})
	u := idpTrustUser(t, f, "admission@example.org")
	before := flagDeployment(t, f, observedBinding(t, observeIssuer, observeIssuer+"/jwks"))
	logged := len(f.changes(t, mfa.DeploymentKey("sso")))
	for range 2 {
		if lt, _ := f.linkTrust(t, u, identity.LinkCredentialID("sso", "subject-"+u.ID)); lt.Flagged {
			t.Fatal("a flag the live configuration no longer confirms reads flagged")
		}
	}
	after := f.record(t, mfa.DeploymentKey("sso"))
	if after.Revision != before.Revision || after.Voids != 0 || !after.Enabled || len(f.changes(t, mfa.DeploymentKey("sso"))) != logged {
		t.Fatalf("a read wrote the record: before %+v, after %+v", before, after)
	}
}

// TestLoadPolicyTrust: loadPolicy reads the pending trust changes of the
// account's linked providers, a change above both the timeline's cursor
// and the link's birth, and fences every linked provider's trust key.
func TestLoadPolicyTrust(t *testing.T) {
	load := func(t *testing.T, f *observeFixture, u identity.User) policyState {
		t.Helper()
		var st policyState
		err := f.a.records.acts.runner.Run(t.Context(), func(tx context.Context) error {
			row, a, err := f.a.facts(tx, u)
			if err != nil {
				return err
			}
			st, err = f.a.loadPolicy(tx, row, a, mfa.AccountScope())
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	key := mfa.DeploymentKey("sso")
	// The trust log is the services' policy store, as in production, so
	// loadPolicy reads the changes the trust store logs.
	shared := func(t *testing.T) *observeFixture {
		f := newObserveFixture(t)
		f.log = f.a.records.store.(*mfa.MemoryStore)
		f.evidence = &MemoryEvidence{TrustRecords: mfa.NewMemoryTrustStore(nil, f.log)}
		for _, s := range []*Service{f.a, f.b} {
			s.records.backfill.Evidence = f.evidence
		}
		return f
	}
	t.Run("Pending", func(t *testing.T) {
		f := shared(t)
		u := idpTrustUser(t, f, "pending@example.org")
		rec := flagDeployment(t, f, observedBinding(t, observeIssuer, observeIssuer+"/jwks"))
		st := load(t, f, u)
		if !slices.Contains(st.keys, mfa.TrustFenceKey(key)) {
			t.Fatalf("keys %v without the provider's trust fence", st.keys)
		}
		if len(st.snapshot.Trust) == 0 || st.snapshot.Trust[len(st.snapshot.Trust)-1].Sequence != rec.ChangeSeq {
			t.Fatalf("pending changes %+v, want the flag-on at %d", st.snapshot.Trust, rec.ChangeSeq)
		}
		if st.current.Through < rec.ChangeSeq {
			t.Fatalf("the replay left the cursor at %d below %d", st.current.Through, rec.ChangeSeq)
		}
	})
	t.Run("BornAfterTheChange", func(t *testing.T) {
		f := shared(t)
		u := idpTrustUser(t, f, "born@example.org")
		rec := flagDeployment(t, f, observedBinding(t, observeIssuer, observeIssuer+"/jwks"))
		row, err := f.a.store.GetUser(t.Context(), u.ID)
		if err != nil {
			t.Fatal(err)
		}
		next := row.Provenance.Clone()
		for i := range next.Links {
			next.Links[i].TrustFrom = rec.ChangeSeq
		}
		if _, err := f.a.store.PatchUser(t.Context(), u.ID, identity.UserPatch{IfProvenance: &row.Provenance, Provenance: next}); err != nil {
			t.Fatal(err)
		}
		if st := load(t, f, u); len(st.snapshot.Trust) != 0 || !slices.Contains(st.keys, mfa.TrustFenceKey(key)) {
			t.Fatalf("a link born after the change read %+v (keys %v)", st.snapshot.Trust, st.keys)
		}
	})
}

// TestIdPTrustFactsUnarmed: on a pod whose records are not armed, a flag
// the live configuration confirms is neither flagged nor assessable.
func TestIdPTrustFactsUnarmed(t *testing.T) {
	f := newObserveFixture(t)
	b := observedBinding(t, observeIssuer, observeIssuer+"/jwks")
	f.a.SetDeploymentBindings(map[string]idpbind.Binding{"sso": b.Config()})
	u := idpTrustUser(t, f, "unarmed@example.org")
	flagDeployment(t, f, b)
	if lt, _ := f.linkTrust(t, u, identity.LinkCredentialID("sso", "subject-"+u.ID)); !lt.Flagged || !lt.Assessable {
		t.Fatalf("fixture: the armed read %+v", lt)
	}
	f.a.records.epoch.Store(nil)
	if lt, _ := f.linkTrust(t, u, identity.LinkCredentialID("sso", "subject-"+u.ID)); lt.Flagged || lt.Assessable || !lt.OnHistory {
		t.Fatalf("an unarmed read %+v, want neither flagged nor assessable, on-history kept", lt)
	}
}
