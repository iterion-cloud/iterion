//go:build desktop

package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

func studioApp(t *testing.T, jar *cloudTokenJar) *App {
	t.Helper()
	return &App{ctx: t.Context(), conns: map[string]*activeConn{"pane": {id: "pane", jar: jar}}}
}

func TestStudioPaneCloseAndReopen(t *testing.T) {
	for _, owner := range []string{"secondary", "current", "changed"} {
		t.Run(owner, func(t *testing.T) {
			old := studioJar(t)
			app := studioApp(t, old)
			if owner == "current" {
				app.cloudJar = old
			}
			rt := cloudRoundTripper{jar: old, base: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if app.CloseConnection("pane") != nil {
					t.Fatal("close")
				}
				if owner == "changed" {
					next := resolveConnectionJar(app.cloudJarFor("pane"), old.connID, old.baseURL, old.store)
					if next.seed(cloudAuthResult{AccessToken: "next", RefreshToken: "after"}) != nil {
						t.Fatal("login")
					}
				}
				res := jsonResponse(r, 200, "{}")
				res.Header.Add("Set-Cookie", cloudAuthCookieName+"=changed")
				res.Header.Add("Set-Cookie", cloudRefreshCookieName+"=replacement")
				return res, nil
			})}
			res, err := rt.RoundTrip(studioPost(t, "/api/me/password"))
			if err != nil {
				t.Fatal("call")
			}
			res.Body.Close()
			reopened := newCloudTokenJar("pane", old.baseURL, old.store)
			if _, err := reopened.hydrate(); err != nil {
				t.Fatal("read")
			}
			want, status := "before", 409
			switch owner {
			case "current":
				want, status = "replacement", 200
			case "changed":
				want = "after"
			}
			if reopened.storedRefresh() != want || res.StatusCode != status {
				t.Error("a closed pane changed ownership of the session")
			}
		})
	}
}

func TestStudioPaneCloseDuringRenewal(t *testing.T) {
	t.Run("closed", func(t *testing.T) { studioPaneClosing(t, false) })
	t.Run("reopened", func(t *testing.T) { studioPaneClosing(t, true) })
}

func studioPaneClosing(t *testing.T, reopen bool) {
	synctest.Test(t, func(t *testing.T) {
		j := studioJar(t)
		app := studioApp(t, j)
		app.config = &Config{RecentProjects: []Project{{ID: "pane", Kind: ProjectKindCloud, CloudURL: j.baseURL}}}
		started, release := make(chan struct{}), make(chan struct{})
		j.hc = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			close(started)
			<-release
			res := jsonResponse(r, 200, `{"access_token":"renewed"}`)
			res.Header.Add("Set-Cookie", cloudRefreshCookieName+"=successor")
			return res, nil
		})}
		ctx, cancel := context.WithCancel(t.Context())
		returned := make(chan struct{})
		go func() { _ = j.refreshNow(ctx); close(returned) }()
		<-started
		cancel()
		<-returned
		closed := make(chan error, 1)
		go func() { closed <- app.CloseConnection("pane") }()
		synctest.Wait()
		if len(closed) != 0 {
			t.Error("close orphaned a detached renewal")
		}
		if reopen {
			if _, err := app.OpenConnection("pane"); err != nil {
				t.Fatal("reopen")
			}
		}
		close(release)
		if err := <-closed; err != nil {
			t.Fatal("close")
		}
		if (app.cloudJarFor("pane") == j) != reopen {
			t.Error("an earlier close removed a reopened pane")
		}
		reopened := newCloudTokenJar("pane", j.baseURL, j.store)
		if _, err := reopened.hydrate(); err != nil || reopened.storedRefresh() != "successor" {
			t.Error("lost the successor on reopen")
		}
	})
}

func TestStudioPaneLoginAfterClose(t *testing.T) {
	for _, step := range []string{"before seed", "before install"} {
		t.Run(step, func(t *testing.T) {
			var abandoned atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/auth/logout" && r.Header.Get("X-Iterion-Refresh") == "earlier" {
					abandoned.Add(1)
				}
				w.WriteHeader(http.StatusNoContent)
			}))
			defer srv.Close()
			j := newCloudTokenJar("pane", srv.URL, newFakeStore())
			app := studioApp(t, j)
			app.keychain = j.store
			app.config = &Config{RecentProjects: []Project{{ID: "pane", Kind: ProjectKindCloud, CloudURL: srv.URL}}}
			old, err := app.prepareSignInJar("pane", srv.URL)
			if err != nil || old != j {
				t.Fatal("prepare")
			}
			if app.CloseConnection("pane") != nil {
				t.Fatal("close")
			}
			if _, err := app.OpenConnection("pane"); err != nil {
				t.Fatal("reopen")
			}
			defer app.CloseConnection("pane")
			next := app.cloudJarFor("pane")
			if next == nil || next == old || next.seed(cloudAuthResult{AccessToken: "current", RefreshToken: "later"}) != nil {
				t.Fatal("new session")
			}
			if step == "before seed" {
				answer, err := app.finishCloudLogin("pane", srv.URL, cloudAuthResult{AccessToken: "first", RefreshToken: "earlier"}, old)
				if err == nil || answer != nil || abandoned.Load() != 1 {
					t.Error("late login did not relinquish its session")
				}
			} else {
				app.mu.Lock()
				app.installSignInJarLocked(old, srv.URL)
				app.mu.Unlock()
			}
			if app.cloudJarFor("pane") != next || next.AccessToken() != "current" || next.storedRefresh() != "later" {
				t.Error("late login replaced the new owner with a retired jar")
			}
		})
	}
}
