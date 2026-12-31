package server

import (
	"net/http/httptest"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/pat"
	"github.com/iterion-cloud/iterion/pkg/secrets"
)

func subscriptionPAT(t *testing.T, s *Server, id auth.Identity) auth.Identity {
	t.Helper()
	now := time.Now().UTC()
	expiry := now.Add(time.Hour)
	w := httptest.NewRecorder()
	_, token, ok := s.mintPATRow(w, subscriptionRequest(dispatchContext(t, id), 0, ""), id, pat.Token{Name: "test", CreatedAt: now, ExpiresAt: &expiry}, "", "1h")
	if !ok {
		t.Fatalf("PAT issuance status %d", w.Code)
	}
	actor, _, err := s.patStanding(t.Context(), token)
	subscriptionCheck(t, err)
	return actor
}

func TestOAuthPresenterConformance(t *testing.T) {
	for _, backend := range []string{"memory", "mongo"} {
		t.Run(backend, func(t *testing.T) {
			p := newSubscriptionPods(t, backend)
			slot := oauthSlot{p.actor.UserID, secrets.OAuthKindClaudeCode, 1}
			t.Run("refresh", func(t *testing.T) {
				calls := 0
				subscriptionIssuer(t, p, &calls, nil)
				session, refresh := subscriptionLogin(t, p.a)
				pending := subscriptionStart(t, p.a, session, slot)
				next, err := p.b.authSvc.Refresh(t.Context(), refresh, "ua", "ip")
				subscriptionCheck(t, err)
				id, err := p.b.signer.Verify(next.AccessToken)
				subscriptionCheck(t, err)
				if id.SessionLineage != session.SessionLineage {
					t.Fatal("fixture changed roots")
				}
				body := `{"code":"fixture#` + pending.State + `","state":"` + pending.State + `"}`
				w := subscriptionFinish(p.b, dispatchContext(t, id), slot, body)
				if w.Code != 200 || calls != 1 {
					t.Fatalf("same lineage status %d calls %d", w.Code, calls)
				}
			})
			t.Run("no-deadline", func(t *testing.T) {
				calls := 0
				subscriptionIssuer(t, p, &calls, nil)
				id := p.actor
				id.ExpiresAt = time.Time{}
				w := httptest.NewRecorder()
				p.a.startOAuthForOwner(w, subscriptionRequest(dispatchContext(t, id), slot.Rank, ""), slot.Owner, slot.Kind)
				if w.Code < 400 || calls != 0 {
					t.Fatalf("missing deadline status %d", w.Code)
				}
			})
			for _, point := range []string{"logout", "revoke-before", "revoke-after"} {
				t.Run(point, func(t *testing.T) {
					calls := 0
					session, refresh := subscriptionLogin(t, p.a)
					actor, other := subscriptionPAT(t, p.a, session), subscriptionPAT(t, p.b, session)
					revoke := func() error { return p.a.pats.Revoke(t.Context(), actor.CredentialID, time.Now().UTC()) }
					subscriptionIssuer(t, p, &calls, func() error {
						if point == "revoke-after" {
							subscriptionCheck(t, revoke())
						}
						return nil
					})
					subscriptionSave(t, p.a, slot, "original")
					subscriptionStart(t, p.a, actor, slot)
					for _, presenter := range []auth.Identity{session, other} {
						if w := subscriptionFinish(p.b, dispatchContext(t, presenter), slot, bareOAuthCode); w.Code < 400 || calls != 0 {
							t.Fatalf("different presenter status %d calls %d", w.Code, calls)
						}
					}
					subscriptionCheck(t, p.b.authSvc.Logout(t.Context(), refresh))
					if point == "revoke-before" {
						p.hook.before = func() { subscriptionCheck(t, revoke()) }
					}
					w := subscriptionFinish(p.b, dispatchContext(t, actor), slot, bareOAuthCode)
					same := string(subscriptionRead(t, p.a, slot).SealedPayload) == "original"
					if point == "logout" {
						if w.Code != 200 || calls != 1 || same {
							t.Fatalf("browser logout status %d calls %d", w.Code, calls)
						}
						return
					}
					if w.Code < 400 || !same || point == "revoke-before" && calls != 0 || point == "revoke-after" && calls != 1 {
						t.Fatalf("revoked PAT status %d calls %d", w.Code, calls)
					}
				})
			}
		})
	}
}

// A super-admin also holds local grants. A local grant lost and then
// restored cannot be replaced with platform authority or a new grant.
func TestOAuthGrantConformance(t *testing.T) {
	for _, backend := range []string{"memory", "mongo"} {
		t.Run(backend, func(t *testing.T) {
			p := newSubscriptionPods(t, backend)
			ctx := t.Context()
			st := p.b.authStore()
			actor := p.actor
			scopes := p.scopes(t)
			for _, scope := range []string{"team", "org"} {
				for _, point := range []string{"before", "after", "created", "unrelated"} {
					t.Run(scope+"/"+point, func(t *testing.T) {
						slot := oauthSlot{scopes[scope], secrets.OAuthKindClaudeCode, 3}
						if point == "unrelated" {
							slot.Owner = actor.UserID
						}
						if point == "created" {
							slot.Rank = 4
						}
						rewrite := func() {
							if scope == "team" {
								m, err := st.GetMembership(ctx, actor.UserID, actor.TeamID)
								subscriptionCheck(t, err)
								subscriptionCheck(t, st.DeleteMembership(ctx, actor.UserID, actor.TeamID))
								subscriptionCheck(t, st.UpsertMembership(ctx, m))
								return
							}
							m, err := st.GetOrgMembership(ctx, actor.UserID, actor.OrgID)
							subscriptionCheck(t, err)
							subscriptionCheck(t, st.DeleteOrgMembership(ctx, actor.UserID, actor.OrgID))
							subscriptionCheck(t, st.UpsertOrgMembership(ctx, m))
						}
						calls := 0
						subscriptionIssuer(t, p, &calls, func() error {
							if point == "after" {
								rewrite()
							}
							return nil
						})
						if point != "created" {
							subscriptionSave(t, p.a, slot, "original")
						}
						subscriptionStart(t, p.a, actor, slot)
						switch point {
						case "created":
							subscriptionSave(t, p.b, slot, "original")
						case "before", "unrelated":
							rewrite()
						}
						w := subscriptionFinish(p.b, dispatchContext(t, actor), slot, bareOAuthCode)
						same := string(subscriptionRead(t, p.a, slot).SealedPayload) == "original"
						if point == "unrelated" {
							if w.Code != 200 || calls != 1 || same {
								t.Fatalf("unrelated grant status %d calls %d", w.Code, calls)
							}
							return
						}
						if w.Code < 400 || !same || point == "after" && calls != 1 || point != "after" && calls != 0 {
							t.Fatalf("stale grant or absent slot status %d calls %d", w.Code, calls)
						}
					})
				}
			}
		})
	}
}
