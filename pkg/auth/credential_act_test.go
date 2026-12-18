package auth

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
	"github.com/iterion-cloud/iterion/pkg/secrets"
)

func testActs(t *testing.T) (context.Context, *CredentialActs) {
	t.Helper()
	ring, err := secrets.NewKeyRingSealer(testKeyRing(t, "active"), "active")
	if err != nil {
		t.Fatal(err)
	}
	ctx, err := WithActID(t.Context(), "")
	if err != nil || len(ActID(ctx)) != 32 {
		t.Fatal("act id")
	}
	return ctx, NewMemoryCredentialActs(credentialtx.NewMemory(), ring, time.Second, time.Hour)
}

type testHistory struct {
	actHistory
	localOnly, failRead bool
}

func (h *testHistory) lookup(ctx context.Context, id string, majority bool) (actRecord, bool, error) {
	if h.failRead {
		return actRecord{}, false, errors.New("read unavailable")
	}
	if majority && h.localOnly {
		return actRecord{}, false, nil
	}
	return h.actHistory.lookup(ctx, id, majority)
}

func exerciseAct(ctx context.Context, a *CredentialActs, b actBinding, write func(context.Context) error) (bool, error) {
	return a.run(ctx, func(context.Context) (actBinding, prepareAct, error) {
		return b, func(context.Context) (func(context.Context) error, error) { return write, nil }, nil
	})
}

func TestMemoryReceiptLookupRespectsActDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, acts := testActs(t)
		locked := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			done <- acts.runner.Run(ctx, func(context.Context) error {
				close(locked)
				time.Sleep(10 * acts.timeout)
				return nil
			})
		}()
		<-locked
		start := time.Now()
		binding := actBinding{actor: "subject", target: "subject", kind: "update"}
		_, err := exerciseAct(ctx, acts, binding, func(context.Context) error {
			t.Fatal("a timed-out receipt lookup admitted a write")
			return nil
		})
		elapsed := time.Since(start)
		if waitErr := <-done; waitErr != nil {
			t.Fatal(waitErr)
		}
		if !errors.Is(err, ErrCredentialNotDurable) || elapsed != acts.timeout {
			t.Fatalf("expected an inconclusive receipt at the act deadline, elapsed=%v err=%v", elapsed, err)
		}
	})
}

func TestActBindingAndDurability(t *testing.T) {
	ctx, a := testActs(t)
	h := &testHistory{actHistory: a.history}
	a.history = h
	binding := actBinding{actor: "admin", target: "M", kind: "reset", inputs: []string{"ab", "c"}}
	count := 0
	apply := func(context.Context) error { count++; return nil }
	if prior, err := exerciseAct(ctx, a, binding, apply); err != nil || prior {
		t.Fatal("new act refused")
	}
	for _, local := range []bool{true, false} {
		h.localOnly = local
		for _, tc := range []struct {
			name string
			b    actBinding
		}{
			{"W2604", actBinding{actor: "admin", target: "M", kind: "erase", inputs: binding.inputs}},
			{"W2903", actBinding{actor: "admin", target: "N", kind: "reset", inputs: binding.inputs}},
			{"actor", actBinding{actor: "other", target: "M", kind: "reset", inputs: binding.inputs}},
			{"fields", actBinding{actor: "admin", target: "M", kind: "reset", inputs: []string{"a", "bc"}}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if prior, err := exerciseAct(ctx, a, tc.b, apply); prior || !errors.Is(err, ErrIdempotencyKeyMismatch) {
					t.Fatal("accepted id for different act")
				}
			})
		}
		prior, err := exerciseAct(ctx, a, binding, apply)
		if prior == local || (local && !errors.Is(err, ErrCredentialNotDurable)) || (!local && err != nil) {
			t.Fatal("wrong outcome for original request")
		}
	}
	h.failRead = true
	if _, err := exerciseAct(ctx, a, binding, apply); !errors.Is(err, ErrCredentialNotDurable) {
		t.Fatal("inconclusive read treated as absence")
	}
	h.failRead = false
	other, err := secrets.NewKeyRingSealer(testKeyRing(t, "rotated"), "rotated")
	if err != nil {
		t.Fatal(err)
	}
	a.ring = other
	if _, err = exerciseAct(ctx, a, binding, apply); !errors.Is(err, ErrIdempotencyKeyMismatch) {
		t.Fatal("retired key accepted")
	}
	if count != 1 {
		t.Fatal("replayed act executed")
	}
}

func TestActIDAndDocumentBoundaries(t *testing.T) {
	ctx, _ := testActs(t)
	first, err := DocumentActID(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	again, err := DocumentActID(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	next, err := DocumentActID(ctx, 1)
	if err != nil || ActID(first) != ActID(again) || ActID(first) == ActID(next) || ActID(first) == ActID(ctx) {
		t.Fatal("unstable or colliding document ids")
	}
	for _, bad := range []string{"0", ActID(ctx) + "0", ActID(ctx)[:31] + "x"} {
		if _, err := WithActID(ctx, bad); !errors.Is(err, ErrIdempotencyKeyMismatch) {
			t.Fatal("malformed key accepted")
		}
	}
}

func TestConcurrentDuplicateIDRollsBack(t *testing.T) {
	ctx, a := testActs(t)
	b := actBinding{actor: "owner", target: "owner", kind: "enroll"}
	coord := a.runner.(*credentialtx.Memory)
	store := identity.NewMemoryStoreWithCoordinator(coord)
	if _, err := store.CreateUser(ctx, identity.User{ID: "owner", Email: "a@example.org", Status: identity.UserStatusActive}); err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{}, 2)
	proceed := make(chan struct{})
	results := make(chan error, 2)
	var committed atomic.Int32
	for range 2 {
		go func() {
			replayed, err := a.run(ctx, func(context.Context) (actBinding, prepareAct, error) {
				return b, func(context.Context) (func(context.Context) error, error) {
					entered <- struct{}{}
					<-proceed
					return func(tx context.Context) error {
						status := identity.UserStatusActive
						_, err := store.PatchUser(tx, "owner", identity.UserPatch{Status: &status})
						return err
					}, nil
				}, nil
			})
			if !replayed && err == nil {
				committed.Add(1)
			}
			results <- err
		}()
	}
	<-entered
	<-entered
	close(proceed)
	for range 2 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	u, err := store.GetUser(ctx, "owner")
	if err != nil || u.StandingStamp != 1 || committed.Load() != 1 {
		t.Fatal("conflicting write escaped rollback")
	}
}

func TestW2803RetryVerifiesReplacement(t *testing.T) {
	ctx, a := testActs(t)
	store := identity.NewMemoryStore()
	svc := &Service{store: store, passwords: newTestHasher(t, PasswordHasherOptions{})}
	pw := "synthetic-replacement-01"
	stored, err := svc.passwords.Hash(ctx, "M", pw)
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.CreateUser(ctx, identity.User{ID: "M", Email: "m@example.org", PasswordHash: stored, Status: identity.UserStatusActive})
	if err != nil {
		t.Fatal(err)
	}
	binding := actBinding{actor: "M", target: "M", kind: "rotate"}
	if _, err = exerciseAct(ctx, a, binding, func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		pw    string
		match bool
	}{{"synthetic-different-02", false}, {pw, true}} {
		binding.recheck = svc.verifyReplacement("M", test.pw)
		replayed, err := exerciseAct(ctx, a, binding, nil)
		if replayed != test.match || (!test.match && !errors.Is(err, ErrIdempotencyKeyMismatch)) || (test.match && err != nil) {
			t.Fatal("password was not checked on retry")
		}
	}
}
