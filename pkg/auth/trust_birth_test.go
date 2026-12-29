package auth

import (
	"testing"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
)

// TestTrustFromAtBirth: a pod dates a link's birth by the trust record the
// link is born under, never by its own arming alone.
func TestTrustFromAtBirth(t *testing.T)      { trustFromAtBirth(t, memoryActPods) }
func TestMongoTrustFromAtBirth(t *testing.T) { trustFromAtBirth(t, mongoActPods) }

func trustFromAtBirth(t *testing.T, pods atomicPods) {
	// births are the two writes that add a link, each on the lagging pod b;
	// the member is the account the link was written for.
	births := map[string]func(w *flaggedWorld) (from int64){
		"SessionLink": func(w *flaggedWorld) int64 {
			linkFixture(w.T, w.b, w.signIn(w.b, challengeFixturePassword), w.external("sso"))
			return w.entry("sso").TrustFrom
		},
		"FirstSignInCreates": func(w *flaggedWorld) int64 {
			ext := oidc.ExternalUser{Provider: "sso", Subject: "newcomer", Email: "newcomer@example.org"}
			if _, err := w.b.LoginWithExternal(w.Context(), ext, "ua", "ip"); err != nil {
				w.Fatalf("the first sign-in: %v", err)
			}
			u, err := w.b.store.GetUserByEmail(w.Context(), ext.Email)
			checkRecord(w.T, err)
			w.u = u
			e := u.Provenance.LinkEntry(ext.Provider, ext.Subject)
			if e == nil {
				w.Fatal("the manifest lists no link")
			}
			return e.TrustFrom
		},
	}
	for name, birth := range births {
		t.Run("LaggingPodAfterVoid/"+name, func(t *testing.T) {
			// Pod b has not observed the idp-trust step armed. The record's
			// own history says that trust is in effect.
			w := newFlaggedWorld(t, pods)
			w.arm(w.a)
			w.flag("sso")
			w.voided(w.rotate("sso", "rotated", w.a))
			if w.b.IdPTrustArmed() || !w.a.IdPTrustArmed() {
				t.Fatal("premise: pod a alone is armed")
			}
			from, rec := birth(w), w.record("sso")
			if rec.Voids != 1 || rec.VoidSeq == 0 {
				t.Fatalf("premise: %d voids, the last at %d", rec.Voids, rec.VoidSeq)
			}
			if from != rec.ChangeSeq {
				t.Fatalf("the lagging pod wrote a link born at %d, want the provider's last change, %d", from, rec.ChangeSeq)
			}
			// The armed pod judges the account: the void came first.
			if _, a := w.facts(w.a); a.Protected() || a.ResetPath() {
				t.Fatalf("a void older than the link holds its account: protected %v, reset path %v", a.Protected(), a.ResetPath())
			}
			w.act(w.a)
			if p := w.stored(); p.Sticky || p.FlagKept != nil {
				t.Fatalf("a void older than the link was committed as its loss: sticky %v, obligation %+v", p.Sticky, p.FlagKept)
			}
		})
		t.Run("NeverOnRecordUnstamped/"+name, func(t *testing.T) {
			// An off record's rebind is a change, and no trust history: a
			// link born after it is written as an older pod writes it.
			w := newFlaggedWorld(t, pods)
			w.write("sso", mfa.TrustCauseRebind, func(r *mfa.ProviderTrust) {
				r.Binding = observedBinding(t, observeIssuer, observeIssuer+"/jwks")
			})
			if got := w.discover("sso", "https://keys.example/moved", w.a); got.Outcome.Kind != mfa.OutcomeRebind {
				t.Fatalf("premise: the discovery wrote %+v, want a rebind", got.Outcome)
			}
			if rec := w.record("sso"); rec.OnHistory() || rec.ChangeSeq == 0 || rec.Voids != 0 {
				t.Fatalf("premise: record %+v, want a change and no history", rec)
			}
			if from := birth(w); from != 0 {
				t.Fatalf("a link to a provider that was never flagged was born at %d, want no cursor", from)
			}
		})
	}
}
