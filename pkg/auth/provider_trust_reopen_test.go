package auth

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/auth/orgsso"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// reopenWorld is the deployment's connector and an org's provider, both
// records off on the binding observed, and the super-admin.
type reopenWorld struct {
	*flaggedWorld
	corp  string
	actor Identity
}

func newReopenWorld(t *testing.T, pods atomicPods) *reopenWorld {
	t.Helper()
	w := &reopenWorld{flaggedWorld: newFlaggedWorld(t, pods)}
	w.arm()
	w.corp = w.orgProvider("corp", "https://corp.example")
	for _, slug := range []string{"sso", w.corp} {
		w.flag(slug)
		w.off(slug)
	}
	w.actor = w.administrator()
	return w
}

// reopen names the legacy class for slug, at the binding its record holds.
func (w *reopenWorld) reopen(slug string) mfa.ProviderReopen {
	rec := w.record(slug)
	return mfa.ProviderReopen{Key: rec.Key, Issuer: rec.Binding.Issuer, Epoch: rec.Epoch, Classes: []mfa.Class{mfa.ClassLegacy}}
}

func (w *reopenWorld) policy() mfa.PolicyView {
	w.Helper()
	view, err := w.a.GetMFAPolicy(WithIdentity(w.Context(), w.actor), w.actor, mfa.PlatformScope())
	checkRecord(w.T, err)
	return view
}

// put writes the platform policy with these reopens and nothing else moved.
func (w *reopenWorld) put(actor Identity, list ...mfa.ProviderReopen) (mfa.PolicyView, error) {
	w.Helper()
	now := w.policy()
	next := now.Policy.Clone()
	next.ProviderClasses = list
	return w.a.PutMFAPolicy(policyRequest(w.T, w.a, actor), actor, mfa.PlatformScope(), mfa.PolicyChange{Revision: now.Revision, Policy: &next})
}

func (w *reopenWorld) refuses(actor Identity, want error, list ...mfa.ProviderReopen) {
	w.Helper()
	before := w.policy()
	if _, err := w.put(actor, list...); !refusedFor(err, want) {
		w.Fatalf("answered %v, want %v", err, want)
	}
	if after := w.policy(); after.Revision != before.Revision {
		w.Fatalf("a refused reopening wrote revision %d over %d", after.Revision, before.Revision)
	}
}

func TestProviderReopenAuthority(t *testing.T)      { providerReopenAuthority(t, memoryActPods) }
func TestMongoProviderReopenAuthority(t *testing.T) { providerReopenAuthority(t, mongoActPods) }

