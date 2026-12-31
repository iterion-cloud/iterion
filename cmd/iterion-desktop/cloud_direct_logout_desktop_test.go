//go:build desktop

package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestDirectLogoutActiveConnection(t *testing.T) {
	for _, action := range []string{"same", "relogin", "switch"} {
		t.Run(action, func(t *testing.T) {
			j := studioJar(t)
			app := studioApp(t, j)
			app.cloudJar = j
			app.config = &Config{RecentProjects: []Project{{ID: "pane", Kind: ProjectKindCloud, CloudURL: j.baseURL}}}
			app.keychain = j.store
			j.onRemovalWarning = app.removal.raise
			var want *cloudTokenJar
			posts := 0
			j.hc = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				posts++
				if posts > 1 {
					return jsonResponse(r, 204, ""), nil
				}
				switch action {
				case "relogin":
					want = j
					if j.seed(cloudAuthResult{AccessToken: "current", RefreshToken: "after"}) != nil {
						t.Fatal("login")
					}
				case "switch":
					want = newCloudTokenJar("another", j.baseURL, newFakeStore())
					if want.seed(cloudAuthResult{AccessToken: "current", RefreshToken: "after"}) != nil {
						t.Fatal("switch")
					}
					app.mu.Lock()
					app.setActiveCloudLocked(want, want.baseURL)
					app.mu.Unlock()
				}
				return jsonResponse(r, 200, `{"applied":true,"durable":false}`), nil
			})}
			if app.LogoutCloud("pane") != nil {
				t.Fatal("logout")
			}
			if app.activeCloudJar() != want {
				t.Error("wrong active connection after sign-out")
			}
			if !app.removal.pending.Load() {
				t.Error("missing direct sign-out warning")
			}
			if want != nil {
				assertDirectLogin(t, want)
			}
		})
	}
}

func TestDirectLogoutAbandonedLogin(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/auth/logout" {
			t.Error("unexpected request")
		}
		_, _ = w.Write([]byte(`{"applied":true,"durable":false}`))
	}))
	defer srv.Close()
	app := &App{ctx: t.Context()}
	app.abandonMintedSession(srv.URL, cloudAuthResult{RefreshToken: "abandoned"}, nil)
	if !app.removal.pending.Load() {
		t.Error("lost the cleanup warning")
	}
}

// A connection need not have an open pane. Sign-in preparation can be on
// either side of the logout request, independently of response order.
func TestDirectLogoutInactiveConnection(t *testing.T) {
	for _, order := range []string{"before", "during", "after refusal", "after another login"} {
		for _, status := range []int{204, 503} {
			if (order == "after refusal" || order == "after another login") && status != 503 {
				continue
			}
			t.Run(order+"/"+http.StatusText(status), func(t *testing.T) {
				started, release := make(chan struct{}), make(chan struct{})
				var once atomic.Bool
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if once.CompareAndSwap(false, true) {
						close(started)
						<-release
					}
					w.WriteHeader(status)
				}))
				defer srv.Close()
				app, store := inactiveDirectApp(t, srv.URL)
				var prepared *cloudTokenJar
				var err error
				if order != "during" {
					prepared, err = app.prepareSignInJar("pane", srv.URL)
					if err != nil {
						t.Fatal("prepare")
					}
				}
				done := make(chan error, 1)
				go func() { done <- app.LogoutCloud("pane") }()
				select {
				case <-started:
				case <-done:
					t.Fatal("no logout request")
				}
				finish := func() {
					close(release)
					if (<-done == nil) != (status == 204) {
						t.Error("wrong sign-out outcome")
					}
				}
				if order == "after refusal" || order == "after another login" {
					finish()
				}
				if order == "after another login" {
					other, e := app.prepareSignInJar("pane", srv.URL)
					if e != nil {
						t.Fatal("prepare other")
					}
					if _, e = app.finishCloudLogin("pane", srv.URL, cloudAuthResult{AccessToken: "intermediate", RefreshToken: "middle"}, other); e != nil {
						t.Fatal("other login")
					}
				}
				if order == "during" {
					prepared, err = app.prepareSignInJar("pane", srv.URL)
				}
				if err == nil {
					_, err = app.finishCloudLogin("pane", srv.URL, cloudAuthResult{AccessToken: "current", RefreshToken: "after"}, prepared)
				}
				if order != "after refusal" && order != "after another login" {
					finish()
				}
				if err != nil {
					t.Fatal("login failed")
				}
				reopened := newCloudTokenJar("pane", srv.URL, store)
				if _, err := reopened.hydrate(); err != nil || reopened.storedRefresh() != "after" || reopened.SignOutPending() {
					t.Error("lost the replacement session")
				}
				if reopened.holdsSignOut() != (status == 503) {
					t.Error("wrong retry obligation for the previous session")
				}
			})
		}
	}
}

