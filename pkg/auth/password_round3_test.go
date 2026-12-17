package auth

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/identity"
)

// ctxHonouringStore answers a write on an ended context with its error,
// as the Mongo driver does: a write on the request's context is lost when
// the client hangs up.
type ctxHonouringStore struct{ *loginHookStore }

func (s ctxHonouringStore) RecordFailedLogin(ctx context.Context, id string, threshold int, lockUntil time.Time) (identity.User, error) {
	if err := ctx.Err(); err != nil {
		return identity.User{}, err
	}
	return s.loginHookStore.RecordFailedLogin(ctx, id, threshold, lockUntil)
}

// A client that hangs up while its wrong password is being compared — when
// a right answer would have arrived — still has the failure counted: the
// count is written as soon as the comparison failed, on a context detached
// from the request's. The account locks at the threshold.
func TestAFailedProofCountsWhenTheClientHangsUp(t *testing.T) {
	for _, path := range []string{"login", "password change"} {
		t.Run(path, func(t *testing.T) {
			f := newRehashFixture(t)
			// The fixture's services read f.store; the count goes through a
			// store that refuses an ended context.
			base := f.store
			svc, err := NewService(Config{
				Store: ctxHonouringStore{base}, Sessions: f.sessions, Signer: f.signer, SignupMode: SignupOpen,
				RefreshTTL: time.Hour, PasswordHash: currentHashConfig, PasswordSealer: f.ring,
			})
			if err != nil {
				t.Fatal(err)
			}
			id := f.user.User.ID
			for i := 0; i < LockoutThreshold; i++ {
				ctx, hangUp := context.WithCancel(context.Background())
				first := true
				svc.passwords.onDerive = func(argonParams) {
					if first {
						first = false
						hangUp()
					}
				}
				if path == "login" {
					_, err = svc.Login(ctx, rehashEmail, "a-wrong-guess", "ua", "ip")
				} else {
					_, err = svc.ChangePassword(ctx, id, "a-wrong-guess", "a-new-password-9", "ua", "ip")
				}
				hangUp()
				if err == nil {
					t.Fatalf("guess %d was accepted", i)
				}
			}
			u, err := base.Store.GetUser(context.Background(), id)
			if err != nil {
				t.Fatal(err)
			}
			if u.FailedLogins < LockoutThreshold || !passwordProofLocked(time.Now(), u) {
				t.Fatalf("after %d wrong guesses whose client hung up: FailedLogins %d, locked %v; want the account locked", LockoutThreshold, u.FailedLogins, passwordProofLocked(time.Now(), u))
			}
		})
	}
}

// Concurrent wrong guesses all count: the store increments atomically,
// whatever count each guess read.
func TestConcurrentWrongGuessesAllCount(t *testing.T) {
	ctx := context.Background()
	f := newRehashFixture(t)
	svc := f.service(t, currentHashConfig, f.ring, nil)
	const n = LockoutThreshold - 1
	// Every guess reads the account before any counts: a counter written
	// from the row each read would land n times on the same value.
	var arrived sync.WaitGroup
	arrived.Add(n)
	f.store.onGetByEmail = func() {
		arrived.Done()
		arrived.Wait()
	}
	errs := make(chan error, n)
	for range n {
		go func() {
			_, err := svc.Login(ctx, rehashEmail, "a-wrong-guess", "ua", "ip")
			errs <- err
		}()
	}
	for range n {
		if err := <-errs; !errors.Is(err, ErrInvalidCredentials) {
			t.Fatalf("a concurrent wrong guess: %v", err)
		}
	}
	u, err := f.store.Store.GetUser(ctx, f.user.User.ID)
	if err != nil {
		t.Fatal(err)
	}
	if u.FailedLogins != n {
		t.Fatalf("after %d concurrent wrong guesses: FailedLogins %d, want %d", n, u.FailedLogins, n)
	}
}

