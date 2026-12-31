package auth

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/idpbind"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/auth/orgsso"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// trustPutWorld is org corp's OIDC provider with its record off, and w.u
// the org's owner on a grant no provider vouches for.
type trustPutWorld struct {
	*flaggedWorld
	slug  string
	owner Identity
	// writes counts the callbacks that reached the record write.
	writes int
}

func newTrustPutWorld(t *testing.T, pods atomicPods) *trustPutWorld {
	t.Helper()
	w := &trustPutWorld{flaggedWorld: newFlaggedWorld(t, pods)}
	w.arm()
	w.slug = w.orgProvider("corp", "https://corp.example/")
	w.off(w.slug)
	checkRecord(t, w.b.store.UpsertOrgMembership(t.Context(), identity.OrgMembership{UserID: w.u.ID, OrgID: "org-of-corp", Role: identity.OrgRoleOwner, JoinedAt: w.b.now()}))
	w.reload()
	w.owner = w.signIn(w.a, challengeFixturePassword)
	return w
}

func (w *trustPutWorld) reload() {
	u, err := w.b.store.GetUser(w.Context(), w.u.ID)
	checkRecord(w.T, err)
	w.u = u
}

// token is a personal access token of owner, an owner of the org, pinned to
// its team.
func (w *trustPutWorld) token(owner Identity) Identity {
	w.Helper()
	const team = "team-of-corp"
	checkRecord(w.T, w.b.store.UpsertMembership(w.Context(), identity.Membership{UserID: owner.UserID, TeamID: team, Role: identity.RoleOwner, JoinedAt: w.b.now()}))
	assurance := mfa.LegacyAssurance(mfa.Anchors{})
	pat := &partialPAT{row: PATSnapshot{ID: "token", UserID: owner.UserID, TeamID: team, Usable: true, Assurance: &assurance, Stamp: identity.StampProvenance(*w.now, "pat", owner.UserID, "token")}}
	for _, s := range []*Service{w.a, w.b} {
		s.SetPATReader(func(context.Context, string, time.Time) (PATSnapshot, error) { return pat.row, nil }, pat)
	}
	return Identity{UserID: owner.UserID, Credential: CredentialPAT, CredentialID: "token", TeamID: team, TeamPin: team, OrgID: "org-of-corp", OrgPin: "org-of-corp"}
}

// put is a trust PUT of the provider as a handler reads it now: the record,
// and a discovery naming the JWKS location beside its issuer.
func (w *trustPutWorld) put(edit func(*TrustPut)) TrustPut {
	w.Helper()
	rec, b := w.record(w.slug), w.bindings[w.slug]
	b.JWKS, b.JWKSObserved = idpbind.Canonical(b.Issuer+"/jwks"), true
	p := TrustPut{Key: w.key(w.slug), Prev: rec, Live: mfa.Live{Binding: b, Full: true, Row: mfa.RowPresent, Authoritative: true}, EndpointsHTTPS: true,
		Body: TrustBody{Flag: rec.Enabled, RequiredAMR: rec.RequiredAMR, Family: rec.Family, IfRevision: rec.Revision}}
	if edit != nil {
		edit(&p)
	}
	return p
}

func flagOn(p *TrustPut) { p.Body.Flag, p.Body.RequiredAMR = true, [][]string{{"hwk", "pin"}} }

func (w *trustPutWorld) change(p TrustPut) GrantChange {
	return GrantChange{Kind: kindProviderTrust, OrgID: "org-of-corp", OrgOnly: true, Provider: w.slug, BindingFields: []string{"trust"}, Trust: &p}
}

func (w *trustPutWorld) submit(ctx context.Context, s *Service, actor Identity, p TrustPut) (res TrustPutResult, replayed bool, err error) {
	replayed, err = s.GrantMutation(ctx, actor, w.change(p), func(tx context.Context) error {
		w.writes++
		res, err = s.PutProviderTrust(tx, p)
		return err
	})
	return res, replayed, err
}

func (w *trustPutWorld) commit(p TrustPut) TrustPutResult {
	w.Helper()
	res, replayed, err := w.submit(policyRequest(w.T, w.a, w.owner), w.a, w.owner, p)
	checkRecord(w.T, err)
	if replayed {
		w.Fatal("a new act answered from a receipt")
	}
	return res
}

