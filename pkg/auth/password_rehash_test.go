package auth

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/identity"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/secrets"
)

// legacyHashConfig is the cost before the RFC 9106 defaults (t=2, one
// lane), at the cheap memory the tests use.
var legacyHashConfig = PasswordHashConfig{MemoryKiB: 256, Time: 2, Threads: 1}

// currentHashConfig is the cost the rehashing services are configured with.
var currentHashConfig = PasswordHashConfig{MemoryKiB: 256, Time: 3, Threads: 1}

// loginHookStore runs hooks around the identity reads and writes a password
// login makes, so a test interleaves two logins, or a credential change and
// a login, deterministically.
type loginHookStore struct {
	identity.Store
	onGetByEmail func()
	// beforePatch runs before each PatchUser reaches the store.
	beforePatch func(id string, p identity.UserPatch)
	// beforeGetUser runs before each GetUser reaches the store, with the
	// call's rank for that id (1 for the first).
	beforeGetUser func(id string, call int)

	getUsers map[string]int

	mu       sync.Mutex
	rewrites int
}

func (s *loginHookStore) GetUserByEmail(ctx context.Context, email string) (identity.User, error) {
	if s.onGetByEmail != nil {
		s.onGetByEmail()
	}
	return s.Store.GetUserByEmail(ctx, email)
}

func (s *loginHookStore) GetUser(ctx context.Context, id string) (identity.User, error) {
	if s.beforeGetUser != nil {
		s.mu.Lock()
		if s.getUsers == nil {
			s.getUsers = map[string]int{}
		}
		s.getUsers[id]++
		call := s.getUsers[id]
		s.mu.Unlock()
		s.beforeGetUser(id, call)
	}
	return s.Store.GetUser(ctx, id)
}

func (s *loginHookStore) PatchUser(ctx context.Context, id string, p identity.UserPatch) (identity.User, error) {
	if s.beforePatch != nil {
		s.beforePatch(id, p)
	}
	u, err := s.Store.PatchUser(ctx, id, p)
	if err == nil && p.PasswordHash != nil && p.LastLoginAt != nil {
		s.mu.Lock()
		s.rewrites++
		s.mu.Unlock()
	}
	return u, err
}

func (s *loginHookStore) loginRewrites() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rewrites
}

// rehashFixture is one account registered under the legacy cost, unsealed,
// and services over the same stores configured with the current cost and a
// key ring.
type rehashFixture struct {
	store    *loginHookStore
	sessions *MemorySessionStore
	signer   *JWTSigner
	ring     secrets.KeyedSealer
	mailer   *captureMailer
	user     LoginResult
}

const rehashEmail, rehashPassword = "rehash@example.org", "the-same-password-1"

