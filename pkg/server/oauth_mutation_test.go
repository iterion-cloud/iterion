package server

import (
	"context"
	"errors"
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/credpool"
	"github.com/iterion-cloud/iterion/pkg/secrets"
)

const subscriptionPaste = `{"tokens":{"access_token":"synthetic","refresh_token":"fixture","account_id":"test","expires_in":3600},"auth_mode":"chatgpt"}`

func subscriptionPrefixes(actor auth.Identity) map[string]string {
	return map[string]string{"account": "/api/me", "team": "/api/teams/" + actor.TeamID, "org": "/api/orgs/" + actor.OrgID, "platform": "/api/admin/llm"}
}

func subscriptionHTTP(s *Server, method, target, bearer, body, act string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Content-Type", "application/json")
	if act != "" {
		req.Header.Set("Idempotency-Key", act)
	}
	w := httptest.NewRecorder()
	s.handler.ServeHTTP(w, req)
	return w
}

func TestOAuthMutationConformance(t *testing.T) {
	for _, backend := range []string{"memory", "mongo"} {
		t.Run(backend, func(t *testing.T) {
			p := newSubscriptionPods(t, backend)
			p.a.cfg.AnthropicOAuthClientID = "fixture"
			prefixes := subscriptionPrefixes(p.actor)
			success, err := p.b.authSvc.Login(t.Context(), fixtureEmail, fixturePassword, "ua", "ip")
			subscriptionCheck(t, err)
			for scope, owner := range p.scopes(t) {
				t.Run(scope, func(t *testing.T) {
					for _, op := range []string{"start", "paste", "rename", "delete", "replaced", "rename-replaced", "delete-replaced"} {
						t.Run(op, func(t *testing.T) {
							session, err := p.a.authSvc.Login(t.Context(), fixtureEmail, fixturePassword, "ua", "ip")
							subscriptionCheck(t, err)
							slot := oauthSlot{owner, secrets.OAuthKindCodex, 2}
							method, path, body := "POST", "/credentials", subscriptionPaste
							switch op {
							case "start":
								slot.Kind = secrets.OAuthKindClaudeCode
								path, body = "/authorize/start", ""
							case "rename", "rename-replaced":
								method, path, body = "PATCH", "", `{"account_label":"name"}`
							case "delete", "delete-replaced":
								method, path, body = "DELETE", "", ""
							}
							target := prefixes[scope] + "/oauth/" + string(slot.Kind) + path + "?rank=2"
							subscriptionSave(t, p.a, slot, "original")
							want := "original"
							p.hook.before = func() { subscriptionCheck(t, p.b.authSvc.Logout(t.Context(), session.RefreshToken)) }
							if strings.HasSuffix(op, "replaced") {
								want = "other"
								p.hook.before = func() { subscriptionSave(t, p.b, slot, want) }
							}
							call := func(bearer string) *httptest.ResponseRecorder {
								return subscriptionHTTP(p.a, method, target, bearer, body, "")
							}
							w := call(session.AccessToken)
							if p.hook.before != nil || w.Code < 400 || w.Header().Get("Idempotency-Key") == "" || strings.Contains(w.Body.String(), "fingerprint") {
								t.Fatalf("refusal status %d reached transaction %t", w.Code, p.hook.before == nil)
							}
							row := subscriptionRead(t, p.b, slot)
							if row.AccountLabel != "" || string(row.SealedPayload) != want {
								t.Fatal("refusal changed connection")
							}
							if op == "start" {
								if _, err := p.b.oauthPending.Inspect(t.Context(), owner, slot.Kind); !errors.Is(err, secrets.ErrOAuthPendingNotFound) {
									t.Fatal("refusal published pending authorization")
								}
							}
							w = call(success.AccessToken)
							if w.Code < 200 || w.Code >= 300 || strings.Contains(w.Body.String(), "synthetic") {
								t.Fatalf("authorized status %d", w.Code)
							}
							switch op {
							case "start":
								pending, err := p.b.oauthPending.Inspect(t.Context(), owner, slot.Kind)
								subscriptionCheck(t, err)
								if pending.StarterID != p.actor.UserID || len(pending.SealedStarter) == 0 {
									t.Fatal("wrong starter")
								}
							case "delete", "delete-replaced":
								if _, err := p.b.oauthStore.GetByID(t.Context(), row.ID); !errors.Is(err, secrets.ErrOAuthNotFound) {
									t.Fatal("connection not deleted")
								}
							case "rename", "rename-replaced":
								latest := subscriptionRead(t, p.b, slot)
								if latest.AccountLabel != "name" || !row.SameCredential(latest) {
									t.Fatal("wrong rename")
								}
							default:
								if row.SameCredential(subscriptionRead(t, p.b, slot)) {
									t.Fatal("missing reconnect")
								}
							}
						})
					}
				})
			}
		})
	}
}

