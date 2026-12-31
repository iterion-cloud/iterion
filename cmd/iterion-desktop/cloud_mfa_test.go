package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestCloudMFAChallenge(t *testing.T) {
	var verified atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/auth/login", "/api/auth/desktop/exchange", "/api/auth/refresh":
			http.SetCookie(w, &http.Cookie{Name: cloudRefreshCookieName, Value: "ignore"})
			w.WriteHeader(403)
			fmt.Fprint(w, `{"error_code":"mfa_required","access_token":"ignore","challenge":{"ticket":"private-test-ticket","expires_at":"2099-01-01T00:00:00Z","methods":["totp","recovery"],"factors":[{"id":"one","kind":"totp"},{"id":"two","kind":"recovery"}]}}`)
		case "/api/auth/mfa/verify":
			var b map[string]string
			if json.NewDecoder(r.Body).Decode(&b) != nil || b["ticket"] != "private-test-ticket" || b["code"] != "example" || b["factor_id"] != "two" || b["method"] != "recovery" {
				t.Error("wrong verification submission")
			}
			verified.Add(1)
			http.SetCookie(w, &http.Cookie{Name: cloudRefreshCookieName, Value: "rotated"})
			fmt.Fprint(w, `{"access_token":"verified","user":{"id":"user"}}`)
		default:
			t.Error("unexpected request")
		}
	}))
	defer srv.Close()
	hc := srv.Client()
	ctx := t.Context()
	var pending cloudChallenges
	for _, sso := range []bool{false, true} {
		var auth cloudAuthResult
		var err error
		if sso {
			auth, err = cloudDesktopExchange(ctx, hc, srv.URL, "sso")
		} else {
			auth, err = cloudLogin(ctx, hc, srv.URL, "u", "p")
		}
		if err != nil || auth.challenge == nil || auth.AccessToken != "" || auth.RefreshToken != "" {
			t.Fatal("challenge installed a session")
		}
		result := pending.offer(srv.URL, "conn", auth.challenge)
		out, err := json.Marshal(result)
		if err != nil || strings.Contains(string(out), "private-test-ticket") || result.User != nil || result.Project != nil || len(result.Challenge.Factors) != 2 {
			t.Fatal("bridge returned more than the public choices")
		}
		id := result.Challenge.ID
		if !sso {
			pending.remove(id)
			if _, err := pending.claim(id); err == nil {
				t.Error("cancelled prompt reusable")
			}
			continue
		}
		p, err := pending.claim(id)
		if err != nil || p.baseURL != srv.URL || p.connection != "conn" {
			t.Fatal("lost destination")
		}
		if _, err := pending.claim(id); err == nil {
			t.Error("parallel verify accepted")
		}
		res, err := pending.verify(ctx, hc, id, 1, "example", nil)
		if err != nil || !pending.remove(id) || res.AccessToken != "verified" || res.RefreshToken != "rotated" {
			t.Error("verified session lost")
		}
	}
	if verified.Load() != 1 {
		t.Error("wrong verification count")
	}
	if _, err := cloudRefresh(ctx, hc, srv.URL, "expired"); !cloudRefreshRefused(err) {
		t.Error("refresh must request a fresh interactive login")
	}
}

func TestCloudMFAActIDAcrossRefresh(t *testing.T) {
	for _, provided := range []string{"", "0123456789abcdef0123456789abcdef"} {
		var attempts atomic.Int32
		var first atomic.Value
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/auth/refresh" {
				http.SetCookie(w, &http.Cookie{Name: cloudRefreshCookieName, Value: "renewed"})
				fmt.Fprint(w, `{"access_token":"ready"}`)
				return
			}
			body, _ := io.ReadAll(r.Body)
			id := r.Header.Get("Idempotency-Key")
			if len(id) != 32 || provided != "" && id != provided || string(body) != "{}" {
				t.Error("invalid original act")
			}
			if attempts.Add(1) == 1 {
				first.Store(id)
				w.WriteHeader(401)
				return
			}
			if first.Load() != id || r.Header.Get("Authorization") != "Bearer ready" {
				t.Error("replayed with a new act id or stale bearer")
			}
		}))
		defer srv.Close()
		jar := newCloudTokenJar("conn", srv.URL, newFakeStore())
		if err := jar.seed(cloudAuthResult{AccessToken: "expired", RefreshToken: "refresh"}); err != nil {
			t.Fatal("seed")
		}
		rt := &cloudRoundTripper{base: http.DefaultTransport, jar: jar}
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/api/me/password", strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		if provided != "" {
			req.Header.Set("Idempotency-Key", provided)
		}
		resp, err := rt.RoundTrip(req)
		if err != nil {
			t.Fatal("replay failed")
		}
		resp.Body.Close()
		if attempts.Load() != 2 || resp.StatusCode != 200 {
			t.Error("expected a single replay")
		}
	}
}

