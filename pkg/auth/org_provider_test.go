package auth

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/orgsso"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
)

type refusingProviders struct{ orgsso.Store }

// noTrustEvidence is evidence whose trust store is missing.
type noTrustEvidence struct{ ProvenanceEvidence }

func (noTrustEvidence) Trust() mfa.TrustStore { return nil }

// typedNilTrustEvidence answers a nil store behind a non-nil interface.
type typedNilTrustEvidence struct{ ProvenanceEvidence }

func (typedNilTrustEvidence) Trust() mfa.TrustStore { return (*mfa.MemoryTrustStore)(nil) }

func (refusingProviders) Create(context.Context, orgsso.OrgSSOProvider) error {
	return errors.New("provider row refused")
}

// TestProviderCreatedWithTrust: an OIDC org provider is created with its
// trust record off and unbound in the same act transaction (F15), whether
// or not records are armed; a GitHub team gate has no trust record.
func TestProviderCreatedWithTrust(t *testing.T) {
	created := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	pod := func(t *testing.T) (*Service, *MemoryEvidence) {
		s, _, _, _ := adminActServices(t)
		e := &MemoryEvidence{}
		s.records.backfill.Evidence = e
		return s, e
	}
	row := func(id string, kind orgsso.Kind) orgsso.OrgSSOProvider {
		return orgsso.OrgSSOProvider{ID: id, TenantID: "team-" + id, Kind: kind, CreatedAt: created}
	}
	create := func(t *testing.T, s *Service, store orgsso.Store, r orgsso.OrgSSOProvider, after error) error {
		t.Helper()
		return credentialtx.SharedMemory().Run(t.Context(), func(tx context.Context) error {
			if err := s.CreateOrgProvider(tx, store, "org-1", r); err != nil {
				return err
			}
			return after
		})
	}
	key := func(r orgsso.OrgSSOProvider) string { return string(mfa.OrgKey("org-1", r.OIDCSlug())) }
	t.Run("OIDC", func(t *testing.T) {
		s, e := pod(t)
		store, r := orgsso.NewMemoryStore(), row("oidc", orgsso.KindOIDC)
		checkRecord(t, create(t, s, store, r, nil))
		if _, err := store.Get(t.Context(), r.ID); err != nil {
			t.Fatalf("row not created: %v", err)
		}
		rec := trustRecord(t, e, key(r))
		if !rec.Exists() || rec.Stood() || rec.Binding.Bound() || rec.Revision != 0 || !rec.CreatedAt.Equal(created) {
			t.Fatalf("trust record %+v, want inserted off and unbound at the row's creation", rec)
		}
	})
	t.Run("GitHubHasNoRecord", func(t *testing.T) {
		s, e := pod(t)
		store, r := orgsso.NewMemoryStore(), row("gh", orgsso.KindGitHub)
		checkRecord(t, create(t, s, store, r, nil))
		if trustRecord(t, e, key(r)).Exists() {
			t.Fatal("a GitHub team gate got a trust record")
		}
	})
	t.Run("RecordsDisabled", func(t *testing.T) {
		s := newTestService(t, SignupOpen)
		if s.RecordsEnabled() {
			t.Fatal("fixture has records")
		}
		store, r := orgsso.NewMemoryStore(), row("plain", orgsso.KindOIDC)
		checkRecord(t, create(t, s, store, r, nil))
		if _, err := store.Get(t.Context(), r.ID); err != nil {
			t.Fatalf("row not created: %v", err)
		}
	})
	t.Run("AbortedActWritesNeither", func(t *testing.T) {
		s, e := pod(t)
		store, r := orgsso.NewMemoryStore(), row("aborted", orgsso.KindOIDC)
		boom := errors.New("the act failed after the create")
		if err := create(t, s, store, r, boom); !errors.Is(err, boom) {
			t.Fatalf("transaction: %v", err)
		}
		if _, err := store.Get(t.Context(), r.ID); !errors.Is(err, orgsso.ErrNotFound) {
			t.Fatalf("row after an aborted act: %v", err)
		}
		if trustRecord(t, e, key(r)).Exists() {
			t.Fatal("trust record after an aborted act")
		}
	})
	t.Run("NoTrustStoreRefused", func(t *testing.T) {
		s, _, _, _ := adminActServices(t)
		if !s.RecordsEnabled() || s.records.backfill.Evidence != nil {
			t.Fatal("fixture: records enabled with no evidence store")
		}
		store, r := orgsso.NewMemoryStore(), row("unstored", orgsso.KindOIDC)
		if err := create(t, s, store, r, nil); err == nil {
			t.Fatal("an OIDC provider was created without a trust store")
		}
		if _, err := store.Get(t.Context(), r.ID); !errors.Is(err, orgsso.ErrNotFound) {
			t.Fatalf("row without its trust record: %v", err)
		}
		gh := row("gh-unstored", orgsso.KindGitHub)
		checkRecord(t, create(t, s, store, gh, nil))
		for name, e := range map[string]ProvenanceEvidence{"nil-trust": noTrustEvidence{&MemoryEvidence{}}, "typed-nil-trust": typedNilTrustEvidence{&MemoryEvidence{}}} {
			s.records.backfill.Evidence = e
			r2 := row(name, orgsso.KindOIDC)
			if err := create(t, s, store, r2, nil); err == nil {
				t.Fatalf("%s: an OIDC provider was created without a trust store", name)
			}
			if _, err := store.Get(t.Context(), r2.ID); !errors.Is(err, orgsso.ErrNotFound) {
				t.Fatalf("%s: row without its trust record: %v", name, err)
			}
		}
	})
	t.Run("RefusedRowWritesNoRecord", func(t *testing.T) {
		s, e := pod(t)
		r := row("refused", orgsso.KindOIDC)
		if err := create(t, s, refusingProviders{orgsso.NewMemoryStore()}, r, nil); err == nil {
			t.Fatal("a refused row was accepted")
		}
		if trustRecord(t, e, key(r)).Exists() {
			t.Fatal("trust record for a refused row")
		}
	})
}
