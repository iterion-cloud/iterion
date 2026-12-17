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

// afterRead runs its armed interleaving once, right after the proof's
// first read of the account (by email or by id).
type afterRead struct {
	identity.Store
	armed atomic.Pointer[func(context.Context, identity.User)]
}

func (w *afterRead) fire(ctx context.Context, u identity.User) {
	if f := w.armed.Swap(nil); f != nil {
		(*f)(ctx, u)
	}
}

func (w *afterRead) GetUserByEmail(ctx context.Context, email string) (identity.User, error) {
	u, err := w.Store.GetUserByEmail(ctx, email)
	if err == nil {
		w.fire(ctx, u)
	}
	return u, err
}

func (w *afterRead) GetUser(ctx context.Context, id string) (identity.User, error) {
	u, err := w.Store.GetUser(ctx, id)
	if err == nil {
		w.fire(ctx, u)
	}
	return u, err
}

// A right password whose account a burst locked while it was being checked
// answers locked after a wrong password's work — one computation at the
// configured cost, one at the legacy cost — whatever else moved meanwhile:
// the account's status (an admin disabling it or forcing a rotation), or
// its hash (another replica rewriting the same password). The claim's
// first failing condition is the status or the hash; neither may speak
// before the lock, nor cost more work.
func TestALockAnswersLockedWhateverElseMovedMeanwhile(t *testing.T) {
	for _, set := range proofStoreSets(t) {
		t.Run(set.name, func(t *testing.T) {
			ctx := context.Background()
			w := &afterRead{Store: set.users}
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
			const pw = "the-right-password-1"
			seq := 0
			register := func() identity.User {
				seq++
				r, err := svc.Register(ctx, fmt.Sprintf("claim-%d@example.org", seq), pw, "", "", "ua", "ip")
				if err != nil {
					t.Fatal(err)
				}
				return r.User
			}
			lock := func(ctx context.Context, id string) {
				for i := 0; i < LockoutThreshold; i++ {
					if _, err := set.users.RecordFailedLogin(ctx, id, LockoutThreshold, time.Now().UTC().Add(LockoutDuration)); err != nil {
						t.Error(err)
					}
				}
			}
			statusTo := func(st identity.UserStatus) func(context.Context, identity.User) {
				return func(ctx context.Context, u identity.User) {
					lock(ctx, u.ID)
					if _, err := set.users.PatchUser(ctx, u.ID, identity.UserPatch{Status: &st}); err != nil {
						t.Error(err)
					}
				}
			}
			rehashed := func(ctx context.Context, u identity.User) {
				lock(ctx, u.ID)
				h, err := hashPHC(pw, svc.passwords.params)
				if err != nil {
					t.Error(err)
					return
				}
				if _, err := set.users.PatchUser(ctx, u.ID, identity.UserPatch{PasswordHash: &h}); err != nil {
					t.Error(err)
				}
			}
			login := func(u identity.User) error { _, err := svc.Login(ctx, u.Email, pw, "ua", "ip"); return err }
			emailChange := func(u identity.User) error {
				_, err := svc.RequestEmailChange(ctx, u.ID, pw, fmt.Sprintf("moved-%d@example.org", seq))
				return err
			}
			change := func(u identity.User) error {
				_, err := svc.ChangePassword(ctx, u.ID, pw, "brand-new-password-6", "ua", "ip")
				return err
			}
			want := map[argonParams]int{svc.passwords.params: 1, svc.passwords.legacy: 1}
			for _, tc := range []struct {
				name  string
				path  func(identity.User) error
				moved func(context.Context, identity.User)
			}{
				{"Login, lock and disabled", login, statusTo(identity.UserStatusDisabled)},
				{"Login, lock and a forced rotation", login, statusTo(identity.UserStatusPendingPasswordChange)},
				{"Login, lock and the same password rehashed", login, rehashed},
				{"RequestEmailChange, lock and disabled", emailChange, statusTo(identity.UserStatusDisabled)},
				{"RequestEmailChange, lock and the same password rehashed", emailChange, rehashed},
				{"ChangePassword, lock and a forced rotation", change, statusTo(identity.UserStatusPendingPasswordChange)},
				{"ChangePassword, lock and the same password rehashed", change, rehashed},
			} {
				t.Run(tc.name, func(t *testing.T) {
					u := register()
					moved := tc.moved
					w.armed.Store(&moved)
					mu.Lock()
					costs = map[argonParams]int{}
					mu.Unlock()
					err := tc.path(u)
					mu.Lock()
					got := fmt.Sprint(costs)
					mu.Unlock()
					if reason, _ := ReasonOf(err); !errors.Is(err, ErrInvalidCredentials) || reason != ReasonLocked {
						t.Errorf("answer %v, want 401 locked", err)
					}
					if got != fmt.Sprint(want) {
						t.Errorf("computations by cost %s, want %v: a wrong password's work on a locked account", got, want)
					}
				})
			}
		})
	}
}

// A right password whose account's status moved while it was being
// checked (no lock) answers the status refusal after a refusal's work —
// one configured and one legacy computation — not after the verification
// alone.
func TestAStatusMovedMeanwhileCostsARefusalsWork(t *testing.T) {
	ctx := context.Background()
	st := proofStoreSets(t)[0]
	w := &afterRead{Store: st.users}
	svc, err := NewService(Config{
		Store: w, Sessions: st.sessions, Signer: proofTestSigner(t), SignupMode: SignupOpen,
		RefreshTTL: time.Hour, Mailer: &captureMailer{}, PublicURL: "https://iterion.invalid", EmailChanges: st.changes,
	})
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	costs := map[argonParams]int{}
	svc.passwords.onDerive = func(p argonParams) { mu.Lock(); costs[p]++; mu.Unlock() }
	const pw = "the-right-password-1"
	want := fmt.Sprint(map[argonParams]int{svc.passwords.params: 1, svc.passwords.legacy: 1})
	for i, tc := range []struct {
		name string
		to   identity.UserStatus
		path func(identity.User) error
		is   func(error) bool
	}{
		{"Login, disabled meanwhile", identity.UserStatusDisabled,
			func(u identity.User) error { _, err := svc.Login(ctx, u.Email, pw, "ua", "ip"); return err },
			func(err error) bool { return errors.Is(err, ErrAccountDisabled) }},
		{"ChangePassword, a forced rotation meanwhile", identity.UserStatusPendingPasswordChange,
			func(u identity.User) error {
				_, err := svc.ChangePassword(ctx, u.ID, pw, "brand-new-password-6", "ua", "ip")
				return err
			},
			func(err error) bool {
				r, _ := ReasonOf(err)
				return errors.Is(err, ErrInvalidCredentials) && r == ReasonWrongStatus
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := svc.Register(ctx, fmt.Sprintf("status-%d@example.org", i), pw, "", "", "ua", "ip")
			if err != nil {
				t.Fatal(err)
			}
			to := tc.to
			moved := func(ctx context.Context, u identity.User) {
				if _, err := st.users.PatchUser(ctx, u.ID, identity.UserPatch{Status: &to}); err != nil {
					t.Error(err)
				}
			}
			w.armed.Store(&moved)
			mu.Lock()
			costs = map[argonParams]int{}
			mu.Unlock()
			err = tc.path(r.User)
			mu.Lock()
			got := fmt.Sprint(costs)
			mu.Unlock()
			if !tc.is(err) {
				t.Errorf("answer %v, want the status refusal", err)
			}
			if got != want {
				t.Errorf("computations by cost %s, want %s: a refusal's work", got, want)
			}
		})
	}
}
