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

// refusalFixture is a service over a memory store holding one account per
// way a password proof is refused, the service's hasher counting every
// Argon2id computation by cost.
type refusalFixture struct {
	svc   *Service
	store *loginHookStore

	mu    sync.Mutex
	costs map[argonParams]int
}

const refusalPassword = "the-right-password-1"

func newRefusalFixture(t *testing.T, cost PasswordHashConfig) *refusalFixture {
	t.Helper()
	ctx := context.Background()
	f := &rehashFixture{
		store:    &loginHookStore{Store: identity.NewMemoryStore()},
		sessions: NewMemorySessionStore(),
		signer:   refusalSigner(t),
		ring:     sealerOver(t, testKeyRing(t, "k1"), "k1"),
		mailer:   &captureMailer{},
	}
	svc := f.service(t, cost, f.ring, nil)
	rf := &refusalFixture{svc: svc, store: f.store, costs: map[argonParams]int{}}
	current, err := svc.HashPassword(ctx, "current", refusalPassword)
	if err != nil {
		t.Fatal(err)
	}
	old, err := hashPHC(refusalPassword, svc.passwords.legacy)
	if err != nil {
		t.Fatal(err)
	}
	lost, err := SealPasswordHash(sealerOver(t, testKeyRing(t, "k0"), "k0"), "lost", "$argon2id$v=19$m=256,t=3,p=1$c2FsdHNhbHRzYWx0c2FsdA$a2V5a2V5a2V5a2V5a2V5a2V5a2V5a2V5a2V5a2V5a2U")
	if err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(time.Hour)
	for _, u := range []identity.User{
		{ID: "current", Email: "current@example.org", Status: identity.UserStatusActive, PasswordHash: current},
		{ID: "old", Email: "old@example.org", Status: identity.UserStatusActive, PasswordHash: old},
		{ID: "locked", Email: "locked@example.org", Status: identity.UserStatusActive, PasswordHash: current, LockedUntil: &later, FailedLogins: LockoutThreshold},
		{ID: "disabled", Email: "disabled@example.org", Status: identity.UserStatusDisabled, PasswordHash: current},
		{ID: "sso", Email: "sso@example.org", Status: identity.UserStatusActive},
		{ID: "corrupt", Email: "corrupt@example.org", Status: identity.UserStatusActive, PasswordHash: "$argon2id$v=19$garbage"},
		{ID: "lost", Email: "lost@example.org", Status: identity.UserStatusActive, PasswordHash: lost},
	} {
		if _, err := f.store.CreateUser(ctx, u); err != nil {
			t.Fatalf("seed %s: %v", u.ID, err)
		}
	}
	svc.passwords.onDerive = func(p argonParams) {
		rf.mu.Lock()
		rf.costs[p]++
		rf.mu.Unlock()
	}
	return rf
}

