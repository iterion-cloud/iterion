package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
	"github.com/iterion-cloud/iterion/pkg/secrets"
)

func subscriptionStart(t *testing.T, s *Server, id auth.Identity, slot oauthSlot) secrets.OAuthPending {
	t.Helper()
	w := httptest.NewRecorder()
	s.startOAuthForOwner(w, subscriptionRequest(dispatchContext(t, id), slot.Rank, ""), slot.Owner, slot.Kind)
	if w.Code != 200 {
		t.Fatalf("start status %d", w.Code)
	}
	var reply struct{ State string }
	subscriptionCheck(t, json.Unmarshal(w.Body.Bytes(), &reply))
	pending, err := s.oauthPending.Inspect(t.Context(), slot.Owner, slot.Kind)
	subscriptionCheck(t, err)
	if reply.State == "" || reply.State != pending.State || pending.StarterID != id.UserID || len(pending.SealedStarter) == 0 {
		t.Fatal("unbound start")
	}
	return pending
}

func subscriptionFinish(s *Server, ctx context.Context, slot oauthSlot, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	s.completeOAuthForOwner(w, subscriptionRequest(ctx, slot.Rank, body), slot.Owner, slot.Kind)
	return w
}

func subscriptionIssuer(t *testing.T, p subscriptionPods, calls *int, send func() error) {
	t.Helper()
	hc := &http.Client{Transport: accountProfileTransport(func(req *http.Request) (*http.Response, error) {
		*calls++
		if credentialtx.InTransaction(req.Context()) || req.Method != http.MethodPost || req.GetBody != nil {
			t.Fatal("redeemed in transaction or retryable request")
		}
		_ = req.Body.Close()
		if send != nil {
			if err := send(); err != nil {
				return nil, err
			}
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"access_token":"synthetic-response-only","refresh_token":"fixture","expires_in":3600}`)), Request: req}, nil
	})}
	for _, s := range []*Server{p.a, p.b} {
		s.httpClient = hc
		s.cfg.AnthropicOAuthClientID = "fixture"
	}
}

const bareOAuthCode = `{"code":"fixture"}`

type refusedTake struct{ secrets.OAuthPendingStore }

func (s refusedTake) TakeIf(ctx context.Context, p secrets.OAuthPending) error {
	if err := s.OAuthPendingStore.TakeIf(ctx, p); err != nil {
		return err
	}
	return auth.ErrCredentialNotDurable
}

func TestOAuthCompletionConformance(t *testing.T) {
	for _, backend := range []string{"memory", "mongo"} {
		t.Run(backend, func(t *testing.T) {
			p := newSubscriptionPods(t, backend)
			other, _ := subscriptionLogin(t, p.b)
			for scope, owner := range p.scopes(t) {
				for _, rank := range []int{0, 2} {
					t.Run(scope+"/"+strconv.Itoa(rank), func(t *testing.T) {
						slot := oauthSlot{owner, secrets.OAuthKindClaudeCode, rank}
						for _, scenario := range []string{"race-first", "race-second", "unacknowledged", "uncertain", "replaced-before", "replaced-after", "superseded", "new-start", "revoked-after"} {
							t.Run(scenario, func(t *testing.T) { checkCompletion(t, p, slot, other, scenario) })
						}
					})
				}
			}
		})
	}
}

func checkCompletion(t *testing.T, p subscriptionPods, slot oauthSlot, other auth.Identity, scenario string) {
	t.Helper()
	a, b := p.a, p.b
	id := p.actor
	var refresh string
	if scenario == "revoked-after" {
		id, refresh = subscriptionLogin(t, a)
	}
	ctx := dispatchContext(t, id)
	calls := 0
	var nextState string
	subscriptionIssuer(t, p, &calls, func() error {
		switch scenario {
		case "uncertain":
			return io.ErrUnexpectedEOF
		case "new-start":
			nextState = subscriptionStart(t, b, id, slot).State
		case "replaced-after":
			subscriptionSave(t, b, slot, "replacement")
		case "revoked-after":
			subscriptionCheck(t, b.authSvc.Logout(t.Context(), refresh))
		}
		return nil
	})
	subscriptionSave(t, a, slot, "old")
	pending := subscriptionStart(t, b, id, slot)
	valid := `{"code":"fixture#` + pending.State + `"}`
	if scenario == "race-first" {
		wrong := slot
		wrong.Rank++
		for name, attempt := range map[string]struct {
			presenter auth.Identity
			target    oauthSlot
			body      string
		}{
			"rank":              {id, wrong, bareOAuthCode},
			"presenter":         {other, slot, bareOAuthCode},
			"wrong-state":       {id, slot, `{"code":"fixture#wrong"}`},
			"conflicting-state": {id, slot, `{"code":"fixture#wrong","state":"` + pending.State + `"}`},
		} {
			if w := subscriptionFinish(a, dispatchContext(t, attempt.presenter), attempt.target, attempt.body); w.Code < 400 || calls != 0 {
				t.Fatalf("%s reached issuer or succeeded, status %d", name, w.Code)
			}
		}
	}
	if scenario == "replaced-before" {
		subscriptionSave(t, b, slot, "replacement")
	}
	if scenario == "unacknowledged" {
		st := a.oauthPending
		a.oauthPending = refusedTake{st}
		defer func() { a.oauthPending = st }()
	}
	if scenario == "superseded" {
		p.hook.before = func() { pending = subscriptionStart(t, b, id, slot) }
	}
	first, second := a, b
	if scenario == "race-second" {
		first, second = b, a
	}
	var won int
	if strings.HasPrefix(scenario, "race-") {
		p.hook.before = func() { won = subscriptionFinish(second, dispatchContext(t, id), slot, bareOAuthCode).Code }
	}
	w := subscriptionFinish(first, ctx, slot, valid)
	got := subscriptionRead(t, b, slot)
	switch scenario {
	case "race-first", "race-second":
		if won != 200 || w.Code < 400 || calls != 1 || string(got.SealedPayload) == "old" {
			t.Fatalf("winner=%d loser=%d calls=%d", won, w.Code, calls)
		}
	case "superseded", "unacknowledged", "replaced-before":
		current, err := b.oauthPending.Inspect(ctx, slot.Owner, slot.Kind)
		if err != nil || current.State != pending.State || calls != 0 || w.Code < 400 {
			t.Fatalf("refused claim status=%d calls=%d", w.Code, calls)
		}
		if scenario == "unacknowledged" && w.Code != 503 {
			t.Fatalf("missing acknowledgement status %d", w.Code)
		}
		if scenario == "replaced-before" && string(got.SealedPayload) != "replacement" {
			t.Fatal("changed target was overwritten")
		}
	case "replaced-after":
		if w.Code != 409 || calls != 1 || string(got.SealedPayload) != "replacement" {
			t.Fatalf("replaced during exchange status=%d calls=%d", w.Code, calls)
		}
	case "new-start":
		current, err := b.oauthPending.Inspect(ctx, slot.Owner, slot.Kind)
		if w.Code != 409 || calls != 1 || err != nil || nextState == "" || current.State != nextState || string(got.SealedPayload) != "old" {
			t.Fatalf("replaced start status %d calls %d", w.Code, calls)
		}
	case "revoked-after", "uncertain":
		if w.Code < 400 || calls != 1 || string(got.SealedPayload) != "old" || strings.Contains(w.Body.String(), "fingerprint") {
			t.Fatalf("private refusal status=%d calls=%d", w.Code, calls)
		}
		if again := subscriptionFinish(b, ctx, slot, valid); again.Code < 400 || calls != 1 {
			t.Fatal("spent code reused after restart")
		}
		if scenario == "uncertain" {
			next := subscriptionStart(t, b, id, slot)
			again := subscriptionFinish(b, ctx, slot, bareOAuthCode)
			still, err := b.oauthPending.Inspect(ctx, slot.Owner, slot.Kind)
			if again.Code < 400 || calls != 1 || err != nil || still.State != next.State {
				t.Fatal("retried redemption consumed a new start")
			}
		}
	}
}

func subscriptionLegacyState(t *testing.T) string {
	t.Helper()
	state, err := secrets.NewOAuthState()
	subscriptionCheck(t, err)
	return state
}

func TestOAuthStartBindingConformance(t *testing.T) {
	for _, backend := range []string{"memory", "mongo"} {
		t.Run(backend, func(t *testing.T) {
			p := newSubscriptionPods(t, backend)
			slot := oauthSlot{p.actor.UserID, secrets.OAuthKindClaudeCode, 1}
			calls := 0
			subscriptionIssuer(t, p, &calls, nil)
			for _, scenario := range []string{"missing-binding", "old-writer", "different-state", "wrong-client", "missing-generation", "missing-deadline", "expired-access", "expired-pending", "unknown-version", "legacy"} {
				t.Run(scenario, func(t *testing.T) {
					calls = 0
					pending := subscriptionStart(t, p.a, p.actor, slot)
					switch scenario {
					case "missing-binding":
						pending.SealedStarter = nil
						pending.StarterID = ""
					case "old-writer":
						pending.State = subscriptionLegacyState(t)
					case "different-state":
						pending.State = oauthStartPrefix + "new"
					case "wrong-client":
						p.b.cfg.AnthropicOAuthClientID = "different"
						defer func() { p.b.cfg.AnthropicOAuthClientID = "fixture" }()
					case "expired-pending":
						pending.ExpiresAt = time.Now()
					case "missing-generation", "missing-deadline", "expired-access":
						encoded, err := secrets.OpenOAuthStarter(p.a.sealer, pending.State, pending.SealedStarter)
						subscriptionCheck(t, err)
						if scenario == "expired-access" || scenario == "missing-deadline" {
							var start oauthStart
							subscriptionCheck(t, json.Unmarshal(encoded, &start))
							start.Actor.ExpiresAt = time.Now().Add(-time.Second)
							if scenario == "missing-deadline" {
								start.Actor.ExpiresAt = time.Time{}
							}
							encoded, err = json.Marshal(start)
							subscriptionCheck(t, err)
						} else {
							encoded = []byte(strings.Replace(string(encoded), `"Generation":0,`, "", 1))
						}
						pending.SealedStarter, err = secrets.SealOAuthStarter(p.a.sealer, pending.State, encoded)
						subscriptionCheck(t, err)
					case "legacy", "unknown-version":
						pending.State = subscriptionLegacyState(t)
						if scenario == "unknown-version" {
							pending.State = "v2." + pending.State
						}
						pending.SealedStarter = nil
						pending.StarterID = ""
					}
					subscriptionCheck(t, p.a.oauthPending.Put(t.Context(), pending))
					w := subscriptionFinish(p.b, dispatchContext(t, p.actor), slot, bareOAuthCode)
					if scenario == "legacy" {
						if w.Code != 200 || calls != 1 {
							t.Fatalf("dormant legacy status %d calls %d", w.Code, calls)
						}
						return
					}
					if w.Code < 400 || calls != 0 {
						t.Fatalf("malformed binding status %d calls %d", w.Code, calls)
					}
				})
			}
			t.Run("unknown", func(t *testing.T) {
				calls = 0
				subscriptionStart(t, p.a, p.actor, slot)
				p.b.authSvc.SetStepUpObserver(func() (time.Time, time.Time, bool) { return time.Time{}, time.Time{}, false })
				if w := subscriptionFinish(p.b, dispatchContext(t, p.actor), slot, bareOAuthCode); w.Code != 503 || calls != 0 {
					t.Fatalf("unknown arm status %d", w.Code)
				}
			})
		})
	}
}

func TestOAuthCompletionMalformed(t *testing.T) {
	for _, input := range []string{`{"code":"x"}` + strings.Repeat(" ", 64<<10) + `{}`, `{"code":"x#"}`, `{"code":"x#s#s"}`, `{"code":"x#wrong","state":"right"}`, `{"code":"x","code":"y"}`, `{"code":"x","state":null}`, `{"code":"x"}{}`, `{"code":"x","state":"a","state":"b"}`} {
		if _, _, ok := oauthCompletion(strings.NewReader(input)); ok {
			t.Error("ambiguous response accepted")
		}
	}
	if _, err := oauthRankParam(httptest.NewRequest("POST", "/?rank=1&rank=0", nil)); err == nil {
		t.Fatal("ambiguous rank")
	}
}

func TestOAuthWriteConfinement(t *testing.T) {
	if err := secrets.InOAuthWrite(t.Context(), nil, nil, func(secrets.OAuthWrite) error { t.Fatal("unbound write"); return nil }); err == nil {
		t.Fatal("missing transaction")
	}
}

func TestOAuthCutover(t *testing.T) {
	for _, backend := range []string{"memory", "mongo"} {
		for _, point := range []string{"before", "after", "bound"} {
			t.Run(backend+"/"+point, func(t *testing.T) {
				p := newSubscriptionPods(t, backend)
				now := time.Now().UTC().Truncate(time.Millisecond)
				observe := func() (time.Time, time.Time, bool) { return now, now, true }
				for _, s := range []*Server{p.a, p.b} {
					subscriptionCheck(t, s.authSvc.ArmRecords(t.Context(), now, map[string]bool{p.actor.UserID: true}))
					s.authSvc.SetEnforcementObserver(observe)
				}
				session, err := p.a.authSvc.Register(t.Context(), "member-oauth@example.test", fixturePassword, "Member", "", "ua", "ip")
				subscriptionCheck(t, err)
				id, err := p.a.signer.Verify(session.AccessToken)
				subscriptionCheck(t, err)
				slot := oauthSlot{id.UserID, secrets.OAuthKindClaudeCode, 0}
				calls := 0
				subscriptionIssuer(t, p, &calls, func() error {
					if point == "after" {
						p.b.authSvc.SetStepUpObserver(observe)
					}
					return nil
				})
				pending := subscriptionStart(t, p.a, id, slot)
				if point != "bound" {
					pending.State = subscriptionLegacyState(t)
					pending.SealedStarter = nil
					pending.StarterID = ""
					subscriptionCheck(t, p.a.oauthPending.Put(t.Context(), pending))
				}
				if point != "after" {
					p.b.authSvc.SetStepUpObserver(observe)
				}
				w := subscriptionFinish(p.b, dispatchContext(t, id), slot, bareOAuthCode)
				_, err = p.a.oauthStore.GetByID(t.Context(), slot.id())
				if point == "bound" {
					if calls != 1 || w.Code != 200 || err != nil {
						t.Fatalf("versioned completion status %d calls %d", w.Code, calls)
					}
					return
				}
				if (point == "before" && calls != 0) || (point == "after" && calls != 1) || w.Code != 400 || !errors.Is(err, secrets.ErrOAuthNotFound) {
					t.Fatalf("legacy cutover status %d calls %d", w.Code, calls)
				}
			})
		}
	}
}

// A new start supersedes the older one for the entire owner/kind, even
// while both exchanges are in flight. Publishing the newer result first
// at a different rank also rules out relying on the old slot's revision.
func TestOAuthPublicationOrder(t *testing.T) {
	for _, backend := range []string{"memory", "mongo"} {
		t.Run(backend, func(t *testing.T) {
			p := newSubscriptionPods(t, backend)
			for scope, owner := range p.scopes(t) {
				for _, order := range []string{"older-first", "newer-first"} {
					t.Run(scope+"/"+order, func(t *testing.T) {
						slot := oauthSlot{owner, secrets.OAuthKindClaudeCode, 2}
						newer := slot
						if order == "newer-first" {
							newer.Rank = 0
						}
						subscriptionSave(t, p.a, slot, "original")
						subscriptionSave(t, p.b, newer, "original")
						checkOAuthPublicationOrder(t, p, slot, newer)
					})
				}
			}
		})
	}
}

func checkOAuthPublicationOrder(t *testing.T, p subscriptionPods, older, newer oauthSlot) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	calls := 0
	entered := make(chan chan struct{}, 2)
	subscriptionIssuer(t, p, &calls, func() error {
		release := make(chan struct{})
		entered <- release
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	start := func(pod *Server, slot oauthSlot) func(int) {
		t.Helper()
		subscriptionStart(t, pod, p.actor, slot)
		request := dispatchContext(t, p.actor)
		done := make(chan int, 1)
		go func() { done <- subscriptionFinish(pod, request, slot, bareOAuthCode).Code }()
		select {
		case status := <-done:
			t.Fatalf("completed before issuer, status %d", status)
		case <-ctx.Done():
			t.Fatal("no exchange")
		case release := <-entered:
			return func(want int) {
				t.Helper()
				close(release)
				if got := <-done; got != want {
					t.Errorf("status %d, want %d", got, want)
				}
			}
		}
		return nil
	}
	first := start(p.a, older)
	second := start(p.b, newer)
	if older == newer {
		first(409)
		if string(subscriptionRead(t, p.b, older).SealedPayload) != "original" {
			t.Error("superseded exchange changed the slot")
		}
		second(200)
	} else {
		second(200)
		first(409)
		if string(subscriptionRead(t, p.b, older).SealedPayload) != "original" {
			t.Error("publishing the new rank revived the earlier exchange")
		}
	}
	if calls != 2 || string(subscriptionRead(t, p.a, newer).SealedPayload) == "original" {
		t.Fatalf("current authorization was not published exactly once, calls %d", calls)
	}
}