// refuses checks that p answers want and leaves the record as it is.
func (w *trustPutWorld) refuses(actor Identity, p TrustPut, want error) {
	w.Helper()
	before := w.record(w.slug)
	if _, _, err := w.submit(policyRequest(w.T, w.a, actor), w.a, actor, p); !refusedFor(err, want) {
		w.Fatalf("answered %v, want %v", err, want)
	}
	if after := w.record(w.slug); after.Revision != before.Revision || after.Voids != before.Voids || after.Enabled != before.Enabled {
		w.Fatalf("a refused act wrote %+v over %+v", after, before)
	}
}

// audited checks the one binding decision audited, in its transaction.
func (w *trustPutWorld) audited(want mfa.OutcomeKind) {
	w.Helper()
	w.audit.mu.Lock()
	defer w.audit.mu.Unlock()
	if len(w.audit.rows) != 1 || w.audit.rows[0].Outcome.Kind != want || !w.audit.rows[0].ByWriter || !w.audit.inTx[0] {
		w.Fatalf("audited %+v, in a transaction %v", w.audit.rows, w.audit.inTx)
	}
}

// on turns the flag on through the act itself.
func (w *trustPutWorld) on() TrustPutResult {
	w.Helper()
	return w.commit(w.put(flagOn))
}

func TestTrustPut(t *testing.T)      { trustPut(t, memoryActPods) }
func TestMongoTrustPut(t *testing.T) { trustPut(t, mongoActPods) }

