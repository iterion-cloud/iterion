package auth

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/idpbind"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/auth/orgsso"
)

// TestPrepareTrustPut: a trust PUT carries the record, the configuration
// and the discovery its handler read, once.
func TestPrepareTrustPut(t *testing.T) {
	world := func(t *testing.T) (*trustPutWorld, TrustBody, oidc.Observation) {
		w := newTrustPutWorld(t, memoryActPods)
		b := w.bindings[w.slug]
		b.JWKS, b.JWKSObserved = idpbind.Canonical(b.Issuer+"/jwks"), true
		return w, TrustBody{Flag: true, RequiredAMR: [][]string{{"pin", "hwk", "pin"}}, IfRevision: w.record(w.slug).Revision}, oidc.Observation{Binding: b, EndpointsHTTPS: true}
	}
	t.Run("Observed", func(t *testing.T) {
		w, body, o := world(t)
		p, err := w.a.PrepareTrustPut(t.Context(), w.key(w.slug), body, func(context.Context) (oidc.Observation, error) { return o, nil })
		checkRecord(t, err)
		want := w.put(flagOn)
		if !reflect.DeepEqual(p, want) {
			t.Fatalf("prepared %+v, want %+v", p, want)
		}
		if res := w.commit(p); !res.After.Stood() || res.Live.Binding != o.Binding {
			t.Fatalf("committed %+v", res)
		}
	})
	t.Run("Stale", func(t *testing.T) {
		w, body, _ := world(t)
		body.IfRevision++
		p, err := w.a.PrepareTrustPut(t.Context(), w.key(w.slug), body, func(context.Context) (oidc.Observation, error) {
			t.Error("a body over another revision made a discovery")
			return oidc.Observation{}, nil
		})
		checkRecord(t, err)
		if !p.effect().Stale || p.Live.Full {
			t.Fatalf("prepared %+v", p)
		}
	})
	t.Run("FailedDiscovery", func(t *testing.T) {
		// Carried, not answered: it refuses a widening and nothing else.
		w, body, _ := world(t)
		down := errors.New("down")
		p, err := w.a.PrepareTrustPut(t.Context(), w.key(w.slug), body, func(context.Context) (oidc.Observation, error) { return oidc.Observation{}, down })
		checkRecord(t, err)
		if !errors.Is(p.ObserveErr, down) || p.Live.Full || p.Live.Binding != w.bindings[w.slug] {
			t.Fatalf("prepared %+v", p)
		}
		w.refuses(w.owner, p, ErrFlagNeedsDiscovery)
		p.Body = TrustBody{IfRevision: body.IfRevision}
		if res := w.commit(p); res.After.Revision != body.IfRevision {
			t.Fatalf("a body that changes nothing wrote %+v", res)
		}
	})
	t.Run("NoDiscovery", func(t *testing.T) {
		w, body, _ := world(t)
		p, err := w.a.PrepareTrustPut(t.Context(), w.key(w.slug), body, nil)
		if err != nil || p.Live.Full || p.ObserveErr != nil {
			t.Fatalf("prepared %+v, %v", p, err)
		}
	})
	t.Run("CallerGone", func(t *testing.T) {
		// The client's disconnection is no failure of the provider's.
		w, body, _ := world(t)
		ctx, cancel := context.WithCancel(t.Context())
		if _, err := w.a.PrepareTrustPut(ctx, w.key(w.slug), body, func(context.Context) (oidc.Observation, error) {
			cancel()
			return oidc.Observation{}, errors.New("request canceled")
		}); !errors.Is(err, context.Canceled) {
			t.Fatalf("answered %v", err)
		}
	})
	t.Run("Unobserved", func(t *testing.T) {
		w, body, o := world(t)
		o.Binding = o.Binding.Config()
		if _, err := w.a.PrepareTrustPut(t.Context(), w.key(w.slug), body, func(context.Context) (oidc.Observation, error) { return o, nil }); err == nil {
			t.Fatal("a discovery that observed no JWKS location was carried as one")
		}
	})
}

