package auth

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

func pendingAccountLink(t *testing.T, s *Service, id Identity, provider string) oidc.PendingAuth {
	t.Helper()
	started, err := s.StartLink(t.Context(), id, provider)
	checkRecord(t, err)
	return oidc.PendingAuth{LinkStart: started, Provider: provider, LinkUserID: id.UserID, LinkSessionLineage: id.SessionLineage, LinkSessionGeneration: id.SessionGeneration}
}

func TestStepUpActions(t *testing.T) {
	t.Run("W275/PermanentRole", permanentRoleBeforeRecords)
	stepAccountActions(t, memoryActPods)
}
func TestMongoStepUpActions(t *testing.T) { stepAccountActions(t, mongoActPods) }

func stepAccountActions(t *testing.T, pods atomicPods) {
	for _, test := range []string{"PAT", "sameProvider", "held", "noLink", "oldest"} {
		t.Run("W57/SignOutDelta/"+test, func(t *testing.T) {
			a, b, _, u := pods(t)
			now := proofClock(t, a, b)
			ctx := t.Context()
			_, id := openedStep(t, a, u)
			ext := oidc.ExternalUser{Provider: "google", Subject: "account", Email: u.Email, AuthTime: *now}
			if test == "held" {
				id = completeEnrollment(t, b, id)
			}
			if test == "oldest" {
				ext.Email = "external@example.test"
				id = verifiedLinkLogin(t, a, ext)
			}
			armProofs(*now, a, b)
			if test != "noLink" && test != "oldest" {
				linkFixture(t, b, id, ext)
			}
			caller := id
			switch test {
			case "sameProvider":
				caller = verifiedLinkLogin(t, a, ext)
			case "PAT":
				caller = partialPersonalRow(t, a, id)
			case "noLink":
				*now = now.Add(16 * time.Minute)
			case "oldest":
				// With no password the oldest link must survive even if it is
				// marked session-written. It is not part of the removal delta.
				row, err := a.store.GetOIDCLink(ctx, ext.Provider, ext.Subject)
				checkRecord(t, err)
				row.SessionLineage = id.SessionLineage
				checkRecord(t, b.store.UpsertOIDCLink(ctx, row))
			}
			end, err := a.EndSessionsAndWhatTheyMinted(WithIdentity(ctx, caller), id.UserID, nil)
			_, readErr := b.store.GetOIDCLink(ctx, ext.Provider, ext.Subject)
			switch test {
			case "PAT", "sameProvider":
				if test == "PAT" && !errors.Is(err, ErrPATPolicy) || test == "sameProvider" && !errors.Is(err, ErrStepUp) || end.Raised || readErr != nil {
					t.Fatal("refused link removal was not atomic")
				}
				_, err = b.CheckStanding(ctx, id)
				checkRecord(t, err)
			case "held":
				checkRecord(t, err)
				if !end.Raised || end.SSOLinks != 1 || !errors.Is(readErr, identity.ErrNotFound) {
					t.Fatal("held proof did not authorize link removal")
				}
			default:
				checkRecord(t, err)
				if !end.Raised || end.SSOLinks != 0 || test == "oldest" && readErr != nil {
					t.Fatal("wrong access-only delta")
				}
			}
		})
	}
	for _, test := range []string{"unlink", "signout", "reuse"} {
		t.Run("W210/LinkDebt/"+test, func(t *testing.T) {
			a, b, _, u := pods(t)
			now := proofClock(t, a, b)
			ctx := t.Context()
			login, id := openedStep(t, a, u)
			ext := oidc.ExternalUser{Provider: "google", Subject: "debt", Email: u.Email}
			armProofs(*now, a, b)
			linkFixture(t, b, id, ext)
			switch test {
			case "unlink":
				checkRecord(t, b.UnlinkExternal(WithIdentity(ctx, id), u.ID, ext.Provider, ext.Subject))
			case "signout":
				_, err := b.EndSessionsAndWhatTheyMinted(WithIdentity(ctx, id), u.ID, nil)
				checkRecord(t, err)
			case "reuse":
				row, err := a.sessionByHash(ctx, HashRefreshToken(login.RefreshToken))
				checkRecord(t, err)
				if !errors.Is(b.reuseDetected(ctx, row), ErrSessionRevoked) {
					t.Fatal("automatic retirement failed")
				}
			}
			if _, err := a.store.GetOIDCLink(ctx, ext.Provider, ext.Subject); !errors.Is(err, identity.ErrNotFound) {
				t.Fatal("removed link survived")
			}
			after, err := a.store.GetUser(ctx, u.ID)
			checkRecord(t, err)
			if after.Provenance == nil || (len(after.Provenance.Removed) > 0) != (test == "reuse") {
				t.Fatal("authorized and automatic removal have the same debt")
			}
		})
	}
	t.Run("W2101/LastLink", func(t *testing.T) { parallelUnlink(t, pods) })
	stepLinkReturn(t, pods)
}