func trustPut(t *testing.T, pods atomicPods) {
	t.Run("FirstFlagOn", func(t *testing.T) {
		// The record the migration left off is bound to all the act observed.
		w := newTrustPutWorld(t, pods)
		p := w.put(flagOn)
		res := w.commit(p)
		if res.Voided || res.Rebound || !res.After.Stood() || res.After.Binding != p.Live.Binding || res.After.LastEnabled.IsZero() {
			t.Fatalf("wrote %+v", res)
		}
		if got := w.record(w.slug); got.Revision != p.Prev.Revision+1 || !got.Stood() || !mfa.SameRequiredAMR(got.RequiredAMR, p.Body.RequiredAMR) {
			t.Fatalf("stored %+v", got)
		}
		w.link(w.slug)
		w.protected(true, "with a link to the provider just flagged")
	})
	t.Run("Unchanged", func(t *testing.T) {
		w := newTrustPutWorld(t, pods)
		w.on()
		before := w.record(w.slug)
		if res := w.commit(w.put(nil)); res.After.Revision != before.Revision || w.record(w.slug).Revision != before.Revision {
			t.Fatalf("a body that repeats the record wrote %+v", res)
		}
	})
	t.Run("ReboundAlone", func(t *testing.T) {
		// Nothing stood and nothing is asked: the binding's own write is the
		// only one.
		w := newTrustPutWorld(t, pods)
		w.flag(w.slug)
		before := w.off(w.slug)
		w.oldBinaryEdits(w.slug, func(r *orgsso.OrgSSOProvider) { r.ClientID = "rotated" })
		if res := w.commit(w.put(nil)); !res.Rebound || res.After.Revision != before.Revision+1 || res.After.Epoch != before.Epoch+1 || w.record(w.slug).Revision != res.After.Revision {
			t.Fatalf("wrote %+v over %+v", res, before)
		}
	})
	t.Run("Refused", func(t *testing.T) {
		for name, tc := range map[string]struct {
			edit func(*trustPutWorld, *TrustPut)
			want error
		}{
			"NoDiscovery":   {func(_ *trustPutWorld, p *TrustPut) { p.Live.Full, p.Live.Binding = false, p.Live.Binding.Config() }, ErrFlagNeedsDiscovery},
			"NoJWKS":        {func(_ *trustPutWorld, p *TrustPut) { p.Live.Binding.JWKS = "" }, ErrFlagNeedsJWKS},
			"UnknownFamily": {func(_ *trustPutWorld, p *TrustPut) { p.Body.Family = "elsewhere" }, ErrInvalidIssuerFamily},
			"GoogleIssuer": {func(w *trustPutWorld, p *TrustPut) {
				w.oldBinaryRepoints(w.slug, "https://accounts.google.com")
				*p = w.put(flagOn)
			}, ErrFlagRefusedProvider},
			"HTTPEndpoints": {func(_ *trustPutWorld, p *TrustPut) { p.EndpointsHTTPS = false }, ErrFlagNeedsHTTPS},
			"HTTPIssuer": {func(w *trustPutWorld, p *TrustPut) {
				w.oldBinaryRepoints(w.slug, "http://corp.internal")
				*p = w.put(flagOn)
			}, ErrFlagNeedsHTTPS},
			"HTTPJWKS": {func(_ *trustPutWorld, p *TrustPut) { p.Live.Binding.JWKS = "http://corp.example/jwks" }, ErrFlagNeedsHTTPS},
			"VouchedForAnotherProvider": {func(w *trustPutWorld, p *TrustPut) {
				w.a.AllowPlaintextTrust(true)
				p.EndpointsHTTPS = false
			}, ErrFlagNeedsHTTPS},
			"RevisionPassed": {func(_ *trustPutWorld, p *TrustPut) { p.Body.IfRevision-- }, ErrProviderChanged},
			"OtherProvider":  {func(_ *trustPutWorld, p *TrustPut) { p.Key = mfa.OrgKey("org-of-corp", "oidc-other") }, ErrNotDerivable},
		} {
			t.Run(name, func(t *testing.T) {
				w := newTrustPutWorld(t, pods)
				p := w.put(flagOn)
				tc.edit(w, &p)
				w.refuses(w.owner, p, tc.want)
			})
		}
		t.Run("StepNotRead", func(t *testing.T) {
			w := newTrustPutWorld(t, pods)
			for _, s := range []*Service{w.a, w.b} {
				s.SetIdPTrustObserver(func() (time.Time, time.Time, bool) { return time.Time{}, time.Time{}, true })
			}
			w.refuses(w.owner, w.put(flagOn), ErrIdPTrustNotArmed)
		})
	})
	t.Run("KindAndBodyTogether", func(t *testing.T) {
		w := newTrustPutWorld(t, pods)
		p := w.put(flagOn)
		bare, other := w.change(p), w.change(p)
		bare.Trust, other.Kind = nil, "update_provider"
		for name, c := range map[string]GrantChange{"NoBody": bare, "AnotherKind": other} {
			if _, err := w.a.GrantMutation(policyRequest(t, w.a, w.owner), w.owner, c, func(context.Context) error { return errors.New("ran") }); !errors.Is(err, ErrNotDerivable) {
				t.Fatalf("%s: %v", name, err)
			}
		}
		err := w.a.records.acts.runner.Run(t.Context(), func(tx context.Context) error { _, err := w.a.PutProviderTrust(tx, p); return err })
		if !errors.Is(err, ErrNotDerivable) || w.record(w.slug).Enabled {
			t.Fatalf("a write no fence admitted answered %v", err)
		}
	})
	t.Run("Ceremony", func(t *testing.T) { trustPutCeremony(t, pods) })
	t.Run("Fence", func(t *testing.T) { trustPutFence(t, pods) })
	t.Run("MovedBinding", func(t *testing.T) { trustPutMoved(t, pods) })
}

// trustPutCeremony: a widening counts no proof made through the provider,
// no anchored grant, no aged proof and no access token.
func trustPutCeremony(t *testing.T, pods atomicPods) {
	t.Run("ProofThroughTheProvider", func(t *testing.T) {
		w := newTrustPutWorld(t, pods)
		w.link(w.slug)
		through := verifiedLinkLogin(t, w.a, w.external(w.slug))
		w.refuses(through, w.put(flagOn), ErrStepUp)
	})
	t.Run("AnchoredGrant", func(t *testing.T) {
		w := newTrustPutWorld(t, pods)
		row, err := w.b.store.GetOrgMembership(t.Context(), w.u.ID, "org-of-corp")
		checkRecord(t, err)
		anchor := mfa.Anchors{mfa.ProviderAnchor("org-of-corp", "oidc-other")}
		checkRecord(t, w.b.store.UpsertOrgMembership(withGrantProofs(t.Context(), anchor), row))
		w.refuses(w.owner, w.put(flagOn), ErrWideningTaintedGrant)
	})
	t.Run("AgedProof", func(t *testing.T) {
		// A refreshed token of the session whose proof is past its age.
		w := newTrustPutWorld(t, pods)
		*w.now = w.now.Add(16 * time.Minute)
		aged := w.owner
		aged.ExpiresAt = w.now.Add(time.Minute)
		w.refuses(aged, w.put(flagOn), ErrStepUp)
	})
	t.Run("AccessToken", func(t *testing.T) {
		w := newTrustPutWorld(t, pods)
		w.refuses(w.token(w.owner), w.put(flagOn), ErrPATPolicy)
	})
}