func TestCloudMFAContinuationAndRetry(t *testing.T) {
	var count atomic.Int32
	var key atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/auth/desktop/exchange" {
			w.WriteHeader(403)
			fmt.Fprint(w, `{"error_code":"mfa_required","challenge":{"ticket":"one","expires_at":"2099-01-01T00:00:00Z","methods":["password"],"factors":[{"id":"password","kind":"password"}]}}`)
			return
		}
		var body map[string]string
		if json.NewDecoder(r.Body).Decode(&body) != nil {
			t.Error("answer missing")
			return
		}
		switch count.Add(1) {
		case 1:
			if body["code"] != " fixture " || body["method"] != "password" || body["ticket"] != "one" {
				t.Error("wrong password answer")
			}
			w.WriteHeader(403)
			fmt.Fprint(w, `{"error_code":"mfa_required","challenge":{"ticket":"two","expires_at":"2099-01-01T00:00:00Z","methods":["recovery"],"factors":[{"id":"batch","kind":"recovery"}]}}`)
		case 2, 3:
			if body["code"] != "code" || body["method"] != "recovery" || body["ticket"] != "two" {
				t.Error("wrong second answer")
			}
			id := r.Header.Get("Idempotency-Key")
			if len(id) != 32 {
				t.Error("missing act id")
			}
			if count.Load() == 2 {
				key.Store(id)
				w.WriteHeader(503)
				fmt.Fprint(w, `{"error_code":"credential_not_durable"}`)
				return
			}
			if id != key.Load() {
				t.Error("retry changed act")
			}
			fmt.Fprint(w, `{"done":true}`)
		default:
			t.Error("unexpected request")
		}
	}))
	defer server.Close()
	hc := server.Client()
	ctx := t.Context()
	auth, err := cloudDesktopExchange(ctx, hc, server.URL, "test")
	if err != nil || auth.challenge == nil {
		t.Fatal("missing password challenge")
	}
	var pending cloudChallenges
	first := pending.offer(server.URL, "connection", auth.challenge).Challenge.ID
	p, err := pending.claim(first)
	if err != nil {
		t.Fatal(err)
	}
	res, err := pending.verify(ctx, hc, first, 0, " fixture ", nil)
	if err != nil || res.challenge == nil || res.AccessToken != "" {
		t.Fatal("intermediate answer opened a session")
	}
	next, err := pending.advance(first, res.challenge)
	if err != nil || next.Challenge.ID == first || pending.remove(first) {
		t.Fatal("first handle still accepted")
	}
	p, err = pending.claim(next.Challenge.ID)
	if err != nil || p.connection != "connection" {
		t.Fatal("continuation lost destination")
	}
	res, err = pending.verify(ctx, hc, next.Challenge.ID, 0, "code", nil)
	if err == nil || res.AccessToken != "" || count.Load() != 3 {
		t.Fatal("credential retry unexpectedly opened a session")
	}
	pending.remove(next.Challenge.ID)
	if _, err := pending.advance(next.Challenge.ID, auth.challenge); err == nil {
		t.Fatal("continuation survived cancellation")
	}
}

func TestCloudMFALinkInSystemBrowser(t *testing.T) {
	var next atomic.Value
	var exchanged atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.Header.Get("Idempotency-Key") == "" || r.Header.Get("Authorization") != "" {
			t.Error("expected anonymous POST with act id")
		}
		switch r.URL.Path {
		case "/api/auth/login":
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"error_code":"mfa_required","challenge":{"ticket":"fictional","expires_at":"2099-01-01T00:00:00Z","methods":["link"],"factors":[{"id":"linked","kind":"link"}]}}`)
		case "/api/auth/mfa/verify":
			query := r.URL.Query()
			var answer map[string]string
			if json.NewDecoder(r.Body).Decode(&answer) != nil || answer["ticket"] != "fictional" || answer["method"] != "link" || answer["factor_id"] != "linked" || len(answer) != 3 || query.Get("desktop") != "1" || !strings.HasPrefix(query.Get("next"), "http://127.0.0.1:") || strings.Contains(r.URL.String(), "fictional") {
				t.Error("incorrect native choice")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			next.Store(query.Get("next"))
			fmt.Fprint(w, `{"authorize_url":"https://idp.example/authorize"}`)
		case "/api/auth/desktop/exchange":
			var answer map[string]string
			if json.NewDecoder(r.Body).Decode(&answer) != nil || answer["ticket"] != "single-use" || exchanged.Swap(true) {
				t.Error("wrong exchange")
			}
			http.SetCookie(w, &http.Cookie{Name: cloudRefreshCookieName, Value: "synthetic"})
			fmt.Fprint(w, `{"access_token":"synthetic","user":{"id":"fixture"}}`)
		default:
			t.Error("unexpected request")
		}
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var pending cloudChallenges
	for _, cancelBrowser := range []bool{true, false} {
		first, err := cloudLogin(ctx, srv.Client(), srv.URL, "user", "test")
		if err != nil || first.challenge == nil || first.AccessToken != "" {
			t.Fatal("valid linked-identity choice lost at login")
		}
		id := pending.offer(srv.URL, "conn", first.challenge).Challenge.ID
		if _, err := pending.claim(id); err != nil {
			t.Fatal("missing pending challenge")
		}
		open := func(link string) error {
			if link != "https://idp.example/authorize" || next.Load() == nil {
				t.Fatal("missing authorize URL")
			}
			if cancelBrowser {
				pending.remove(id)
				return nil
			}
			callback, err := http.NewRequestWithContext(ctx, http.MethodGet, next.Load().(string)+"?ticket=single-use", nil)
			if err != nil {
				t.Fatal("invalid local callback")
			}
			response, err := srv.Client().Do(callback)
			if err != nil {
				return err
			}
			response.Body.Close()
			if response.StatusCode != http.StatusOK {
				t.Error("callback failed")
			}
			return nil
		}
		session, err := pending.verify(ctx, srv.Client(), id, 0, "", open)
		if cancelBrowser {
			if err == nil || ctx.Err() != nil || exchanged.Load() {
				t.Fatal("cancel did not stop the browser handoff")
			}
			continue
		}
		if err != nil || session.User.ID != "fixture" || session.AccessToken == "" || session.RefreshToken == "" || !exchanged.Load() {
			t.Fatal("no session after native proof")
		}
	}
}
