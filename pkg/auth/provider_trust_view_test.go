package auth

import (
	"context"
	"errors"
	"reflect"
	"slices"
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

func TestTrustViewAMRSeen(t *testing.T)      { trustViewAMRSeen(t, memoryActPods) }
func TestMongoTrustViewAMRSeen(t *testing.T) { trustViewAMRSeen(t, mongoActPods) }

// trustViewAMRSeen: a flagged provider's view says whether the newest
// sign-in through it asserted methods that may count.
func trustViewAMRSeen(t *testing.T, pods atomicPods) {
	world := func(t *testing.T) *trustPutWorld {
		t.Helper()
		w := newTrustPutWorld(t, pods)
		w.on()
		w.link(w.slug)
		return w
	}
	signsIn := func(w *trustPutWorld, edit func(*oidc.IDProof), amr ...string) time.Time {
		w.Helper()
		*w.now = w.now.Add(time.Minute)
		ext := w.verified(w.external(w.slug), amr...)
		if edit != nil {
			edit(ext.Proof)
		}
		_, err := w.a.LoginWithExternal(w.Context(), ext, "ua", "ip")
		checkRecord(w.T, err)
		return *w.now
	}
	sees := func(w *trustPutWorld, want *AMRSeen, warnings ...string) {
		w.Helper()
		v, err := w.b.GetProviderTrust(w.Context(), w.key(w.slug))
		checkRecord(w.T, err)
		if (v.AMRSeen == nil) != (want == nil) || want != nil && (!v.AMRSeen.At.Equal(want.At) || v.AMRSeen.Asserted != want.Asserted || v.AMRSeen.Usable != want.Usable) || !slices.Equal(v.Warnings, warnings) {
			w.Fatalf("sees %+v and warns %q, want %+v and %q", v.AMRSeen, v.Warnings, want, warnings)
		}
	}
	t.Run("Usable", func(t *testing.T) {
		w := world(t)
		sees(w, nil, TrustWarnNoSignIn)
		first := signsIn(w, nil, "hwk", "pin")
		sees(w, &AMRSeen{At: first, Asserted: true, Usable: true})
		// Another sign-in by the same methods dates nothing.
		signsIn(w, nil, "hwk", "pin")
		sees(w, &AMRSeen{At: first, Asserted: true, Usable: true})
		// Methods required_amr does not admit are the person's choice.
		sees(w, &AMRSeen{At: signsIn(w, nil, "pwd"), Asserted: true, Usable: true})
		sees(w, &AMRSeen{At: signsIn(w, nil)}, TrustWarnNoUsableAMR)
	})
	t.Run("UnusableClass", func(t *testing.T) {
		w := world(t)
		at := signsIn(w, func(p *oidc.IDProof) { p.Key.Alg, p.Key.RSABits = "RS256", 2048 }, "hwk", "pin")
		sees(w, &AMRSeen{At: at, Asserted: true}, TrustWarnNoUsableAMR)
	})
	t.Run("PlaintextExchange", func(t *testing.T) {
		w := world(t)
		at := signsIn(w, func(p *oidc.IDProof) { p.ExchangeHTTPS = false }, "hwk", "pin")
		sees(w, &AMRSeen{At: at, Asserted: true}, TrustWarnNoUsableAMR)
	})
	t.Run("FormerConfiguration", func(t *testing.T) {
		w := world(t)
		signsIn(w, nil, "hwk", "pin")
		w.write(w.slug, mfa.TrustCauseDelete, func(r *mfa.ProviderTrust) { *r = r.Retired(*w.now) })
		sees(w, nil)
	})
	t.Run("Off", func(t *testing.T) {
		w := world(t)
		at := signsIn(w, nil)
		w.off(w.slug)
		sees(w, &AMRSeen{At: at})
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
		before := row
		change(&row)
		_, err = w.a.GrantMutation(policyRequest(w.T, w.a, w.owner), w.owner, w.edits(before, row), func(tx context.Context) error {
			_, err := w.a.UpdateOrgProvider(tx, w.rows, "org-of-corp", row)
			return err
		})
		return err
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
		if err := edit(w, func(r *orgsso.OrgSSOProvider) { r.ClientID = "rotated" }); err == nil {
			t.Fatal("an OIDC provider was re-pointed without its trust store")
		}
		if row, err := w.rows.Get(t.Context(), "corp"); err != nil || row.ClientID != observeClient {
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
