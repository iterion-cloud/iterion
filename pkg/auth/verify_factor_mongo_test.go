package auth

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
	"github.com/iterion-cloud/iterion/pkg/secrets"
)

func mongoChallengePods(t *testing.T) (*Service, *Service, Identity, identity.User) {
	t.Helper()
	db := mongoDBForTest(t, "answer")
	ctx := t.Context()
	ring, err := secrets.NewKeyRingSealer(testKeyRing(t, "active"), "active")
	if err != nil {
		t.Fatal(err)
	}
	signer := newTestService(t, SignupOpen).signer
	pod := func() *Service {
		users, sessions, factors := identity.NewMongoStore(db), NewMongoSessionStore(db), mfa.NewMongoStore(db)
		acts := NewMongoCredentialActs(db, ring, steadyActBudget, time.Hour)
		for _, ensure := range []func(context.Context) error{users.EnsureSchema, sessions.EnsureSchema, factors.EnsureSchema, acts.EnsureSchema} {
			if err := ensure(ctx); err != nil {
				t.Fatal(err)
			}
		}
		rec, err := NewRecords(factors, ring, acts, Backfill{DB: db, Sessions: sessions, Timeout: steadyActBudget}, mfa.Options{})
		if err != nil {
			t.Fatal(err)
		}
		svc, err := NewService(Config{Store: users, Sessions: sessions, Records: rec, Signer: signer, SignupMode: SignupOpen, RefreshTTL: time.Hour})
		if err != nil {
			t.Fatal(err)
		}
		return svc
	}
	a, b := pod(), pod()
	original, err := a.Register(ctx, "answer-admin@example.test", challengeFixturePassword, "Actor", "", "ua", "ip")
	if err != nil {
		t.Fatal(err)
	}
	u, err := b.store.GetUser(ctx, original.User.ID)
	if err != nil {
		t.Fatal(err)
	}
	enabled := true
	u.Provenance.SetPlatformRole(true, time.Now())
	if _, err = b.store.PatchUser(ctx, u.ID, identity.UserPatch{IsSuperAdmin: &enabled, Provenance: u.Provenance}); err != nil {
		t.Fatal(err)
	}
	actor, err := a.Login(ctx, u.Email, challengeFixturePassword, "ua", "ip")
	if err != nil {
		t.Fatal(err)
	}
	admin, err := signer.Verify(actor.AccessToken)
	if err != nil || !admin.IsSuperAdmin {
		t.Fatal("missing platform proof")
	}
	user, err := a.Register(ctx, "answer-user@example.test", challengeFixturePassword, "Fixture", "", "ua", "ip")
	if err != nil {
		t.Fatal(err)
	}
	claim := time.Now()
	for _, s := range []*Service{a, b} {
		if err = s.ArmRecords(ctx, claim, map[string]bool{u.ID: true}); err != nil {
			t.Fatal(err)
		}
	}
	return a, b, admin, user.User
}

func TestMongoChallengeContinuation(t *testing.T) {
	a, b, _, u := mongoChallengePods(t)
	checkSSOContinuation(t, a, b, u)
}

