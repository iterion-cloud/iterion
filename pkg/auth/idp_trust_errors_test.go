package auth

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/idpbind"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/orgsso"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// A failed read of a trust record, of an org provider's row or of the pending
// trust changes fails the evaluation, never reads as "not flagged" or
// "nothing pending".

var errTrustStoreDown = errors.New("test: the store is down")

type failingTrustStore struct {
	mfa.TrustStore
}

func (failingTrustStore) Get(context.Context, mfa.ProviderKey) (mfa.ProviderTrust, error) {
	return mfa.ProviderTrust{}, errTrustStoreDown
}

type wrappedTrustEvidence struct {
	ProvenanceEvidence
	trust mfa.TrustStore
}

func (p wrappedTrustEvidence) Trust() mfa.TrustStore { return p.trust }

type failingProviderRows struct {
	orgsso.Store
}

func (failingProviderRows) Get(context.Context, string) (orgsso.OrgSSOProvider, error) {
	return orgsso.OrgSSOProvider{}, errTrustStoreDown
}

type failingTrustChanges struct {
	mfa.Store
}

func (failingTrustChanges) TrustChanges(context.Context, []mfa.ProviderKey, int64) ([]mfa.TrustChange, error) {
	return nil, errTrustStoreDown
}

func TestIdPTrustFactsErrorsPropagate(t *testing.T) {
	t.Run("TrustRecordRead", func(t *testing.T) {
		f := newObserveFixture(t)
		u := idpTrustUser(t, f, "err-record@example.org")
		f.a.records.backfill.Evidence = wrappedTrustEvidence{f.evidence, failingTrustStore{f.evidence.Trust()}}
		if _, _, err := f.a.facts(t.Context(), u); !errors.Is(err, errTrustStoreDown) {
			t.Fatalf("facts with the trust record unreadable: %v, want the store's error", err)
		}
	})
	t.Run("OrgProviderRowRead", func(t *testing.T) {
		f := newOrgLinkFixture(t, "err-row@example.org")
		f.flag(t)
		f.a.orgSSO = failingProviderRows{f.rows}
		if _, _, err := f.a.facts(t.Context(), f.u); !errors.Is(err, errTrustStoreDown) {
			t.Fatalf("facts with the provider's row unreadable: %v, want the store's error", err)
		}
	})
	t.Run("PendingTrustChangesRead", func(t *testing.T) {
		f := newObserveFixture(t)
		f.log = f.a.records.store.(*mfa.MemoryStore)
		f.evidence = &MemoryEvidence{TrustRecords: mfa.NewMemoryTrustStore(nil, f.log)}
		for _, s := range []*Service{f.a, f.b} {
			s.records.backfill.Evidence = f.evidence
		}
		f.a.SetDeploymentBindings(map[string]idpbind.Binding{"sso": configBinding(t, observeIssuer)})
		u := idpTrustUser(t, f, "err-changes@example.org")
		flagDeployment(t, f, observedBinding(t, observeIssuer, observeIssuer+"/jwks"))
		f.a.records.store = failingTrustChanges{f.a.records.store}
		err := f.a.records.acts.runner.Run(t.Context(), func(tx context.Context) error {
			row, a, err := f.a.facts(tx, u)
			if err != nil {
				return err
			}
			_, err = f.a.loadPolicy(tx, row, a, mfa.AccountScope())
			return err
		})
		if !errors.Is(err, errTrustStoreDown) {
			t.Fatalf("loadPolicy with the pending trust changes unreadable: %v, want the store's error", err)
		}
	})
}

type editedTrustStore struct {
	mfa.TrustStore
	edit func(*mfa.ProviderTrust)
}

func (p editedTrustStore) Get(ctx context.Context, key mfa.ProviderKey) (mfa.ProviderTrust, error) {
	rec, err := p.TrustStore.Get(ctx, key)
	if err == nil && rec.Exists() {
		p.edit(&rec)
	}
	return rec, err
}