// trustPutFence: what moved since the act read the provider refuses it for
// good, once its history was read.
func trustPutFence(t *testing.T, pods atomicPods) {
	t.Run("RecordMoved", func(t *testing.T) {
		w := newTrustPutWorld(t, pods)
		p := w.put(flagOn)
		w.write(w.slug, mfa.TrustCauseFamily, func(r *mfa.ProviderTrust) { r.Family = mfa.FamilyOkta })
		w.refuses(w.owner, p, ErrProviderChanged)
		if w.writes != 0 {
			t.Fatalf("the write ran %d times on a record that moved", w.writes)
		}
	})
	t.Run("TwinCommittedReplays", func(t *testing.T) {
		// The act another replica committed under the same identifier is
		// answered, not refused on the revision it moved itself.
		w := newTrustPutWorld(t, pods)
		p, ctx := w.put(flagOn), policyRequest(t, w.a, w.owner)
		_, _, err := w.submit(ctx, w.b, w.owner, p)
		checkRecord(t, err)
		if _, replayed, err := w.submit(ctx, w.a, w.owner, p); err != nil || !replayed || w.writes != 1 {
			t.Fatalf("replayed %v after %d writes: %v", replayed, w.writes, err)
		}
		if got := w.record(w.slug); got.Revision != p.Prev.Revision+1 {
			t.Fatalf("revision %d, want one write over %d", got.Revision, p.Prev.Revision)
		}
	})
	t.Run("TwinCommitsInBetween", func(t *testing.T) {
		// The twin commits after this pod read the act's history: the fence
		// finds its revision, and the next attempt its receipt.
		w := newTrustPutWorld(t, pods)
		p, ctx := w.put(flagOn), policyRequest(t, w.a, w.owner)
		between := sync.OnceFunc(func() {
			_, _, err := w.submit(ctx, w.b, w.owner, p)
			checkRecord(t, err)
		})
		w.a.records.acts.runner = &countingRunner{Runner: w.a.records.acts.runner, before: between}
		if _, replayed, err := w.submit(ctx, w.a, w.owner, p); err != nil || !replayed || w.writes != 1 {
			t.Fatalf("replayed %v after %d writes: %v", replayed, w.writes, err)
		}
	})
	t.Run("ObservedBeforeAnEdit", func(t *testing.T) {
		w := newTrustPutWorld(t, pods)
		p := w.put(flagOn)
		w.oldBinaryRepoints(w.slug, "https://elsewhere.example")
		w.refuses(w.owner, p, ErrProviderChanged)
	})
	t.Run("RepeatedBodyTurnsWidening", func(t *testing.T) {
		// Admitted as changing nothing, on no discovery: the provider moved
		// since, and restating the flag would now widen.
		w := newTrustPutWorld(t, pods)
		w.on()
		p := w.put(func(p *TrustPut) { p.Live.Full, p.Live.Binding = false, p.Live.Binding.Config() })
		w.oldBinaryRepoints(w.slug, "https://elsewhere.example")
		w.refuses(w.owner, p, ErrProviderChanged)
	})
	t.Run("RowGone", func(t *testing.T) {
		w := newTrustPutWorld(t, pods)
		p := w.put(flagOn)
		id, _ := orgsso.ParseOIDCSlug(w.slug)
		checkRecord(t, w.rows.Delete(t.Context(), id))
		w.refuses(w.owner, p, ErrProviderChanged)
		// An observation that names no configuration matches a missing row's.
		p.Live.Binding = idpbind.Binding{JWKS: "https://corp.example/jwks", JWKSObserved: true}
		p.Body.Flag, p.Body.RequiredAMR = false, [][]string{{"hwk"}}
		w.refuses(w.owner, p, ErrProviderChanged)
	})
}

