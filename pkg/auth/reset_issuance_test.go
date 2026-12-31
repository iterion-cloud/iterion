package auth

import (
	"context"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/identity"
)

type delayedResetAddress struct {
	identity.Store
	after func()
}

func (s *delayedResetAddress) GetUserByEmail(ctx context.Context, email string) (identity.User, error) {
	u, err := s.Store.GetUserByEmail(ctx, email)
	if s.after != nil && err == nil {
		f := s.after
		s.after = nil
		f()
	}
	return u, err
}

func TestResetIssuedDuringCleanup(t *testing.T) {
	for _, step := range []string{"normal", "erase", "resume-legacy", "moved"} {
		t.Run(step, func(t *testing.T) {
			a, b, admin, target := memoryActPods(t)
			ctx, err := WithActID(WithIdentity(t.Context(), admin), "")
			checkRecord(t, err)
			notices := &captureMailer{}
			a.mailer = notices
			delay := &delayedResetAddress{Store: a.store, after: func() {
				switch step {
				case "resume-legacy":
					_, err := b.store.MarkUserErased(ctx, target.ID)
					checkRecord(t, err)
					fallthrough
				case "erase":
					done, err := b.EraseUser(ctx, target.ID, EraseOptions{})
					checkRecord(t, err)
					if !identity.IsErasedEmail(done.User.Email) {
						t.Fatal("missing terminal pseudonym")
					}
				case "moved":
					next := "changed@example.test"
					_, _, err := b.ChangeAccount(ctx, admin, target, identity.UserPatch{Email: &next})
					checkRecord(t, err)
				}
			}}
			a.store = delay
			checkRecord(t, a.RequestPasswordReset(t.Context(), target.Email))
			if delay.after != nil {
				t.Fatal("request did not resolve the account")
			}
			rows, err := b.resets.DeleteByUser(ctx, target.ID)
			checkRecord(t, err)
			want := 0
			if step == "normal" {
				want = 1
			}
			if rows != int64(want) || len(notices.sent) != want {
				t.Errorf("expected %d stored reset and notice, observed %d rows and %d notices", want, rows, len(notices.sent))
			}
		})
	}
}
