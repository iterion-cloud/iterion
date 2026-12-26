package auth

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/iterion-cloud/iterion/pkg/identity"
)

type stalledOfflineRead struct{ identity.Store }

func (s stalledOfflineRead) GetUserByEmail(ctx context.Context, email string) (identity.User, error) {
	select {
	case <-ctx.Done():
		return identity.User{}, ctx.Err()
	case <-time.After(10 * time.Second):
		return identity.User{}, context.DeadlineExceeded
	}
}
func TestTargetResolutionBudget(t *testing.T) {
	for _, step := range []string{"offline", "erase", "resume-legacy", "resume-current"} {
		t.Run(step, func(t *testing.T) {
			s, b, actor, target := memoryActPods(t)
			admitted, err := WithActID(WithIdentity(t.Context(), actor), "")
			checkRecord(t, err)
			switch step {
			case "resume-legacy":
				_, err = b.store.MarkUserErased(t.Context(), target.ID)
				checkRecord(t, err)
			case "resume-current":
				stop := errors.New("stop after durable mark")
				done, err := b.EraseUser(admitted, target.ID, EraseOptions{BeforeAnonymize: func(context.Context, identity.User) error { return stop }})
				if !errors.Is(err, stop) || !done.Marked {
					t.Fatal("missing durable mark")
				}
			}
			now := s.now()
			s.now = func() time.Time { return now }
			s.records.acts.timeout = time.Second
			if step == "offline" {
				s.offline = true
				s.store = stalledOfflineRead{s.store}
			} else {
				s.store = stalledAdminRead{Store: s.store, actor: target.ID}
			}
			synctest.Test(t, func(t *testing.T) {
				ctx, e := WithActID(WithIdentity(t.Context(), actor), ActID(admitted))
				checkRecord(t, e)
				start := time.Now()
				var err error
				if step == "offline" {
					_, err = s.OfflineReset(ctx, target.Email)
				} else {
					_, err = s.EraseUser(ctx, target.ID, EraseOptions{})
				}
				elapsed := time.Since(start)
				if elapsed != time.Second || !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("first read: elapsed=%v expected=1s deadline error=%t", elapsed, errors.Is(err, context.DeadlineExceeded))
				}
			})
		})
	}
}
func TestErasureCleanupHasOwnBudget(t *testing.T) {
	s, b, actor, target := memoryActPods(t)
	admitted, err := WithActID(WithIdentity(t.Context(), actor), "")
	checkRecord(t, err)
	stop := errors.New("stop after durable mark")
	done, err := b.EraseUser(admitted, target.ID, EraseOptions{BeforeAnonymize: func(context.Context, identity.User) error { return stop }})
	if !errors.Is(err, stop) || !done.Marked {
		t.Fatal("missing durable mark")
	}
	now := s.now()
	s.now = func() time.Time { return now }
	s.records.acts.timeout = time.Second
	synctest.Test(t, func(t *testing.T) {
		ctx, e := WithActID(WithIdentity(t.Context(), actor), ActID(admitted))
		checkRecord(t, e)
		done, err := s.EraseUser(ctx, target.ID, EraseOptions{BeforeAnonymize: func(inner context.Context, _ identity.User) error { time.Sleep(2 * time.Second); return inner.Err() }})
		if err != nil || !identity.IsErasedEmail(done.User.Email) {
			t.Errorf("outer cleanup interrupted, deadline=%t", errors.Is(err, context.DeadlineExceeded))
		}
	})
}