// trustPutMoved: a provider that moved while its flag stood, and one whose
// settings stood on another binding.
func trustPutMoved(t *testing.T, pods atomicPods) {
	t.Run("VoidRestated", func(t *testing.T) {
		// The owner holds a link to the provider: reading its facts in the
		// act's transaction would commit the void first and refuse the act.
		w := newTrustPutWorld(t, pods)
		w.on()
		w.link(w.slug)
		w.protected(true, "with the flag on")
		w.oldBinaryRepoints(w.slug, "https://elsewhere.example")
		before := w.record(w.slug)
		res := w.commit(w.put(nil))
		if !res.Voided || res.Rebound || res.After.Voids != before.Voids+1 || !res.After.Stood() || res.After.Epoch != before.Epoch+1 || !mfa.SameRequiredAMR(res.After.RequiredAMR, before.RequiredAMR) || len(before.RequiredAMR) != 1 {
			t.Fatalf("restated over a void: %+v", res)
		}
		w.audited(mfa.OutcomeVoid)
		w.protected(true, "once the flag is on again over the link")
	})
	t.Run("JWKSOnlyTheActObserved", func(t *testing.T) {
		w := newTrustPutWorld(t, pods)
		w.on()
		before := w.record(w.slug)
		res := w.commit(w.put(func(p *TrustPut) { p.Live.Binding.JWKS = idpbind.Canonical("https://corp.example/other") }))
		if !res.Voided || res.After.Voids != before.Voids+1 || res.After.Binding.JWKS != "https://corp.example/other" {
			t.Fatalf("a moved key location left %+v", res)
		}
	})
	t.Run("SettingsRebound", func(t *testing.T) {
		w := newTrustPutWorld(t, pods)
		w.commit(w.put(func(p *TrustPut) { p.Body.RequiredAMR = [][]string{{"hwk", "pin"}} }))
		w.oldBinaryRepoints(w.slug, "https://elsewhere.example")
		before := w.record(w.slug)
		res := w.commit(w.put(nil))
		if res.Voided || !res.Rebound || res.After.Epoch != before.Epoch+1 || res.After.Voids != 0 || len(res.After.RequiredAMR) != 1 || res.After.Binding.Issuer != w.bindings[w.slug].Issuer {
			t.Fatalf("settings restated over another binding: %+v", res)
		}
		w.audited(mfa.OutcomeRebind)
	})
}

// TestTrustPutAction: what the effect of a trust PUT asks of its step-up.
func TestTrustPutAction(t *testing.T) {
	w := newTrustPutWorld(t, memoryActPods)
	base := mfa.Action{Operation: kindProviderTrust, Target: w.slug}
	asked := func(p TrustPut) (mfa.Action, error) {
		a := base.Clone()
		err := w.a.authorizeTrustPut(&a, p)
		return a, err
	}
	widening := base.Clone()
	widening.Always, widening.Untainted = true, true
	stale := w.put(flagOn)
	stale.Body.IfRevision--
	for name, tc := range map[string]struct {
		p    TrustPut
		want mfa.Action
	}{"Widens": {w.put(flagOn), widening}, "Unchanged": {w.put(nil), base}, "Stale": {stale, base}} {
		if got, err := asked(tc.p); err != nil || !got.Equal(tc.want) {
			t.Fatalf("%s: %+v, %v", name, got, err)
		}
	}
	w.on()
	for name, tc := range map[string]struct {
		off  func(*TrustPut)
		want mfa.Action
	}{
		"Takes":          {func(p *TrustPut) { p.Body.Flag = false }, base},
		"TakesAndWidens": {func(p *TrustPut) { p.Body.Flag, p.Body.RequiredAMR = false, nil }, widening},
	} {
		if got, err := asked(w.put(tc.off)); err != nil || !got.Equal(tc.want) {
			t.Fatalf("%s: %+v, %v", name, got, err)
		}
	}
}

