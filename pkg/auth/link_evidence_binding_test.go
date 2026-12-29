package auth

import (
	"errors"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/idpbind"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// trustedLink is a bound link whose provider both pods trust, with a
// verification of that provider's current generation.
func trustedLink(t *testing.T) (*observeFixture, identity.User, oidc.ExternalUser) {
	t.Helper()
	f, u, ext := linkObservation(t)
	ctx := t.Context()
	key := mfa.DeploymentKey(ext.Provider)
	links, err := f.a.store.ListOIDCLinksByUser(ctx, u.ID)
	checkRecord(t, err)
	if len(links) != 1 {
		t.Fatal("expected one link")
	}
	link := links[0]
	link.Provenance = link.BindLink(mfa.Credential{Version: 1, Anchors: mfa.Anchors{}}, time.Now().UTC())
	checkRecord(t, f.a.store.UpsertOIDCLink(ctx, link))
	f.b.SetDeploymentBindings(map[string]idpbind.Binding{ext.Provider: ext.Proof.Binding.Config()})
	flagEntra(t, f, key)
	ext.Proof.Key.Use = "sig"
	ext.Proof.Generation = generationOf(f.fence(t, f.a, key))
	return f, u, ext
}

func generationOf(fence oidc.Fence) oidc.TrustGeneration {
	return oidc.TrustGeneration{Key: fence.Key, Epoch: fence.Epoch}
}

// flagEntra flags key's record on the binding it holds.
func flagEntra(t *testing.T, f *observeFixture, key mfa.ProviderKey) mfa.ProviderTrust {
	t.Helper()
	return f.put(t, key, mfa.TrustCauseFlagOn, func(r *mfa.ProviderTrust) {
		r.Enabled, r.Family, r.RequiredAMR = true, mfa.FamilyEntra, [][]string{{"fido"}}
		r.LastEnabled = time.Now().UTC()
	})
}

// opensWith judges an opening on p alone for an account that also holds a
// second factor: Full when p is multi-factor, a challenge otherwise.
func opensWith(f *observeFixture, u identity.User, a mfa.Account, p mfa.Proof) mfa.Outcome {
	held := mfa.Credential{ID: "held", Version: 1, Method: mfa.KindTOTP, Level: mfa.AAL2, Class: mfa.Symmetric, Algorithm: mfa.SHA512, Transport: mfa.TransportPQ}
	a.Credentials = append(a.Credentials, held)
	return mfa.Evaluate(mfa.Request{AccountID: u.ID, Root: "opening", Use: mfa.Open, Scope: mfa.AccountScope(), Account: a, Verified: []mfa.Proof{p}, Now: f.a.now(), RecordsArmed: true, StepUpArmed: true}).Outcome
}

// bindingCallback signs in on pod A with a verification of the epoch in
// force, so the binding alone decides whether it counts.
func bindingCallback(t *testing.T, f *observeFixture, u identity.User, ext oidc.ExternalUser, want mfa.Outcome) {
	t.Helper()
	ctx := t.Context()
	d, err := f.a.LoginWithExternalDesktop(ctx, ext, "ua", "ip")
	checkRecord(t, err)
	id := identity.LinkCredentialID(ext.Provider, ext.Subject)
	_, a, err := f.a.primaryFacts(ctx, u, id)
	checkRecord(t, err)
	trust, p := a.IdPTrust[id], d.Primary
	if p == nil || p.IdP == nil || !trust.Flagged || p.IdP.Epoch != trust.Epoch || p.IdP.Binding != ext.Proof.Binding.Digest() {
		t.Fatalf("the callback's proof %+v is not of the flagged epoch %d on the binding it used", p, trust.Epoch)
	}
	if got := opensWith(f, u, a, *p); got != want {
		t.Fatalf("a verification on binding %q under record %q: got %s want %s", p.IdP.Binding, trust.Binding, got, want)
	}
}

// refuseVoids makes pod A's binding writes fail, counted.
func refuseVoids(f *observeFixture) *int {
	attempts := new(int)
	f.a.records.backfill.Evidence = trustEvidence{f.evidence, materializeStore{TrustStore: f.evidence.Trust(), fail: func() error {
		*attempts++
		return errors.New("test: write refused")
	}}}
	return attempts
}

// voidWriteFails: a discovery that moved cannot void the record, which
// keeps standing at the epoch the callback fenced. The sign-in goes on and
// its verification, made under the moved keys, counts for nothing.
func voidWriteFails(t *testing.T) {
	f, u, ext := trustedLink(t)
	key := mfa.DeploymentKey(ext.Provider)
	before := f.record(t, key)
	fence := f.fence(t, f.a, key)
	moved := observedBinding(t, observeIssuer, observeIssuer+"/rotated")
	attempts := refuseVoids(f)
	if _, err := f.a.ObserveDiscovery(t.Context(), key, fence, oidc.Observation{Binding: moved, EndpointsHTTPS: true}); err == nil || *attempts != 1 {
		t.Fatalf("the void was not refused by its write: %v after %d attempts", err, *attempts)
	}
	if rec := f.record(t, key); !rec.Stood() || rec.Revision != before.Revision {
		t.Fatalf("record %+v, want it still standing", rec)
	}
	ext.Proof.Binding, ext.Proof.Key.JWKSURL = moved, moved.JWKS
	bindingCallback(t, f, u, ext, mfa.ChallengeRequired)
	if _, ok := loadHint(t, f, u, identity.LinkCredentialID(ext.Provider, ext.Subject)); ok {
		t.Fatal("a verification on the moved binding installed a hint")
	}
}

// matchingBinding: the same failing store costs nothing to a discovery
// that found the record's own binding.
func matchingBinding(t *testing.T) {
	f, u, ext := trustedLink(t)
	key := mfa.DeploymentKey(ext.Provider)
	attempts := refuseVoids(f)
	if got := f.observe(t, f.a, key, f.fence(t, f.a, key), ext.Proof.Binding); got.Written() || *attempts != 0 {
		t.Fatalf("the record's own binding attempted a write: %+v, %d attempts", got.Outcome, *attempts)
	}
	bindingCallback(t, f, u, ext, mfa.Full)
	row, ok := loadHint(t, f, u, identity.LinkCredentialID(ext.Provider, ext.Subject))
	if !ok || row.Evidence.Binding != ext.Proof.Binding.Digest() {
		t.Fatalf("hint %+v (present %t), want the matching verification", row, ok)
	}
}

// TestLinkEvidenceStaleConnectorBinding: a pod whose connector still holds
// the document of the previous binding fences the epoch in force. Its
// verification neither counts nor touches the stored observation, until the
// connector discovers again.
func TestLinkEvidenceStaleConnectorBinding(t *testing.T) {
	f, u, ext := trustedLink(t)
	key := mfa.DeploymentKey(ext.Provider)
	id := identity.LinkCredentialID(ext.Provider, ext.Subject)
	at := time.Now().UTC().Truncate(time.Millisecond)
	f.a.now = func() time.Time { return at }
	bindingCallback(t, f, u, ext, mfa.Full)
	installed, ok := loadHint(t, f, u, id)
	if !ok {
		t.Fatal("missing initial observation")
	}
	moved := observedBinding(t, observeIssuer, observeIssuer+"/rotated")
	f.observe(t, f.b, key, f.fence(t, f.b, key), moved)
	flagEntra(t, f, key)
	at = at.Add(time.Second)
	ext.Proof.Generation = generationOf(f.fence(t, f.a, key))
	if ext.Proof.Generation.Epoch == installed.Evidence.Epoch {
		t.Fatal("the binding moved without a new epoch")
	}
	runs := f.runner.runs.Load()
	bindingCallback(t, f, u, ext, mfa.ChallengeRequired)
	kept, ok := loadHint(t, f, u, id)
	if !ok || !mfa.SameEvidenceContent(kept.Evidence, installed.Evidence) || !kept.Evidence.VerifiedAt.Equal(installed.Evidence.VerifiedAt) || f.runner.runs.Load() != runs {
		t.Fatalf("a stale binding moved the hint: %+v, want %+v", kept, installed)
	}
	at = at.Add(time.Second)
	ext.Proof.Binding, ext.Proof.Key.JWKSURL = moved, moved.JWKS
	bindingCallback(t, f, u, ext, mfa.Full)
	if row, _ := loadHint(t, f, u, id); row.Evidence.Binding != moved.Digest() || row.Evidence.Epoch != ext.Proof.Generation.Epoch {
		t.Fatalf("hint %+v, want the rediscovered binding's", row)
	}
}
