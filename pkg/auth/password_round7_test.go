package auth

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/identity"
)

// claimHooks runs first right after the proof's first read of the account
// (by email), and reread right after the claim's re-read (by id).
type claimHooks struct {
	identity.Store
	first, reread atomic.Pointer[func(context.Context, identity.User)]
}

func (w *claimHooks) GetUserByEmail(ctx context.Context, email string) (identity.User, error) {
	u, err := w.Store.GetUserByEmail(ctx, email)
	if f := w.first.Swap(nil); err == nil && f != nil {
		(*f)(ctx, u)
	}
	return u, err
}

func (w *claimHooks) GetUser(ctx context.Context, id string) (identity.User, error) {
	u, err := w.Store.GetUser(ctx, id)
	if f := w.reread.Swap(nil); err == nil && f != nil {
		(*f)(ctx, u)
	}
	return u, err
}

// A refused second claim follows the first's rule: the row is read again
// and a live lock answers locked — never "account disabled" — whatever else
// moved after the first re-read. (The second claim's extra verification is
// the accepted residual of ADR-190 §3.)
func TestASecondClaimAnswersALockAsLocked(t *testing.T) {
	for _, set := range proofStoreSets(t) {
		t.Run(set.name, func(t *testing.T) {
			ctx := context.Background()
			w := &claimHooks{Store: set.users}
			svc, err := NewService(Config{
				Store: w, Sessions: set.sessions, Signer: proofTestSigner(t), SignupMode: SignupOpen,
				RefreshTTL: time.Hour, Mailer: &captureMailer{}, PublicURL: "https://iterion.invalid", EmailChanges: set.changes,
			})
			if err != nil {
				t.Fatal(err)
			}
			const pw = "the-right-password-1"
			lock := func(ctx context.Context, id string) {
				for i := 0; i < LockoutThreshold; i++ {
					if _, err := set.users.RecordFailedLogin(ctx, id, LockoutThreshold, time.Now().UTC().Add(LockoutDuration)); err != nil {
						t.Error(err)
					}
				}
			}
			rehash := func(ctx context.Context, u identity.User) {
				h, err := hashPHC(pw, svc.passwords.params)
				if err != nil {
					t.Error(err)
					return
				}
				if _, err := set.users.PatchUser(ctx, u.ID, identity.UserPatch{PasswordHash: &h}); err != nil {
					t.Error(err)
				}
			}
			for i, tc := range []struct {
				name  string
				after func(context.Context, identity.User)
			}{
				{"a lock lands after the re-read", func(ctx context.Context, u identity.User) { lock(ctx, u.ID) }},
				{"a disable and a lock land after the re-read", func(ctx context.Context, u identity.User) {
					lock(ctx, u.ID)
					disabled := identity.UserStatusDisabled
					if _, err := set.users.PatchUser(ctx, u.ID, identity.UserPatch{Status: &disabled}); err != nil {
						t.Error(err)
					}
				}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					r, err := svc.Register(ctx, fmt.Sprintf("reread-%d@example.org", i), pw, "", "", "ua", "ip")
					if err != nil {
						t.Fatal(err)
					}
					first := rehash
					after := tc.after
					w.first.Store(&first)
					w.reread.Store(&after)
					_, err = svc.Login(ctx, r.User.Email, pw, "ua", "ip")
					if reason, _ := ReasonOf(err); errors.Is(err, ErrAccountDisabled) || !errors.Is(err, ErrInvalidCredentials) || reason != ReasonLocked {
						t.Fatalf("answer %v, want 401 locked", err)
					}
				})
			}
		})
	}
}

// Every write that installs a new password clears the lockout: an account
// locked by failed guesses that an administrator resets rotates its new
// temporary password at once.
func TestAnAdminResetClearsTheLockout(t *testing.T) {
	for _, set := range proofStoreSets(t) {
		t.Run(set.name, func(t *testing.T) {
			ctx := context.Background()
			svc, err := NewService(Config{
				Store: set.users, Sessions: set.sessions, Signer: proofTestSigner(t), SignupMode: SignupOpen,
				RefreshTTL: time.Hour, Mailer: &captureMailer{}, PublicURL: "https://iterion.invalid", EmailChanges: set.changes,
			})
			if err != nil {
				t.Fatal(err)
			}
			r, err := svc.Register(ctx, "locked-reset@example.org", "the-right-password-1", "", "", "ua", "ip")
			if err != nil {
				t.Fatal(err)
			}
			for i := 0; i < LockoutThreshold; i++ {
				if _, err := set.users.RecordFailedLogin(ctx, r.User.ID, LockoutThreshold, time.Now().UTC().Add(LockoutDuration)); err != nil {
					t.Fatal(err)
				}
			}
			const temp = "a-temporary-password-7"
			h, err := svc.HashPassword(ctx, r.User.ID, temp)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := svc.ResetPasswordByAdmin(ctx, r.User.ID, h); err != nil {
				t.Fatal(err)
			}
			if _, err := svc.ChangePasswordPending(ctx, r.User.Email, temp, "the-chosen-password-7", "ua", "ip"); err != nil {
				t.Fatalf("the temporary password of a locked account an admin reset: %v, want the rotation", err)
			}
		})
	}
}