func TestMongoChallengeConcurrentFinalCode(t *testing.T) {
	a, b, _, u := mongoChallengePods(t)
	ctx := t.Context()
	_, enrolled := enrollChallengeFixture(t, a, u)
	challenge := func() mfa.Prompt {
		r, err := a.Login(ctx, u.Email, challengeFixturePassword, "ua", "ip")
		return mustChallengeOnly(t, r, err, mfa.KindRecovery)
	}
	for _, code := range enrolled.Codes[:len(enrolled.Codes)-1] {
		p := challenge()
		r, err := b.VerifySecondFactor(ctx, p.Ticket, mfa.KindRecovery, "", code, "ua", "ip")
		if err != nil || r.AccessToken == "" {
			t.Fatalf("fixture answer: %v", err)
		}
	}
	before, err := b.store.GetUser(ctx, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	prompts := []mfa.Prompt{challenge(), challenge()}
	code := enrolled.Codes[len(enrolled.Codes)-1]
	type response struct {
		index  int
		result LoginResult
		err    error
	}
	start := make(chan struct{})
	results := make(chan response, 2)
	keys := make([]context.Context, 2)
	for i, pod := range []*Service{a, b} {
		keys[i], err = WithActID(ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			<-start
			r, err := pod.VerifySecondFactor(keys[i], prompts[i].Ticket, mfa.KindRecovery, "", code, "ua", "ip")
			results <- response{i, r, err}
		}()
	}
	close(start)
	winner := -1
	for range 2 {
		r := <-results
		if r.err != nil {
			if !errors.Is(r.err, mfa.ErrFactorChanged) && !errors.Is(r.err, mfa.ErrExpiredChallenge) && !errors.Is(r.err, ErrInvalidCredentials) && !errors.Is(r.err, mfa.ErrBadCode) {
				t.Errorf("unexpected loser refusal: %v", r.err)
			}
			if r.result.AccessToken != "" || r.result.RefreshToken != "" {
				t.Error("loser opened a session")
			}
			continue
		}
		if winner >= 0 || r.result.AccessToken == "" || r.result.Replayed {
			t.Error("two winners or missing credential")
		}
		winner = r.index
	}
	if winner < 0 {
		t.Fatal("no winning act")
	}
	after, err := a.store.GetUser(ctx, u.ID)
	if err != nil || after.CredentialVersion != before.CredentialVersion+1 || after.ProtectionVersion != before.ProtectionVersion+1 {
		t.Fatal("missing or duplicate version bump")
	}
	r, err := []*Service{b, a}[winner].VerifySecondFactor(keys[winner], prompts[winner].Ticket, mfa.KindRecovery, "", code, "ua", "ip")
	if err != nil || !r.Replayed || r.AccessToken != "" || r.RefreshToken != "" {
		t.Fatal("cross-replica receipt failed")
	}
}

func TestMongoChallengePlatformDispatchFence(t *testing.T) {
	a, b, actor, _ := mongoChallengePods(t)
	ctx, err := WithActID(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	other, err := WithActID(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	var sends, books atomic.Int32
	entered, resume := make(chan struct{}, 1), make(chan struct{})
	op := WebhookDispatch("fixture-only", 1)
	work := DispatchWork{
		Check: func(tx context.Context) error {
			if !credentialtx.InTransaction(tx) {
				t.Error("admission outside transaction")
			}
			return nil
		},
		Send: func(send context.Context) DispatchPhase {
			if credentialtx.InTransaction(send) {
				t.Error("external call inside transaction")
			}
			if sends.Add(1) == 1 {
				entered <- struct{}{}
				<-resume
			}
			return DispatchComplete
		},
		Book: func(tx context.Context) error {
			if !credentialtx.InTransaction(tx) {
				t.Error("bookkeeping outside transaction")
			}
			books.Add(1)
			return nil
		},
	}
	audit := func(DispatchPhase) {}
	finished := make(chan error, 1)
	go func() {
		phase, replay, err := a.DispatchPlatform(ctx, actor, op, work, audit)
		if err == nil && (replay || phase != DispatchComplete) {
			err = errors.New("missing initial completion")
		}
		finished <- err
	}()
	select {
	case <-entered:
	case err = <-finished:
		t.Fatalf("no dispatch: %v", err)
	}
	phase, replay, err := b.DispatchPlatform(ctx, actor, op, work, audit)
	if err != nil || !replay || phase != DispatchAttempted {
		t.Errorf("duplicate id not fenced: %s, %v", phase, err)
	}
	if _, _, err = b.DispatchPlatform(other, actor, op, work, audit); !errors.Is(err, ErrDispatchHeld) {
		t.Errorf("target not fenced: %v", err)
	}
	close(resume)
	if err = <-finished; err != nil {
		t.Fatal(err)
	}
	phase, replay, err = b.DispatchPlatform(ctx, actor, op, work, audit)
	if err != nil || !replay || phase != DispatchComplete || sends.Load() != 1 || books.Load() != 1 {
		t.Fatalf("lost or duplicated dispatch: %s, %v", phase, err)
	}
}