type refusedOAuthDelete struct{ secrets.OAuthStore }

func (s refusedOAuthDelete) Delete(ctx context.Context, id string) error {
	if err := s.OAuthStore.Delete(ctx, id); err != nil {
		return err
	}
	return auth.ErrCredentialNotDurable
}

func TestOAuthDeletePledgeConformance(t *testing.T) {
	for _, backend := range []string{"memory", "mongo"} {
		t.Run(backend, func(t *testing.T) {
			p := newSubscriptionPods(t, backend)
			slot := oauthSlot{p.actor.UserID, secrets.OAuthKindCodex, 0}
			subscriptionSave(t, p.a, slot, "original")
			id := credpool.OAuthPledgeID(slot.Owner, string(slot.Kind))
			subscriptionCheck(t, p.a.credPoolPledges.Upsert(t.Context(), credpool.Pledge{ID: id, PoolID: "p", UserID: slot.Owner, Credential: credpool.Credential{Source: credpool.SourceOAuth, Ref: string(slot.Kind)}, Enabled: true}))
			remove := func() int {
				w := httptest.NewRecorder()
				p.a.deleteOAuthForOwner(w, subscriptionRequest(dispatchContext(t, p.actor), 0, ""), slot.Owner, slot.Kind)
				return w.Code
			}
			store := p.a.oauthStore
			p.a.oauthStore = refusedOAuthDelete{store}
			if status := remove(); status != 503 {
				t.Fatalf("refusal status %d", status)
			}
			subscriptionRead(t, p.b, slot)
			if _, err := p.b.credPoolPledges.Get(t.Context(), id); err != nil {
				t.Fatal("pledge lost on rollback")
			}
			p.a.oauthStore = store
			if status := remove(); status != 204 {
				t.Fatalf("deletion status %d", status)
			}
			if _, err := p.b.credPoolPledges.Get(t.Context(), id); !errors.Is(err, credpool.ErrNotFound) {
				t.Fatal("pledge survived deletion")
			}
		})
	}
}

// Exercise the registered route, admission, real one-send exchange,
// fenced publish and replay on another replica as a single request path.
func TestOAuthWireConformance(t *testing.T) {
	for _, backend := range []string{"memory", "mongo"} {
		t.Run(backend, func(t *testing.T) {
			p := newSubscriptionPods(t, backend)
			p.a.cfg.CodexOAuthClientID = "fixture"
			p.b.cfg.CodexOAuthClientID = "fixture"
			prefixes := subscriptionPrefixes(p.actor)
			session, err := p.a.authSvc.Login(t.Context(), fixtureEmail, fixturePassword, "ua", "ip")
			subscriptionCheck(t, err)
			for scope, owner := range p.scopes(t) {
				for _, kind := range []secrets.OAuthKind{secrets.OAuthKindClaudeCode, secrets.OAuthKindCodex} {
					t.Run(scope+"/"+string(kind), func(t *testing.T) {
						slot := oauthSlot{owner, kind, 2}
						calls := 0
						lose := false
						subscriptionIssuer(t, p, &calls, func() error {
							if lose {
								return io.ErrUnexpectedEOF
							}
							return nil
						})
						request := func(pod *Server, op, body, act string, status int) string {
							t.Helper()
							target := prefixes[scope] + "/oauth/" + string(slot.Kind) + "/" + op + "?rank=2"
							w := subscriptionHTTP(pod, "POST", target, session.AccessToken, body, act)
							key := w.Header().Get("Idempotency-Key")
							if w.Code != status || key == "" || strings.Contains(w.Body.String(), "synthetic") {
								t.Fatalf("%s status %d calls %d", op, w.Code, calls)
							}
							if act != "" && (act != key || strings.Contains(w.Body.String(), "fingerprint") || strings.Contains(w.Body.String(), "authorize_url")) {
								t.Fatal("unsafe or mismatched replay")
							}
							return key
						}
						if kind == secrets.OAuthKindClaudeCode {
							start := request(p.a, "authorize/start", "", "", 200)
							request(p.b, "authorize/start", "", start, 200)
							finish := request(p.b, "authorize/complete", bareOAuthCode, "", 200)
							request(p.a, "authorize/complete", bareOAuthCode, finish, 200)
							if calls != 1 {
								t.Fatalf("redemptions %d", calls)
							}
						} else {
							paste := request(p.a, "credentials", subscriptionPaste, "", 200)
							request(p.b, "credentials", subscriptionPaste, paste, 200)
							if calls != 0 {
								t.Fatal("paste called issuer")
							}
						}
						calls = 0
						row := subscriptionRead(t, p.b, slot)
						handoff := request(p.a, "refresh", "", "", 200)
						request(p.b, "refresh", "", handoff, 202)
						fresh := subscriptionRead(t, p.b, slot)
						if calls != 1 || row.SameCredential(fresh) || fresh.RefreshClaimOwner != "" || fresh.RefreshNotBefore != nil {
							t.Fatalf("renewal calls %d", calls)
						}
						lose = true
						attempt := request(p.b, "refresh", "", "", 503)
						request(p.a, "refresh", "", attempt, 202)
						request(p.a, "refresh", "", "", 409)
						pending := subscriptionRead(t, p.a, slot)
						if calls != 2 || !pending.ManuallyReservedBy(pending.RefreshClaimOwner) || !fresh.SameCredential(pending) {
							t.Fatalf("uncertain renewal calls %d", calls)
						}
					})
				}
			}
		})
	}
}

