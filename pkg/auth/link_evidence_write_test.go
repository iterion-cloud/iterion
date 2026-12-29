package auth

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/idpbind"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
)

func TestTrustInEffect(t *testing.T) {
	s := &Service{}
	link := func(t mfa.IdPTrust) mfa.Account { return mfa.Account{IdPTrust: map[string]mfa.IdPTrust{"L": t}} }
	if s.trustInEffect(link(mfa.IdPTrust{})) {
		t.Fatal("an absent record is not evidence of arming")
	}
	if !s.trustInEffect(link(mfa.IdPTrust{OnHistory: true})) {
		t.Fatal("a record with on-history was ignored")
	}
	if s.trustInEffect(mfa.Account{}, mfa.ProviderTrust{}) || !s.trustInEffect(mfa.Account{}, mfa.ProviderTrust{Key: "org:X/p", Voids: 1}) {
		t.Fatal("a birth's own record was not read as evidence")
	}
	s.SetIdPTrustObserver(func() (time.Time, time.Time, bool) { return time.Time{}, time.Now(), false })
	if !s.trustInEffect(link(mfa.IdPTrust{})) {
		t.Fatal("the latch was lost during an outage")
	}
}

func linkObservation(t *testing.T) (*observeFixture, identity.User, oidc.ExternalUser) {
	t.Helper()
	return linkObservationOn(t, flagDeployment)
}

// linkObservationOn is a linked account and a verification of the provider
// whose record write leaves.
func linkObservationOn(t *testing.T, write func(*testing.T, *observeFixture, idpbind.Binding) mfa.ProviderTrust) (*observeFixture, identity.User, oidc.ExternalUser) {
	t.Helper()
	f := newObserveFixture(t)
	b := observedBinding(t, observeIssuer, observeIssuer+"/jwks")
	f.a.SetDeploymentBindings(map[string]idpbind.Binding{"sso": b.Config()})
	u := idpTrustUser(t, f, "observed@example.org")
	rec := write(t, f, b)
	ext := oidc.ExternalUser{Provider: "sso", Subject: "subject-" + u.ID, Email: u.Email}
	ext.Proof = &oidc.IDProof{Subject: ext.Subject, Issuer: b.Issuer, Binding: b, AMR: []string{"fido"}, ExchangeHTTPS: true, Key: oidc.VerifiedKey{Alg: "PS384", RSABits: 3072, JWKSURL: b.JWKS}, Generation: oidc.TrustGeneration{Key: string(mfa.DeploymentKey("sso")), Epoch: rec.Epoch}}
	return f, u, ext
}

func TestLinkEvidenceWrites(t *testing.T) {
	f, u, ext := linkObservation(t)
	ctx := t.Context()
	id := identity.LinkCredentialID(ext.Provider, ext.Subject)
	c, a, err := f.a.primaryFacts(ctx, u, id)
	checkRecord(t, err)
	at := time.Now().UTC().Truncate(time.Millisecond)
	p, err := f.a.linkProof(c, a.IdPTrust[id], ext, at)
	checkRecord(t, err)
	if _, err = f.a.writeLinkEvidence(ctx, u.ID, p); !errors.Is(err, mfa.ErrTransactionRequired) {
		t.Fatalf("outside transaction: %v", err)
	}
	write := func(proof mfa.Proof, want mfa.EvidenceStep) {
		t.Helper()
		checkRecord(t, f.a.records.acts.runner.Run(ctx, func(tx context.Context) error {
			got, err := f.a.writeLinkEvidence(tx, u.ID, proof)
			if err == nil && got != want {
				t.Errorf("step %v want %v", got, want)
			}
			return err
		}))
	}
	stale := p.Clone()
	stale.FactorVersion++
	// A proof with nothing to store is refused there too.
	if _, err = f.a.writeLinkEvidence(ctx, u.ID, stale); !errors.Is(err, mfa.ErrTransactionRequired) {
		t.Fatalf("stale proof outside transaction: %v", err)
	}
	write(stale, mfa.EvidenceSkip)
	stale = p.Clone()
	stale.IdP.Epoch++
	write(stale, mfa.EvidenceSkip)
	if _, ok := loadHint(t, f, u, id); ok {
		t.Fatal("a stale proof installed a row")
	}
	write(p, mfa.EvidenceReplace)
	write(p, mfa.EvidenceSkip)
	p.IdP.VerifiedAt = at.Add(time.Second)
	write(p, mfa.EvidenceObserve)
	row, ok := loadHint(t, f, u, id)
	if !ok || !row.FirstSeen.Equal(at) || !row.Evidence.VerifiedAt.Equal(p.IdP.VerifiedAt) {
		t.Fatalf("watermark: %+v", row)
	}
	p.IdP.VerifiedAt = at.Add(2 * time.Second)
	p.IdP.AMR = []string{"pwd"}
	abort := errors.New("test: abort replacement")
	err = f.a.records.acts.runner.Run(ctx, func(tx context.Context) error {
		if err := f.a.recordCallbackEvidence(tx, u.ID, a, p); err != nil {
			return err
		}
		return abort
	})
	if !errors.Is(err, abort) {
		t.Fatal(err)
	}
	if got, _ := loadHint(t, f, u, id); !mfa.SameEvidenceContent(got.Evidence, row.Evidence) {
		t.Fatal("aborted replacement persisted")
	}
	write(p, mfa.EvidenceReplace)
	if got, _ := loadHint(t, f, u, id); !mfa.SameEvidenceContent(got.Evidence, *p.IdP) || !got.FirstSeen.Equal(p.IdP.VerifiedAt) {
		t.Fatalf("replacement: %+v", got)
	}
}

