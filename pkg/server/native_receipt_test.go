package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/desktopsso"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
)

type exchangeSessionStore struct {
	*auth.MemorySessionStore
	err error
}

func (s *exchangeSessionStore) SessionGeneration(ctx context.Context, id string) (int64, error) {
	if s.err != nil {
		return 0, s.err
	}
	return s.MemorySessionStore.SessionGeneration(ctx, id)
}
func TestNativeLinkAnswerReceipt(t *testing.T) {
	for _, step := range []string{"normal", "expired", "uncertain"} {
		t.Run(step, func(t *testing.T) {
			sessions := &exchangeSessionStore{MemorySessionStore: auth.NewMemorySessionStore()}
			now := time.Now()
			a, b, _ := linkedIdentityPods(t, platformTestConfig{now: func() time.Time { return now }, sessions: sessions})
			ctx := t.Context()
			_, err := a.authSvc.Login(ctx, fixtureEmail, fixturePassword, "ua", "ip")
			var c *auth.ChallengeError
			if !errors.As(err, &c) || len(c.Prompt.Factors) != 1 {
				t.Fatal("missing challenge")
			}
			state, err := a.authSvc.BeginLinkAnswer(ctx, c.Prompt.Ticket, c.Prompt.Factors[0].ID)
			if err != nil {
				t.Fatal("start link")
			}
			ext := oidc.ExternalUser{Provider: "testsso", Subject: "synthetic", Email: fixtureEmail}
			deferred, err := a.authSvc.DeferLinkAnswer(ctx, state, ext)
			if err != nil {
				t.Fatal("defer answer")
			}
			b.desktopTickets = desktopsso.NewMemoryStore(time.Minute)
			ticket, err := b.desktopTickets.Mint(ctx, deferred)
			if err != nil {
				t.Fatal("mint")
			}
			// The proof was built on the auth service's real clock, after the
			// frozen MFA clock of this fixture was captured: keep the MFA
			// clock at or ahead of it so the proof is not judged as future.
			now = time.Now().Add(time.Second)
			switch step {
			case "expired":
				now = c.Prompt.ExpiresAt.Add(time.Millisecond)
			case "uncertain":
				sessions.err = auth.ErrCredentialNotDurable
			}
			payload, _ := json.Marshal(desktopExchangeReq{Ticket: ticket})
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/auth/desktop/exchange", bytes.NewReader(payload))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			b.authMiddleware(b.mux).ServeHTTP(rec, req)
			var got struct {
				Code    string `json:"error_code"`
				Act     string `json:"act_id"`
				Session string `json:"access_token"`
			}
			if json.Unmarshal(rec.Body.Bytes(), &got) != nil {
				t.Fatal("missing response")
			}
			expected := map[string]int{"normal": 200, "expired": 401, "uncertain": 503}[step]
			want := map[string]string{"normal": "", "expired": "mfa_invalid", "uncertain": "credential_not_durable"}[step]
			if rec.Code != expected || got.Code != want || got.Act == "" || got.Act != rec.Header().Get("Idempotency-Key") || (got.Session != "") != (step == "normal") {
				t.Errorf("HTTP=%d want %d, typed response=%v, act_id present=%t, has session=%t", rec.Code, expected, got.Code == want, got.Act != "", got.Session != "")
			}
		})
	}
}