func TestPermanentMiss(t *testing.T) {
	refusal, other := errors.New("moved"), errors.New("other")
	answers, ran := []error{nil, other, refusal}, 0
	act := permanentMiss(refusal, func(context.Context) error { ran++; return answers[ran-1] })
	var got []error
	for range 5 {
		got = append(got, act(t.Context()))
	}
	if want := []error{nil, other, ErrCredentialConflict, refusal, refusal}; !slices.Equal(got, want) || ran != 3 {
		t.Fatalf("answered %v after %d runs, want %v after 3", got, ran, want)
	}
}

// TestTrustTransport: what a widening of the deployment's generic connector
// asks of its transport, with and without the operator's word on it.
func TestTrustTransport(t *testing.T) {
	down := errors.New("connection refused")
	for name, tc := range map[string]struct {
		slug    string
		vouched bool
		edit    func(*TrustPut)
		want    error
	}{
		"HTTPS":               {slug: "sso"},
		"HTTP":                {slug: "sso", edit: plaintextPut, want: ErrFlagNeedsHTTPS},
		"HTTPVouched":         {slug: "sso", vouched: true, edit: plaintextPut},
		"HTTPVouchedOther":    {slug: "other", vouched: true, edit: plaintextPut, want: ErrFlagNeedsHTTPS},
		"OffRecordHTTP":       {slug: "sso", edit: func(p *TrustPut) { plaintextPut(p); p.Body.Flag = false }},
		"Downgrade":           {slug: "sso", edit: failedPut(oidc.ErrRedirectDowngrade), want: ErrFlagNeedsHTTPS},
		"DowngradeVouched":    {slug: "sso", vouched: true, edit: failedPut(oidc.ErrRedirectDowngrade), want: ErrFlagNeedsHTTPS},
		"DiscoveryDown":       {slug: "sso", edit: failedPut(down), want: ErrFlagNeedsDiscovery},
		"DiscoveryDownReason": {slug: "sso", edit: failedPut(down), want: down},
	} {
		t.Run(name, func(t *testing.T) {
			w := newFlaggedWorld(t, memoryActPods)
			w.arm()
			w.a.AllowPlaintextTrust(tc.vouched)
			b := configBinding(t, observeIssuer)
			b.JWKS, b.JWKSObserved = observeIssuer+"/jwks", true
			p := TrustPut{Key: mfa.DeploymentKey(tc.slug), Prev: mfa.ProviderTrust{Key: mfa.DeploymentKey(tc.slug)}, EndpointsHTTPS: true,
				Live: mfa.Live{Binding: b, Full: true, Row: mfa.RowPresent}, Body: TrustBody{Flag: true, RequiredAMR: [][]string{{"hwk", "pin"}}}}
			if tc.edit != nil {
				tc.edit(&p)
			}
			if err := w.a.admitWidening(p, p.Live, p.effect()); !errors.Is(err, tc.want) {
				t.Fatalf("answered %v, want %v", err, tc.want)
			}
		})
	}
}

func plaintextPut(p *TrustPut) {
	p.EndpointsHTTPS = false
	p.Live.Binding.Issuer, p.Live.Binding.Discovery, p.Live.Binding.JWKS = "http://keycloak.svc", "http://keycloak.svc/discovery", "http://keycloak.svc/jwks"
}

func failedPut(err error) func(*TrustPut) {
	return func(p *TrustPut) {
		p.ObserveErr, p.EndpointsHTTPS = err, false
		p.Live.Full, p.Live.Binding = false, p.Live.Binding.Config()
	}
}

// TestPlaintextTrustWithdrawn: a pod the operator no longer lets reach the
// provider in plaintext stops counting its proofs at once, and still
// protects its accounts.
func TestPlaintextTrustWithdrawn(t *testing.T) {
	w := newFlaggedWorld(t, memoryActPods)
	w.arm()
	w.bind("sso", "http://keycloak.svc")
	_, link := w.link("sso")
	w.flag("sso")
	w.a.AllowPlaintextTrust(true)
	for name, pod := range map[string]struct {
		s    *Service
		want bool
	}{"Vouched": {w.a, true}, "Withdrawn": {w.b, false}} {
		_, a := w.facts(pod.s)
		got := a.IdPTrust[linkID(link.ext)]
		if !got.Flagged || got.TransportOK != pod.want || got.PlaintextAllowed != pod.want {
			t.Fatalf("%s: %+v", name, got)
		}
	}
	w.protected(true, "on both pods")
}

