package main

import (
	"net/http"
	"slices"
	"testing"
)

func TestDirectLogoutOwnership(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		fail   bool
	}{
		{"confirmed", 200, false},
		{"refused", 503, false},
		{"interrupted", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j := studioJar(t)
			posts := 0
			j.hc = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				posts++
				if posts > 1 {
					// Reauthentication first settles the previous session's hold.
					return jsonResponse(r, 204, ""), nil
				}
				if r.URL.Path != "/api/auth/logout" || r.Header.Get("X-Iterion-Refresh") != "before" {
					t.Fatal("wrong sign-out request")
				}
				if err := j.seed(cloudAuthResult{AccessToken: "current", RefreshToken: "after"}); err != nil {
					t.Fatal("could not install the new session")
				}
				if tc.fail {
					return nil, http.ErrServerClosed
				}
				return jsonResponse(r, tc.status, "{}"), nil
			})}
			err := j.logout(t.Context())
			if (err == nil) != (tc.status == 200) {
				t.Fatal("unexpected confirmation")
			}
			assertDirectLogin(t, j)
		})
	}
}

func TestDirectLogoutLateConfirmation(t *testing.T) {
	j := studioJar(t)
	j.heldSignOuts = []string{"earlier"}
	posts := 0
	j.hc = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		posts++
		if posts == 1 {
			if j.seed(cloudAuthResult{AccessToken: "current", RefreshToken: "after"}) != nil {
				t.Fatal("login")
			}
			return jsonResponse(r, 204, ""), nil
		}
		return jsonResponse(r, 503, ""), nil
	})}
	if j.logout(t.Context()) != nil || posts != 2 {
		t.Fatal("expected the first request to succeed after the second failed")
	}
	assertDirectLogin(t, j)
	next := newCloudTokenJar(j.connID, j.baseURL, j.store)
	if _, err := next.hydrate(); err != nil || !slices.Equal(next.heldSignOuts, []string{"earlier"}) {
		t.Error("late confirmation failed to retire only its held session")
	}
}

func assertDirectLogin(t *testing.T, j *cloudTokenJar) {
	t.Helper()
	reopened := newCloudTokenJar(j.connID, j.baseURL, j.store)
	if _, err := reopened.hydrate(); err != nil || reopened.storedRefresh() != "after" || reopened.SignOutPending() ||
		j.AccessToken() != "current" || !j.LoggedIn() || j.storedRefresh() != "after" || j.SignOutPending() {
		t.Fatal("late sign-out changed the replacement session")
	}
}

func TestDirectLogoutHold(t *testing.T) {
	j := studioJar(t)
	j.hc = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		next := newCloudTokenJar(j.connID, j.baseURL, j.store)
		if _, err := next.hydrate(); err != nil || !next.SignOutPending() || next.storedRefresh() != "before" || !j.SignOutPending() || j.LoggedIn() || j.AccessToken() != "" {
			t.Error("sign-out was not held before the request")
		}
		return jsonResponse(r, 204, ""), nil
	})}
	if j.logout(t.Context()) != nil || j.SignOutPending() || j.storedRefresh() != "" {
		t.Fatal("confirmed request did not settle")
	}
}

func TestDirectLogoutRemovalWarning(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		warn       bool
	}{
		{"primary only", `{"applied":true,"durable":false}`, true},
		{"committed", `{"applied":true,"durable":true}`, false},
		{"no effect", `{"applied":false,"durable":false}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j := studioJar(t)
			var signal cloudRemovalSignal
			j.onRemovalWarning = signal.raise
			j.hc = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return jsonResponse(r, 200, tc.body), nil
			})}
			if j.logout(t.Context()) != nil {
				t.Fatal("logout failed")
			}
			if signal.pending.Load() != tc.warn {
				t.Fatal("wrong sign-out durability warning")
			}
		})
	}
}