func refusalSigner(t *testing.T) *JWTSigner {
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

// take returns the computations counted since the last take.
func (f *refusalFixture) take() map[argonParams]int {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.costs
	f.costs = map[argonParams]int{}
	return out
}

// refusalAttempts are the refused password proofs, each by the path it
// takes: the sign-in, and the proof of an authenticated route.
func refusalAttempts(f *refusalFixture) map[string]func() error {
	ctx := context.Background()
	login := func(email, pw string) func() error {
		return func() error {
			_, err := f.svc.Login(ctx, email, pw, "ua", "ip")
			return err
		}
	}
	change := func(id, pw string) func() error {
		return func() error {
			_, err := f.svc.ChangePassword(ctx, id, pw, "a-new-password-9", "ua", "ip")
			return err
		}
	}
	return map[string]func() error{
		"login: unknown account":                   login("nobody@example.org", refusalPassword),
		"login: wrong password, current-cost hash": login("current@example.org", "a-wrong-password"),
		"login: wrong password, legacy-cost hash":  login("old@example.org", "a-wrong-password"),
		"login: locked account":                    login("locked@example.org", refusalPassword),
		"login: disabled account":                  login("disabled@example.org", refusalPassword),
		"login: SSO-only account":                  login("sso@example.org", refusalPassword),
		"login: corrupt hash":                      login("corrupt@example.org", refusalPassword),
		"login: hash under a lost key":             login("lost@example.org", refusalPassword),
		"pending rotation: unknown account": func() error {
			_, err := f.svc.ChangePasswordPending(ctx, "nobody@example.org", refusalPassword, "a-new-password-9", "ua", "ip")
			return err
		},
		"pending rotation: account not pending": func() error {
			_, err := f.svc.ChangePasswordPending(ctx, "current@example.org", refusalPassword, "a-new-password-9", "ua", "ip")
			return err
		},
		"password change: unknown account":             change("nobody", refusalPassword),
		"password change: wrong password":              change("current", "a-wrong-password"),
		"password change: wrong password, legacy hash": change("old", "a-wrong-password"),
		"password change: disabled account":            change("disabled", refusalPassword),
		"password change: corrupt hash":                change("corrupt", refusalPassword),
	}
}

// Every refused password proof does the same Argon2id work: one
// computation at the configured cost and one at the legacy cost — the
// verification of a stored hash standing in for the one of its own cost.
// Counted by cost, not timed.
func TestEveryPasswordRefusalDoesTheSameWork(t *testing.T) {
	f := newRefusalFixture(t, currentHashConfig)
	legacy := f.svc.passwords.legacy
	if f.svc.passwords.params == legacy {
		t.Fatalf("the configured cost %+v is the legacy cost: the count could not tell them apart", legacy)
	}
	want := map[argonParams]int{f.svc.passwords.params: 1, legacy: 1}
	for name, attempt := range refusalAttempts(f) {
		f.take()
		err := attempt()
		if !errors.Is(err, ErrInvalidCredentials) && !errors.Is(err, ErrAccountDisabled) {
			t.Errorf("%s: %v, want a refusal", name, err)
			continue
		}
		if got := f.take(); len(got) != len(want) || got[f.svc.passwords.params] != 1 || got[legacy] != 1 {
			t.Errorf("%s: computations by cost %v, want one at the configured cost and one at the legacy cost %v", name, got, want)
		}
	}
}

// Under a saturated budget every password proof answers busy after the
// wait — the unknown, active, disabled, locked and password-less accounts
// alike — never an immediate refusal that a status code would tell apart.
func TestEveryPasswordRefusalIsBusyOnAFullBudget(t *testing.T) {
	busy := currentHashConfig
	busy.BudgetKiB, busy.Wait = MinPasswordHashBudgetKiB, 10*time.Millisecond
	f := newRefusalFixture(t, busy)
	ctx := context.Background()
	h := f.svc.passwords
	if err := h.budget.Acquire(ctx, int64(h.budgetKiB)); err != nil {
		t.Fatal(err)
	}
	defer h.budget.Release(int64(h.budgetKiB))
	for name, attempt := range refusalAttempts(f) {
		if err := attempt(); !errors.Is(err, ErrPasswordHashingBusy) {
			t.Errorf("%s on a full budget: %v, want ErrPasswordHashingBusy", name, err)
		}
	}
	if _, err := f.svc.Login(ctx, "current@example.org", refusalPassword, "ua", "ip"); !errors.Is(err, ErrPasswordHashingBusy) {
		t.Errorf("a right password on a full budget: %v, want ErrPasswordHashingBusy", err)
	}
}

// failingSealer opens like its ring and refuses to seal.
type failingSealer struct{ secrets.KeyedSealer }

func (failingSealer) SealWith(string, []byte, []byte) ([]byte, error) {
	return nil, errors.New("sealing refused")
}

// The rehash a verified sign-in owes is optional: when the new hash cannot
// be written — the seal fails, or the budget has room for the verification
// but not for the rehash — the sign-in proceeds and stamps without it,
// logged at warn; the next sign-in rehashes.
func TestLoginProceedsWhenTheRehashFails(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cost  PasswordHashConfig
		ring  func(f *rehashFixture) secrets.KeyedSealer
		block func(t *testing.T, svc *Service) (release func())
		cause string
	}{
		{
			name:  "the seal fails",
			cost:  currentHashConfig,
			ring:  func(f *rehashFixture) secrets.KeyedSealer { return failingSealer{f.ring} },
			block: func(*testing.T, *Service) func() { return func() {} },
			cause: "sealing refused",
		},
		{
			// The stored hash (m=256) fits the free budget; the configured
			// rehash (m=65536, the whole budget) does not while another
			// request holds 512 KiB.
			name: "the budget has no room for the rehash",
			cost: PasswordHashConfig{MemoryKiB: 65536, Time: 2, Threads: 1, BudgetKiB: MinPasswordHashBudgetKiB, Wait: 20 * time.Millisecond},
			ring: func(f *rehashFixture) secrets.KeyedSealer { return f.ring },
			block: func(t *testing.T, svc *Service) func() {
				if err := svc.passwords.budget.Acquire(context.Background(), 512); err != nil {
					t.Fatal(err)
				}
				return func() { svc.passwords.budget.Release(512) }
			},
			cause: "password hashing is busy",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f := newRehashFixture(t)
			var logs bytes.Buffer
			svc := f.service(t, tc.cost, tc.ring(f), iterlog.New(iterlog.LevelWarn, &logs))
			before := f.stored(t)
			release := tc.block(t, svc)
			_, err := svc.Login(ctx, rehashEmail, rehashPassword, "ua", "ip")
			release()
			if err != nil {
				t.Fatalf("a verified login whose rehash fails: %v, want it signed in", err)
			}
			if f.stored(t) != before {
				t.Fatal("the failed rehash wrote a hash")
			}
			if !strings.Contains(logs.String(), f.user.User.ID) || !strings.Contains(logs.String(), tc.cause) {
				t.Fatalf("warn log %q, want the user and the cause %q", logs.String(), tc.cause)
			}
			if _, err := f.service(t, currentHashConfig, f.ring, nil).Login(ctx, rehashEmail, rehashPassword, "ua", "ip"); err != nil {
				t.Fatal(err)
			}
			if got := f.stored(t); !strings.HasPrefix(got, "$iterion-sealed$v=1$k1$") {
				t.Fatalf("the next sign-in left %q, want it rehashed and sealed", got)
			}
		})
	}
}