// TestProviderTrustView: what an administrator reads of a provider's trust
// is what a proof through it meets now.
func TestProviderTrustView(t *testing.T) {
	view := func(t *testing.T, w *trustPutWorld, slug string) ProviderTrustView {
		t.Helper()
		v, err := w.a.GetProviderTrust(t.Context(), w.key(slug))
		checkRecord(t, err)
		return v
	}
	t.Run("NoRecord", func(t *testing.T) {
		w := newTrustPutWorld(t, memoryActPods)
		slug := w.orgProvider("new", "https://login.microsoftonline.com/tenant/v2.0")
		if v := view(t, w, slug); v.State != ProviderTrustOff || v.Revision != 0 || v.Key != w.key(slug) || v.EffectiveFamily != mfa.FamilyEntra || v.RequiredAMR == nil || v.Warnings == nil {
			t.Fatalf("read %+v", v)
		}
	})
	t.Run("UnknownWriter", func(t *testing.T) {
		w := newTrustPutWorld(t, memoryActPods)
		w.on()
		on := w.unknownWriter()
		if v := view(t, w, w.slug); v.State != ProviderTrustOn {
			t.Fatalf("read %+v", v)
		}
		on.Store(true)
		if v := view(t, w, w.slug); v.State != ProviderTrustVoidPending {
			t.Fatalf("a flag of a writer this pod does not trust reads %+v", v)
		}
	})
	t.Run("SetAnyway", func(t *testing.T) {
		// Written past this route on Google's issuer: on, and worth nothing.
		w := newTrustPutWorld(t, memoryActPods)
		slug := w.orgProvider("g", "https://accounts.google.com")
		w.flag(slug)
		if v := view(t, w, slug); v.State != ProviderTrustOff || !v.IdPSatisfiesMFA || !v.Refused {
			t.Fatalf("read %+v", v)
		}
	})
	t.Run("UnknownArming", func(t *testing.T) {
		w := newTrustPutWorld(t, memoryActPods)
		w.a.SetIdPTrustObserver(func() (time.Time, time.Time, bool) { return time.Time{}, time.Time{}, false })
		if _, err := w.a.GetProviderTrust(t.Context(), w.key(w.slug)); !errors.Is(err, ErrMFAUnknown) {
			t.Fatalf("answered %v", err)
		}
	})
}

func TestUpdateOrgProvider(t *testing.T)      { updateOrgProvider(t, memoryActPods) }
func TestMongoUpdateOrgProvider(t *testing.T) { updateOrgProvider(t, mongoActPods) }

