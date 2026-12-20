package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestStudioPaneProofRefusals(t *testing.T) {
	for _, tc := range []struct{ path, body string }{
		{"/prefix/api/me/mfa/step-up/verify", `{"error":"expired"}`},
		{"/api/auth/mfa/verify", `{"error":"incorrect password"}`},
		{"/prefix/api/me/mfa/totp/finish", `{"error_code":"mfa_invalid"}`},
	} {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(401)
			_, _ = io.WriteString(w, tc.body)
		}))
		jar := newCloudTokenJar("proof", srv.URL, newFakeStore())
		if err := jar.seed(cloudAuthResult{AccessToken: "initial", RefreshToken: "before"}); err != nil {
			t.Fatal("seed")
		}
		rt := cloudRoundTripper{base: http.DefaultTransport, jar: jar}
		req, _ := http.NewRequestWithContext(t.Context(), "POST", srv.URL+tc.path, strings.NewReader("{}"))
		resp, err := rt.RoundTrip(req)
		srv.Close()
		if err != nil {
			t.Fatal("proof request failed")
		}
		data, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || string(data) != tc.body || resp.StatusCode != 401 || calls.Load() != 1 || !jar.LoggedIn() {
			t.Error("a rejected proof was not delivered exactly once")
		}
	}
}

func TestStudioPaneDelivery(t *testing.T) {
	for _, action := range []string{"deliver", "login", "logout", "hold", "late renewal", "access only"} {
		t.Run(action, func(t *testing.T) {
			jar := newCloudTokenJar("account", "", newFakeStore())
			if err := jar.seed(cloudAuthResult{AccessToken: "first", RefreshToken: "start"}); err != nil {
				t.Fatal("seed")
			}
			old, _, _ := jar.paneSession()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Sec-Fetch-Mode") != "cors" || r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "Bearer first" || r.Header.Get("X-Iterion-Refresh") != "" {
					t.Error("wrong credential projection")
				}
				var err error
				switch action {
				case "login":
					err = jar.seed(cloudAuthResult{AccessToken: "later", RefreshToken: "fresh"})
				case "logout":
					err = jar.clear()
				case "hold":
					err = jar.markSignOutPending()
				}
				if err != nil {
					t.Error("fixture transition failed")
				}
				http.SetCookie(w, &http.Cookie{Name: "__Host-" + cloudAuthCookieName, Value: "replacement"})
				if action != "access only" {
					http.SetCookie(w, &http.Cookie{Name: cloudRefreshCookieName, Value: "rotated"})
				}
				_, _ = io.WriteString(w, `{"restricted":false}`)
			}))
			defer srv.Close()
			rt := cloudRoundTripper{base: http.DefaultTransport, jar: jar}
			req, _ := http.NewRequestWithContext(t.Context(), "POST", srv.URL+"/api/me/mfa/totp/finish", strings.NewReader("{}"))
			req.Header.Set("Cookie", "ignore=1")
			req.Header.Set("X-Iterion-Refresh", "ignore")
			resp, err := rt.RoundTrip(req)
			if err != nil {
				t.Fatal("transport")
			}
			defer resp.Body.Close()
			body, _ := io.ReadAll(resp.Body)
			if len(resp.Cookies()) != 0 {
				t.Fatal("session cookie reached the pane")
			}
			if action == "login" || action == "logout" || action == "hold" {
				if resp.StatusCode != 409 || !strings.Contains(string(body), "session_changed") || strings.Contains(string(body), "restricted") {
					t.Error("a stale delivery reached the pane")
				}
				if action == "login" && jar.AccessToken() != "later" || action != "login" && jar.AccessToken() != "" || action == "hold" && !jar.SignOutPending() {
					t.Error("late delivery changed session ownership")
				}
				return
			}
			if action == "late renewal" && jar.seedAt(cloudAuthResult{AccessToken: "stale", RefreshToken: "stale"}, old) == nil {
				t.Error("old renewal displaced new sign-in")
			}
			want := "rotated"
			if action == "access only" {
				want = "start"
			}
			if resp.StatusCode != 200 || jar.AccessToken() != "replacement" || jar.storedRefresh() != want {
				t.Error("session replacement was not adopted")
			}
		})
	}
}

