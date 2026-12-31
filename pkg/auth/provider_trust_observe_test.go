package auth

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/idpbind"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/auth/orgsso"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
)

// countingRunner counts the transactions an observation opens, and those
// it commits.
type countingRunner struct {
	credentialtx.Runner
	runs, commits atomic.Int64
	// before, when set, runs ahead of each transaction; after, when set,
	// answers in place of a committed transaction's nil.
	before func()
	after  func() error
}

func (r *countingRunner) Run(ctx context.Context, fn func(context.Context) error) error {
	r.runs.Add(1)
	if r.before != nil {
		r.before()
	}
	err := r.Runner.Run(ctx, fn)
	if err == nil {
		r.commits.Add(1)
		if r.after != nil {
			return r.after()
		}
	}
	return err
}

const observeIssuer, observeClient = "https://idp.example", "client"

// observeFixture is two pods sharing one trust store and one org row.
type observeFixture struct {
	a, b     *Service
	evidence *MemoryEvidence
	rows     *orgsso.MemoryStore
	row      orgsso.OrgSSOProvider
	org      mfa.ProviderKey
	runner   *countingRunner
	// log is the trust store's change log; clock the store clock.
	log   *mfa.MemoryStore
	clock time.Time
}

// changes reads key's trust change log.
func (f *observeFixture) changes(t *testing.T, key mfa.ProviderKey) []mfa.TrustChange {
	t.Helper()
	got, err := f.log.TrustChanges(t.Context(), []mfa.ProviderKey{key}, 0)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func newObserveFixture(t *testing.T) *observeFixture {
	t.Helper()
	a, b, _, _ := adminActServices(t)
	f := &observeFixture{a: a, b: b, rows: orgsso.NewMemoryStore(), log: mfa.NewMemoryStore(nil), clock: time.Date(2026, 12, 27, 9, 0, 0, 0, time.UTC)}
	f.evidence = &MemoryEvidence{TrustRecords: mfa.NewMemoryTrustStore(nil, f.log)}
	a.sessions.(*MemorySessionStore).SetClock(func() time.Time { return f.clock })
	f.row = orgsso.OrgSSOProvider{ID: "p1", TenantID: "team-1", Kind: orgsso.KindOIDC, Enabled: true, IssuerURL: observeIssuer, ClientID: observeClient}
	if err := f.rows.Create(t.Context(), f.row); err != nil {
		t.Fatal(err)
	}
	f.org = mfa.OrgKey("org-1", f.row.OIDCSlug())
	for _, s := range []*Service{a, b} {
		s.records.backfill.Evidence = f.evidence
		s.orgSSO = f.rows
		s.SetTrustAudit(NoTrustAudit)
	}
	f.runner = &countingRunner{Runner: a.records.acts.runner}
	a.records.acts.runner = f.runner
	return f
}

func configBinding(t *testing.T, issuer string) idpbind.Binding {
	t.Helper()
	b, err := oidc.ConfigBinding(issuer, observeClient)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func observedBinding(t *testing.T, issuer, jwks string) idpbind.Binding {
	t.Helper()
	b := configBinding(t, issuer)
	b.JWKS, b.JWKSObserved = idpbind.Canonical(jwks), true
	return b
}

// put writes key's record as edit leaves it, through an act's
// compare-and-set.
func (f *observeFixture) put(t *testing.T, key mfa.ProviderKey, cause mfa.TrustCause, edit func(*mfa.ProviderTrust)) mfa.ProviderTrust {
	t.Helper()
	var written mfa.ProviderTrust
	err := credentialtx.SharedMemory().Run(t.Context(), func(tx context.Context) error {
		store := f.evidence.Trust()
		rec, err := store.EnsureOff(tx, key, time.Now().UTC())
		if err != nil {
			return err
		}
		next := rec
		edit(&next)
		written, err = store.Put(tx, next, rec.Revision, rec.LinkSeq, cause, time.Now().UTC())
		return err
	})
	if err != nil {
		t.Fatalf("write trust record %s: %v", key, err)
	}
	return written
}

func (f *observeFixture) record(t *testing.T, key mfa.ProviderKey) mfa.ProviderTrust {
	t.Helper()
	return trustRecord(t, f.evidence, string(key))
}

func (f *observeFixture) fence(t *testing.T, s *Service, key mfa.ProviderKey) oidc.Fence {
	t.Helper()
	fence, err := s.TrustFence(t.Context(), key)
	if err != nil {
		t.Fatalf("fence %s: %v", key, err)
	}
	return fence
}

func (f *observeFixture) observe(t *testing.T, s *Service, key mfa.ProviderKey, fence oidc.Fence, b idpbind.Binding) TrustObservation {
	t.Helper()
	got, err := s.ObserveDiscovery(t.Context(), key, fence, oidc.Observation{Binding: b, EndpointsHTTPS: true})
	if err != nil {
		t.Fatalf("observe %s: %v", key, err)
	}
	return got
}

// observeStale observes and wants the observation refused as stale.
func (f *observeFixture) observeStale(t *testing.T, s *Service, key mfa.ProviderKey, fence oidc.Fence, b idpbind.Binding) {
	t.Helper()
	got, err := s.ObserveDiscovery(t.Context(), key, fence, oidc.Observation{Binding: b, EndpointsHTTPS: true})
	if !errors.Is(err, ErrObservationStale) || got.Written() {
		t.Fatalf("observation %+v, %v; want ErrObservationStale and nothing written", got.Outcome, err)
	}
}

// TestDiscoveryVoid: an observation voids a flag that stood on another
// binding once, whichever pod observes it, and writes nothing otherwise;
// it opens a transaction only on a difference.
func TestDiscoveryVoid(t *testing.T) {
	stand := func(t *testing.T, f *observeFixture, key mfa.ProviderKey, jwks string) mfa.ProviderTrust {
		return f.put(t, key, mfa.TrustCauseFlagOn, func(r *mfa.ProviderTrust) {
			r.Enabled = true
			r.Binding = observedBinding(t, observeIssuer, jwks)
		})
	}
	t.Run("VoidWriteFailsProofNotCounted", voidWriteFails)
	t.Run("MatchingBindingCounts", matchingBinding)
	t.Run("NothingToVoid", func(t *testing.T) {
		f := newObserveFixture(t)
		before := stand(t, f, f.org, "https://idp.example/jwks")
		var audited auditRecorder
		f.a.SetTrustAudit(audited.audit)
		got := f.observe(t, f.a, f.org, f.fence(t, f.a, f.org), observedBinding(t, observeIssuer, "https://idp.example/jwks"))
		if got.Written() || len(audited.rows) != 0 {
			t.Fatalf("an observation of the stored binding wrote %+v, audited %d rows", got.Outcome, len(audited.rows))
		}
		if rec := f.record(t, f.org); rec.Revision != before.Revision || !rec.Stood() {
			t.Fatalf("record %+v after observing its own binding, want unchanged at revision %d", rec, before.Revision)
		}
	})
	t.Run("TwoPodsVoidOnce", func(t *testing.T) {
		f := newObserveFixture(t)
		stand(t, f, f.org, "https://idp.example/jwks")
		fa, fb := f.fence(t, f.a, f.org), f.fence(t, f.b, f.org)
		moved := observedBinding(t, observeIssuer, "https://idp.example/rotated")
		first := f.observe(t, f.a, f.org, fa, moved)
		if first.Outcome != (mfa.BindingOutcome{Kind: mfa.OutcomeVoid, Cause: mfa.CauseJWKSMoved}) || !first.Before.Stood() || first.After.Stood() {
			t.Fatalf("first observation %+v, want the jwks_moved void of the standing flag", first)
		}
		if second := f.observe(t, f.b, f.org, fb, moved); second.Written() {
			t.Fatalf("the second pod's observation wrote %+v after the first voided", second.Outcome)
		}
		rec := f.record(t, f.org)
		if rec.Voids != 1 || rec.Epoch != 1 || rec.Stood() || rec.Binding != moved || !rec.LastVoided.Equal(f.clock) {
			t.Fatalf("record %+v, want one void at the store clock, epoch 1, nothing standing, bound to the observed JWKS", rec)
		}
		changes := f.changes(t, f.org)
		if last := changes[len(changes)-1]; len(changes) != 2 || last.Cause != mfa.TrustCauseVoid || !last.At.Equal(f.clock) {
			t.Fatalf("trust log %+v, want the flag-on then one void entry at the store clock", changes)
		}
	})
	t.Run("FenceStopsStaleVoid", func(t *testing.T) {
		f := newObserveFixture(t)
		stand(t, f, f.org, "https://idp.example/jwks")
		stale := f.fence(t, f.a, f.org)
		moved := f.put(t, f.org, mfa.TrustCauseRequiredAMR, func(r *mfa.ProviderTrust) { r.RequiredAMR = [][]string{{"mfa"}} })
		f.observeStale(t, f.a, f.org, stale, observedBinding(t, observeIssuer, "https://idp.example/rotated"))
		if rec := f.record(t, f.org); rec.Revision != moved.Revision || !rec.Stood() || rec.Voids != 0 {
			t.Fatalf("record %+v, want the write's revision %d still standing", rec, moved.Revision)
		}
	})
	t.Run("OffRecordUnobservedWritesNothing", func(t *testing.T) {
		f := newObserveFixture(t)
		before := f.put(t, f.org, mfa.TrustCauseRepoint, func(r *mfa.ProviderTrust) { r.Binding = configBinding(t, observeIssuer) })
		if got := f.observe(t, f.a, f.org, f.fence(t, f.a, f.org), observedBinding(t, observeIssuer, "https://idp.example/jwks")); got.Written() {
			t.Fatalf("an observation of an off record never observed wrote %+v", got.Outcome)
		}
		if rec := f.record(t, f.org); rec.Revision != before.Revision || rec.Binding.JWKSObserved {
			t.Fatalf("record %+v, want unchanged: an observer never adopts", rec)
		}
		if n := f.runner.runs.Load(); n != 0 {
			t.Fatalf("%d transactions opened, want none", n)
		}
	})
	for _, order := range []string{"AFirst", "BFirst"} {
		t.Run("OffRebindTwoPodsOnce/"+order, func(t *testing.T) {
			f := newObserveFixture(t)
			f.put(t, f.org, mfa.TrustCauseRequiredAMR, func(r *mfa.ProviderTrust) {
				r.Binding = observedBinding(t, observeIssuer, "https://idp.example/jwks")
				r.RequiredAMR = [][]string{{"mfa"}}
			})
			pods := []*Service{f.a, f.b}
			if order == "BFirst" {
				pods[0], pods[1] = pods[1], pods[0]
			}
			fences := []oidc.Fence{f.fence(t, pods[0], f.org), f.fence(t, pods[1], f.org)}
			moved := observedBinding(t, observeIssuer, "https://idp.example/rotated")
			first := f.observe(t, pods[0], f.org, fences[0], moved)
			if first.Outcome != (mfa.BindingOutcome{Kind: mfa.OutcomeRebind, Cause: mfa.CauseJWKSMoved}) || !first.Written() {
				t.Fatalf("first observation %+v, want the jwks_moved rebind of an off record with settings", first.Outcome)
			}
			if second := f.observe(t, pods[1], f.org, fences[1], moved); second.Written() {
				t.Fatalf("the second observation wrote %+v", second.Outcome)
			}
			rec := f.record(t, f.org)
			if rec.Epoch != 1 || rec.Voids != 0 || len(rec.RequiredAMR) != 0 || rec.Binding != moved {
				t.Fatalf("record %+v, want one rebind: epoch 1, no void, settings cleared, bound to the observed JWKS", rec)
			}
		})
	}
	t.Run("NoDifferenceOpensNoTransaction/Unchanged", func(t *testing.T) {
		f := newObserveFixture(t)
		stand(t, f, f.org, "https://idp.example/jwks")
		f.observe(t, f.a, f.org, f.fence(t, f.a, f.org), observedBinding(t, observeIssuer, "https://idp.example/jwks"))
		if n := f.runner.runs.Load(); n != 0 {
			t.Fatalf("%d transactions opened for an unchanged observation, want none", n)
		}
	})
	t.Run("NoDifferenceOpensNoTransaction/OrgObservationStale", func(t *testing.T) {
		f := newObserveFixture(t)
		stand(t, f, f.org, "https://idp.example/jwks")
		edited := f.row
		edited.IssuerURL = "https://other.example"
		if err := f.rows.Update(t.Context(), edited); err != nil {
			t.Fatal(err)
		}
		before := f.record(t, f.org)
		f.observeStale(t, f.a, f.org, f.fence(t, f.a, f.org), observedBinding(t, observeIssuer, "https://idp.example/rotated"))
		if rec := f.record(t, f.org); rec.Revision != before.Revision || !rec.Stood() {
			t.Fatalf("record %+v, want unchanged by a stale observation", rec)
		}
		if n := f.runner.runs.Load(); n != 0 {
			t.Fatalf("%d transactions opened for a stale observation, want none", n)
		}
	})
	t.Run("NoDifferenceOpensNoTransaction/FenceRevisionBehind", func(t *testing.T) {
		f := newObserveFixture(t)
		stand(t, f, f.org, "https://idp.example/jwks")
		stale := f.fence(t, f.a, f.org)
		f.put(t, f.org, mfa.TrustCauseRequiredAMR, func(r *mfa.ProviderTrust) { r.RequiredAMR = [][]string{{"mfa"}} })
		f.observeStale(t, f.a, f.org, stale, observedBinding(t, observeIssuer, "https://idp.example/rotated"))
		if n := f.runner.runs.Load(); n != 0 {
			t.Fatalf("%d transactions opened for a fence behind the record, want none", n)
		}
	})
	t.Run("OffRecordConfigMoved/NothingStandingOpensNothing", func(t *testing.T) {
		f := newObserveFixture(t)
		key := mfa.DeploymentKey("sso")
		before := f.put(t, key, mfa.TrustCauseRepoint, func(r *mfa.ProviderTrust) {
			r.Binding = observedBinding(t, observeIssuer, "https://idp.example/jwks")
		})
		got := f.observe(t, f.a, key, f.fence(t, f.a, key), observedBinding(t, "https://other.example", "https://other.example/jwks"))
		if got.Written() {
			t.Fatalf("a Config move of an off record with nothing standing wrote %+v", got.Outcome)
		}
		if rec := f.record(t, key); rec.Revision != before.Revision {
			t.Fatalf("record %+v, want unchanged at revision %d", rec, before.Revision)
		}
		if n := f.runner.runs.Load(); n != 0 {
			t.Fatalf("%d transactions opened, want none: no reopen can make the transaction write", n)
		}
	})
	t.Run("MovedBeforeTransaction/AbortsReadOnly", func(t *testing.T) {
		f := newObserveFixture(t)
		stand(t, f, f.org, "https://idp.example/jwks")
		fence := f.fence(t, f.a, f.org)
		var moved mfa.ProviderTrust
		f.runner.before = func() {
			f.runner.before = nil
			moved = f.put(t, f.org, mfa.TrustCauseRequiredAMR, func(r *mfa.ProviderTrust) { r.RequiredAMR = [][]string{{"mfa"}} })
		}
		f.observeStale(t, f.a, f.org, fence, observedBinding(t, observeIssuer, "https://idp.example/rotated"))
		if n, c := f.runner.runs.Load(), f.runner.commits.Load(); n != 1 || c != 0 {
			t.Fatalf("%d transactions opened, %d committed; want the one the pre-check opened, aborted read-only", n, c)
		}
		if rec := f.record(t, f.org); rec.Revision != moved.Revision || !rec.Stood() {
			t.Fatalf("record %+v, want the concurrent write's, still standing", rec)
		}
	})
	t.Run("EqualUnderATrailingFenceIsObserved", func(t *testing.T) {
		f := newObserveFixture(t)
		stand(t, f, f.org, "https://idp.example/jwks")
		trailing := f.fence(t, f.a, f.org)
		f.put(t, f.org, mfa.TrustCauseRequiredAMR, func(r *mfa.ProviderTrust) { r.RequiredAMR = [][]string{{"mfa"}} })
		got, err := f.a.ObserveDiscovery(t.Context(), f.org, trailing, oidc.Observation{Binding: observedBinding(t, observeIssuer, "https://idp.example/jwks")})
		if err != nil || got.Written() {
			t.Fatalf("an observation equal to the record under a trailing fence: %+v, %v; want acknowledged, nothing written", got.Outcome, err)
		}
	})
	t.Run("DeploymentVoid", func(t *testing.T) {
		f := newObserveFixture(t)
		key := mfa.DeploymentKey("sso")
		stand(t, f, key, "https://idp.example/jwks")
		got := f.observe(t, f.a, key, f.fence(t, f.a, key), observedBinding(t, "https://other.example", "https://other.example/jwks"))
		if got.Outcome != (mfa.BindingOutcome{Kind: mfa.OutcomeVoid, Cause: mfa.CauseConfigMoved}) {
			t.Fatalf("observation %+v, want the config_moved void: a deployment observation is current for its pod", got.Outcome)
		}
	})
	t.Run("AbsentRecordWritesNothing", func(t *testing.T) {
		f := newObserveFixture(t)
		if got := f.observe(t, f.a, f.org, f.fence(t, f.a, f.org), observedBinding(t, observeIssuer, "https://idp.example/jwks")); got.Written() {
			t.Fatalf("an observation of a provider without a record wrote %+v", got.Outcome)
		}
		if f.record(t, f.org).Exists() {
			t.Fatal("an observation created a trust record")
		}
	})
	t.Run("Refusals", func(t *testing.T) {
		f := newObserveFixture(t)
		if _, err := f.a.ObserveDiscovery(t.Context(), f.org, oidc.Fence{Key: "platform:sso"}, oidc.Observation{}); err == nil {
			t.Fatal("an observation fenced by another key was accepted")
		}
		err := credentialtx.SharedMemory().Run(t.Context(), func(tx context.Context) error {
			_, err := f.a.ObserveDiscovery(tx, f.org, oidc.Fence{Key: string(f.org)}, oidc.Observation{})
			return err
		})
		if err == nil {
			t.Fatal("an observation inside a transaction was accepted")
		}
	})
}

// generationStore is a trust store whose Generation answers through gen
// and whose Get counts its calls; deadlines records whether each
// Generation read carried a deadline.
type generationStore struct {
	mfa.TrustStore
	gen       func(context.Context) (int64, int64, error)
	mu        sync.Mutex
	gets      int
	deadlines []bool
}

func (g *generationStore) Generation(ctx context.Context, _ mfa.ProviderKey) (int64, int64, error) {
	_, has := ctx.Deadline()
	g.mu.Lock()
	g.deadlines = append(g.deadlines, has)
	g.mu.Unlock()
	return g.gen(ctx)
}

func (g *generationStore) Get(ctx context.Context, key mfa.ProviderKey) (mfa.ProviderTrust, error) {
	g.mu.Lock()
	g.gets++
	g.mu.Unlock()
	return g.TrustStore.Get(ctx, key)
}

type trustEvidence struct {
	ProvenanceEvidence
	trust mfa.TrustStore
}

func (e trustEvidence) Trust() mfa.TrustStore { return e.trust }

// TestTrustFence: the fence is what a majority holds of the record's
// generation, read once within trustGenerationRead, with no weaker read in
// its place.
func TestTrustFence(t *testing.T) {
	pod := func(t *testing.T, gen func(context.Context) (int64, int64, error)) (*Service, *generationStore) {
		s, _, _, _ := adminActServices(t)
		g := &generationStore{TrustStore: (&MemoryEvidence{}).Trust(), gen: gen}
		s.records.backfill.Evidence = trustEvidence{&MemoryEvidence{}, g}
		return s, g
	}
	key := mfa.DeploymentKey("sso")
	t.Run("KeyedGeneration", func(t *testing.T) {
		s, g := pod(t, func(context.Context) (int64, int64, error) { return 7, 3, nil })
		f, err := s.TrustFence(t.Context(), key)
		if err != nil || f != (oidc.Fence{Key: string(key), Revision: 7, Epoch: 3}) {
			t.Fatalf("fence %+v, %v; want {%s 7 3}", f, err, key)
		}
		if len(g.deadlines) != 1 || g.deadlines[0] {
			t.Fatalf("generation reads with a deadline %v, want one read whose context carries none (the driver retries without limit under a deadline)", g.deadlines)
		}
	})
	t.Run("AbsentIsZero", func(t *testing.T) {
		f := newObserveFixture(t)
		got, err := f.a.TrustFence(t.Context(), f.org)
		if err != nil || got != (oidc.Fence{Key: string(f.org)}) {
			t.Fatalf("fence of an absent record %+v, %v; want {%s 0 0}", got, err, f.org)
		}
	})
	t.Run("GenerationError/NoLocalFallback", func(t *testing.T) {
		boom := errors.New("majority read refused")
		s, g := pod(t, func(context.Context) (int64, int64, error) { return 0, 0, boom })
		if _, err := s.TrustFence(t.Context(), key); !errors.Is(err, boom) {
			t.Fatalf("fence error %v, want the generation's error", err)
		}
		if g.gets != 0 {
			t.Fatalf("the fence read the record %d times after the generation failed, want no fallback", g.gets)
		}
	})
	t.Run("GenerationBlocks", func(t *testing.T) {
		s, _ := pod(t, func(ctx context.Context) (int64, int64, error) {
			<-ctx.Done()
			return 0, 0, ctx.Err()
		})
		done := make(chan error, 1)
		start := time.Now()
		go func() {
			_, err := s.TrustFence(t.Context(), key)
			done <- err
		}()
		select {
		case err := <-done:
			if took := time.Since(start); took > trustGenerationRead+time.Second {
				t.Fatalf("the fence answered after %s, want within %s", took, trustGenerationRead+time.Second)
			}
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("fence error %v, want the bound's deadline", err)
			}
		case <-time.After(3 * trustGenerationRead):
			t.Fatal("generation read unbounded")
		}
	})
	t.Run("CallerCancellationEndsTheRead", func(t *testing.T) {
		s, _ := pod(t, func(ctx context.Context) (int64, int64, error) {
			<-ctx.Done()
			return 0, 0, ctx.Err()
		})
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		start := time.Now()
		_, err := s.TrustFence(ctx, key)
		if err == nil || errors.Is(err, context.DeadlineExceeded) || time.Since(start) > trustGenerationRead/2 {
			t.Fatalf("fence error %v after %s, want the caller's cancellation at once, not the bound", err, time.Since(start))
		}
	})
	t.Run("RecordsDisabled", func(t *testing.T) {
		if _, err := newTestService(t, SignupOpen).TrustFence(t.Context(), key); !errors.Is(err, errNoTrustRecords) {
			t.Fatalf("fence error %v, want records disabled", err)
		}
	})
}

// materializeStore is a trust store whose MaterializeBinding fails while
// fail returns an error.
type materializeStore struct {
	mfa.TrustStore
	fail func() error
}

func (m materializeStore) MaterializeBinding(ctx context.Context, key mfa.ProviderKey, fenceRevision int64, live mfa.Live, direct mfa.BindingCause, reopened bool, now time.Time) (mfa.ProviderTrust, mfa.BindingOutcome, error) {
	if err := m.fail(); err != nil {
		return mfa.ProviderTrust{}, mfa.BindingOutcome{}, err
	}
	return m.TrustStore.MaterializeBinding(ctx, key, fenceRevision, live, direct, reopened, now)
}

func quickBootBackoff(t *testing.T) {
	prev := bootBindingBackoff
	bootBindingBackoff = func(int) time.Duration { return time.Millisecond }
	t.Cleanup(func() { bootBindingBackoff = prev })
}

// bootFailures records a boot comparison's failed attempts.
type bootFailures struct {
	mu    sync.Mutex
	steps []BootFailure
}

func (b *bootFailures) record(step BootFailure, _ error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.steps = append(b.steps, step)
}

// TestBootBinding: the boot inserts a deployment connector's record off and
// compares its Config with the configured one, voiding a flag that stood on
// another and retrying a failed write until it lands.
func TestBootBinding(t *testing.T) {
	key := mfa.DeploymentKey("sso")
	stand := func(t *testing.T, f *observeFixture) mfa.ProviderTrust {
		return f.put(t, key, mfa.TrustCauseFlagOn, func(r *mfa.ProviderTrust) {
			r.Enabled = true
			r.Binding = observedBinding(t, observeIssuer, "https://idp.example/jwks")
		})
	}
	t.Run("InsertsOffRecord", func(t *testing.T) {
		f := newObserveFixture(t)
		got, err := f.a.BootBinding(t.Context(), key, configBinding(t, observeIssuer), nil)
		if err != nil || got.Written() {
			t.Fatalf("boot of a provider without a record: %+v, %v; want the record inserted and nothing observed", got, err)
		}
		if rec := f.record(t, key); !rec.Exists() || rec.Stood() || rec.Binding.Bound() || rec.Revision != 0 {
			t.Fatalf("record %+v, want inserted off and unbound: an observer never adopts", rec)
		}
	})
	t.Run("SameConfigWritesNothing", func(t *testing.T) {
		f := newObserveFixture(t)
		before := stand(t, f)
		got, err := f.a.BootBinding(t.Context(), key, configBinding(t, observeIssuer), nil)
		if err != nil || got.Written() {
			t.Fatalf("boot under the stored Config: %+v, %v; want nothing written", got, err)
		}
		if n := f.runner.runs.Load(); n != 0 {
			t.Fatalf("%d transactions opened by a boot with nothing to insert or write, want none", n)
		}
		if rec := f.record(t, key); rec.Revision != before.Revision || rec.Binding != before.Binding {
			t.Fatalf("record %+v, want unchanged, the stored JWKS kept", rec)
		}
	})
	t.Run("RepointOntoRefusedIssuer/Voids", func(t *testing.T) {
		f := newObserveFixture(t)
		stand(t, f)
		got, err := f.a.BootBinding(t.Context(), key, configBinding(t, "https://accounts.google.com"), nil)
		if err != nil || got.Outcome != (mfa.BindingOutcome{Kind: mfa.OutcomeVoid, Cause: mfa.CauseConfigMoved}) {
			t.Fatalf("boot under Google's issuer: %+v, %v; want the config_moved void", got.Outcome, err)
		}
		rec := f.record(t, key)
		if rec.Stood() || rec.Voids != 1 || rec.Binding != configBinding(t, "https://accounts.google.com") {
			t.Fatalf("record %+v, want voided once and bound to the configured Config, JWKS unobserved", rec)
		}
	})
	t.Run("RepointOntoRefusedIssuer/WriteFailsRetried", func(t *testing.T) {
		quickBootBackoff(t)
		f := newObserveFixture(t)
		stand(t, f)
		var calls atomic.Int64
		f.a.records.backfill.Evidence = trustEvidence{f.evidence, materializeStore{TrustStore: f.evidence.Trust(), fail: func() error {
			if calls.Add(1) <= 2 {
				return errors.New("write refused")
			}
			return nil
		}}}
		var failures bootFailures
		got, err := f.a.BootBinding(t.Context(), key, configBinding(t, "https://accounts.google.com"), failures.record)
		if err != nil || got.Outcome.Kind != mfa.OutcomeVoid {
			t.Fatalf("boot after two failed writes: %+v, %v; want the void written", got.Outcome, err)
		}
		if len(failures.steps) != 2 || failures.steps[0] != BootObserve || failures.steps[1] != BootObserve {
			t.Fatalf("failures %v, want two failed observe attempts reported", failures.steps)
		}
		if rec := f.record(t, key); rec.Voids != 1 {
			t.Fatalf("record %+v, want one void after the retries", rec)
		}
	})
	t.Run("StopsWithItsContext", func(t *testing.T) {
		quickBootBackoff(t)
		f := newObserveFixture(t)
		stand(t, f)
		f.a.records.backfill.Evidence = trustEvidence{f.evidence, materializeStore{TrustStore: f.evidence.Trust(), fail: func() error { return errors.New("write refused") }}}
		ctx, cancel := context.WithCancel(t.Context())
		var failures bootFailures
		failed := func(step BootFailure, err error) {
			failures.record(step, err)
			if len(failures.steps) == 3 {
				cancel()
			}
		}
		if _, err := f.a.BootBinding(ctx, key, configBinding(t, "https://accounts.google.com"), failed); !errors.Is(err, context.Canceled) {
			t.Fatalf("boot error %v, want the context's end once the pod stops", err)
		}
		if rec := f.record(t, key); !rec.Stood() {
			t.Fatalf("record %+v, want the flag standing: no write landed", rec)
		}
	})
	t.Run("UnboundLiveOnlyInserts", func(t *testing.T) {
		f := newObserveFixture(t)
		before := stand(t, f)
		got, err := f.a.BootBinding(t.Context(), key, idpbind.Binding{}, nil)
		if err != nil || got.Written() {
			t.Fatalf("boot of a connector without a binding: %+v, %v; want nothing observed", got, err)
		}
		if rec := f.record(t, key); rec.Revision != before.Revision || !rec.Stood() {
			t.Fatalf("record %+v, want unchanged: an unconfigured connector is no Config move", rec)
		}
		google := mfa.DeploymentKey("google")
		if _, err := f.a.BootBinding(t.Context(), google, idpbind.Binding{}, nil); err != nil {
			t.Fatal(err)
		}
		if rec := f.record(t, google); !rec.Exists() || rec.Binding.Bound() {
			t.Fatalf("record %+v, want Google's inserted off and unbound", rec)
		}
	})
	t.Run("LostCompareAndSetIsFinal", func(t *testing.T) {
		quickBootBackoff(t)
		f := newObserveFixture(t)
		stand(t, f)
		var moved mfa.ProviderTrust
		f.runner.before = func() {
			// The record exists, so the boot's only transaction is the
			// observation's, which this write beats.
			if f.runner.runs.Load() == 1 {
				moved = f.put(t, key, mfa.TrustCauseRequiredAMR, func(r *mfa.ProviderTrust) { r.RequiredAMR = [][]string{{"mfa"}} })
			}
		}
		var failures bootFailures
		got, err := f.a.BootBinding(t.Context(), key, configBinding(t, "https://other.example"), failures.record)
		if err != nil || got.Written() || len(failures.steps) != 0 {
			t.Fatalf("boot after a write raced it: %+v, %v, failures %v; want final, nothing written, nothing retried", got.Outcome, err, failures.steps)
		}
		if rec := f.record(t, key); rec.Revision != moved.Revision || !rec.Stood() {
			t.Fatalf("record %+v, want the racing write's", rec)
		}
	})
	t.Run("OrgKeyRefused", func(t *testing.T) {
		f := newObserveFixture(t)
		if _, err := f.a.BootBinding(t.Context(), f.org, configBinding(t, observeIssuer), nil); err == nil {
			t.Fatal("a boot comparison of an org provider was accepted")
		}
	})
}

// TestDeploymentTrustVoid: a boot void is logged once, at the store clock.
func TestDeploymentTrustVoid(t *testing.T) {
	t.Run("BootVoidLogged", func(t *testing.T) {
		f := newObserveFixture(t)
		key := mfa.DeploymentKey("sso")
		f.put(t, key, mfa.TrustCauseFlagOn, func(r *mfa.ProviderTrust) {
			r.Enabled = true
			r.Binding = observedBinding(t, observeIssuer, "https://idp.example/jwks")
		})
		if _, err := f.a.BootBinding(t.Context(), key, configBinding(t, "https://other.example"), nil); err != nil {
			t.Fatal(err)
		}
		if _, err := f.b.BootBinding(t.Context(), key, configBinding(t, "https://other.example"), nil); err != nil {
			t.Fatal(err)
		}
		changes := f.changes(t, key)
		var voids []mfa.TrustChange
		for _, c := range changes {
			if c.Cause == mfa.TrustCauseVoid {
				voids = append(voids, c)
			}
		}
		if len(voids) != 1 || !voids[0].At.Equal(f.clock) || !voids[0].Before.Standing || voids[0].After.Standing {
			t.Fatalf("trust log %+v, want one void entry at the store clock, from standing to off", changes)
		}
	})
}

// auditRecorder is a TrustAudit that records each call and whether it ran
// inside a transaction; fail, while it returns an error, refuses the row.
type auditRecorder struct {
	mu   sync.Mutex
	rows []TrustObservation
	inTx []bool
	fail func() error
}

func (a *auditRecorder) audit(tx context.Context, _ mfa.ProviderKey, got TrustObservation) error {
	if a.fail != nil {
		if err := a.fail(); err != nil {
			return err
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.rows = append(a.rows, got)
	a.inTx = append(a.inTx, credentialtx.InTransaction(tx))
	return nil
}

// TestTrustAuditInTransaction: an observer's write is audited inside the
// transaction that commits it, so a refused row refuses the write and an
// uncertain commit carries its row.
func TestTrustAuditInTransaction(t *testing.T) {
	stand := func(t *testing.T, f *observeFixture) {
		f.put(t, f.org, mfa.TrustCauseFlagOn, func(r *mfa.ProviderTrust) {
			r.Enabled = true
			r.Binding = observedBinding(t, observeIssuer, "https://idp.example/jwks")
		})
	}
	moved := func(t *testing.T) idpbind.Binding {
		return observedBinding(t, observeIssuer, "https://idp.example/rotated")
	}
	t.Run("AuditedInTheWriteTransaction", func(t *testing.T) {
		f := newObserveFixture(t)
		stand(t, f)
		var rec auditRecorder
		f.a.SetTrustAudit(rec.audit)
		got := f.observe(t, f.a, f.org, f.fence(t, f.a, f.org), moved(t))
		if len(rec.rows) != 1 || !rec.inTx[0] || rec.rows[0].Outcome != got.Outcome || rec.rows[0].After.Revision != got.After.Revision {
			t.Fatalf("audit calls %+v (in transaction %v), want the one void, inside its transaction", rec.rows, rec.inTx)
		}
	})
	t.Run("AuditFailureRefusesTheWrite", func(t *testing.T) {
		f := newObserveFixture(t)
		stand(t, f)
		refuse := true
		rec := auditRecorder{fail: func() error {
			if refuse {
				return errors.New("audit store unavailable")
			}
			return nil
		}}
		f.a.SetTrustAudit(rec.audit)
		if _, err := f.a.ObserveDiscovery(t.Context(), f.org, f.fence(t, f.a, f.org), oidc.Observation{Binding: moved(t)}); err == nil {
			t.Fatal("a void whose audit row was refused was acknowledged")
		}
		if r := f.record(t, f.org); !r.Stood() || r.Voids != 0 {
			t.Fatalf("record %+v, want the void refused with its row", r)
		}
		refuse = false
		got := f.observe(t, f.a, f.org, f.fence(t, f.a, f.org), moved(t))
		if got.Outcome.Kind != mfa.OutcomeVoid || len(rec.rows) != 1 {
			t.Fatalf("the next observation %+v, audit rows %d; want the void and its row", got.Outcome, len(rec.rows))
		}
	})
	t.Run("UncertainCommitCarriesItsRow", func(t *testing.T) {
		f := newObserveFixture(t)
		stand(t, f)
		var rec auditRecorder
		f.a.SetTrustAudit(rec.audit)
		f.runner.after = func() error { return credentialtx.ErrNotDurable }
		if _, err := f.a.ObserveDiscovery(t.Context(), f.org, f.fence(t, f.a, f.org), oidc.Observation{Binding: moved(t)}); !errors.Is(err, credentialtx.ErrNotDurable) {
			t.Fatalf("observation error %v, want the uncertain commit", err)
		}
		f.runner.after = nil
		if r := f.record(t, f.org); r.Voids != 1 || len(rec.rows) != 1 || !rec.inTx[0] {
			t.Fatalf("record %+v, audit rows %d; want the committed void with the row its transaction wrote", r, len(rec.rows))
		}
		if got := f.observe(t, f.a, f.org, f.fence(t, f.a, f.org), moved(t)); got.Written() || len(rec.rows) != 1 {
			t.Fatalf("the next observation wrote %+v, %d rows; want nothing more", got.Outcome, len(rec.rows))
		}
	})
}

// TestOrgObservationCurrent: an org observation is current only when it
// names the Config of the provider's OIDC row as read now.
func TestOrgObservationCurrent(t *testing.T) {
	cases := map[string]struct {
		edit    func(*orgsso.MemoryStore, orgsso.OrgSSOProvider) error
		current bool
	}{
		"SameConfig": {func(*orgsso.MemoryStore, orgsso.OrgSSOProvider) error { return nil }, true},
		"IssuerEdited": {func(m *orgsso.MemoryStore, r orgsso.OrgSSOProvider) error {
			r.IssuerURL = "https://other.example"
			return m.Update(context.Background(), r)
		}, false},
		"ClientEdited": {func(m *orgsso.MemoryStore, r orgsso.OrgSSOProvider) error {
			r.ClientID = "other-client"
			return m.Update(context.Background(), r)
		}, false},
		"RowDeleted": {func(m *orgsso.MemoryStore, r orgsso.OrgSSOProvider) error {
			return m.Delete(context.Background(), r.ID)
		}, false},
		"GitHubRow": {func(m *orgsso.MemoryStore, r orgsso.OrgSSOProvider) error {
			r.Kind, r.IssuerURL, r.ClientID = orgsso.KindGitHub, "", ""
			return m.Update(context.Background(), r)
		}, false},
		"UnbindableRow": {func(m *orgsso.MemoryStore, r orgsso.OrgSSOProvider) error {
			r.IssuerURL = "https://idp.ex\u00e4mple"
			return m.Update(context.Background(), r)
		}, false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newObserveFixture(t)
			if err := tc.edit(f.rows, f.row); err != nil {
				t.Fatal(err)
			}
			live := mfa.Live{Binding: observedBinding(t, observeIssuer, "https://idp.example/jwks"), Full: true, Row: mfa.RowPresent}
			got, err := f.a.orgObservationCurrent(t.Context(), f.row.OIDCSlug(), live)
			if err != nil || got != tc.current {
				t.Fatalf("current = %v, %v; want %v", got, err, tc.current)
			}
		})
	}
}

// TestObserveRefusesAnUnboundObservation: an observation without a
// configured binding or an observed JWKS location compares nothing.
func TestObserveRefusesAnUnboundObservation(t *testing.T) {
	f := newObserveFixture(t)
	key := mfa.DeploymentKey("sso")
	before := f.put(t, key, mfa.TrustCauseFlagOn, func(r *mfa.ProviderTrust) {
		r.Enabled = true
		r.Binding = observedBinding(t, observeIssuer, "https://idp.example/jwks")
	})
	unobserved := configBinding(t, observeIssuer)
	for name, b := range map[string]idpbind.Binding{"NoConfig": {JWKS: "https://idp.example/jwks", JWKSObserved: true}, "JWKSUnobserved": unobserved} {
		if _, err := f.a.ObserveDiscovery(t.Context(), key, f.fence(t, f.a, key), oidc.Observation{Binding: b}); err == nil {
			t.Errorf("%s: an unbound observation was compared", name)
		}
	}
	if rec := f.record(t, key); rec.Revision != before.Revision || !rec.Stood() {
		t.Fatalf("record %+v, want unchanged", rec)
	}
}

// TestTrustAuditRequired: a service whose audit was never chosen refuses an
// observer's write instead of leaving it unaudited; an observation that
// writes nothing needs no audit.
func TestTrustAuditRequired(t *testing.T) {
	f := newObserveFixture(t)
	f.a.trustAudit.Store(nil)
	f.put(t, f.org, mfa.TrustCauseFlagOn, func(r *mfa.ProviderTrust) {
		r.Enabled = true
		r.Binding = observedBinding(t, observeIssuer, "https://idp.example/jwks")
	})
	if _, err := f.a.ObserveDiscovery(t.Context(), f.org, f.fence(t, f.a, f.org), oidc.Observation{Binding: observedBinding(t, observeIssuer, "https://idp.example/jwks")}); err != nil {
		t.Fatalf("an observation that writes nothing was refused: %v", err)
	}
	_, err := f.a.ObserveDiscovery(t.Context(), f.org, f.fence(t, f.a, f.org), oidc.Observation{Binding: observedBinding(t, observeIssuer, "https://idp.example/rotated")})
	if !errors.Is(err, errNoTrustAudit) {
		t.Fatalf("a void with no audit chosen: %v, want errNoTrustAudit", err)
	}
	if rec := f.record(t, f.org); !rec.Stood() || rec.Voids != 0 {
		t.Fatalf("record %+v, want the void refused", rec)
	}
}
