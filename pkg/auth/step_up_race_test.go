package auth

import (
	"errors"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
)

func TestStepUpOrdering(t *testing.T)      { stepUpOrdering(t, memoryActPods, false) }
func TestMongoStepUpOrdering(t *testing.T) { stepUpOrdering(t, mongoActPods, true) }

func stepUpOrdering(t *testing.T, pods atomicPods, mongo bool) {
	for _, name := range []string{"logout", "everywhere", "reuse", "admin", "password", "erase", "expiry", "answer", "refresh"} {
		t.Run("W2206/SignedOut/"+name, func(t *testing.T) {
			a, b, admin, u := pods(t)
			ctx := t.Context()
			now := proofClock(t, a, b)
			old, id := openedStep(t, a, u)
			*now = now.Add(16 * time.Minute)
			admin.ExpiresAt = now.Add(time.Hour)
			p := requireStep(t, a, id, enrollAction(id), mfa.KindPassword, nil)
			var afterRefresh LoginResult
			betweenAdmissionAndWrite(t, a, func() {
				var err error
				switch name {
				case "logout":
					err = b.Logout(ctx, old.RefreshToken)
				case "everywhere":
					signOutEverywhere(t, b, id)
				case "admin":
					_, err = b.ResetAccount(ctx, admin, u)
				case "password":
					_, err = b.ChangePassword(WithIdentity(ctx, id), u.ID, challengeFixturePassword, replacementPassword, "ua", "ip")
				case "erase":
					_, err = b.EraseUser(WithIdentity(ctx, admin), u.ID, EraseOptions{})
				case "expiry":
					*now = id.ExpiresAt
				case "answer":
					q := requireStep(t, b, id, enrollAction(id), mfa.KindPassword, nil)
					_, err = b.VerifyStepUp(ctx, id, q.Ticket, mfa.KindPassword, "password", challengeFixturePassword, "ua", "ip")
				case "refresh", "reuse":
					afterRefresh, err = b.Refresh(ctx, old.RefreshToken, "ua", "ip")
					checkRecord(t, err)
					if name == "reuse" {
						retired, err := b.sessionByHash(ctx, HashRefreshToken(old.RefreshToken))
						checkRecord(t, err)
						if !errors.Is(b.reuseDetected(ctx, retired), ErrSessionRevoked) {
							t.Fatal("reuse fixture did not revoke the root")
						}
					}
				}
				checkRecord(t, err)
			})
			out, err := a.VerifyStepUp(ctx, id, p.Ticket, mfa.KindPassword, "password", challengeFixturePassword, "ua", "ip")
			if name == "refresh" {
				if err != nil || out.AccessToken == "" {
					t.Fatal("ordinary rotation invalidated a standing challenge")
				}
				rotated, e := b.signer.Verify(afterRefresh.AccessToken)
				checkRecord(t, e)
				expectEnded(t, a, rotated)
			} else if err == nil || out.AccessToken != "" || out.RefreshToken != "" {
				t.Fatal("proof outlived its original standing")
			}
		})
	}
	for _, first := range []bool{false, true} {
		name := "StepFirst"
		if first {
			name = "ActionFirst"
		}
		t.Run("W2208/Snapshot/"+name, func(t *testing.T) {
			a, b, _, u := pods(t)
			ctx := t.Context()
			now := proofClock(t, a, b)
			_, id := openedStep(t, a, u)
			if id.SessionGeneration != 0 {
				t.Fatal("expected initial generation")
			}
			// A dormant category still checks standing at the write.
			starter, err := a.PlanAction(ctx, id, mfa.Action{Operation: "fixture-write", Target: u.ID, Scope: mfa.AccountScope(), Category: mfa.Credentials})
			checkRecord(t, err)
			*now = now.Add(16 * time.Minute)
			p := requireStep(t, a, id, enrollAction(id), mfa.KindPassword, nil)
			var successor Identity
			step := func() {
				t.Helper()
				if successor.UserID != "" {
					t.Fatal("duplicate replacement")
				}
				res, err := b.VerifyStepUp(ctx, id, p.Ticket, mfa.KindPassword, "password", challengeFixturePassword, "ua", "ip")
				checkRecord(t, err)
				successor, err = b.signer.Verify(res.AccessToken)
				checkRecord(t, err)
			}
			key, err := WithActID(ctx, "")
			checkRecord(t, err)
			if !first && !mongo {
				// The memory backend serializes the whole transaction.
				betweenAdmissionAndWrite(t, a, step)
			}
			entered := false
			_, err = a.WriteStarter(key, starter, nil, func(w Write) error {
				entered = true
				if !first && mongo {
					// The Mongo transaction has already read its actor. A
					// replacement must conflict even for disjoint documents.
					step()
				}
				return nil
			})
			if first {
				if err != nil || !entered {
					t.Fatal("standing action could not win")
				}
				step()
			} else if err == nil || entered != mongo {
				t.Fatal("a stale standing write committed over replacement")
			}
			if successor.UserID != id.UserID {
				t.Fatal("no winning successor")
			}
			if _, err := a.CheckStarter(ctx, starter); err == nil {
				t.Fatal("old starter followed a replacement")
			}
			if _, err := b.CheckStanding(ctx, successor); err != nil {
				t.Fatal("lost successor")
			}
			_, found, err := b.records.acts.history.lookup(ctx, ActID(key), true)
			if err != nil || found != first {
				t.Fatal("receipt did not follow commit order")
			}
		})
	}
	t.Run("W114/CompetingAnswers", func(t *testing.T) {
		a, b, _, u := pods(t)
		now := proofClock(t, a, b)
		_, enrolled := enrollChallengeFixture(t, a, u)
		id, err := a.signer.Verify(enrolled.Session.AccessToken)
		checkRecord(t, err)
		*now = now.Add(16 * time.Minute)
		p := requireStep(t, a, id, enrollAction(id), mfa.KindRecovery, nil)
		type answer struct {
			result LoginResult
			err    error
		}
		ch := make(chan answer, 2)
		start := make(chan struct{})
		for i, s := range []*Service{a, b} {
			go func() {
				<-start
				out, err := s.VerifyStepUp(t.Context(), id, p.Ticket, mfa.KindRecovery, "", enrolled.Codes[i], "ua", "ip")
				ch <- answer{out, err}
			}()
		}
		close(start)
		winners := 0
		for range 2 {
			got := <-ch
			if got.err == nil && got.result.AccessToken != "" && got.result.RefreshToken != "" {
				winners++
			} else if got.err == nil || got.result.AccessToken != "" || got.result.RefreshToken != "" {
				t.Fatal("partial publication")
			}
		}
		remaining, err := b.records.store.Recovery(t.Context(), u.ID)
		if winners != 1 || err != nil || len(remaining.Digests) != len(enrolled.Codes)-1 {
			t.Fatal("answers did not serialize")
		}
	})
}