func TestDirectLogoutOfflineHold(t *testing.T) {
	for _, step := range []string{"read", "write", "switch"} {
		t.Run(step, func(t *testing.T) {
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if step == "write" && requests.Add(1) <= 2 {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				if step != "write" {
					requests.Add(1)
				}
				w.WriteHeader(http.StatusNoContent)
			}))
			defer srv.Close()
			store := &keychainBlip{fakeStore: newFakeStore()}
			j := newCloudTokenJar("pane", srv.URL, store)
			if j.seed(cloudAuthResult{AccessToken: "initial", RefreshToken: "before"}) != nil {
				t.Fatal("setup")
			}
			app := &App{ctx: t.Context(), keychain: store, config: &Config{RecentProjects: []Project{{ID: "pane", Kind: ProjectKindCloud, CloudURL: srv.URL}}}}
			if step == "read" {
				store.failGets.Store(1)
			} else if step == "write" {
				app.keychain = &unwritableStore{store.fakeStore}
			} else {
				app.cloudJar = j
				j.store = &unwritableStore{store.fakeStore}
				j.hc = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					app.deactivateCloud()
					return jsonResponse(r, 503, "{}"), nil
				})}
			}
			if app.LogoutCloud("pane") == nil {
				t.Fatal("unexpected confirmation")
			}
			if step == "write" {
				if _, err := app.prepareSignInJar("pane", srv.URL); err == nil {
					t.Fatal("transferred a hold to an unwritable store")
				}
			}
			retry := app.cloudJarFor("pane")
			if retry == nil || !retry.SignOutPending() {
				t.Fatal("lost the in-memory hold")
			}
			retry.store = store
			retry.hc = srv.Client()
			before := requests.Load()
			if app.LogoutCloud("pane") != nil || requests.Load() != before+1 {
				t.Fatal("no retry after storage recovered")
			}
			if app.cloudJarFor("pane") != nil {
				t.Fatal("kept a detached jar after successful sign-out")
			}
		})
	}
}

func TestDirectLogoutBeforeRenewalCompletes(t *testing.T) {
	for _, step := range []string{"open", "activate", "prepare"} {
		t.Run(step, func(t *testing.T) {
			started, release := make(chan struct{}), make(chan struct{})
			var first atomic.Bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if first.CompareAndSwap(false, true) {
					close(started)
					<-release
				}
				if step == "prepare" {
					w.WriteHeader(http.StatusNoContent)
					return
				}
				if r.URL.Path == "/api/auth/refresh" {
					_, _ = w.Write([]byte(`{"access_token":"renewed","expires_at":"2099-01-01T00:00:00Z"}`))
					return
				}
				w.WriteHeader(http.StatusServiceUnavailable)
			}))
			defer srv.Close()
			app, store := inactiveDirectApp(t, srv.URL)
			p := app.config.RecentProjects[0]
			if step == "activate" {
				app.config.CurrentProjectID = p.ID
			}
			if step == "prepare" && store.Set(cloudRefreshKeyPrefix+"pane", encodeStoredSession("before", true, nil)) != nil {
				t.Fatal("setup pending logout")
			}
			done := make(chan error, 1)
			go func() {
				var err error
				switch step {
				case "activate":
					err = app.activateCloudConnection(t.Context(), &p)
				case "open":
					_, err = app.OpenConnection("pane")
				case "prepare":
					_, err = app.prepareSignInJar("pane", srv.URL)
				}
				done <- err
			}()
			select {
			case <-started:
			case <-done:
				t.Fatal("no pending request")
			}
			err := app.LogoutCloud("pane")
			if step == "prepare" && err == nil {
				var prepared *cloudTokenJar
				prepared, err = app.prepareSignInJar("pane", srv.URL)
				if err == nil {
					_, err = app.finishCloudLogin("pane", srv.URL, cloudAuthResult{AccessToken: "current", RefreshToken: "after"}, prepared)
				}
			}
			close(release)
			if <-done != nil || (err == nil) != (step == "prepare") {
				t.Fatal("unexpected completion")
			}
			defer app.CloseConnection("pane")
			defer app.deactivateCloud()
			reopened := newCloudTokenJar("pane", srv.URL, store)
			if _, err := reopened.hydrate(); err != nil {
				t.Fatal("hydrate")
			}
			if step == "prepare" {
				if reopened.storedRefresh() != "after" {
					t.Fatal("late preparation lost the new session")
				}
				return
			}
			owner := app.cloudJarFor("pane")
			if owner == nil || owner.LoggedIn() || !owner.SignOutPending() || !reopened.SignOutPending() {
				t.Error("delayed renewal lost the sign-out hold")
			}
		})
	}
}