// TestLinkEvidenceConnect: linking from an open session is an observation
// too. The row commits with the link, so the next password sign-in already
// sees what the provider asserted.
func TestLinkEvidenceConnect(t *testing.T) {
	f, u, ext := linkObservation(t)
	login, err := f.a.Login(t.Context(), u.Email, "synthetic fixture only", "ua", "ip")
	checkRecord(t, err)
	actor, err := f.a.signer.Verify(login.AccessToken)
	checkRecord(t, err)
	ext.Subject = "connected"
	ext.Proof.Subject = ext.Subject
	id := identity.LinkCredentialID(ext.Provider, ext.Subject)
	runs := f.runner.runs.Load()
	linkFixture(t, f.a, actor, ext)
	if n := f.runner.runs.Load() - runs; n != 1 {
		t.Errorf("the link and its observation took %d transactions, want one", n)
	}
	c, a, err := f.a.primaryFacts(t.Context(), u, id)
	checkRecord(t, err)
	row, ok := a.IdPEvidence[id]
	if !ok || row.Version != c.Version || !mfa.EvidenceDescribes(a.IdPTrust[id], row.Evidence) || !slices.Equal(row.Evidence.AMR, ext.Proof.AMR) {
		t.Fatalf("the linked identity's evidence: %+v (stored %t)", row, ok)
	}
	// The other link of the same provider keeps its own silence.
	if _, ok := a.IdPEvidence[identity.LinkCredentialID(ext.Provider, "subject-"+u.ID)]; ok {
		t.Fatal("one link's observation was attributed to another")
	}
}

// TestLinkEvidenceConnectCrossedGeneration: the record leaves its binding and
// returns to it between a verification and its connection. The link is bound and
// no evidence stored: the epoch the act reads never relabels the verification.
func TestLinkEvidenceConnectCrossedGeneration(t *testing.T) {
	f, u, ext := linkObservation(t)
	login, err := f.a.Login(t.Context(), u.Email, "synthetic fixture only", "ua", "ip")
	checkRecord(t, err)
	actor, err := f.a.signer.Verify(login.AccessToken)
	checkRecord(t, err)
	ext.Subject = "crossed"
	ext.Proof.Subject = ext.Subject
	verified := ext.Proof.Generation.Epoch
	key := mfa.DeploymentKey(ext.Provider)
	for _, binding := range []idpbind.Binding{observedBinding(t, observeIssuer, observeIssuer+"/rotated"), ext.Proof.Binding} {
		f.observe(t, f.b, key, f.fence(t, f.b, key), binding)
	}
	flagDeployment(t, f, ext.Proof.Binding)
	id := identity.LinkCredentialID(ext.Provider, ext.Subject)
	linkFixture(t, f.a, actor, ext)
	c, a, err := f.a.primaryFacts(t.Context(), u, id)
	checkRecord(t, err)
	if trust := a.IdPTrust[id]; c.Unusable || !trust.Flagged || trust.Epoch != verified+2 {
		t.Fatalf("fixture: link %+v, record flagged %t at epoch %d, verified at %d", c, trust.Flagged, trust.Epoch, verified)
	}
	if row, ok := a.IdPEvidence[id]; ok {
		t.Fatalf("a verification of epoch %d is stored as evidence of epoch %d", verified, row.Evidence.Epoch)
	}
}

