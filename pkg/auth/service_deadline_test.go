package auth

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/iterion-cloud/iterion/pkg/identity"
)

type stalledLookup struct{ actHistory }

func (s stalledLookup) lookup(ctx context.Context, id string, majority bool) (actRecord, bool, error) {
	select {
	case <-ctx.Done():
		return actRecord{}, false, ctx.Err()
	case <-time.After(10 * time.Second):
		return actRecord{}, false, context.DeadlineExceeded
	}
}

type stalledAdminRead struct {
	identity.Store
	actor string
}

func (s stalledAdminRead) GetUser(ctx context.Context, id string) (identity.User, error) {
	if id != s.actor {
		return s.Store.GetUser(ctx, id)
	}
	select {
	case <-ctx.Done():
		return identity.User{}, ctx.Err()
	case <-time.After(10 * time.Second):
		return identity.User{}, context.DeadlineExceeded
	}
}

func TestCredentialServiceBudget(t *testing.T) {
	for _, step := range []string{"disable", "revoke", "eraseResume", "platformReplay", "dispatchStatus", "resetControl", "standingControl"} {
		t.Run(step, func(t *testing.T) {
			s, b, actor, target := memoryActPods(t)
			ctx, err := WithActID(WithIdentity(t.Context(), actor), "")
			checkRecord(t, err)
			if step == "eraseResume" {
				interrupted := errors.New("stop before anonymization")
				result, err := b.EraseUser(ctx, target.ID, EraseOptions{BeforeAnonymize: func(context.Context, identity.User) error { return interrupted }})
				if !errors.Is(err, interrupted) || !result.Marked {
					t.Fatal("missing durable mark")
				}
			}
			now := s.now()
			s.now = func() time.Time { return now }
			s.records.acts.timeout = time.Second
			if step == "disable" || step == "revoke" || step == "resetControl" {
				s.store = stalledAdminRead{Store: s.store, actor: actor.UserID}
			} else {
				s.records.acts.history = stalledLookup{s.records.acts.history}
			}
			synctest.Test(t, func(t *testing.T) {
				ctx, e := WithActID(WithIdentity(t.Context(), actor), ActID(ctx))
				checkRecord(t, e)
				start := time.Now()
				var err error
				switch step {
				case "disable":
					status := identity.UserStatusDisabled
					_, _, err = s.ChangeAccount(ctx, actor, target, identity.UserPatch{Status: &status})
				case "revoke":
					_, err = s.EndOtherSessions(ctx, actor, target)
				case "eraseResume":
					_, err = s.EraseUser(ctx, target.ID, EraseOptions{})
				case "platformReplay":
					_, err = s.PlatformReplay(ctx, actor, "platform-oauth-connect", nil)
				case "dispatchStatus":
					_, err = s.DispatchStatus(ctx, actor, WebhookDispatch("test", 1))
				case "resetControl":
					_, err = s.ResetAccount(ctx, actor, target)
				case "standingControl":
					_, err = s.StandingWrite(ctx, actor, "platform-oauth-connect", nil, func(Write) error { return nil })
				}
				elapsed := time.Since(start)
				if elapsed != time.Second || (!errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, ErrCredentialNotDurable)) {
					t.Fatalf("service admission, elapsed=%v expected=1s err=%v", elapsed, err)
				}
			})
		})
	}
}