func TestDirectLogoutRepeatedDuringLogin(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var asks atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if asks.Add(1) == 2 {
			close(started)
			<-release
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	app, store := inactiveDirectApp(t, srv.URL)
	prepared, err := app.prepareSignInJar("pane", srv.URL)
	if err != nil || app.LogoutCloud("pane") == nil {
		t.Fatal("setup failed")
	}
	done := make(chan error, 1)
	go func() {
		_, err := app.finishCloudLogin("pane", srv.URL, cloudAuthResult{AccessToken: "current", RefreshToken: "after"}, prepared)
		done <- err
	}()
	select {
	case <-started:
	case <-done:
		t.Fatal("no presentation")
	}
	err = app.LogoutCloud("pane")
	close(release)
	if <-done != nil || err == nil {
		t.Fatal("unexpected completion")
	}
	next := newCloudTokenJar("pane", srv.URL, store)
	if _, err := next.hydrate(); err != nil || next.storedRefresh() != "after" || !next.holdsSignOut() {
		t.Fatal("login overwrote the repeated sign-out")
	}
}

// Only the first read waits. A login can read and settle the original
// entry during the wait, so the first read can no longer name its target.
type delayedLogoutStore struct {
	*heldKeychain
	blocked  atomic.Bool
	lockNext bool
}

func (s *delayedLogoutStore) Get(key string) (string, error) {
	if s.blocked.CompareAndSwap(false, true) {
		return s.heldKeychain.Get(key)
	}
	if s.lockNext {
		return "", errKeychainLocked
	}
	return s.fakeStore.Get(key)
}

func TestDirectLogoutDelayedFirstRead(t *testing.T) {
	for _, status := range []int{204, 503} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var targeted, wrong atomic.Bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("X-Iterion-Refresh") == "before" {
					targeted.Store(true)
				} else {
					wrong.Store(true)
				}
				w.WriteHeader(status)
			}))
			defer srv.Close()
			app, store := inactiveDirectApp(t, srv.URL)
			prepared, err := app.prepareSignInJar("pane", srv.URL)
			if err != nil {
				t.Fatal("prepare")
			}
			slow := &delayedLogoutStore{heldKeychain: &heldKeychain{fakeStore: store, entered: make(chan struct{}), release: make(chan struct{})}}
			app.keychain = slow
			done := make(chan error, 1)
			go func() { done <- app.LogoutCloud("pane") }()
			select {
			case <-slow.entered:
			case <-done:
				t.Fatal("no read")
			}
			_, err = app.finishCloudLogin("pane", srv.URL, cloudAuthResult{AccessToken: "current", RefreshToken: "after"}, prepared)
			close(slow.release)
			if (<-done == nil) != (status == 204) || err != nil {
				t.Fatal("wrong confirmation after a delayed read")
			}
			next := newCloudTokenJar("pane", srv.URL, store)
			if _, err := next.hydrate(); err != nil || next.storedRefresh() != "after" || next.holdsSignOut() != (status == 503) || wrong.Load() || !targeted.Load() {
				t.Fatal("delayed keychain read changed the logout target")
			}
		})
	}
}

// The first sign-out waits on the keychain. A second caller can read
// the same entry and receive its answer before the first read returns.
func TestDirectLogoutSharedConfirmation(t *testing.T) {
	for _, via := range []string{"direct", "pane", "locked pane"} {
		for _, status := range []int{204, 503} {
			if via == "locked pane" && status == 204 {
				continue
			}
			t.Run(via+"/"+http.StatusText(status), func(t *testing.T) {
				const url = "http://local.invalid"
				_, store := inactiveDirectApp(t, url)
				slow := &delayedLogoutStore{heldKeychain: &heldKeychain{fakeStore: store, entered: make(chan struct{}), release: make(chan struct{})}}
				slow.lockNext = via == "locked pane"
				j := newCloudTokenJar("pane", url, slow)
				var posts atomic.Int32
				transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
					posts.Add(1)
					if r.Header.Get("X-Iterion-Refresh") != "before" {
						t.Error("wrong sign-out target")
					}
					return jsonResponse(r, status, ""), nil
				})
				j.hc = &http.Client{Transport: transport}
				first := make(chan error, 1)
				go func() { first <- j.logout(t.Context()) }()
				select {
				case <-slow.entered:
				case <-first:
					t.Fatal("no read")
				}
				want := status == http.StatusNoContent
				if via != "direct" {
					if code, _ := paneLogout(t, j, transport, url); code != status {
						t.Error("wrong pane response")
					}
				} else if (j.logout(t.Context()) == nil) != want {
					t.Error("wrong second response")
				}
				close(slow.release)
				if (<-first == nil) != want {
					t.Error("lost the shared confirmation")
				}
				if slow.lockNext {
					next := newCloudTokenJar("pane", url, store)
					if _, err := next.hydrate(); err != nil || !next.SignOutPending() || next.storedRefresh() != "before" {
						t.Error("late read lost the pending sign-out on restart")
					}
				} else if posts.Load() != 1 || j.SignOutPending() == want {
					t.Fatal("wrong sign-out state")
				}
			})
		}
	}
}

