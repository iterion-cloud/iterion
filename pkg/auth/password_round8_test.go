package auth

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/identity"
)

// beforeStamp runs its armed interleaving once, right before the sign-in's
// stamp (the write carrying LastLoginAt) — after the proof's claim.
type beforeStamp struct {
	identity.Store
	armed atomic.Pointer[func(context.Context, string)]
}

func (w *beforeStamp) PatchUser(ctx context.Context, id string, p identity.UserPatch) (identity.User, error) {
	if p.LastLoginAt != nil {
		if f := w.armed.Swap(nil); f != nil {
			(*f)(ctx, id)
		}
	}
	return w.Store.PatchUser(ctx, id, p)
}

// The sign-in's stamp follows claimProof's rule: refused on the status,
// the row is read again — a live lock answers locked, a status alone
// answers disabled — and both after a refusal's work (one configured, one
// legacy computation), on both stores.
func TestAStampRefusedOnItsStatusReadsTheLockFirst(t *testing.T) {
	for _, set := range proofStoreSets(t) {
		t.Run(set.name, func(t *testing.T) {
			ctx := context.Background()
			w := &beforeStamp{Store: set.users}
			svc, err := NewService(Config{
				Store: w, Sessions: set.sessions, Signer: proofTestSigner(t), SignupMode: SignupOpen,
				RefreshTTL: time.Hour, Mailer: &captureMailer{}, PublicURL: "https://iterion.invalid", EmailChanges: set.changes,
			})
			if err != nil {
				t.Fatal(err)
			}
			var mu sync.Mutex
			costs := map[argonParams]int{}
			svc.passwords.onDerive = func(p argonParams) { mu.Lock(); costs[p]++; mu.Unlock() }
			want := fmt.Sprint(map[argonParams]int{svc.passwords.params: 1, svc.passwords.legacy: 1})
			const pw = "the-right-password-1"
			disable := func(ctx context.Context, id string) {
				disabled := identity.UserStatusDisabled
				if _, err := set.users.PatchUser(ctx, id, identity.UserPatch{Status: &disabled}); err != nil {
					t.Error(err)
				}
			}
			for i, tc := range []struct {
				name  string
				moved func(context.Context, string)
				is    func(error) bool
			}{
				{"disabled and locked before the stamp", func(ctx context.Context, id string) {
					for i := 0; i < LockoutThreshold; i++ {
						if _, err := set.users.RecordFailedLogin(ctx, id, LockoutThreshold, time.Now().UTC().Add(LockoutDuration)); err != nil {
							t.Error(err)
						}
					}
					disable(ctx, id)
				}, func(err error) bool {
					r, _ := ReasonOf(err)
					return errors.Is(err, ErrInvalidCredentials) && r == ReasonLocked
				}},
				{"disabled before the stamp", disable, func(err error) bool { return errors.Is(err, ErrAccountDisabled) }},
			} {
				t.Run(tc.name, func(t *testing.T) {
					r, err := svc.Register(ctx, fmt.Sprintf("stamp-%d@example.org", i), pw, "", "", "ua", "ip")
					if err != nil {
						t.Fatal(err)
					}
					moved := tc.moved
					w.armed.Store(&moved)
					mu.Lock()
					costs = map[argonParams]int{}
					mu.Unlock()
					_, err = svc.Login(ctx, r.User.Email, pw, "ua", "ip")
					mu.Lock()
					got := fmt.Sprint(costs)
					mu.Unlock()
					if !tc.is(err) {
						t.Errorf("answer %v", err)
					}
					if got != want {
						t.Errorf("computations by cost %s, want %s: a refusal's work", got, want)
					}
				})
			}
		})
	}
}

// The reseal gate is read at the write: in a cost rehash, after the
// rehash's computation, right before the key is chosen — not before the
// budget wait and the Argon2 run, which can take longer than the
// agreement's freshness.
func TestTheResealGateIsReadAfterTheRehash(t *testing.T) {
	ctx := context.Background()
	f := newRehashFixture(t)
	svc := f.service(t, PasswordHashConfig{MemoryKiB: 512, Time: 2, Threads: 1}, f.ring, nil)
	var mu sync.Mutex
	derived := 0
	svc.passwords.onDerive = func(argonParams) { mu.Lock(); derived++; mu.Unlock() }
	seenAtGate := -1
	svc.SetPasswordResealGate(func(context.Context) bool {
		mu.Lock()
		if seenAtGate == -1 {
			seenAtGate = derived
		}
		mu.Unlock()
		return true
	})
	if _, err := svc.Login(ctx, rehashEmail, rehashPassword, "ua", "ip"); err != nil {
		t.Fatalf("login: %v", err)
	}
	if seenAtGate < 2 {
		t.Fatalf("the gate was read after %d computations, want it after the verification and the rehash (2)", seenAtGate)
	}
}
