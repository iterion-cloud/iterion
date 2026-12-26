package auth

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/identity"
)

// A pre-records replica can stop immediately after writing the terminal
// mark and before the still-separated revocation.
func TestResumedErasureGeneration(t *testing.T) {
	for _, step := range []string{"normal", "resume-current", "resume-legacy", "resume-legacy-previous-generation"} {
		t.Run(step, func(t *testing.T) {
			s, b, actor, target := memoryActPods(t)
			ctx, err := WithActID(WithIdentity(t.Context(), actor), "")
			checkRecord(t, err)
			if step == "resume-legacy-previous-generation" {
				_, err = b.sessions.RecordAccountRevocation(ctx, target.ID, b.now(), true)
				checkRecord(t, err)
			}
			subject := signInForAct(t, b, target, challengeFixturePassword)
			before := subject.SessionGeneration
			switch step {
			case "resume-legacy", "resume-legacy-previous-generation":
				_, err = b.store.MarkUserErased(ctx, target.ID)
				checkRecord(t, err)
			case "resume-current":
				stop := errors.New("stop before anonymization")
				result, err := b.EraseUser(ctx, target.ID, EraseOptions{BeforeAnonymize: func(context.Context, identity.User) error { return stop }})
				if !errors.Is(err, stop) || !result.Marked {
					t.Fatal("missing durable mark")
				}
			}
			for _, retry := range []bool{false, true} {
				done, err := s.EraseUser(ctx, target.ID, EraseOptions{})
				checkRecord(t, err)
				if !identity.IsErasedEmail(done.User.Email) || done.AlreadyErased != retry {
					t.Fatal("unexpected erasure result")
				}
				after, err := b.sessions.SessionGeneration(ctx, target.ID)
				checkRecord(t, err)
				if after != before+1 {
					t.Fatalf("erasure missing a single terminal revocation, generation before=%d after=%d retry=%v", before, after, retry)
				}
			}
		})
	}
}

func TestResumedErasureResetAddresses(t *testing.T) {
	for _, step := range []string{"normal", "resume-legacy"} {
		t.Run(step, func(t *testing.T) {
			s, b, actor, target := memoryActPods(t)
			ctx, err := WithActID(WithIdentity(t.Context(), actor), "")
			checkRecord(t, err)
			now := time.Now()
			for _, entry := range []PasswordReset{
				{ID: "pending", UserID: target.ID, Email: target.Email, TokenHash: "pending", CreatedAt: now, ExpiresAt: now.Add(time.Hour)},
				{ID: "spent", UserID: target.ID, Email: target.Email, TokenHash: "spent", CreatedAt: now, ExpiresAt: now.Add(time.Hour), ConsumedAt: &now},
				{ID: "other", UserID: actor.UserID, Email: "other@example.test", TokenHash: "other", CreatedAt: now, ExpiresAt: now.Add(time.Hour)},
			} {
				checkRecord(t, b.resets.Create(ctx, entry))
			}
			if step == "resume-legacy" {
				_, err = b.store.MarkUserErased(ctx, target.ID)
				checkRecord(t, err)
			}
			done, err := s.EraseUser(ctx, target.ID, EraseOptions{})
			checkRecord(t, err)
			if !identity.IsErasedEmail(done.User.Email) {
				t.Fatal("missing terminal pseudonym")
			}
			for _, id := range []string{"pending", "spent"} {
				row, err := b.resets.GetByTokenHash(ctx, id)
				if !errors.Is(err, ErrResetNotFound) {
					t.Errorf("%s reset survives, stores former address=%t", id, row.Email == target.Email)
				}
			}
			if _, err := b.resets.GetByTokenHash(ctx, "other"); err != nil {
				t.Fatal("other account changed")
			}
		})
	}
}