// TestIdPTrustFactsTerms holds the terms of idpTrust: the writer half of
// Assessable, and the two history halves of OnHistory. The records are the
// flagged record as stored, edited on the way out of the store.
func TestIdPTrustFactsTerms(t *testing.T) {
	read := func(t *testing.T, edit func(*mfa.ProviderTrust)) mfa.IdPTrust {
		t.Helper()
		f := newObserveFixture(t)
		b := observedBinding(t, observeIssuer, observeIssuer+"/jwks")
		f.a.SetDeploymentBindings(map[string]idpbind.Binding{"sso": b.Config()})
		u := idpTrustUser(t, f, "terms@example.org")
		flagDeployment(t, f, b)
		if lt, _ := f.linkTrust(t, u, identity.LinkCredentialID("sso", "subject-"+u.ID)); !lt.Flagged || !lt.Assessable || !lt.OnHistory {
			t.Fatalf("fixture: the flagged read %+v", lt)
		}
		f.a.records.backfill.Evidence = wrappedTrustEvidence{f.evidence, editedTrustStore{f.evidence.Trust(), edit}}
		lt, ok := f.linkTrust(t, u, identity.LinkCredentialID("sso", "subject-"+u.ID))
		if !ok {
			t.Fatal("no trust for the link")
		}
		return lt
	}
	t.Run("UnknownWriter", func(t *testing.T) {
		lt := read(t, func(r *mfa.ProviderTrust) { r.Stamp = mfa.FactorStamp{} })
		if lt.Flagged || lt.Assessable || !lt.OnHistory {
			t.Fatalf("a record an unknown writer wrote reads %+v, want neither flagged nor assessable", lt)
		}
	})
	t.Run("FormerlyEnabled", func(t *testing.T) {
		lt := read(t, func(r *mfa.ProviderTrust) { r.Enabled = false })
		if lt.Flagged || !lt.OnHistory {
			t.Fatalf("a record enabled once reads %+v, want on-history", lt)
		}
	})
	t.Run("VoidedOnly", func(t *testing.T) {
		lt := read(t, func(r *mfa.ProviderTrust) { r.Enabled, r.Voids = false, 1; r.LastEnabled = zeroTime() })
		if lt.Flagged || !lt.OnHistory {
			t.Fatalf("a voided record reads %+v, want on-history", lt)
		}
	})
	t.Run("NeverOn", func(t *testing.T) {
		lt := read(t, func(r *mfa.ProviderTrust) { r.Enabled, r.Voids = false, 0; r.LastEnabled = zeroTime() })
		if lt.Flagged || lt.OnHistory {
			t.Fatalf("a record never enabled reads %+v, want no on-history", lt)
		}
	})
}

func zeroTime() time.Time { return time.Time{} }

// orgLinkFixture is an account linked to the fixture's org OIDC
// provider, whose team belongs to org-1.
type orgLinkFixture struct {
	*observeFixture
	u    identity.User
	link string
	slug string
}

func newOrgLinkFixture(t *testing.T, email string) orgLinkFixture {
	t.Helper()
	f := newObserveFixture(t)
	ctx := t.Context()
	now := time.Now().UTC()
	if _, err := f.a.store.CreateOrg(ctx, identity.Org{ID: "org-1", Name: "Org", Slug: "org-1-" + email, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.a.store.CreateTeam(ctx, identity.Team{ID: "team-1", OrgID: "org-1", Name: "Team", Slug: "team-1-" + email, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	f.evidence.Catalog = []ProviderFact{{ID: f.row.ID, TeamID: f.row.TenantID, Kind: orgsso.KindOIDC}}
	if _, err := f.a.Register(ctx, email, "synthetic fixture only", "U", "", "ua", "ip"); err != nil {
		t.Fatal(err)
	}
	u, err := f.a.store.GetUserByEmail(ctx, email)
	if err != nil {
		t.Fatal(err)
	}
	slug := f.row.OIDCSlug()
	if err := f.a.store.UpsertOIDCLink(ctx, identity.OIDCLink{UserID: u.ID, Provider: slug, ProviderUserID: "subject", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.a.facts(ctx, u); err != nil {
		t.Fatal(err)
	}
	return orgLinkFixture{f, u, identity.LinkCredentialID(slug, "subject"), slug}
}

func (f orgLinkFixture) flag(t *testing.T) mfa.ProviderTrust {
	t.Helper()
	return f.put(t, f.org, mfa.TrustCauseFlagOn, func(r *mfa.ProviderTrust) {
		r.Binding = observedBinding(t, observeIssuer, observeIssuer+"/jwks")
		r.Enabled, r.RequiredAMR, r.LastEnabled = true, [][]string{{"fido"}}, time.Now().UTC()
		r.Stamp = mfa.FactorStamp{WrittenAt: time.Now().UTC().Add(-time.Minute), Steps: mfa.WriterSteps()}
	})
}