type observeFailureStore struct {
	mfa.Store
	mfa.EvidenceStore
	failure error
}

func (s observeFailureStore) ObserveLinkEvidence(context.Context, string, string, mfa.LinkEvidence, mfa.LinkEvidence) (bool, error) {
	return false, s.failure
}

// TestLinkEvidencePreArming: while no provider was ever trusted and the
// deployment shows no arming, a callback stores nothing and opens no
// transaction, though its proof carries the evidence. The first sign of
// arming is enough to store it.
func TestLinkEvidencePreArming(t *testing.T) {
	f, u, ext := linkObservationOn(t, func(t *testing.T, f *observeFixture, b idpbind.Binding) mfa.ProviderTrust {
		return f.put(t, mfa.DeploymentKey("sso"), mfa.TrustCauseRequiredAMR, func(r *mfa.ProviderTrust) {
			r.Binding, r.RequiredAMR = b, [][]string{{"fido"}}
		})
	})
	id := identity.LinkCredentialID(ext.Provider, ext.Subject)
	writes := &callbackWrites{MemoryStore: f.a.records.store.(*mfa.MemoryStore)}
	f.a.records.store = writes
	callback := func(proof *oidc.IDProof) DesktopLogin {
		t.Helper()
		request := ext
		request.Proof = proof
		d, err := f.a.LoginWithExternalDesktop(t.Context(), request, "ua", "ip")
		checkRecord(t, err)
		return d
	}
	callback(nil)
	runs := f.runner.runs.Load()
	if d := callback(ext.Proof); d.Primary == nil || d.Primary.IdP == nil {
		t.Fatal("the deferred proof lost its evidence")
	}
	if n := f.runner.runs.Load() - runs; n != 0 || writes.records.Load() != 0 || writes.observations.Load() != 0 {
		t.Fatalf("before arming a callback opened %d transactions, wrote %d rows and %d watermarks", n, writes.records.Load(), writes.observations.Load())
	}
	armIdPTrust(f.a, true)
	callback(ext.Proof)
	if _, ok := loadHint(t, f, u, id); !ok || writes.records.Load() != 1 {
		t.Fatalf("after arming a callback wrote %d rows (hint %t), want one", writes.records.Load(), ok)
	}
}

func TestLinkEvidenceCallbackCommitOutcome(t *testing.T) {
	for _, name := range []string{"ObserveNotDurable", "ChangedHintNotDurable"} {
		t.Run(name, func(t *testing.T) {
			f, u, ext := linkObservation(t)
			ctx := t.Context()
			id := identity.LinkCredentialID(ext.Provider, ext.Subject)
			_, err := f.a.LoginWithExternal(ctx, ext, "ua", "ip")
			checkRecord(t, err)
			c, a, err := f.a.primaryFacts(ctx, u, id)
			checkRecord(t, err)
			at := a.IdPEvidence[id].Evidence.VerifiedAt.Add(time.Second)
			p, err := f.a.linkProof(c, a.IdPTrust[id], ext, at)
			checkRecord(t, err)
			// The callback reads the original row. A concurrent replacement
			// can turn its lost watermark CAS into a content write.
			changed := name == "ChangedHintNotDurable"
			if changed {
				other := p
				other.IdP = p.IdP.Clone()
				other.IdP.AMR = []string{"pwd"}
				other.IdP.VerifiedAt = at.Add(-time.Millisecond)
				checkRecord(t, f.a.recordCallbackEvidence(ctx, u.ID, a, other))
			} else {
				store := f.a.records.store
				f.a.records.store = observeFailureStore{store, store.(mfa.EvidenceStore), nil}
			}
			count := 0
			f.a.SetEvidenceWatermarkFailure(func() { count++ })
			before := f.runner.commits.Load()
			f.runner.after = func() error { return credentialtx.ErrNotDurable }
			err = f.a.recordCallbackEvidence(ctx, u.ID, a, p)
			if f.runner.commits.Load() != before+1 {
				t.Fatal("expected one transactional recheck")
			}
			if changed {
				if !errors.Is(err, credentialtx.ErrNotDurable) || count != 0 {
					t.Fatalf("uncertain replacement: err=%v warnings=%d", err, count)
				}
			} else if err != nil || count != 1 {
				t.Fatalf("uncertain observation: err=%v warnings=%d", err, count)
			}
		})
	}
}

