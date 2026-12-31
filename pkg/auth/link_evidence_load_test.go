package auth

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/idpbind"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// storeHint writes a link's hint row for user, in a transaction.
func storeHint(t *testing.T, f *observeFixture, user, credential string, row mfa.LinkEvidence) {
	t.Helper()
	store := f.a.records.store.(mfa.EvidenceStore)
	err := f.a.records.acts.runner.Run(t.Context(), func(tx context.Context) error {
		return store.RecordLinkEvidence(tx, user, credential, nil, row)
	})
	if err != nil {
		t.Fatalf("write the hint row: %v", err)
	}
}

func loadHint(t *testing.T, f *observeFixture, user identity.User, credential string) (mfa.LinkEvidence, bool) {
	t.Helper()
	_, a, err := f.a.facts(t.Context(), user)
	if err != nil {
		t.Fatalf("facts: %v", err)
	}
	row, ok := a.IdPEvidence[credential]
	return row, ok
}

// TestLinkEvidenceLoad: a linked account's hint rows load with its links,
// in the same read, whatever any record assesses.
func TestLinkEvidenceLoad(t *testing.T) {
	id := func(u identity.User) string { return identity.LinkCredentialID("sso", "subject-"+u.ID) }
	row := func() mfa.LinkEvidence {
		ev := mfa.IdPEvidence{Provider: "sso", TrustKey: mfa.DeploymentKey("sso"), Issuer: observeIssuer, AMR: []string{"fido"},
			Alg: "PS384", KeyUse: "sig", JWKSURL: observeIssuer + "/jwks", KeyClasses: []mfa.Class{mfa.ClassInterim},
			Binding: "binding-1", Epoch: 2, VerifiedAt: time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC), ExchangeHTTPS: true}
		return mfa.LinkEvidence{Version: 1, Evidence: ev, FirstSeen: ev.VerifiedAt}
	}

	t.Run("WhateverTheRecordAssesses", func(t *testing.T) {
		for name, assess := range map[string]func(t *testing.T, f *observeFixture){
			"SoleProviderOff": func(t *testing.T, f *observeFixture) {},
			"SoleProviderVoidPending": func(t *testing.T, f *observeFixture) {
				flagDeployment(t, f, observedBinding(t, observeIssuer, observeIssuer+"/jwks"))
			},
		} {
			t.Run(name, func(t *testing.T) {
				f := newObserveFixture(t)
				u := idpTrustUser(t, f, "load-"+name+"@example.org")
				// The flag stands on a binding the live configuration does
				// not confirm: the record assesses VoidPending.
				f.a.SetDeploymentBindings(map[string]idpbind.Binding{"sso": configBinding(t, "https://moved.example")})
				assess(t, f)
				storeHint(t, f, u.ID, id(u), row())
				got, ok := loadHint(t, f, u, id(u))
				if !ok || !mfa.SameEvidenceContent(got.Evidence, row().Evidence) || got.Version != 1 || !got.FirstSeen.Equal(row().FirstSeen) {
					t.Fatalf("the hint row read %+v (present %t), want %+v", got, ok, row())
				}
				got.Evidence.AMR[0] = "x"
				if again, _ := loadHint(t, f, u, id(u)); again.Evidence.AMR[0] != "fido" {
					t.Fatal("a loaded row shares its stored evidence")
				}
			})
		}
	})

	t.Run("PendingEntryOnly", func(t *testing.T) {
		// No record at all: the row still loads, and nothing is written.
		f := newObserveFixture(t)
		u := idpTrustUser(t, f, "pending-only@example.org")
		storeHint(t, f, u.ID, id(u), row())
		if _, ok := loadHint(t, f, u, id(u)); !ok {
			t.Fatal("the hint row of a link whose provider has no record did not load")
		}
	})

	t.Run("RemovedLinkRowIsInert", func(t *testing.T) {
		f := newObserveFixture(t)
		u := idpTrustUser(t, f, "removed@example.org")
		storeHint(t, f, u.ID, id(u), row())
		// Keep another link so the account still loads its hint rows.
		other := identity.OIDCLink{UserID: u.ID, Provider: "other", ProviderUserID: "remaining", CreatedAt: time.Now()}
		if err := f.a.store.UpsertOIDCLink(t.Context(), other); err != nil {
			t.Fatal(err)
		}
		if err := f.a.store.DeleteOIDCLink(t.Context(), "sso", "subject-"+u.ID); err != nil {
			t.Fatal(err)
		}
		_, a, err := f.a.facts(t.Context(), u)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := a.IdPEvidence[id(u)]; !ok {
			t.Fatal("the row of a removed link was dropped from the read")
		}
		for _, c := range a.Credentials {
			if c.ID == id(u) {
				t.Fatal("the removed link is still a credential")
			}
		}
	})

	t.Run("NoLiveLinkNoRead", func(t *testing.T) {
		f := newObserveFixture(t)
		u, err := f.a.Register(t.Context(), "no-link@example.org", "synthetic fixture only", "U", "", "ua", "ip")
		if err != nil {
			t.Fatal(err)
		}
		called := false
		f.a.records.backfill.Hints = func(context.Context, string) (map[string]mfa.LinkEvidence, error) {
			called = true
			return nil, nil
		}
		_, a, err := f.a.facts(t.Context(), u.User)
		if err != nil || called || a.IdPEvidence != nil {
			t.Fatalf("an account without links: hints read %t, %v, %+v", called, err, a.IdPEvidence)
		}
	})

	t.Run("WithoutHintsALinkedAccountIsRefused", func(t *testing.T) {
		f := newObserveFixture(t)
		u := idpTrustUser(t, f, "no-hints@example.org")
		f.a.records.backfill.Hints = nil
		if _, _, err := f.a.facts(t.Context(), u); !errors.Is(err, errHintsMissing) {
			t.Fatalf("a linked account read without hints: %v", err)
		}
	})

	t.Run("ReadErrorPropagates", func(t *testing.T) {
		f := newObserveFixture(t)
		u := idpTrustUser(t, f, "read-error@example.org")
		refusal := errors.New("test: the hint store is down")
		f.a.records.backfill.Hints = func(context.Context, string) (map[string]mfa.LinkEvidence, error) { return nil, refusal }
		if _, _, err := f.a.facts(t.Context(), u); !errors.Is(err, refusal) {
			t.Fatalf("a failed read of the hint rows: %v", err)
		}
	})
}