func newRehashFixture(t *testing.T) *rehashFixture {
	t.Helper()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	signer, err := NewJWTSigner(base64.RawStdEncoding.EncodeToString(key), 15*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	f := &rehashFixture{
		store:    &loginHookStore{Store: identity.NewMemoryStore()},
		sessions: NewMemorySessionStore(),
		signer:   signer,
		ring:     sealerOver(t, testKeyRing(t, "k1"), "k1"),
		mailer:   &captureMailer{},
	}
	legacy := f.service(t, legacyHashConfig, nil, nil)
	if f.user, err = legacy.Register(context.Background(), rehashEmail, rehashPassword, "", "", "ua", "ip"); err != nil {
		t.Fatalf("register: %v", err)
	}
	if stored := f.stored(t); !strings.HasPrefix(stored, "$argon2id$v=19$m=256,t=2,p=1$") {
		t.Fatalf("the legacy account holds %q, want an unsealed t=2 hash", stored)
	}
	return f
}

// service is a service over the fixture's stores; with a ring it is armed:
// it seals what it writes.
func (f *rehashFixture) service(t *testing.T, cost PasswordHashConfig, ring secrets.KeyedSealer, logger *iterlog.Logger) *Service {
	t.Helper()
	svc := f.unarmedService(t, cost, ring, logger)
	if ring != nil {
		if err := svc.ArmPasswordSealing(); err != nil {
			t.Fatal(err)
		}
	}
	return svc
}

// unarmedService is a service over the fixture's stores that holds ring
// but has not armed sealing: it writes unsealed hashes.
func (f *rehashFixture) unarmedService(t *testing.T, cost PasswordHashConfig, ring secrets.KeyedSealer, logger *iterlog.Logger) *Service {
	t.Helper()
	svc, err := NewService(Config{
		Store: f.store, Sessions: f.sessions, Signer: f.signer, SignupMode: SignupOpen,
		RefreshTTL: time.Hour, Mailer: f.mailer, PasswordHash: cost, PasswordSealer: ring, Logger: logger,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	return svc
}

func (f *rehashFixture) stored(t *testing.T) string {
	t.Helper()
	u, err := f.store.Store.GetUserByEmail(context.Background(), rehashEmail)
	if err != nil {
		t.Fatal(err)
	}
	return u.PasswordHash
}

// A sign-in on a hash written under an older cost and unsealed stores the
// password as the service writes it today — sealed, the configured cost —
// in the login's own stamp: no session of the account ends, no mail goes
// out, and the password keeps signing in.
func TestLoginRehashesALegacyHashTransparently(t *testing.T) {
	ctx := context.Background()
	f := newRehashFixture(t)
	svc := f.service(t, currentHashConfig, f.ring, nil)

	if _, err := svc.Login(ctx, rehashEmail, rehashPassword, "ua", "ip"); err != nil {
		t.Fatalf("login: %v", err)
	}
	stored := f.stored(t)
	if !strings.HasPrefix(stored, "$iterion-sealed$v=1$k1$") {
		t.Fatalf("after the login the account holds %q, want it sealed under k1", stored)
	}
	_, inner, _, err := openSealedPasswordHash(f.ring, f.user.User.ID, stored)
	if err != nil || !strings.HasPrefix(inner, "$argon2id$v=19$m=256,t=3,p=1$") {
		t.Fatalf("the sealed hash holds %q (%v), want the configured cost", inner, err)
	}
	if f.store.loginRewrites() != 1 {
		t.Fatalf("%d login stamps rewrote the hash, want 1", f.store.loginRewrites())
	}
	// The session the registration opened still refreshes: a rehash is no
	// credential change.
	if _, err := svc.Refresh(ctx, f.user.RefreshToken, "ua", "ip"); err != nil {
		t.Fatalf("the account's session after the rehash: %v", err)
	}
	if len(f.mailer.sent) != 0 {
		t.Fatalf("the rehash sent %d mails, want none", len(f.mailer.sent))
	}
	if _, err := svc.Login(ctx, rehashEmail, rehashPassword, "ua", "ip"); err != nil {
		t.Fatalf("login on the rehashed hash: %v", err)
	}
	if f.store.loginRewrites() != 1 || f.stored(t) != stored {
		t.Fatal("a login on a current hash rewrote it")
	}
}

// Two replicas sign the same account in at once, both on the legacy hash:
// both read it before either stamps. Exactly one stamp rewrites the hash;
// the other is refused by the moved hash, verifies the same password
// against the new value and stamps under it. Both sign in.
func TestConcurrentLoginsOnALegacyHashRewriteItOnce(t *testing.T) {
	ctx := context.Background()
	f := newRehashFixture(t)
	a := f.service(t, currentHashConfig, f.ring, nil)
	b := f.service(t, currentHashConfig, f.ring, nil)

	var arrived sync.WaitGroup
	arrived.Add(2)
	f.store.onGetByEmail = func() {
		arrived.Done()
		arrived.Wait()
	}
	errs := make(chan error, 2)
	for _, svc := range []*Service{a, b} {
		go func() {
			_, err := svc.Login(ctx, rehashEmail, rehashPassword, "ua", "ip")
			errs <- err
		}()
	}
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatalf("a concurrent login failed: %v", err)
		}
	}
	if n := f.store.loginRewrites(); n != 1 {
		t.Fatalf("%d login stamps rewrote the hash, want exactly 1", n)
	}
	if stored := f.stored(t); !strings.HasPrefix(stored, "$iterion-sealed$v=1$k1$") {
		t.Fatalf("the account holds %q, want it sealed", stored)
	}
}

// A stamp refused because the hash moved is retried only when the SAME
// password verifies against the new value: a password changed between the
// verification and the stamp refuses the login (credential_replaced), an
// admin reset (a temporary hash and pending_password_change) refuses it,
// and a hash another replica re-sealed for the same password lets it
// through — for a login that rehashes nothing.
func TestLoginStampAfterTheHashMoved(t *testing.T) {
	for _, tc := range []struct {
		name string
		// move is what lands between the login's verification and its stamp.
		move    func(t *testing.T, svc *Service, id string) identity.UserPatch
		refused func(err error) bool
	}{
		{
			name: "a real password change",
			move: func(t *testing.T, svc *Service, id string) identity.UserPatch {
				h, err := svc.HashPassword(context.Background(), id, "a-new-password-2")
				if err != nil {
					t.Fatal(err)
				}
				return identity.UserPatch{PasswordHash: &h}
			},
			refused: func(err error) bool {
				r, _ := ReasonOf(err)
				return errors.Is(err, ErrInvalidCredentials) && r == ReasonCredentialReplaced
			},
		},
		{
			name: "an admin reset",
			move: func(t *testing.T, svc *Service, id string) identity.UserPatch {
				h, err := svc.HashPassword(context.Background(), id, "temporary-password-1")
				if err != nil {
					t.Fatal(err)
				}
				pending := identity.UserStatusPendingPasswordChange
				return identity.UserPatch{PasswordHash: &h, Status: &pending}
			},
			refused: func(err error) bool {
				return errors.Is(err, ErrInvalidCredentials) || errors.Is(err, ErrAccountDisabled)
			},
		},
		{
			name: "the same password re-sealed by another replica",
			move: func(t *testing.T, svc *Service, id string) identity.UserPatch {
				h, err := svc.HashPassword(context.Background(), id, rehashPassword)
				if err != nil {
					t.Fatal(err)
				}
				return identity.UserPatch{PasswordHash: &h}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f := newRehashFixture(t)
			svc := f.service(t, currentHashConfig, f.ring, nil)
			// The account already holds a current hash: the login under test
			// rehashes nothing.
			if _, err := svc.Login(ctx, rehashEmail, rehashPassword, "ua", "ip"); err != nil {
				t.Fatal(err)
			}
			id := f.user.User.ID
			var moved string
			var once sync.Once
			f.store.beforePatch = func(pid string, p identity.UserPatch) {
				if pid != id || p.LastLoginAt == nil {
					return
				}
				once.Do(func() {
					patch := tc.move(t, svc, id)
					if _, err := f.store.Store.PatchUser(ctx, id, patch); err != nil {
						t.Errorf("move the hash: %v", err)
					}
					moved = *patch.PasswordHash
				})
			}
			res, err := svc.Login(ctx, rehashEmail, rehashPassword, "ua", "ip")
			if tc.refused == nil {
				if err != nil {
					t.Fatalf("login after the hash was re-sealed for the same password: %v", err)
				}
				if res.User.LastLoginAt == nil || f.stored(t) != moved {
					t.Fatal("the retried stamp did not land on the moved hash")
				}
				return
			}
			if !tc.refused(err) {
				t.Fatalf("login after %s: %v, want it refused", tc.name, err)
			}
			if f.stored(t) != moved {
				t.Fatal("the refused login rewrote the moved hash")
			}
		})
	}
}

// A stored hash sealed under a key the ring no longer holds refuses the
// sign-in with its own reason, logged at error under the user id — never
// the hash.
func TestLoginOnAHashUnderALostKey(t *testing.T) {
	ctx := context.Background()
	f := newRehashFixture(t)
	if _, err := f.service(t, currentHashConfig, f.ring, nil).Login(ctx, rehashEmail, rehashPassword, "ua", "ip"); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	lost := f.service(t, currentHashConfig, sealerOver(t, testKeyRing(t, "k2"), "k2"), iterlog.New(iterlog.LevelError, &logs))
	_, err := lost.Login(ctx, rehashEmail, rehashPassword, "ua", "ip")
	wantReason(t, "a hash under a lost key", err, ReasonPasswordKeyUnavailable)
	if !strings.Contains(logs.String(), f.user.User.ID) {
		t.Fatalf("error log %q does not name the user", logs.String())
	}
	if stored := f.stored(t); strings.Contains(logs.String(), stored) || strings.Contains(logs.String(), stored[len(stored)-20:]) {
		t.Fatal("the error log carries the stored hash")
	}
}

// A full hashing budget answers every password path busy, the dummy burns
// included, rather than a refusal or a timing difference.
func TestPasswordPathsOnAFullHashingBudgetAreBusy(t *testing.T) {
	ctx := context.Background()
	f := newRehashFixture(t)
	busy := currentHashConfig
	busy.BudgetKiB, busy.Wait = MinPasswordHashBudgetKiB, 10*time.Millisecond
	svc := f.service(t, busy, f.ring, nil)
	if err := svc.passwords.budget.Acquire(ctx, int64(svc.passwords.budgetKiB)); err != nil {
		t.Fatal(err)
	}
	defer svc.passwords.budget.Release(int64(svc.passwords.budgetKiB))
	for name, call := range map[string]func() error{
		"login on an unknown account": func() error {
			_, err := svc.Login(ctx, "nobody@example.org", rehashPassword, "ua", "ip")
			return err
		},
		"login": func() error {
			_, err := svc.Login(ctx, rehashEmail, rehashPassword, "ua", "ip")
			return err
		},
		"registration": func() error {
			_, err := svc.Register(ctx, "new@example.org", rehashPassword, "", "", "ua", "ip")
			return err
		},
		"password change proof": func() error {
			_, err := svc.ChangePassword(ctx, f.user.User.ID, rehashPassword, "another-password-3", "ua", "ip")
			return err
		},
	} {
		if err := call(); !errors.Is(err, ErrPasswordHashingBusy) {
			t.Errorf("%s on a full budget: %v, want ErrPasswordHashingBusy", name, err)
		}
	}
}

// A registration under a key ring stores the password sealed for the
// account it creates: the account signs in with it, rehashing nothing.
func TestRegistrationSealsThePasswordForTheNewAccount(t *testing.T) {
	ctx := context.Background()
	f := newRehashFixture(t)
	svc := f.service(t, currentHashConfig, f.ring, nil)
	res, err := svc.Register(ctx, "sealed@example.org", rehashPassword, "", "", "ua", "ip")
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	u, err := f.store.Store.GetUser(ctx, res.User.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(u.PasswordHash, "$iterion-sealed$v=1$k1$") {
		t.Fatalf("the new account holds %q, want it sealed", u.PasswordHash)
	}
	if _, err := svc.Login(ctx, "sealed@example.org", rehashPassword, "ua", "ip"); err != nil {
		t.Fatalf("login on the registered account: %v", err)
	}
	if f.store.loginRewrites() != 0 {
		t.Fatal("a login on a freshly registered account rehashed it")
	}
}

// Before sealing is armed, a sign-in rehashes a hash only for a cost
// change, and writes it unsealed: a release that cannot read sealed hashes
// may still be serving. Once armed, the next sign-in seals it.
func TestLoginBeforeArmingRehashesUnsealed(t *testing.T) {
	ctx := context.Background()
	f := newRehashFixture(t)
	svc := f.unarmedService(t, currentHashConfig, f.ring, nil)
	if _, err := svc.Login(ctx, rehashEmail, rehashPassword, "ua", "ip"); err != nil {
		t.Fatalf("login: %v", err)
	}
	stored := f.stored(t)
	if !strings.HasPrefix(stored, "$argon2id$v=19$m=256,t=3,p=1$") {
		t.Fatalf("after a login before arming the account holds %q, want an unsealed hash under the configured cost", stored)
	}
	if _, err := svc.Login(ctx, rehashEmail, rehashPassword, "ua", "ip"); err != nil {
		t.Fatal(err)
	}
	if f.store.loginRewrites() != 1 || f.stored(t) != stored {
		t.Fatal("a login before arming rewrote a current unsealed hash")
	}
	if err := svc.ArmPasswordSealing(); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Login(ctx, rehashEmail, rehashPassword, "ua", "ip"); err != nil {
		t.Fatal(err)
	}
	if got := f.stored(t); !strings.HasPrefix(got, "$iterion-sealed$v=1$k1$") || f.store.loginRewrites() != 2 {
		t.Fatalf("after arming the next login left %q (%d rewrites), want it sealed by a second rewrite", got, f.store.loginRewrites())
	}
}