func TestOAuthSlotConformance(t *testing.T) {
	for _, backend := range []string{"memory", "mongo"} {
		t.Run(backend, func(t *testing.T) {
			p := newSubscriptionPods(t, backend)
			for _, kind := range []secrets.OAuthKind{secrets.OAuthKindClaudeCode, secrets.OAuthKindCodex} {
				for _, scenario := range []string{"legacy-id", "foreign-id"} {
					t.Run(string(kind)+"/"+scenario, func(t *testing.T) {
						calls := 0
						subscriptionIssuer(t, p, &calls, nil)
						slot := oauthSlot{p.actor.UserID, kind, 3}
						original := secrets.OAuthRecord{UserID: slot.Owner, Rank: slot.Rank, Kind: kind, ID: "legacy-" + string(kind), SealedPayload: []byte("original")}
						if scenario == "foreign-id" {
							slot.Rank++
							original.Rank = slot.Rank
							original.ID = slot.id()
							original.UserID = "other"
						}
						subscriptionCheck(t, p.a.oauthStore.Upsert(t.Context(), original))
						w := httptest.NewRecorder()
						if kind == secrets.OAuthKindClaudeCode {
							p.a.startOAuthForOwner(w, subscriptionRequest(dispatchContext(t, p.actor), slot.Rank, ""), slot.Owner, kind)
							if w.Code == 200 {
								w = subscriptionFinish(p.b, dispatchContext(t, p.actor), slot, bareOAuthCode)
							}
						} else {
							p.a.uploadOAuthForOwner(w, subscriptionRequest(dispatchContext(t, p.actor), slot.Rank, subscriptionPaste), slot.Owner, kind)
						}
						row, err := p.b.oauthStore.GetByID(t.Context(), original.ID)
						subscriptionCheck(t, err)
						if scenario == "foreign-id" {
							if w.Code != 409 || calls != 0 || !original.SameCredential(row) {
								t.Fatalf("foreign id status %d calls %d", w.Code, calls)
							}
							return
						}
						if w.Code != 200 || !slot.matches(row) || original.SameCredential(row) {
							t.Fatalf("previous id status %d", w.Code)
						}
						if _, err := p.b.oauthStore.GetByID(t.Context(), slot.id()); !errors.Is(err, secrets.ErrOAuthNotFound) {
							t.Fatal("created duplicate connection")
						}
					})
				}
			}
		})
	}
}

func TestOAuthDeleteReceipt(t *testing.T) {
	for _, backend := range []string{"memory", "mongo"} {
		t.Run(backend, func(t *testing.T) {
			p := newSubscriptionPods(t, backend)
			for scope, owner := range p.scopes(t) {
				t.Run(scope, func(t *testing.T) {
					slot := oauthSlot{owner, secrets.OAuthKindCodex, 1}
					ctx := dispatchContext(t, p.actor)
					remove := func(s *Server) int {
						w := httptest.NewRecorder()
						s.deleteOAuthForOwner(w, subscriptionRequest(ctx, slot.Rank, ""), owner, slot.Kind)
						return w.Code
					}
					if status := remove(p.a); status != 204 {
						t.Fatalf("absent status %d", status)
					}
					subscriptionSave(t, p.a, slot, "new")
					if status := remove(p.b); status != 200 {
						t.Fatalf("replayed no-op status %d", status)
					}
					if string(subscriptionRead(t, p.a, slot).SealedPayload) != "new" {
						t.Fatal("replay deleted replacement")
					}
				})
			}
		})
	}
}
