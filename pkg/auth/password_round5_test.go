package auth

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/identity"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
)

// lockOnRead locks an account through the store's own failure counter the
// first time the armed lookup reads it: a burst of wrong guesses landing
// right after a password proof read the row, while the proof is checked.
type lockOnRead struct {
	identity.Store
	email atomic.Pointer[string]
	id    atomic.Pointer[string]
}

func (w *lockOnRead) lock(ctx context.Context, id string) error {
	for i := 0; i < LockoutThreshold; i++ {
		if _, err := w.RecordFailedLogin(ctx, id, LockoutThreshold, time.Now().UTC().Add(LockoutDuration)); err != nil {
			return err
		}
	}
	return nil
}

func (w *lockOnRead) GetUserByEmail(ctx context.Context, email string) (identity.User, error) {
	u, err := w.Store.GetUserByEmail(ctx, email)
	if p := w.email.Load(); err == nil && p != nil && *p == identity.NormalizeEmail(email) && w.email.CompareAndSwap(p, nil) {
		if lerr := w.lock(ctx, u.ID); lerr != nil {
			return u, lerr
		}
	}
	return u, err
}

func (w *lockOnRead) GetUser(ctx context.Context, id string) (identity.User, error) {
	u, err := w.Store.GetUser(ctx, id)
	if p := w.id.Load(); err == nil && p != nil && *p == id && w.id.CompareAndSwap(p, nil) {
		if lerr := w.lock(ctx, u.ID); lerr != nil {
			return u, lerr
		}
	}
	return u, err
}