func stepLinkReturn(t *testing.T, pods atomicPods) {
	for _, test := range []string{"before-arm", "after-arm", "during-commit", "expired", "prior-logout", "after-logout", "moved", "other-user", "other-root", "other-provider", "absent", "commit"} {
		t.Run("LinkReturn/"+test, func(t *testing.T) {
			a, b, _, u := pods(t)
			now := proofClock(t, a, b)
			ctx := t.Context()
			login, id := openedStep(t, a, u)
			ext := oidc.ExternalUser{Provider: "google", Subject: "flow", Email: u.Email}
			pending := pendingAccountLink(t, a, id, ext.Provider)
			switch test {
			case "before-arm", "after-arm", "during-commit":
				pending.LinkStart = oidc.LinkStart{}
			case "expired":
				*now = id.ExpiresAt
			case "prior-logout":
				checkRecord(t, b.Logout(ctx, login.RefreshToken))
			}
			if test != "before-arm" && test != "during-commit" {
				armProofs(*now, a, b)
			}
			authorized, err := b.ResumeLink(ctx, pending)
			if test == "prior-logout" || test == "expired" || test == "after-arm" {
				if err == nil {
					t.Fatal("stale authorization admitted before exchange")
				}
				return
			}
			checkRecord(t, err)
			switch test {
			case "during-commit":
				betweenAdmissionAndWrite(t, b, func() { armProofs(*now, a, b) })
			case "absent":
				authorized = ctx
			case "other-user":
				id.UserID = "other"
			case "other-root":
				_, id = openedStep(t, a, u)
			case "other-provider":
				ext.Provider = "github"
			case "after-logout":
				checkRecord(t, a.Logout(ctx, login.RefreshToken))
			case "moved":
				checkRecord(t, a.records.acts.runner.Run(ctx, func(tx context.Context) error {
					_, err := a.store.WriteCredential(tx, u.ID, identity.CredentialWrite{Standing: true})
					return err
				}))
			}
			written, err := b.ConnectExternal(authorized, ext, id.UserID, id.SessionLineage, id.SessionGeneration)
			_, readErr := a.store.GetOIDCLink(ctx, ext.Provider, ext.Subject)
			if test == "before-arm" || test == "commit" {
				if err != nil || !written.Created || readErr != nil {
					t.Fatal("authorized connection failed")
				}
			} else if err == nil || written.Created || !errors.Is(readErr, identity.ErrNotFound) {
				t.Fatal("exchange no longer had standing at commit")
			}
		})
	}
}

func TestEmailConfirmationPolicy(t *testing.T)      { emailConfirmationPolicy(t, memoryActPods) }
func TestMongoEmailConfirmationPolicy(t *testing.T) { emailConfirmationPolicy(t, mongoActPods) }

