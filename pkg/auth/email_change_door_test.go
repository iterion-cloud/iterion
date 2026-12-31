package auth

import (
	"strings"
	"testing"
	"time"
)

// The confirmation mail advertises a one-hour link. The door outlives the
// access token that asked for it: the confirmation is judged on the
// requesting lineage's standing until the link's own end, before and after
// step-ups are armed (ADR-191 §2, the writers' table; D8).
func TestEmailChangeConfirmationOutlivesTheAccessToken(t *testing.T) {
	for _, armed := range []bool{false, true} {
		name := "dormant"
		if armed {
			name = "armed"
		}
		t.Run(name, func(t *testing.T) {
			a, b, _, u := memoryActPods(t)
			ctx := t.Context()
			now := proofClock(t, a, b)
			// Shorter than the compiled account_security age (15 minutes),
			// so an armed confirmation six minutes later cannot fail on age.
			a.signer.accessTTL = 5 * time.Minute
			box := &captureMailer{}
			a.mailer, b.mailer = box, box
			a.publicURL = "https://iterion.example.test"
			changes := NewMemoryEmailChangeStore()
			a.emailChanges, b.emailChanges = changes, changes
			if armed {
				armProofs(*now, a, b)
			}
			res, err := a.Login(ctx, u.Email, challengeFixturePassword, "ua", "ip")
			checkRecord(t, err)
			id, err := a.signer.Verify(res.AccessToken)
			checkRecord(t, err)
			to := "new@example.test"
			pending, err := a.RequestEmailChange(WithIdentity(ctx, id), u.ID, challengeFixturePassword, to)
			checkRecord(t, err)
			m := (&emailChangeFixture{mailer: box}).sentTo(to)
			if len(m) != 1 {
				t.Fatal("missing confirmation mail")
			}
			body := m[0].TextBody
			i := strings.Index(body, EmailChangeTokenPrefix)
			if i < 0 {
				t.Fatal("missing confirmation token")
			}
			token := strings.Fields(body[i:])[0]
			*now = now.Add(6 * time.Minute)
			if !now.Before(pending.ExpiresAt) {
				t.Fatal("fixture: the link itself expired")
			}
			if now.Before(id.ExpiresAt) {
				t.Fatal("fixture: the initiating access token has not expired")
			}
			if _, err := a.CheckStanding(ctx, StandingOfOpenSocket(id)); err != nil {
				t.Fatalf("fixture: the requesting lineage no longer stands: %v", err)
			}
			act, err := WithActID(ctx, "")
			checkRecord(t, err)
			result, err := b.ConfirmEmailChange(act, token)
			if err != nil || result.User.Email != to {
				t.Fatalf("confirmation refused after the initiating access token expired, before the link's end: %v", err)
			}
		})
	}
}