// The forced rotation's temporary password is a password proof like any
// other: wrong ones feed the lockout, and a locked account is refused even
// the right one.
func TestForcedRotationCountsTowardTheLockout(t *testing.T) {
	ctx := context.Background()
	f := newRehashFixture(t)
	svc := f.service(t, currentHashConfig, f.ring, nil)
	u, _, err := svc.CreateUserAndPersonalTeam(ctx, "pending@example.org", "Pending", "temporary-password-1", false, identity.UserStatusPendingPasswordChange)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < LockoutThreshold; i++ {
		if _, err := svc.ChangePasswordPending(ctx, "pending@example.org", "a-wrong-guess", "the-new-password-8", "ua", "ip"); !errors.Is(err, ErrInvalidCredentials) {
			t.Fatalf("guess %d: %v, want a refusal", i, err)
		}
	}
	after, err := f.store.Store.GetUser(ctx, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.FailedLogins != LockoutThreshold || !passwordProofLocked(time.Now(), after) {
		t.Fatalf("after %d wrong temporary passwords: FailedLogins %d, locked %v; want locked", LockoutThreshold, after.FailedLogins, passwordProofLocked(time.Now(), after))
	}
	_, err = svc.ChangePasswordPending(ctx, "pending@example.org", "temporary-password-1", "the-new-password-8", "ua", "ip")
	if r, _ := ReasonOf(err); r != ReasonLocked {
		t.Fatalf("the right temporary password on a locked account: %v, want refused as locked", err)
	}
}

// A sign-in seals a behind hash again at its own cost only while the
// reseal gate holds (the servers agree on the current key); otherwise it
// leaves the hash as it is, and signs in.
func TestReSealWaitsForTheKeyAgreement(t *testing.T) {
	ctx := context.Background()
	f := newRehashFixture(t)
	svc := f.service(t, legacyHashConfig, f.ring, nil) // same cost: only the seal is behind
	var agreed atomic.Bool
	svc.SetPasswordResealGate(func(context.Context) bool { return agreed.Load() })
	before := f.stored(t)
	if _, err := svc.Login(ctx, rehashEmail, rehashPassword, "ua", "ip"); err != nil {
		t.Fatalf("login while the servers disagree: %v", err)
	}
	if f.stored(t) != before {
		t.Fatal("a hash was sealed again while the servers disagree on the key")
	}
	agreed.Store(true)
	if _, err := svc.Login(ctx, rehashEmail, rehashPassword, "ua", "ip"); err != nil {
		t.Fatal(err)
	}
	if got := f.stored(t); !strings.HasPrefix(got, "$iterion-sealed$v=1$k1$") {
		t.Fatalf("once the servers agree the login left %q, want it sealed", got)
	}
}

// A stamp refused because the hash moved, whose re-verification against
// the new value fails its comparison and then meets a busy budget, answers
// the moved credential (credential_replaced) — the answer stillProven
// gives — not busy: the mismatch is known.
func TestStampRetryMismatchUnderABusyBudgetIsACredentialReplaced(t *testing.T) {
	ctx := context.Background()
	f := newRehashFixture(t)
	cost := currentHashConfig
	cost.BudgetKiB, cost.Wait = MinPasswordHashBudgetKiB, 10*time.Millisecond
	svc := f.service(t, cost, f.ring, nil)
	// A first login rehashes the legacy hash: the next one rewrites nothing.
	if _, err := svc.Login(ctx, rehashEmail, rehashPassword, "ua", "ip"); err != nil {
		t.Fatal(err)
	}
	id := f.user.User.ID
	g := &complementHog{}
	var once sync.Once
	f.store.beforePatch = func(pid string, p identity.UserPatch) {
		if pid != id || p.LastLoginAt == nil {
			return
		}
		once.Do(func() {
			moved, err := svc.HashPassword(ctx, id, "another-password-7")
			if err != nil {
				t.Errorf("hash: %v", err)
				return
			}
			if _, err := f.store.Store.PatchUser(ctx, id, identity.UserPatch{PasswordHash: &moved}); err != nil {
				t.Errorf("move: %v", err)
			}
			g.install(svc.passwords) // the retry's comparison fills the budget
		})
	}
	_, err := svc.Login(ctx, rehashEmail, rehashPassword, "ua", "ip")
	g.release()
	if r, _ := ReasonOf(err); !errors.Is(err, ErrInvalidCredentials) || r != ReasonCredentialReplaced {
		t.Fatalf("a stamp retry whose re-verification mismatched under a busy budget: %v, want credential_replaced", err)
	}
}