// A callback whose watermark lost to a newer one, or whose link went away,
// has nothing left to write: its re-read commits no transaction, so no
// majority's answer decides the sign-in.
func TestLinkEvidenceCallbackNothingLeftToWrite(t *testing.T) {
	for _, name := range []string{"NewerCallback", "LinkGone"} {
		t.Run(name, func(t *testing.T) {
			f, u, ext := linkObservation(t)
			ctx := t.Context()
			id := identity.LinkCredentialID(ext.Provider, ext.Subject)
			_, err := f.a.LoginWithExternal(ctx, ext, "ua", "ip")
			checkRecord(t, err)
			c, a, err := f.a.primaryFacts(ctx, u, id)
			checkRecord(t, err)
			at := a.IdPEvidence[id].Evidence.VerifiedAt
			p, err := f.a.linkProof(c, a.IdPTrust[id], ext, at.Add(time.Second))
			checkRecord(t, err)
			if name == "NewerCallback" {
				newer, err := f.a.linkProof(c, a.IdPTrust[id], ext, at.Add(2*time.Second))
				checkRecord(t, err)
				checkRecord(t, f.a.recordCallbackEvidence(ctx, u.ID, a, newer))
			} else {
				checkRecord(t, f.a.store.DeleteOIDCLink(ctx, ext.Provider, ext.Subject))
				store := f.a.records.store
				f.a.records.store = observeFailureStore{store, store.(mfa.EvidenceStore), nil}
			}
			count := 0
			f.a.SetEvidenceWatermarkFailure(func() { count++ })
			runs, commits := f.runner.runs.Load(), f.runner.commits.Load()
			f.runner.after = func() error { return credentialtx.ErrNotDurable }
			checkRecord(t, f.a.recordCallbackEvidence(ctx, u.ID, a, p))
			if r, c := f.runner.runs.Load()-runs, f.runner.commits.Load()-commits; r != 1 || c != 0 || count != 0 {
				t.Fatalf("%d transactions, %d commits, %d warnings; want one re-read that commits nothing", r, c, count)
			}
		})
	}
}

func TestLinkEvidenceCallbackCrossedGeneration(t *testing.T) {
	f, u, ext := linkObservation(t)
	ctx := t.Context()
	id := identity.LinkCredentialID(ext.Provider, ext.Subject)
	_, err := f.a.LoginWithExternalDesktop(ctx, ext, "ua", "ip")
	checkRecord(t, err)
	before, ok := loadHint(t, f, u, id)
	if !ok {
		t.Fatal("missing initial observation")
	}
	// Move away and back so only the epoch distinguishes the old proof.
	key := mfa.DeploymentKey(ext.Provider)
	moved := observedBinding(t, observeIssuer, observeIssuer+"/rotated")
	f.observe(t, f.a, key, f.fence(t, f.a, key), moved)
	f.observe(t, f.a, key, f.fence(t, f.a, key), ext.Proof.Binding)
	current := flagDeployment(t, f, ext.Proof.Binding)
	if current.Epoch == ext.Proof.Generation.Epoch || current.Binding.Digest() != before.Evidence.Binding {
		t.Fatal("expected the same binding at a new epoch")
	}
	f.a.now = func() time.Time { return before.Evidence.VerifiedAt.Add(time.Second) }
	ext.Proof.AMR = []string{"pwd"}
	writes := &callbackWrites{MemoryStore: f.a.records.store.(*mfa.MemoryStore)}
	f.a.records.store = writes
	runs := f.runner.runs.Load()
	d, err := f.a.LoginWithExternalDesktop(ctx, ext, "ua", "ip")
	checkRecord(t, err)
	if d.Primary == nil || d.Primary.IdP == nil || d.Primary.IdP.Epoch != before.Evidence.Epoch {
		t.Fatal("callback relabelled the old verification")
	}
	if f.runner.runs.Load() != runs || writes.records.Load() != 0 || writes.observations.Load() != 0 {
		t.Fatal("stale verification triggered a write or transaction")
	}
	after, ok := loadHint(t, f, u, id)
	if !ok || !mfa.SameEvidenceContent(before.Evidence, after.Evidence) || !before.Evidence.VerifiedAt.Equal(after.Evidence.VerifiedAt) || !before.FirstSeen.Equal(after.FirstSeen) || before.Version != after.Version {
		t.Fatal("stale verification changed the stored observation")
	}
}