// updateOrgProvider: an edit of a provider's row that moves its issuer or
// client rebinds the record its settings were made for, in one transaction.
func updateOrgProvider(t *testing.T, pods atomicPods) {
	world := func(t *testing.T) *trustPutWorld {
		w := newTrustPutWorld(t, pods)
		w.commit(w.put(func(p *TrustPut) {
			p.Body.RequiredAMR, p.Body.Family = [][]string{{"hwk", "pin"}}, mfa.FamilyOkta
		}))
		return w
	}
	edit := func(w *trustPutWorld, change func(*orgsso.OrgSSOProvider)) error {
		w.Helper()
		row, err := w.rows.Get(w.Context(), "corp")
		checkRecord(w.T, err)
		change(&row)
		return w.a.records.acts.runner.Run(w.Context(), func(tx context.Context) error {
			return w.a.UpdateOrgProvider(tx, w.rows, "org-of-corp", row)
		})
	}
	rename := func(r *orgsso.OrgSSOProvider) { r.DisplayName = "Renamed" }
	for name, change := range map[string]func(*orgsso.OrgSSOProvider){
		"Client": func(r *orgsso.OrgSSOProvider) { r.ClientID = "rotated" },
		"Issuer": func(r *orgsso.OrgSSOProvider) { r.IssuerURL = "https://other.example" },
	} {
		t.Run(name, func(t *testing.T) {
			w := world(t)
			before := w.record(w.slug)
			checkRecord(t, edit(w, change))
			row, err := w.rows.Get(t.Context(), "corp")
			checkRecord(t, err)
			b, err := oidc.ConfigBinding(row.IssuerURL, row.ClientID)
			checkRecord(t, err)
			if rec := w.record(w.slug); rec.Epoch != before.Epoch+1 || rec.RequiredAMR != nil || rec.Family != "" || rec.Binding != b || rec.Voids != before.Voids {
				t.Fatalf("rebound %+v, was %+v", rec, before)
			}
			w.audited(mfa.OutcomeRebind)
		})
	}
	t.Run("SameBinding", func(t *testing.T) {
		w := world(t)
		before := w.record(w.slug)
		checkRecord(t, edit(w, func(r *orgsso.OrgSSOProvider) { rename(r); r.SealedSecret = []byte("rotated") }))
		if rec := w.record(w.slug); rec.Revision != before.Revision {
			t.Fatalf("a renamed provider wrote %+v over %+v", rec, before)
		}
	})
	t.Run("Standing", func(t *testing.T) {
		// The flag's own void is another act's to commit and to judge.
		w := world(t)
		on := w.on().After
		checkRecord(t, edit(w, func(r *orgsso.OrgSSOProvider) { r.ClientID = "rotated" }))
		if rec := w.record(w.slug); rec.Revision != on.Revision || !rec.Stood() {
			t.Fatalf("wrote %+v over %+v", rec, on)
		}
		if v, err := w.b.GetProviderTrust(t.Context(), w.key(w.slug)); err != nil || v.State != ProviderTrustVoidPending {
			t.Fatalf("reads %+v, %v", v, err)
		}
	})
	t.Run("OneTransaction", func(t *testing.T) {
		w := world(t)
		before := w.record(w.slug)
		refused := errors.New("audit refused")
		w.a.SetTrustAudit(func(context.Context, mfa.ProviderKey, TrustObservation) error { return refused })
		if err := edit(w, func(r *orgsso.OrgSSOProvider) { r.ClientID = "rotated" }); !errors.Is(err, refused) {
			t.Fatalf("answered %v", err)
		}
		row, err := w.rows.Get(t.Context(), "corp")
		checkRecord(t, err)
		if rec := w.record(w.slug); rec.Revision != before.Revision || row.ClientID != observeClient {
			t.Fatalf("an aborted edit left the row at %q and the record %+v", row.ClientID, rec)
		}
	})
	t.Run("NeverBound", func(t *testing.T) {
		// As the migration left it: a trust PUT binds it, never an edit.
		w := newTrustPutWorld(t, pods)
		checkRecord(t, edit(w, func(r *orgsso.OrgSSOProvider) { r.ClientID = "rotated" }))
		if rec := w.record(w.slug); rec.Binding.Bound() || rec.Revision != 1 {
			t.Fatalf("wrote %+v", rec)
		}
	})
	t.Run("Unbindable", func(t *testing.T) {
		// Stored by an older binary: it signs no one in, and stays editable.
		w := world(t)
		w.oldBinaryRow("corp", func(r *orgsso.OrgSSOProvider) { r.IssuerURL = "https://\u00e9xample.com" })
		before := w.record(w.slug)
		checkRecord(t, edit(w, rename))
		if rec := w.record(w.slug); rec.Revision != before.Revision {
			t.Fatalf("wrote %+v over %+v", rec, before)
		}
	})
	t.Run("NoTrustStore", func(t *testing.T) {
		w := world(t)
		b := w.a.records.backfill
		b.configure()
		w.a.records.backfill.Evidence = noTrustEvidence{b.Evidence}
		if err := edit(w, rename); err == nil {
			t.Fatal("an OIDC provider was edited without its trust store")
		}
		if row, err := w.rows.Get(t.Context(), "corp"); err != nil || row.DisplayName != "" {
			t.Fatalf("a refused edit left %+v, %v", row, err)
		}
	})
}

// oldBinaryRow edits a provider's row beside every service.
func (w *flaggedWorld) oldBinaryRow(id string, edit func(*orgsso.OrgSSOProvider)) orgsso.OrgSSOProvider {
	w.Helper()
	row, err := w.rows.Get(w.Context(), id)
	checkRecord(w.T, err)
	edit(&row)
	checkRecord(w.T, w.rows.Update(w.Context(), row))
	return row
}