func TestDirectLogoutOlderObligation(t *testing.T) {
	for _, step := range []string{"prepare", "retry", "pane"} {
		t.Run(step, func(t *testing.T) {
			var presented atomic.Bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("X-Iterion-Refresh") == "before" {
					presented.Store(true)
				}
				w.WriteHeader(http.StatusNoContent)
			}))
			defer srv.Close()
			app, store := inactiveDirectApp(t, srv.URL)
			if store.Set(cloudRefreshKeyPrefix+"pane", encodeStoredSession("before", false, []string{"earlier"})) != nil {
				t.Fatal("setup")
			}
			blip := &keychainBlip{fakeStore: store}
			blip.failGets.Store(1)
			if step == "pane" {
				blip.failGets.Store(2)
			}
			app.keychain = blip
			if app.LogoutCloud("pane") == nil {
				t.Fatal("store should be locked")
			}
			var err error
			if step != "prepare" {
				j := app.cloudJarFor("pane")
				if j == nil {
					t.Fatal("no owner")
				}
				if step == "pane" {
					if code, _ := paneLogout(t, j, http.DefaultTransport, srv.URL); code != http.StatusServiceUnavailable || !j.SignOutPending() {
						t.Fatal("a second sign-out should still be held")
					}
				}
				j.allowKeychainRead()
				err = j.retrySignOut(t.Context())
			} else {
				_, err = app.prepareSignInJar("pane", srv.URL)
			}
			next := newCloudTokenJar("pane", srv.URL, store)
			_, readErr := next.hydrate()
			if err != nil || readErr != nil || !presented.Load() || next.storedRefresh() != "" || !next.holdsSignOut() {
				t.Fatal("an older obligation obscured the new sign-out")
			}
		})
	}
}

func TestDirectLogoutRecoveredStore(t *testing.T) {
	for _, step := range []string{"refresh", "prepare", "remove"} {
		t.Run(step, func(t *testing.T) {
			const url = "http://local.invalid"
			app, store := inactiveDirectApp(t, url)
			blip := &keychainBlip{fakeStore: store}
			blip.failGets.Store(1)
			app.keychain = blip
			if app.LogoutCloud("pane") == nil {
				t.Fatal("expected a locked store")
			}
			j := app.cloudJarFor("pane")
			if j == nil || !j.SignOutPending() {
				t.Fatal("no pending sign-out")
			}
			j.allowKeychainRead()
			checkRestart := func() {
				t.Helper()
				next := newCloudTokenJar("pane", url, store)
				if _, err := next.hydrate(); err != nil || !next.SignOutPending() || next.storedRefresh() != "before" {
					t.Error("first successful read failed to persist the sign-out")
				}
			}
			var posts atomic.Int32
			j.hc = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				posts.Add(1)
				if r.Header.Get("X-Iterion-Refresh") != "before" || r.URL.Path != "/api/auth/logout" {
					t.Error("wrong sign-out request")
				}
				checkRestart()
				return jsonResponse(r, 503, ""), nil
			})}
			switch step {
			case "refresh":
				if !errors.Is(j.refreshNow(t.Context()), errCloudSignOutPending) || posts.Load() != 0 {
					t.Fatal("renewal should be refused")
				}
				checkRestart()
			case "prepare":
				if _, err := app.prepareSignInJar("pane", url); err != nil || posts.Load() != 1 || !j.holdsSignOut() {
					t.Fatal("expected the previous session to be held")
				}
			case "remove":
				if app.RemoveConnection("pane") == nil || posts.Load() != 1 {
					t.Fatal("removal should be refused")
				}
				checkRestart()
			}
		})
	}
}

func inactiveDirectApp(t *testing.T, url string) (*App, *fakeStore) {
	t.Helper()
	store := newFakeStore()
	j := newCloudTokenJar("pane", url, store)
	if j.seed(cloudAuthResult{AccessToken: "initial", RefreshToken: "before"}) != nil {
		t.Fatal("setup")
	}
	p := Project{ID: "pane", Kind: ProjectKindCloud, CloudURL: url}
	return &App{ctx: t.Context(), keychain: store, config: &Config{RecentProjects: []Project{p}}}, store
}