func TestStudioPaneRestrictedRenewal(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/auth/refresh" {
			_, _ = io.WriteString(w, `{"access_token":"renewed","restricted":true}`)
			return
		}
		if attempts.Add(1) == 1 {
			w.WriteHeader(401)
		}
	}))
	defer srv.Close()
	jar := newCloudTokenJar("account", srv.URL, newFakeStore())
	if err := jar.seed(cloudAuthResult{AccessToken: "initial", RefreshToken: "before"}); err != nil {
		t.Fatal("seed")
	}
	rt := cloudRoundTripper{base: http.DefaultTransport, jar: jar}
	req, _ := http.NewRequestWithContext(t.Context(), "POST", srv.URL+"/api/me/password", strings.NewReader("{}"))
	resp, err := rt.RoundTrip(req)
	if err != nil {
		t.Fatal("renewal request")
	}
	defer resp.Body.Close()
	if resp.StatusCode != 409 || attempts.Load() != 1 {
		t.Error("restricted renewal replayed the operation")
	}
}

func TestStudioPaneStepUp(t *testing.T) {
	for _, outcome := range []string{"success", "wrong actor", "wrong id", "same lineage", "missing lineage", "receipt", "replay", "bearer", "wrong header", "truncated", "incomplete", "new login", "logout", "pending logout", "renewal race"} {
		t.Run(outcome, func(t *testing.T) {
			j := studioJar(t)
			path := "/api/me/mfa/step-up/verify"
			req := studioPost(t, path)
			req.Header.Set("X-Iterion-Expected-Actor", "user")
			if outcome != "missing lineage" {
				req.Header.Set("X-Iterion-Expected-Lineage", "old")
			}
			rt := cloudRoundTripper{jar: j, base: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				id, actor, root := r.Header.Get("Idempotency-Key"), "user", "new"
				if len(id) != 32 || r.Header.Get("Authorization") != "Bearer initial" {
					t.Fatal("initial pane credential")
				}
				switch outcome {
				case "wrong actor":
					actor = "other"
				case "wrong id":
					id = "other"
				case "same lineage":
					root = "old"
				case "new login":
					if j.seed(cloudAuthResult{AccessToken: "later", RefreshToken: "later"}) != nil {
						t.Fatal("replacement")
					}
				case "logout":
					if j.clear() != nil {
						t.Fatal("logout")
					}
				case "pending logout":
					if j.markSignOutPending() != nil {
						t.Fatal("mark")
					}
				case "renewal race":
					j.clearIfStillHolds(j.storedRefresh())
				}
				extra := ""
				if outcome == "receipt" {
					extra = `,"done":true`
				} else if outcome == "replay" {
					extra = `,"replayed":true`
				} else if outcome == "truncated" {
					extra = ","
				} else if outcome == "bearer" {
					extra = `,"access_token":"unexpected"`
				}
				resp := jsonResponse(r, 200, fmt.Sprintf(`{"act_id":%q,"user":{"id":%q},"session_lineage":%q%s}`, id, actor, root, extra))
				if outcome == "wrong header" {
					resp.Header.Set("act_id", "unrelated")
				}
				resp.Header.Add("Set-Cookie", cloudAuthCookieName+"=rotated")
				if outcome != "incomplete" {
					resp.Header.Add("Set-Cookie", cloudRefreshCookieName+"=fresh")
				}
				return resp, nil
			})}
			resp, err := rt.RoundTrip(req)
			if err != nil {
				t.Fatal("delivery failed")
			}
			defer resp.Body.Close()
			if len(resp.Cookies()) != 0 {
				t.Fatal("pane received session cookie")
			}
			if outcome != "success" && outcome != "renewal race" {
				if resp.StatusCode != 409 || j.AccessToken() == "rotated" || j.storedRefresh() == "fresh" {
					t.Fatal("accepted invalid step-up")
				}
				return
			}
			if resp.StatusCode != 200 || j.AccessToken() != "rotated" || j.storedRefresh() != "fresh" {
				t.Fatal("missing step-up delivery")
			}
			rt.base = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Header.Get("X-Iterion-Refresh") != "fresh" {
					t.Fatal("stale logout")
				}
				return jsonResponse(r, 204, ""), nil
			})
			logout, err := rt.RoundTrip(studioPost(t, "/api/auth/logout?lineage=new"))
			if err != nil {
				t.Fatal("direct logout failed")
			}
			logout.Body.Close()
			if logout.StatusCode != 204 || j.LoggedIn() {
				t.Fatal("stepped-up session survived logout")
			}
		})
	}
}
