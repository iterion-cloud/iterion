package auth

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

func TestStepUpProvider(t *testing.T) { stepUpProvider(t, memoryActPods) }

func TestMongoStepUpProvider(t *testing.T) { stepUpProvider(t, mongoActPods) }

func stepUpProvider(t *testing.T, pods atomicPods) {
	for _, name := range []string{"browser", "desktop"} {
		t.Run(name, func(t *testing.T) {
			a, b, _, _ := pods(t)
			ctx := t.Context()
			now := proofClock(t, a, b)
			ext := oidc.ExternalUser{Provider: "sso", Subject: "provider-one", Email: "step-link@example.test", AuthTime: now.Add(-16 * time.Minute)}
			open, err := a.LoginWithExternal(ctx, ext, "ua", "ip")
			checkRecord(t, err)
			id, err := a.signer.Verify(open.AccessToken)
			checkRecord(t, err)
			initial := matrixProofs(t, a, id)
			if len(initial) != 1 || !initial[0].AssertedTime || !initial[0].At.Equal(ext.AuthTime) {
				t.Fatal("opening used callback time despite ID token assertion")
			}
			// A deployment with no capable connector cannot offer the link.
			action := enrollAction(id)
			_, err = b.PlanAction(ctx, id, action)
			bound, ok := StepUpAction(err)
			if !ok {
				t.Fatal("expired opening proof counted")
			}
			none, err := b.IssueStepUp(ctx, id, bound, nil)
			if err != nil || none.Challenge != nil {
				t.Fatal("offered an unsupported timed method")
			}
			prompt := func() mfa.Prompt {
				return requireStep(t, a, id, action, mfa.KindLink, func(_ context.Context, provider string, age time.Duration) (bool, error) {
					return provider == ext.Provider && age == 15*time.Minute, nil
				})
			}
			begin := func() oidc.LinkAnswer {
				p := prompt()
				f := identity.LinkCredentialID(ext.Provider, ext.Subject)
				if _, err := a.BeginLinkAnswer(ctx, p.Ticket, f); !errors.Is(err, mfa.ErrExpiredChallenge) {
					t.Fatal("step-up link started an opening")
				}
				pending, err := b.BeginStepUpLink(ctx, id, p.Ticket, f)
				checkRecord(t, err)
				if !pending.StartedAt.Equal(*now) || pending.MaximumAge != 15*time.Minute {
					t.Fatal("provider request lost age or start")
				}
				if err := b.CheckStepUpLink(ctx, pending, &id); err != nil {
					t.Fatal("challenge is not redeemable on the other pod")
				}
				return pending
			}
			p := begin()
			if out, err := a.FinishLinkAnswer(ctx, p, ext, "ua", "ip"); err == nil || out.AccessToken != "" {
				t.Fatal("provider answer opened a session")
			}
			otherLogin, err := b.LoginWithExternal(ctx, ext, "ua", "ip")
			checkRecord(t, err)
			other, err := a.signer.Verify(otherLogin.AccessToken)
			checkRecord(t, err)
			if err := b.CheckStepUpLink(ctx, p, &other); err == nil {
				t.Fatal("provider continuation followed another browser session")
			}
			mismatch := p
			mismatch.MaximumAge++
			if err := a.CheckStepUpLink(ctx, mismatch, &id); err == nil {
				t.Fatal("changed requested age accepted")
			}
			refuse := func(pending oidc.LinkAnswer, answer oidc.ExternalUser) {
				t.Helper()
				if name == "desktop" {
					if d, err := a.DeferLinkAnswer(ctx, pending, answer); err == nil || d.UserID != "" {
						t.Fatal("invalid provider proof reached desktop redemption")
					}
					return
				}
				if out, err := b.FinishStepUpLink(ctx, id, pending, answer, "ua", "ip"); err == nil || out.AccessToken != "" {
					t.Fatal("invalid provider proof accepted")
				}
			}
			for _, at := range []time.Time{{}, p.StartedAt.Add(-p.MaximumAge - time.Millisecond), now.Add(time.Millisecond)} {
				bad := ext
				bad.AuthTime = at
				refuse(p, bad)
			}
			bad := ext
			bad.Subject = "substitute"
			bad.AuthTime = *now
			refuse(p, bad)
			if _, err := b.store.GetOIDCLink(ctx, ext.Provider, bad.Subject); !errors.Is(err, identity.ErrNotFound) {
				t.Fatal("verification linked a new identity")
			}
			// Equality passes the initial request check but not a later action.
			p = begin()
			ext.AuthTime = p.StartedAt.Add(-p.MaximumAge)
			*now = now.Add(time.Millisecond)
			if name == "desktop" {
				deferred, err := b.DeferLinkAnswer(ctx, p, ext)
				checkRecord(t, err)
				if out, err := a.RedeemDesktopLogin(ctx, deferred, "ua", "ip"); err == nil || out.AccessToken != "" {
					t.Fatal("desktop proof expired before redemption")
				}
			} else {
				refuse(p, ext)
			}
			p = begin()
			ext.AuthTime = p.StartedAt.Add(-p.MaximumAge)
			var result LoginResult
			if name == "desktop" {
				deferred, err := a.DeferLinkAnswer(ctx, p, ext)
				checkRecord(t, err)
				if _, err := a.CheckStanding(ctx, id); err != nil {
					t.Fatal("unredeemed proof replaced session")
				}
				result, err = b.RedeemDesktopLogin(ctx, deferred, "ua", "ip")
				checkRecord(t, err)
			} else {
				result, err = b.FinishStepUpLink(ctx, id, p, ext, "ua", "ip")
				checkRecord(t, err)
			}
			next, err := a.signer.Verify(result.AccessToken)
			checkRecord(t, err)
			proofs := matrixProofs(t, a, next)
			if len(proofs) != 2 || !proofs[1].AssertedTime || proofs[1].Opening || !proofs[1].At.Equal(ext.AuthTime) || proofs[1].Level != mfa.AAL1 {
				t.Fatal("provider time, use or trust changed")
			}
			if _, err := a.PlanAction(ctx, next, action); err != nil {
				t.Fatal("exact age boundary rejected")
			}
			*now = now.Add(time.Millisecond)
			if _, err := a.PlanAction(ctx, next, action); !errors.Is(err, ErrStepUp) {
				t.Fatal("provider proof stale at actual action")
			}
			expectEnded(t, a, id)
		})
	}
}