func proofTestSigner(t *testing.T) *JWTSigner {
	t.Helper()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	signer, err := NewJWTSigner(base64.RawStdEncoding.EncodeToString(key), 15*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	return signer
}

type proofStores struct {
	name     string
	users    identity.Store
	sessions SessionStore
	changes  EmailChangeStore
}

func proofStoreSets(t *testing.T) []proofStores {
	sets := []proofStores{{name: "memory", users: identity.NewMemoryStore(), sessions: NewMemorySessionStore(), changes: NewMemoryEmailChangeStore()}}
	if os.Getenv("ITERION_TEST_MONGO_URI") == "" {
		return sets
	}
	db := mongoDBForTest(t, "proof_claim")
	ctx := context.Background()
	users := identity.NewMongoStore(db)
	sessions := NewMongoSessionStore(db)
	changes := NewMongoEmailChangeStore(db)
	for _, ensure := range []func(context.Context) error{users.EnsureSchema, sessions.EnsureSchema, changes.EnsureSchema} {
		if err := ensure(ctx); err != nil {
			t.Fatal(err)
		}
	}
	return append(sets, proofStores{name: "mongo", users: users, sessions: sessions, changes: changes})
}

// A right password on an account a burst locked while the password was
// being checked is answered on every proof path exactly as a locked
// account is: 401 locked, after one computation at the configured cost and
// one at the legacy cost — never the pending account's 403, the address
// change's 400 or 409, a second hash, or the caller's session revoked —
// and the lock stands.
func TestARightPasswordLockedMeanwhileAnswersLockedOnEveryProofPath(t *testing.T) {
	for _, set := range proofStoreSets(t) {
		t.Run(set.name, func(t *testing.T) {
			ctx := context.Background()
			w := &lockOnRead{Store: set.users}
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
			reset := func() { mu.Lock(); costs = map[argonParams]int{}; mu.Unlock() }
			const pw, temp = "the-right-password-1", "the-temporary-pw-2"
			seq := 0
			register := func(prefix string) identity.User {
				seq++
				r, err := svc.Register(ctx, fmt.Sprintf("%s-%d@example.org", prefix, seq), pw, "", "", "ua", "ip")
				if err != nil {
					t.Fatal(err)
				}
				return r.User
			}
			pending := func(prefix string) identity.User {
				u := register(prefix)
				h, err := svc.HashPassword(ctx, u.ID, temp)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := svc.ResetPasswordByAdmin(ctx, u.ID, h); err != nil {
					t.Fatal(err)
				}
				return u
			}
			legacyCost := func() identity.User {
				u := register("legacy")
				h, err := hashPHC(pw, svc.passwords.legacy)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := set.users.PatchUser(ctx, u.ID, identity.UserPatch{PasswordHash: &h}); err != nil {
					t.Fatal(err)
				}
				return u
			}
			lockAtEmail := func(u identity.User) { e := identity.NormalizeEmail(u.Email); w.email.Store(&e) }
			lockAtID := func(u identity.User) { id := u.ID; w.id.Store(&id) }
			other := register("holder")

			type row struct {
				name string
				run  func() (identity.User, func(t *testing.T), error)
			}
			rows := []row{
				{"Login, pending account", func() (identity.User, func(*testing.T), error) {
					u := pending("pending")
					lockAtEmail(u)
					reset()
					_, err := svc.Login(ctx, u.Email, temp, "ua", "ip")
					return u, nil, err
				}},
				{"Login, legacy-cost hash", func() (identity.User, func(*testing.T), error) {
					u := legacyCost()
					lockAtEmail(u)
					reset()
					_, err := svc.Login(ctx, u.Email, pw, "ua", "ip")
					return u, func(t *testing.T) {
						got, err := set.users.GetUser(ctx, u.ID)
						if err != nil {
							t.Fatal(err)
						}
						if p, perr := parsePHC(got.PasswordHash); perr != nil || p.params != svc.passwords.legacy {
							t.Errorf("the stored hash was rewritten to %v (%v): want it left at the legacy cost", p.params, perr)
						}
					}, err
				}},
				{"RequestEmailChange, own address", func() (identity.User, func(*testing.T), error) {
					u := register("email")
					lockAtID(u)
					reset()
					_, err := svc.RequestEmailChange(ctx, u.ID, pw, u.Email)
					return u, nil, err
				}},
				{"RequestEmailChange, another account's address", func() (identity.User, func(*testing.T), error) {
					u := register("email")
					lockAtID(u)
					reset()
					_, err := svc.RequestEmailChange(ctx, u.ID, pw, other.Email)
					return u, nil, err
				}},
				{"RequestEmailChange, a fresh address", func() (identity.User, func(*testing.T), error) {
					u := register("email")
					lockAtID(u)
					reset()
					_, err := svc.RequestEmailChange(ctx, u.ID, pw, fmt.Sprintf("fresh-%d@example.org", seq))
					return u, func(t *testing.T) {
						if n, err := set.changes.DeleteByUser(ctx, u.ID); err != nil || n != 0 {
							t.Errorf("%d email changes pending (%v), want none", n, err)
						}
					}, err
				}},
				{"ChangePassword", func() (identity.User, func(*testing.T), error) {
					u := register("change")
					session, err := svc.Login(ctx, u.Email, pw, "ua", "ip")
					if err != nil {
						t.Fatal(err)
					}
					lockAtID(u)
					reset()
					_, err = svc.ChangePassword(ctx, u.ID, pw, "brand-new-password-3", "ua", "ip")
					return u, func(t *testing.T) {
						if _, rerr := svc.Refresh(ctx, session.RefreshToken, "ua", "ip"); rerr != nil {
							t.Errorf("the caller's session refreshes: %v, want it kept (nothing revoked)", rerr)
						}
					}, err
				}},
				{"ChangePasswordPending", func() (identity.User, func(*testing.T), error) {
					u := pending("rotation")
					lockAtEmail(u)
					reset()
					_, err := svc.ChangePasswordPending(ctx, u.Email, temp, "brand-new-password-4", "ua", "ip")
					return u, nil, err
				}},
			}
			want := map[argonParams]int{svc.passwords.params: 1, svc.passwords.legacy: 1}
			for _, r := range rows {
				t.Run(r.name, func(t *testing.T) {
					u, check, err := r.run()
					mu.Lock()
					got := costs
					mu.Unlock()
					if reason, _ := ReasonOf(err); !errors.Is(err, ErrInvalidCredentials) || reason != ReasonLocked {
						t.Errorf("a right password after the lock landed: %v, want 401 locked", err)
					}
					if fmt.Sprint(got) != fmt.Sprint(want) {
						t.Errorf("computations by cost %v, want %v: one configured and one legacy, as any refusal", got, want)
					}
					after, gerr := set.users.GetUser(ctx, u.ID)
					if gerr != nil {
						t.Fatal(gerr)
					}
					if !passwordProofLocked(time.Now(), after) {
						t.Errorf("the lock was cleared: %+v", after.LockedUntil)
					}
					if check != nil {
						check(t)
					}
				})
			}
		})
	}
}

// With the seal gate closed (the ring no longer matches the key pins),
// an armed hasher seals nothing: a new password is refused
// (ErrPasswordSealRefused), and a sign-in on a sealed hash at a lower cost
// rewrites nothing, even with the reseal gate open; the hash stays as it
// was and the sign-in proceeds.
func TestAClosedSealGateSealsNothing(t *testing.T) {
	ctx := context.Background()
	f := newRehashFixture(t)
	id := f.user.User.ID
	low, err := hashPHC(rehashPassword, argonParams{memoryKiB: 256, time: 1, threads: 1})
	if err != nil {
		t.Fatal(err)
	}
	sealedLow, err := SealPasswordHash(f.ring, id, low)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.Store.PatchUser(ctx, id, identity.UserPatch{PasswordHash: &sealedLow}); err != nil {
		t.Fatal(err)
	}
	svc := f.service(t, PasswordHashConfig{MemoryKiB: 512, Time: 2, Threads: 1}, f.ring, nil)
	svc.SetPasswordResealGate(func(context.Context) bool { return true })
	svc.SetPasswordSealGate(func() bool { return false })
	if h, err := svc.HashPassword(ctx, id, "a-new-password-5"); !errors.Is(err, ErrPasswordSealRefused) || h != "" {
		t.Fatalf("a new password under a closed seal gate: %q (%v), want ErrPasswordSealRefused", h, err)
	}
	if _, err := svc.Login(ctx, rehashEmail, rehashPassword, "ua", "ip"); err != nil {
		t.Fatalf("login: %v", err)
	}
	if got := f.stored(t); got != sealedLow {
		t.Fatalf("the stored hash became %q, want it left as it was", got)
	}
}

// Armed with the reseal gate closed, a sign-in on an unsealed hash below
// the configured cost rehashes it unsealed — and says so, not that it was
// sealed.
func TestAnUnsealedRehashUnderAClosedGateIsLoggedAsUnsealed(t *testing.T) {
	f := newRehashFixture(t)
	var logs bytes.Buffer
	svc := f.service(t, currentHashConfig, f.ring, iterlog.New(iterlog.LevelDebug, &logs))
	svc.SetPasswordResealGate(func(context.Context) bool { return false })
	if _, err := svc.Login(context.Background(), rehashEmail, rehashPassword, "ua", "ip"); err != nil {
		t.Fatalf("login: %v", err)
	}
	if after := f.stored(t); !IsUnsealedPasswordHash(after) {
		t.Fatalf("stored %.30q…, want it rehashed unsealed (the gate is closed)", after)
	}
	if strings.Contains(logs.String(), "sealed at this sign-in") || !strings.Contains(logs.String(), "still unsealed") {
		t.Fatalf("log %q, want the rehash said unsealed, never sealed", logs.String())
	}
}