func providerReopenAuthority(t *testing.T, pods atomicPods) {
	for _, name := range []string{"Deployment", "Org"} {
		t.Run("Accepted/"+name, func(t *testing.T) {
			w := newReopenWorld(t, pods)
			slug := map[string]string{"Deployment": "sso", "Org": w.corp}[name]
			view, err := w.put(w.actor, w.reopen(slug))
			checkRecord(t, err)
			if len(view.Policy.ProviderClasses) != 1 || !slices.Contains(view.Warnings, "provider_classes_reopened") || !slices.Contains(view.Warnings, "policy_relaxed") {
				t.Fatalf("committed %+v with warnings %v", view.Policy.ProviderClasses, view.Warnings)
			}
			if view, err = w.put(w.actor); err != nil || len(view.Policy.ProviderClasses) != 0 || slices.Contains(view.Warnings, "provider_classes_reopened") {
				t.Fatalf("withdrawn: %+v, %v", view.Policy.ProviderClasses, err)
			}
		})
	}
	t.Run("Refused", func(t *testing.T) {
		for name, tc := range map[string]struct {
			move func(*reopenWorld)
			edit func(*mfa.ProviderReopen)
			want error
		}{
			"StaleEpoch":      {edit: func(r *mfa.ProviderReopen) { r.Epoch++ }, want: ErrProviderRebound},
			"OtherIssuer":     {edit: func(r *mfa.ProviderReopen) { r.Issuer = "https://other.example" }, want: ErrProviderRebound},
			"NoRecord":        {edit: func(r *mfa.ProviderReopen) { r.Key = mfa.OrgKey("org-of-corp", "oidc-none") }, want: ErrProviderRebound},
			"LiveConfigMoved": {move: func(w *reopenWorld) { w.oldBinaryRepoints(w.corp, "https://elsewhere.example") }, want: ErrProviderRebound},
			"NeverObserved": {move: func(w *reopenWorld) {
				w.write(w.corp, mfa.TrustCauseRebind, func(r *mfa.ProviderTrust) { r.Binding = r.Binding.Config() })
			}, want: ErrProviderRebound},
			"RowGone": {move: func(w *reopenWorld) {
				id, _ := orgsso.ParseOIDCSlug(w.corp)
				checkRecord(w.T, w.rows.Delete(w.Context(), id))
			}, want: ErrProviderRebound},
			"NowAtGoogle":     {move: func(w *reopenWorld) { w.oldBinaryRepoints(w.corp, "https://accounts.google.com") }, want: mfa.ErrReopenRefusedProvider},
			"GoogleConnector": {edit: func(r *mfa.ProviderReopen) { r.Key = mfa.DeploymentKey("google") }, want: mfa.ErrReopenRefusedProvider},
			"Plaintext": {move: func(w *reopenWorld) {
				w.oldBinaryRepoints(w.corp, "http://corp.internal")
				w.flag(w.corp)
				w.off(w.corp)
			}, want: ErrFlagNeedsHTTPS},
			"StepNotRead": {move: func(w *reopenWorld) {
				w.a.SetIdPTrustObserver(func() (time.Time, time.Time, bool) { return time.Time{}, time.Time{}, true })
			}, want: ErrIdPTrustNotArmed},
		} {
			t.Run(name, func(t *testing.T) {
				w := newReopenWorld(t, pods)
				if tc.move != nil {
					tc.move(w)
				}
				r := w.reopen(w.corp)
				if tc.edit != nil {
					tc.edit(&r)
				}
				w.refuses(w.actor, tc.want, r)
			})
		}
	})
	t.Run("PlaintextVouched", func(t *testing.T) {
		w := newReopenWorld(t, pods)
		w.bind("sso", "http://keycloak.svc")
		w.flag("sso")
		w.off("sso")
		w.refuses(w.actor, ErrFlagNeedsHTTPS, w.reopen("sso"))
		w.a.AllowPlaintextTrust(true)
		_, err := w.put(w.actor, w.reopen("sso"))
		checkRecord(t, err)
	})
	t.Run("W78/ProofThroughTheProvider", func(t *testing.T) {
		// The proof made through the provider reopens nothing for it, and
		// withdraws what stands.
		w := newReopenWorld(t, pods)
		ext := oidc.ExternalUser{Provider: "sso", Subject: "the-admin", Email: "admin-at-sso@example.test"}
		linkFixture(t, w.a, w.actor, ext)
		_, err := w.put(w.actor, w.reopen("sso"))
		checkRecord(t, err)
		through := verifiedLinkLogin(t, w.a, ext)
		wider := w.reopen("sso")
		wider.Classes = []mfa.Class{mfa.ClassClassical256, mfa.ClassLegacy}
		w.refuses(through, ErrStepUp, wider)
		// Another provider reopened in the same write changes nothing to it.
		w.refuses(through, ErrStepUp, w.reopen(w.corp), wider)
		_, err = w.put(through, w.reopen("sso"))
		checkRecord(t, err)
		_, err = w.put(through)
		checkRecord(t, err)
	})
	t.Run("AnchoredGrantInTheOrg", func(t *testing.T) {
		w := newReopenWorld(t, pods)
		member := identity.OrgMembership{UserID: w.actor.UserID, OrgID: "org-of-corp", Role: identity.OrgRoleMember, JoinedAt: w.b.now()}
		checkRecord(t, w.b.store.UpsertOrgMembership(withGrantProofs(t.Context(), mfa.Anchors{mfa.ProviderAnchor("org-of-corp", "oidc-other")}), member))
		w.actor = w.administrator()
		w.refuses(w.actor, ErrWideningTaintedGrant, w.reopen(w.corp))
		_, err := w.put(w.actor, w.reopen("sso"))
		checkRecord(t, err)
	})
	t.Run("TenantNeverReadsIt", func(t *testing.T) {
		// A reopen names the providers of every org.
		w := newReopenWorld(t, pods)
		_, err := w.put(w.actor, w.reopen(w.corp))
		checkRecord(t, err)
		view, err := w.a.GetMFAPolicy(WithIdentity(t.Context(), w.actor), w.actor, mfa.ScopeForOrg(w.u.DefaultOrgID))
		checkRecord(t, err)
		body, err := json.Marshal(view)
		checkRecord(t, err)
		if strings.Contains(string(body), "org-of-corp") || strings.Contains(string(body), "provider_classes") {
			t.Fatalf("an org reads another's reopen: %s", body)
		}
	})
	t.Run("Observed", func(t *testing.T) { reopenObserved(t, pods) })
}

// reopenObserved: a reopened class is a setting that stands on the record's
// binding. A configuration that moved rebinds the record, whose new epoch
// ends the reopening, though no flag or setting of its own stands.
func reopenObserved(t *testing.T, pods atomicPods) {
	for name, tc := range map[string]struct {
		reopen, rebinds bool
	}{"Reopened": {true, true}, "NothingStands": {false, false}} {
		t.Run(name, func(t *testing.T) {
			w := newReopenWorld(t, pods)
			if tc.reopen {
				_, err := w.put(w.actor, w.reopen("sso"))
				checkRecord(t, err)
			}
			before := w.record("sso")
			got := w.rotate("sso", "rotated", w.b)
			after := w.record("sso")
			if got.Written() != tc.rebinds || (after.Epoch == before.Epoch+1) != tc.rebinds || after.Voids != before.Voids {
				t.Fatalf("observed %+v: epoch %d over %d", got.Outcome, after.Epoch, before.Epoch)
			}
		})
	}
	t.Run("ReopenedAtAnotherEpoch", func(t *testing.T) {
		w := newReopenWorld(t, pods)
		_, err := w.put(w.actor, w.reopen("sso"))
		checkRecord(t, err)
		w.rotate("sso", "rotated", w.b)
		if got := w.rotate("sso", "again", w.a); got.Written() {
			t.Fatalf("a reopen of an epoch gone rebound the record: %+v", got.Outcome)
		}
	})
}