func TestLinkEvidenceCallback(t *testing.T) {
	f, u, ext := linkObservation(t)
	ctx := t.Context()
	id := identity.LinkCredentialID(ext.Provider, ext.Subject)
	if _, err := f.a.LoginWithExternal(ctx, ext, "ua", "ip"); err != nil {
		t.Fatal(err)
	}
	row, ok := loadHint(t, f, u, id)
	if !ok {
		t.Fatal("callback did not install evidence")
	}
	c, a, err := f.a.primaryFacts(ctx, u, id)
	checkRecord(t, err)
	at := row.Evidence.VerifiedAt.Add(time.Second)
	p, err := f.a.linkProof(c, a.IdPTrust[id], ext, at)
	checkRecord(t, err)
	original := f.a.records.store
	count := 0
	f.a.SetEvidenceWatermarkFailure(func() { count++ })
	runs := f.runner.runs.Load()
	// A failed direct advance fails the sign-in, an uncertain one included:
	// only the transaction's own uncertain watermark is left behind.
	for _, failure := range []error{errors.New("test: store unavailable"), credentialtx.ErrNotDurable} {
		f.a.records.store = observeFailureStore{original, original.(mfa.EvidenceStore), failure}
		if err = f.a.recordCallbackEvidence(ctx, u.ID, a, p); !errors.Is(err, failure) || f.runner.runs.Load() != runs || count != 0 {
			t.Fatalf("a direct advance failed by %q: err=%v, %d transactions, %d warnings", failure, err, f.runner.runs.Load()-runs, count)
		}
	}
	f.a.records.store = observeFailureStore{original, original.(mfa.EvidenceStore), nil}
	checkRecord(t, f.a.recordCallbackEvidence(ctx, u.ID, a, p))
	if n := f.runner.runs.Load() - runs; n != 1 || count != 0 {
		t.Fatalf("a lost advance: %d transactions, %d warnings", n, count)
	}
	got, _ := loadHint(t, f, u, id)
	if !got.Evidence.VerifiedAt.Equal(at) || !got.FirstSeen.Equal(row.FirstSeen) {
		t.Fatalf("lost CAS did not retry transactionally: %+v", got)
	}
}

// TestLinkEvidenceWithoutRecords: an embedded service keeps no second-factor
// record. The proof its connector returns is not evidence there, and the link
// signs in as it always did.
func TestLinkEvidenceWithoutRecords(t *testing.T) {
	svc, team := githubFixture(t, identity.RoleMember)
	if svc.records != nil {
		t.Fatal("the fixture keeps records")
	}
	ext := githubExt("embedded", "acme/*", "acme/eng")
	ext.Proof = &oidc.IDProof{Subject: ext.Subject, Issuer: observeIssuer, Binding: observedBinding(t, observeIssuer, observeIssuer+"/jwks"), AMR: []string{"fido"}}
	for _, visit := range []string{"first", "returning"} {
		res, err := svc.LoginWithExternal(t.Context(), ext, "ua", "ip")
		if err != nil || res.AccessToken == "" || res.ActiveTeamID != team {
			t.Fatalf("%s sign-in with a verified proof: team %q, %v", visit, res.ActiveTeamID, err)
		}
	}
}