// deploymentPutWorld is the deployment's generic connector with its record
// off, and the super-admin.
type deploymentPutWorld struct {
	*flaggedWorld
	actor  Identity
	writes int
}

func newDeploymentPutWorld(t *testing.T, pods atomicPods) *deploymentPutWorld {
	t.Helper()
	w := &deploymentPutWorld{flaggedWorld: newFlaggedWorld(t, pods)}
	w.arm()
	w.off("sso")
	w.actor = w.administrator()
	return w
}

func (w *deploymentPutWorld) put(edit func(*TrustPut)) TrustPut {
	w.Helper()
	rec, b := w.record("sso"), w.bindings["sso"]
	b.JWKS, b.JWKSObserved = idpbind.Canonical(b.Issuer+"/jwks"), true
	p := TrustPut{Key: mfa.DeploymentKey("sso"), Prev: rec, Live: mfa.Live{Binding: b, Full: true, Row: mfa.RowPresent, Authoritative: true}, EndpointsHTTPS: true,
		Body: TrustBody{Flag: rec.Enabled, RequiredAMR: rec.RequiredAMR, Family: rec.Family, IfRevision: rec.Revision}}
	if edit != nil {
		edit(&p)
	}
	return p
}

func (w *deploymentPutWorld) submit(ctx context.Context, s *Service, actor Identity, p TrustPut) (replayed bool, err error) {
	return s.DeploymentTrustWrite(ctx, actor, p, []string{"trust"}, func(act Write) error {
		w.writes++
		_, err := s.PutProviderTrust(act.Context(), p)
		return err
	})
}

func (w *deploymentPutWorld) refuses(actor Identity, p TrustPut, want error) {
	w.Helper()
	before := w.record("sso")
	if _, err := w.submit(policyRequest(w.T, w.a, actor), w.a, actor, p); !refusedFor(err, want) {
		w.Fatalf("answered %v, want %v", err, want)
	}
	if after := w.record("sso"); after.Revision != before.Revision || after.Enabled != before.Enabled || after.Voids != before.Voids {
		w.Fatalf("a refused act wrote %+v over %+v", after, before)
	}
}

func TestDeploymentTrustPut(t *testing.T)      { deploymentTrustPut(t, memoryActPods) }
func TestMongoDeploymentTrustPut(t *testing.T) { deploymentTrustPut(t, mongoActPods) }

