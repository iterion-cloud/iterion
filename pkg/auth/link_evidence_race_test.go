package auth

import (
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/idpbind"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// Race a callback against a round trip back to the same binding. The reader
// owns its observations and sends them together, never in completion order.
func generationVsRepoint(t *testing.T) {
	f, u, ext := trustedLink(t)
	ctx := t.Context()
	key := mfa.DeploymentKey(ext.Provider)
	id := identity.LinkCredentialID(ext.Provider, ext.Subject)
	original := ext.Proof.Binding
	before := f.record(t, key)
	type result struct {
		login   DesktopLogin
		account mfa.Account
		err     error
	}
	callback := func(user oidc.ExternalUser) result {
		d, err := f.a.LoginWithExternalDesktop(ctx, user, "ua", "ip")
		if err != nil {
			return result{err: err}
		}
		_, a, err := f.a.primaryFacts(ctx, u, id)
		return result{d, a, err}
	}
	check := func(r result, epoch int64, concurrent bool) {
		t.Helper()
		checkRecord(t, r.err)
		p := r.login.Primary
		if p == nil || p.IdP == nil || p.IdP.Epoch != epoch {
			t.Fatal("callback lost the verification epoch")
		}
		trust, ok := r.account.IdPTrust[id]
		if !ok || trust.Epoch < epoch || trust.Epoch > before.Epoch+2 {
			t.Fatal("unexpected trust snapshot")
		}
		want := mfa.ChallengeRequired
		if !concurrent && (!trust.Flagged || trust.Epoch != f.fence(t, f.a, key).Epoch) {
			t.Fatal("expected the current re-flagged record")
		}
		if trust.Epoch == epoch && trust.Flagged {
			want = mfa.Full
		}
		if got := opensWith(f, u, r.account, *p); got != want {
			t.Fatalf("proof epoch %d, snapshot %d: got %s want %s", epoch, trust.Epoch, got, want)
		}
	}
	at := time.Now().UTC().Truncate(time.Millisecond)
	f.a.now = func() time.Time { return at }
	check(callback(ext), before.Epoch, false)
	at = at.Add(time.Second)
	moved := observedBinding(t, observeIssuer, observeIssuer+"/rotated")
	done := make(chan result, 1)
	go func(user oidc.ExternalUser) { done <- callback(user) }(ext)
	for _, binding := range []idpbind.Binding{moved, original} {
		f.observe(t, f.b, key, f.fence(t, f.b, key), binding)
	}
	after := flagEntra(t, f, key)
	raced := <-done
	if after.Epoch != before.Epoch+2 || after.Binding != original {
		t.Fatal("round trip did not restore the binding at E+2")
	}
	check(raced, before.Epoch, true)
	check(callback(ext), before.Epoch, false)
	row, ok := loadHint(t, f, u, id)
	if !ok || row.Evidence.Epoch != before.Epoch {
		t.Fatal("old callback installed a current-generation hint")
	}
	at = at.Add(time.Second)
	fresh := f.fence(t, f.a, key)
	ext.Proof.Generation = oidc.TrustGeneration{Key: fresh.Key, Epoch: fresh.Epoch}
	check(callback(ext), after.Epoch, false)
	row, ok = loadHint(t, f, u, id)
	if !ok || row.Evidence.Epoch != after.Epoch {
		t.Fatal("fresh callback did not replace the old hint")
	}
}

func TestIdPEvidenceRaces(t *testing.T) {
	t.Run("GenerationVsRepoint", generationVsRepoint)
	for _, tc := range []struct {
		name, earlier, later string
	}{
		{"ObserveThenReplace", "fido", "pwd"},
		{"ReplaceThenObserve", "pwd", "fido"},
		{"TwoWatermarks", "fido", "fido"},
		{"TwoReplacements", "pwd", "otp"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, u, ext := linkObservation(t)
			ctx := t.Context()
			id := identity.LinkCredentialID(ext.Provider, ext.Subject)
			c, a, err := f.a.primaryFacts(ctx, u, id)
			checkRecord(t, err)
			at := time.Now().UTC().Truncate(time.Millisecond)
			initial, err := f.a.linkProof(c, a.IdPTrust[id], ext, at)
			checkRecord(t, err)
			checkRecord(t, f.a.recordCallbackEvidence(ctx, u.ID, a, initial))

			// Both pods prepare against the same row. The clock, not the
			// order in which the goroutines finish, determines the winner.
			start := make(chan struct{})
			done := make(chan error, 2)
			var launch [2]func()
			for i, pod := range []*Service{f.a, f.b} {
				link, snapshot, err := pod.primaryFacts(ctx, u, id)
				checkRecord(t, err)
				ext.Proof.AMR = []string{[]string{tc.earlier, tc.later}[i]}
				proof, err := pod.linkProof(link, snapshot.IdPTrust[id], ext, at.Add(time.Duration(i+1)*time.Second))
				checkRecord(t, err)
				launch[i] = func() {
					<-start
					done <- pod.recordCallbackEvidence(ctx, u.ID, snapshot, proof)
				}
			}
			go launch[0]()
			go launch[1]()
			close(start)
			err1, err2 := <-done, <-done
			checkRecord(t, err1)
			checkRecord(t, err2)
			got, ok := loadHint(t, f, u, id)
			if !ok || !got.Evidence.VerifiedAt.Equal(at.Add(2*time.Second)) || len(got.Evidence.AMR) != 1 || got.Evidence.AMR[0] != tc.later {
				t.Fatalf("newest observation lost: %+v", got)
			}
			if tc.later != "fido" && !got.FirstSeen.Equal(got.Evidence.VerifiedAt) {
				t.Fatal("replacement retained another method's first sight")
			}
			if tc.earlier == "fido" && tc.later == "fido" && !got.FirstSeen.Equal(at) {
				t.Fatal("watermark changed first sight")
			}
		})
	}
}