func TestOpeningLinkTime(t *testing.T)      { openingLinkTime(t, memoryActPods) }
func TestMongoOpeningLinkTime(t *testing.T) { openingLinkTime(t, mongoActPods) }

func openingLinkTime(t *testing.T, pods atomicPods) {
	for _, client := range []string{"browser", "desktop"} {
		for _, source := range []string{"assertion", "callback"} {
			t.Run(client+"/"+source, func(t *testing.T) {
				a, b, _, u := pods(t)
				ctx := t.Context()
				now := proofClock(t, a, b)
				id := signInForAct(t, a, u, challengeFixturePassword)
				ext := oidc.ExternalUser{Provider: "sso", Subject: "secondary", Email: u.Email}
				linkFixture(t, b, id, ext)
				row, err := a.store.GetUser(ctx, u.ID)
				checkRecord(t, err)
				provenance := row.Provenance.Clone()
				provenance.Sticky = true
				_, err = b.store.PatchUser(ctx, u.ID, identity.UserPatch{Provenance: provenance})
				checkRecord(t, err)
				armProofs(*now, a, b)
				askReset(t, a, u)
				result, err := b.ConfirmPasswordReset(ctx, "synthetic", replacementPassword, "ua", "ip")
				var question *ChallengeError
				if !errors.As(err, &question) || len(question.Prompt.Factors) != 1 || question.Prompt.Factors[0].Kind != mfa.KindLink || result.AccessToken != "" || result.RefreshToken != "" {
					t.Fatal("missing opening link challenge")
				}
				prompt := question.Prompt
				factorID := identity.LinkCredentialID(ext.Provider, ext.Subject)
				pending, err := a.BeginLinkAnswer(ctx, prompt.Ticket, factorID)
				checkRecord(t, err)
				if _, _, err = a.records.factors.StepLinkBinding(ctx, pending.Challenge, factorID); !errors.Is(err, mfa.ErrExpiredChallenge) {
					t.Fatal("opening accepted as a step-up")
				}
				*now = now.Add(time.Second)
				want := *now
				if source == "assertion" {
					ext.AuthTime = now.Add(-time.Hour)
					want = ext.AuthTime
				}
				future := ext
				future.AuthTime = now.Add(time.Nanosecond)
				if client == "desktop" {
					if source == "callback" {
						if bad, err := b.DeferLinkAnswer(ctx, pending, future); !errors.Is(err, mfa.ErrBadCode) || bad.Primary != nil {
							t.Error("future assertion deferred")
						}
					}
					deferred, err := b.DeferLinkAnswer(ctx, pending, ext)
					checkRecord(t, err)
					if source == "callback" {
						ahead := deferred.Primary.Clone()
						ahead.At = now.Add(time.Millisecond)
						prepared, err := a.records.factors.PrepareLink(ctx, pending.Challenge, factorID, func(mfa.Binding, mfa.Choice) (mfa.Proof, error) { return ahead, nil })
						if !errors.Is(err, mfa.ErrBadCode) || prepared != nil {
							t.Fatal("future proof passed preparation")
						}
					}
					*now = now.Add(time.Second)
					result, err = a.RedeemDesktopLogin(ctx, deferred, "ua", "ip")
					checkRecord(t, err)
				} else {
					if source == "callback" {
						if bad, err := b.FinishLinkAnswer(ctx, pending, future, "ua", "ip"); !errors.Is(err, mfa.ErrBadCode) || bad.AccessToken != "" {
							t.Error("future assertion opened a session")
							return
						}
					}
					result, err = b.FinishLinkAnswer(ctx, pending, ext, "ua", "ip")
					checkRecord(t, err)
				}
				next, err := a.signer.Verify(result.AccessToken)
				checkRecord(t, err)
				proofs := matrixProofs(t, a, next)
				if len(proofs) != 2 || proofs[1].Method != mfa.KindLink || proofs[1].Level != mfa.AAL1 || !proofs[1].Opening || proofs[1].FactorID != factorID || proofs[1].Challenge != proofs[0].Challenge {
					t.Fatal("link changed use, trust or identity")
				}
				if proofs[1].AssertedTime != (source == "assertion") || !proofs[1].At.Equal(want) {
					t.Fatal("incorrect provider proof time or source")
				}
			})
		}
	}
}