// A password change whose stored hash moved between its proof and its
// commit re-verifies the current password against the new value: another
// replica's sign-in rehashing it carries the change on, a change to
// another password refuses it.
func TestChangePasswordAfterTheHashMoved(t *testing.T) {
	for _, tc := range []struct {
		name    string
		moved   string
		refused bool
	}{
		{name: "another replica rehashed the same password", moved: rehashPassword},
		{name: "the password was changed meanwhile", moved: "another-password-7", refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f := newRehashFixture(t)
			svc := f.service(t, currentHashConfig, f.ring, nil)
			id := f.user.User.ID
			// The proof reads the account (call 1), the commit re-reads it
			// under the claim (call 2): the hash moves in between.
			var movedTo string
			f.store.beforeGetUser = func(uid string, call int) {
				if uid != id || call != 2 {
					return
				}
				h, err := svc.HashPassword(ctx, id, tc.moved)
				if err != nil {
					t.Errorf("hash: %v", err)
					return
				}
				if _, err := f.store.Store.PatchUser(ctx, id, identity.UserPatch{PasswordHash: &h}); err != nil {
					t.Errorf("move the hash: %v", err)
				}
				movedTo = h
			}
			_, err := svc.ChangePassword(ctx, id, rehashPassword, "the-new-password-8", "ua", "ip")
			if movedTo == "" {
				t.Fatal("the hash never moved: the change did not re-read the account")
			}
			if tc.refused {
				if r, _ := ReasonOf(err); !errors.Is(err, ErrInvalidCredentials) || r != ReasonCredentialReplaced {
					t.Fatalf("a change after the password changed meanwhile: %v, want credential_replaced", err)
				}
				if f.stored(t) != movedTo {
					t.Fatal("the refused change wrote over the moved hash")
				}
				return
			}
			if err != nil {
				t.Fatalf("a change after another replica rehashed the same password: %v", err)
			}
			if ok, _, err := svc.VerifyPassword(ctx, id, "the-new-password-8", f.stored(t)); err != nil || !ok {
				t.Fatalf("the new password is not stored: ok %v, err %v", ok, err)
			}
		})
	}
}

// The legacy cost a production hasher spends is the previous release's:
// m=64 MiB, t=2, p=1 (the suite runs a cheap stand-in for it). A hasher
// holding it verifies a hash written at it and answers a wrong password,
// and a refusal, with one computation at it and one at the configured
// cost.
func TestRefusalWorkAtThePreviousReleaseCost(t *testing.T) {
	ctx := context.Background()
	if previousReleaseArgonParams != (argonParams{memoryKiB: 65536, time: 2, threads: 1}) {
		t.Fatalf("the previous release's cost is %+v, want m=65536,t=2,p=1", previousReleaseArgonParams)
	}
	h := newTestHasher(t, PasswordHasherOptions{Config: PasswordHashConfig{MemoryKiB: DefaultPasswordMemoryKiB, Time: DefaultPasswordTime, Threads: DefaultPasswordThreads}})
	h.legacy = previousReleaseArgonParams
	costs := map[argonParams]int{}
	h.onDerive = func(p argonParams) { costs[p]++ }
	stored, err := hashPHC(refusalPassword, previousReleaseArgonParams)
	if err != nil {
		t.Fatal(err)
	}
	if ok, rehash, err := h.Verify(ctx, "u", refusalPassword, stored); err != nil || !ok || !rehash {
		t.Fatalf("a hash at the previous release's cost = ok %v, rehash %v, err %v; want a match that asks for a rehash (t=2 < 3)", ok, rehash, err)
	}
	for name, refuse := range map[string]func() error{
		"wrong password": func() error {
			ok, _, err := h.Verify(ctx, "u", "a-wrong-password", stored)
			if ok {
				return errors.New("a wrong password matched")
			}
			return err
		},
		"refusal": func() error { return h.Refuse(ctx, refusalPassword) },
	} {
		clear(costs)
		if err := refuse(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(costs) != 2 || costs[previousReleaseArgonParams] != 1 || costs[h.params] != 1 {
			t.Fatalf("%s: computations by cost %v, want one at m=65536,t=2,p=1 and one at %+v", name, costs, h.params)
		}
	}
}