func deploymentTrustPut(t *testing.T, pods atomicPods) {
	t.Run("FirstFlagOn", func(t *testing.T) {
		w := newDeploymentPutWorld(t, pods)
		p := w.put(flagOn)
		replayed, err := w.submit(policyRequest(t, w.a, w.actor), w.a, w.actor, p)
		checkRecord(t, err)
		if rec := w.record("sso"); replayed || !rec.Stood() || rec.Binding != p.Live.Binding || rec.Revision != p.Prev.Revision+1 {
			t.Fatalf("stored %+v, replayed %v", rec, replayed)
		}
		w.link("sso")
		w.protected(true, "with a link to the provider just flagged")
	})
	t.Run("NotASuperAdmin", func(t *testing.T) {
		w := newDeploymentPutWorld(t, pods)
		w.refuses(w.signIn(w.a, challengeFixturePassword), w.put(flagOn), ErrNotDerivable)
	})
	t.Run("ProofThroughTheProvider", func(t *testing.T) {
		// The super-admin signs in through the provider it would widen.
		w := newDeploymentPutWorld(t, pods)
		ext := oidc.ExternalUser{Provider: "sso", Subject: "the-admin", Email: "admin-at-sso@example.test"}
		linkFixture(t, w.a, w.actor, ext)
		through := verifiedLinkLogin(t, w.a, ext)
		w.refuses(through, w.put(flagOn), ErrStepUp)
	})
	t.Run("AgedProof", func(t *testing.T) {
		w := newDeploymentPutWorld(t, pods)
		*w.now = w.now.Add(11 * time.Minute)
		w.refuses(w.actor, w.put(flagOn), ErrStepUp)
	})
	t.Run("RecordMoved", func(t *testing.T) {
		w := newDeploymentPutWorld(t, pods)
		p := w.put(flagOn)
		w.write("sso", mfa.TrustCauseFamily, func(r *mfa.ProviderTrust) { r.Family = mfa.FamilyOkta })
		w.refuses(w.actor, p, ErrProviderChanged)
	})
	t.Run("TwinCommitsInBetween", func(t *testing.T) {
		w := newDeploymentPutWorld(t, pods)
		p, ctx := w.put(flagOn), policyRequest(t, w.a, w.actor)
		between := sync.OnceFunc(func() {
			_, err := w.submit(ctx, w.b, w.actor, p)
			checkRecord(t, err)
		})
		w.a.records.acts.runner = &countingRunner{Runner: w.a.records.acts.runner, before: between}
		if replayed, err := w.submit(ctx, w.a, w.actor, p); err != nil || !replayed || w.writes != 1 {
			t.Fatalf("replayed %v after %d writes: %v", replayed, w.writes, err)
		}
	})
	// The environment names an issuer no binding is built on: the connector
	// is left out, and the flag still goes off.
	t.Run("FlagOffWithoutABinding", func(t *testing.T) {
		w := newDeploymentPutWorld(t, pods)
		_, err := w.submit(policyRequest(t, w.a, w.actor), w.a, w.actor, w.put(flagOn))
		checkRecord(t, err)
		before := w.record("sso")
		for _, s := range []*Service{w.a, w.b} {
			s.SetDeploymentBindings(map[string]idpbind.Binding{})
		}
		off, err := w.a.PrepareTrustPut(t.Context(), mfa.DeploymentKey("sso"), TrustBody{IfRevision: before.Revision, RequiredAMR: before.RequiredAMR}, noDiscovery)
		checkRecord(t, err)
		_, err = w.submit(policyRequest(t, w.a, w.actor), w.a, w.actor, off)
		checkRecord(t, err)
		if rec := w.record("sso"); rec.Enabled || rec.Binding != before.Binding || rec.Voids != before.Voids {
			t.Fatalf("the flag-off left %+v over %+v", rec, before)
		}
	})
	t.Run("VoidRestatedByALinkedActor", func(t *testing.T) {
		w := newDeploymentPutWorld(t, pods)
		_, err := w.submit(policyRequest(t, w.a, w.actor), w.a, w.actor, w.put(flagOn))
		checkRecord(t, err)
		linkFixture(t, w.a, w.actor, oidc.ExternalUser{Provider: "sso", Subject: "the-admin", Email: "admin-at-sso@example.test"})
		w.move("sso", observeIssuer, "rotated")
		_, err = w.submit(policyRequest(t, w.a, w.actor), w.a, w.actor, w.put(nil))
		checkRecord(t, err)
		if rec := w.record("sso"); rec.Voids != 1 || !rec.Stood() || rec.Binding.ClientID != "rotated" {
			t.Fatalf("restated over a void: %+v", rec)
		}
	})
	t.Run("Asks", func(t *testing.T) {
		w := newDeploymentPutWorld(t, pods)
		want := mfa.Action{Operation: kindPlatformProviderTrust, Target: "sso", Scope: mfa.PlatformScope(), Category: mfa.Platform, ExcludeProviders: []string{"sso"}}
		if got, err := w.a.deploymentTrustAction(w.put(nil), false); err != nil || !got.Equal(want) {
			t.Fatalf("a body that changes nothing asks %+v, %v", got, err)
		}
		want.Always, want.Untainted = true, true
		if got, err := w.a.deploymentTrustAction(w.put(flagOn), false); err != nil || !got.Equal(want) {
			t.Fatalf("a widening asks %+v, %v", got, err)
		}
		want.TakesOthers = true
		if got, err := w.a.deploymentTrustAction(w.put(flagOn), true); err != nil || !got.Equal(want) {
			t.Fatalf("a widening that takes others' protection asks %+v, %v", got, err)
		}
	})
	t.Run("OrgKey", func(t *testing.T) {
		w := newDeploymentPutWorld(t, pods)
		p := w.put(flagOn)
		p.Key = mfa.OrgKey("org", "oidc-1")
		w.refuses(w.actor, p, ErrNotDerivable)
	})
}
