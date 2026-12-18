package auth

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/identity"
)

// lockMeanwhile locks the account by LockoutThreshold failures recorded
// through the store, as a burst of wrong guesses does while a right one is
// being checked.
func lockMeanwhile(t *testing.T, st identity.Store, id string) {
	t.Helper()
	for i := 0; i < LockoutThreshold; i++ {
		if _, err := st.RecordFailedLogin(context.Background(), id, LockoutThreshold, time.Now().Add(LockoutDuration)); err != nil {
			t.Errorf("record a failure: %v", err)
		}
	}
}

// A right password whose account a burst of wrong guesses locked while it
// was being checked — the row read before the lock, the stamp after it —
// answers locked, and the lock stands: the stamp's precondition refuses a
// row locked at its instant. The same holds right after an expired lock
// with a high counter (the steady state of an attack). The refusal costs
// what a refusal costs: the verification and its complement.
func TestARightPasswordDoesNotClearALockLandedMeanwhile(t *testing.T) {
	for _, tc := range []struct {
		name string
		pre  func(t *testing.T, st identity.Store, id string)
	}{
		{name: "a fresh account"},
		{name: "a lock just expired, counter high", pre: func(t *testing.T, st identity.Store, id string) {
			past := time.Now().Add(-time.Second)
			if _, err := st.PatchUser(context.Background(), id, identity.UserPatch{Lockout: &identity.UserLockout{FailedLogins: 50, LockedUntil: &past}}); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f := newRehashFixture(t)
			// The stored cost is configured and sealing unarmed: the login
			// rewrites nothing, so the computations are the refusal's alone.
			svc := f.unarmedService(t, legacyHashConfig, f.ring, nil)
			id := f.user.User.ID
			if tc.pre != nil {
				tc.pre(t, f.store.Store, id)
			}
			var once sync.Once
			f.store.beforePatch = func(pid string, p identity.UserPatch) {
				if pid == id && p.LastLoginAt != nil {
					once.Do(func() { lockMeanwhile(t, f.store.Store, id) })
				}
			}
			costs := map[argonParams]int{}
			svc.passwords.onDerive = func(p argonParams) { costs[p]++ }
			res, err := svc.Login(ctx, rehashEmail, rehashPassword, "ua", "ip")
			if r, _ := ReasonOf(err); !errors.Is(err, ErrInvalidCredentials) || r != ReasonLocked || res.AccessToken != "" {
				t.Fatalf("the right password after the lock landed: %v (token %q), want refused as locked", err, res.AccessToken)
			}
			u, gerr := f.store.Store.GetUser(ctx, id)
			if gerr != nil {
				t.Fatal(gerr)
			}
			if !passwordProofLocked(time.Now(), u) || u.FailedLogins < LockoutThreshold || u.LastLoginAt != nil {
				t.Fatalf("after the right guess: locked %v, FailedLogins %d, last login %v; want the lock standing and no login", passwordProofLocked(time.Now(), u), u.FailedLogins, u.LastLoginAt)
			}
			if len(costs) != 2 || costs[svc.passwords.params] != 1 || costs[svc.passwords.legacy] != 1 {
				t.Fatalf("computations by cost %v, want the verification and its complement, as any refusal", costs)
			}
		})
	}
}

// A burst of concurrent guesses, every one reading the account before any
// counts, the right one among them: the account ends locked, whatever the
// order the guesses land in.
func TestABurstOfGuessesEndsLocked(t *testing.T) {
	ctx := context.Background()
	f := newRehashFixture(t)
	svc := f.unarmedService(t, legacyHashConfig, f.ring, nil)
	const n = 24
	var arrived sync.WaitGroup
	arrived.Add(n)
	f.store.onGetByEmail = func() {
		arrived.Done()
		arrived.Wait()
	}
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			pw := "a-wrong-guess"
			if i == n-1 {
				pw = rehashPassword
			}
			_, _ = svc.Login(ctx, rehashEmail, pw, "ua", "ip")
		}()
	}
	wg.Wait()
	u, err := f.store.Store.GetUser(ctx, f.user.User.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !passwordProofLocked(time.Now(), u) {
		t.Fatalf("after a burst of %d guesses: FailedLogins %d, locked false; want locked", n, u.FailedLogins)
	}
}

// A password change and a forced rotation whose account a burst locked
// while the proof was being checked do not commit, and leave the lock.
func TestACredentialChangeDoesNotClearALockLandedMeanwhile(t *testing.T) {
	for _, path := range []string{"password change", "forced rotation"} {
		t.Run(path, func(t *testing.T) {
			ctx := context.Background()
			f := newRehashFixture(t)
			svc := f.service(t, currentHashConfig, f.ring, nil)
			id, current, call := f.user.User.ID, rehashPassword, 2
			if path == "forced rotation" {
				u, _, err := svc.CreateUserAndPersonalTeam(ctx, "pending@example.org", "Pending", "temporary-password-1", false, identity.UserStatusPendingPasswordChange)
				if err != nil {
					t.Fatal(err)
				}
				id, current, call = u.ID, "temporary-password-1", 1
			}
			// The commit re-reads the account under its claim: the lock lands
			// just before.
			f.store.beforeGetUser = func(uid string, n int) {
				if uid == id && n == call {
					lockMeanwhile(t, f.store.Store, id)
				}
			}
			var err error
			if path == "password change" {
				_, err = svc.ChangePassword(ctx, id, current, "the-new-password-8", "ua", "ip")
			} else {
				_, err = svc.ChangePasswordPending(ctx, "pending@example.org", current, "the-new-password-8", "ua", "ip")
			}
			if r, _ := ReasonOf(err); !errors.Is(err, ErrInvalidCredentials) || r != ReasonLocked {
				t.Fatalf("a change after the lock landed: %v, want refused as locked", err)
			}
			u, gerr := f.store.Store.GetUser(ctx, id)
			if gerr != nil {
				t.Fatal(gerr)
			}
			if !passwordProofLocked(time.Now(), u) {
				t.Fatal("the refused change cleared the lock")
			}
			if ok, _, _ := svc.VerifyPassword(ctx, id, "the-new-password-8", u.PasswordHash); ok {
				t.Fatal("the refused change committed the new password")
			}
		})
	}
}