// The public confirmation can arrive from a different browser. Evaluate
// the requester's original proofs, never any identity at the receiving end.
func emailConfirmationPolicy(t *testing.T, pods atomicPods) {
	for _, name := range []string{"dormant", "fresh", "boundary", "late", "tightened", "revoked", "expired", "replaced"} {
		t.Run(name, func(t *testing.T) {
			a, b, admin, u := pods(t)
			ctx := t.Context()
			now := proofClock(t, a, b)
			box := &captureMailer{}
			a.mailer, b.mailer = box, box
			a.publicURL = "https://iterion.example.test"
			if db := a.records.backfill.DB; db != nil {
				store := NewMongoEmailChangeStore(db)
				checkRecord(t, store.EnsureSchema(ctx))
				a.emailChanges, b.emailChanges = store, NewMongoEmailChangeStore(db)
			} else {
				a.emailChanges = NewMemoryEmailChangeStore()
				b.emailChanges = a.emailChanges
			}
			if name == "tightened" {
				admin = completeEnrollment(t, a, admin)
			}
			if name != "dormant" {
				armProofs(*now, a, b)
			}
			if name == "expired" {
				a.signer.accessTTL = time.Minute
			}
			login, id := openedStep(t, a, u)
			const target = "destination@example.test"
			request := func(actor Identity) string {
				t.Helper()
				_, err := a.RequestEmailChange(WithIdentity(ctx, actor), u.ID, challengeFixturePassword, target)
				checkRecord(t, err)
				msgs := (&emailChangeFixture{mailer: box}).sentTo(target)
				if len(msgs) == 0 {
					t.Fatal("missing confirmation")
				}
				body := msgs[len(msgs)-1].TextBody
				i := strings.Index(body, EmailChangeTokenPrefix)
				if i < 0 {
					t.Fatal("missing link")
				}
				return strings.Fields(body[i:])[0]
			}
			link := request(id)
			delay := time.Minute
			switch name {
			case "boundary":
				delay = 15 * time.Minute
			case "late", "dormant", "replaced":
				delay = 15*time.Minute + time.Millisecond
			case "tightened":
				age := int64(300)
				spec := mfa.PolicySpec{Categories: map[mfa.Category]mfa.CategoryRule{mfa.AccountSecurity: {MaxAgeSeconds: &age}}}
				_, err := a.PutMFAPolicy(policyRequest(t, a, admin), admin, mfa.PlatformScope(), mfa.PolicyChange{Policy: &spec})
				checkRecord(t, err)
				delay = 6 * time.Minute
			case "revoked":
				checkRecord(t, a.Logout(ctx, login.RefreshToken))
			case "expired":
				// The door outlives the access token that asked for it: the
				// confirmation is judged on the requesting lineage and the
				// current account_security policy, not on that token's
				// expiry (operator arbitration, 2026-12-19).
				delay = 2 * time.Minute
			}
			*now = now.Add(delay)
			replace := func() Identity {
				t.Helper()
				p := requireStep(t, a, id, accountAction("change-email", id.UserID), mfa.KindPassword, nil)
				proven, err := b.VerifyStepUp(ctx, id, p.Ticket, mfa.KindPassword, "password", challengeFixturePassword, "ua", "ip")
				checkRecord(t, err)
				next, err := a.signer.Verify(proven.AccessToken)
				checkRecord(t, err)
				return next
			}
			if name == "replaced" {
				replace()
			}
			act, err := WithActID(ctx, "")
			checkRecord(t, err)
			result, err := b.ConfirmEmailChange(act, link)
			live := standingAccount(t, a, u.ID)
			switch name {
			case "fresh", "boundary", "dormant", "expired":
				if err != nil || result.User.Email != target || live.Email != target {
					t.Fatal("valid confirmation refused")
				}
				*now = now.Add(16 * time.Minute)
				again, err := a.ConfirmEmailChange(act, link)
				if err != nil || !again.Replayed || again.User.Email != "" {
					t.Fatal("did not return only the receipt")
				}
			default:
				if !errors.Is(err, ErrEmailChangeLinkInvalid) || result.User.Email != "" || live.Email != u.Email {
					t.Fatal("address changed or wrong public refusal")
				}
				pending, err := a.emailChanges.GetByTokenHash(ctx, HashRefreshToken(link))
				if err != nil || pending.ConsumedAt != nil {
					t.Fatal("refusal consumed pending change")
				}
				if name == "late" {
					next := replace()
					fresh := request(next)
					retry, err := WithActID(ctx, "")
					checkRecord(t, err)
					updated, err := b.ConfirmEmailChange(retry, fresh)
					if err != nil || updated.User.Email != target {
						t.Fatal("new proof and new link could not change address")
					}
				}
			}
		})
	}
}