// An address change whose account a burst locked while its password proof
// was being checked records nothing and sends nothing: the account is read
// again before the change is put.
func TestAnEmailChangeDoesNotOutliveALockLandedMeanwhile(t *testing.T) {
	var hook *loginHookStore
	f := newEmailChangeFixture(t, func(c *Config) {
		hook = &loginHookStore{Store: c.Store}
		c.Store = hook
	})
	hook.beforeGetUser = func(id string, n int) {
		if id == "u1" && n == 2 {
			lockMeanwhile(t, hook.Store, "u1")
		}
	}
	_, err := f.svc.RequestEmailChange(context.Background(), "u1", emailChangeTestPassword, "new@example.org")
	if r, _ := ReasonOf(err); !errors.Is(err, ErrInvalidCredentials) || r != ReasonLocked {
		t.Fatalf("an address change after the lock landed: %v, want refused as locked", err)
	}
	if msgs := f.sentTo("new@example.org"); len(msgs) != 0 {
		t.Fatal("the refused change sent its confirmation")
	}
	_, releaseView, viewErr := f.changes.view(context.Background())
	checkRecord(t, viewErr)
	recorded := len(f.changes.byID)
	releaseView()
	if recorded != 0 {
		t.Fatal("the refused change was recorded")
	}
}

// One rewrite rule. A sealed hash is never replaced by an unsealed one: an
// unarmed pod (after the step, before its poll) leaves a sealed hash at a
// lower cost as it is. With the agreement gate closed, a cost rehash of a
// sealed hash is sealed under the key that opened it — never the current
// key the servers do not agree on — and an unsealed hash is rehashed
// unsealed.
func TestTheRewriteRule(t *testing.T) {
	ctx := context.Background()
	material := testKeyRing(t, "k1", "k2")
	underK1, underK2 := sealerOver(t, material, "k1"), sealerOver(t, material, "k2")
	low := argonParams{memoryKiB: 256, time: 1, threads: 1}
	high := PasswordHashConfig{MemoryKiB: 512, Time: 2, Threads: 1}
	lowPHC, err := hashPHC(rehashPassword, low)
	if err != nil {
		t.Fatal(err)
	}
	sealedLow := func(t *testing.T, id string) string {
		h, err := SealPasswordHash(underK1, id, lowPHC)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	for _, tc := range []struct {
		name   string
		stored func(t *testing.T, id string) string
		armed  bool
		gate   bool
		check  func(t *testing.T, before, after string, id string)
	}{
		{
			name:   "an unarmed pod leaves a sealed hash sealed",
			stored: sealedLow,
			gate:   true,
			check: func(t *testing.T, before, after, _ string) {
				if after != before {
					t.Fatalf("the sealed hash became %q, want it left as it is", after)
				}
			},
		},
		{
			name:   "gate closed: a sealed hash is rehashed under the key that opened it",
			stored: sealedLow,
			armed:  true,
			check: func(t *testing.T, _, after, id string) {
				o, err := OpenSealedPasswordHash(underK2, id, after)
				if err != nil || o.Named != "k1" || o.OpenedBy != "k1" || !strings.HasPrefix(o.PHC, "$argon2id$v=19$m=512,t=2,p=1$") {
					t.Fatalf("after = %+v (%v), want the configured cost sealed under k1, not the current k2", o, err)
				}
			},
		},
		{
			name:   "gate closed: an unsealed hash is rehashed unsealed",
			stored: func(*testing.T, string) string { return lowPHC },
			armed:  true,
			check: func(t *testing.T, _, after, _ string) {
				if !strings.HasPrefix(after, "$argon2id$v=19$m=512,t=2,p=1$") {
					t.Fatalf("after = %q, want the configured cost, unsealed", after)
				}
			},
		},
		{
			name:   "gate open, armed: sealed under the current key",
			stored: sealedLow,
			armed:  true,
			gate:   true,
			check: func(t *testing.T, _, after, id string) {
				o, err := OpenSealedPasswordHash(underK2, id, after)
				if err != nil || o.Named != "k2" || !strings.HasPrefix(o.PHC, "$argon2id$v=19$m=512,t=2,p=1$") {
					t.Fatalf("after = %+v (%v), want the configured cost under k2", o, err)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRehashFixture(t)
			id := f.user.User.ID
			before := tc.stored(t, id)
			if _, err := f.store.Store.PatchUser(ctx, id, identity.UserPatch{PasswordHash: &before}); err != nil {
				t.Fatal(err)
			}
			svc := f.unarmedService(t, high, underK2, nil)
			if tc.armed {
				if err := svc.ArmPasswordSealing(); err != nil {
					t.Fatal(err)
				}
			}
			gate := tc.gate
			svc.SetPasswordResealGate(func(context.Context) bool { return gate })
			if _, err := svc.Login(ctx, rehashEmail, rehashPassword, "ua", "ip"); err != nil {
				t.Fatalf("login: %v", err)
			}
			tc.check(t, before, f.stored(t), id)
		})
	}
}
