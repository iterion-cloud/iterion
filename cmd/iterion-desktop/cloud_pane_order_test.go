package main

import (
	"compress/gzip"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/mfaclient"
	iserver "github.com/iterion-cloud/iterion/pkg/server"
)

func studioJar(t *testing.T) *cloudTokenJar {
	t.Helper()
	j := newCloudTokenJar("pane", "https://fixture.invalid", newFakeStore())
	if j.seed(cloudAuthResult{AccessToken: "initial", RefreshToken: "before"}) != nil {
		t.Fatal("initialization")
	}
	return j
}

func studioPost(t *testing.T, path string) *http.Request {
	t.Helper()
	r, err := http.NewRequestWithContext(t.Context(), "POST", "https://fixture.invalid"+path, strings.NewReader("{}"))
	if err != nil {
		t.Fatal("fixture request")
	}
	return r
}

func TestStudioPaneRefusedOldRoot(t *testing.T) {
	for _, order := range []string{"before delivery", "after delivery", "lost delivery", "explicit logout", "fresh login"} {
		t.Run(order, func(t *testing.T) {
			j := studioJar(t)
			old := j.storedRefresh()
			j.hc = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return jsonResponse(r, 401, `{"error":"previous session ended"}`), nil
			})}
			rt := cloudRoundTripper{jar: j, base: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if order != "after delivery" && !cloudRefreshRefused(j.refreshNow(r.Context())) {
					t.Fatal("expected expired session")
				}
				switch order {
				case "before delivery":
					// An unrelated read in this gap has no session. A
					// session_changed answer would abort the original
					// operation in Studio before it receives its codes.
					other := cloudRoundTripper{jar: j, base: roundTripFunc(func(r *http.Request) (*http.Response, error) {
						return jsonResponse(r, 401, `{"error":"expired"}`), nil
					})}
					read, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://fixture.invalid/api/auth/me", nil)
					answer, err := other.RoundTrip(read)
					if err != nil {
						t.Fatal("background read")
					}
					answer.Body.Close()
					if answer.StatusCode != http.StatusServiceUnavailable {
						t.Errorf("replacement interrupted by concurrent read, status %d", answer.StatusCode)
					}
				case "explicit logout":
					if j.clear() != nil {
						t.Fatal("clear")
					}
				case "fresh login":
					if j.seed(cloudAuthResult{AccessToken: "later", RefreshToken: "fresh"}) != nil {
						t.Fatal("login")
					}
				case "lost delivery":
					return nil, errors.New("response lost")
				}
				res := jsonResponse(r, 200, `{"done":true,"replayed":false,"restricted":false}`)
				res.Header.Add("Set-Cookie", cloudAuthCookieName+"=replacement")
				res.Header.Add("Set-Cookie", cloudRefreshCookieName+"=replaced")
				return res, nil
			})}
			res, err := rt.RoundTrip(studioPost(t, "/api/me/mfa/totp/finish"))
			if order == "lost delivery" {
				if err == nil || j.LoggedIn() || j.storedRefresh() != "" {
					t.Fatal("lost replacement restored the expired session")
				}
				return
			}
			if err != nil {
				t.Fatal("transport")
			}
			defer res.Body.Close()
			if order == "after delivery" {
				j.clearIfStillHolds(old)
			}
			if order == "explicit logout" || order == "fresh login" {
				if res.StatusCode != 409 || (order == "fresh login") != (j.AccessToken() == "later") || (order == "explicit logout" && j.LoggedIn()) {
					t.Fatal("stale delivery restored")
				}
				return
			}
			if res.StatusCode != 200 || j.AccessToken() != "replacement" || j.storedRefresh() != "replaced" {
				t.Fatal("previous refusal discarded the committed replacement")
			}
		})
	}
}

func TestStudioPaneLogoutOrdering(t *testing.T) {
	for _, reply := range []string{"success", "failed", "lost", "another hold", "old lineage"} {
		t.Run(reply, func(t *testing.T) {
			j := studioJar(t)
			j.hc = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return jsonResponse(r, 204, ""), nil
			})}
			rt := cloudRoundTripper{jar: j, base: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if j.seed(cloudAuthResult{AccessToken: "after", RefreshToken: "next"}) != nil {
					t.Fatal("login")
				}
				switch reply {
				case "lost":
					return nil, errors.New("response lost")
				case "failed":
					return jsonResponse(r, 500, ""), nil
				case "another hold", "old lineage":
					if j.markSignOutPending() != nil {
						t.Fatal("hold")
					}
				}
				res := jsonResponse(r, 204, "")
				if reply == "old lineage" {
					res.Header.Set(iserver.LogoutOutcomeHeader, iserver.LogoutOtherSession)
				}
				return res, nil
			})}
			res, err := rt.RoundTrip(studioPost(t, "/api/auth/logout?lineage=earlier"))
			if res != nil {
				defer res.Body.Close()
			}
			if (reply == "lost") != (err != nil) {
				t.Fatal("unexpected transport result")
			}
			held := reply == "another hold" || reply == "old lineage"
			if j.SignOutPending() != held || (!held && j.AccessToken() != "after") || j.storedRefresh() != "next" {
				t.Fatal("old logout changed the new session")
			}
		})
	}
}

func TestStudioPaneNamedLogout(t *testing.T) {
	for _, restart := range []bool{false, true} {
		name := "concurrent"
		if restart {
			name = "restart"
		}
		t.Run(name, func(t *testing.T) {
			j := studioJar(t)
			req := studioPost(t, "/api/auth/logout?lineage=earlier")
			id := mfaclient.Stamp(req)
			hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Query().Get("lineage") != "earlier" || r.Header.Get(mfaclient.ActHeader) != id {
					t.Error("named logout lost its scope or act reference")
				}
				res := jsonResponse(r, 204, "")
				res.Header.Set(iserver.LogoutOutcomeHeader, iserver.LogoutOtherSession)
				return res, nil
			})}
			j.hc = hc
			rt := cloudRoundTripper{jar: j, base: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if restart {
					return nil, errors.New("lost")
				}
				if err := j.retrySignOut(t.Context()); err != nil {
					t.Fatal("background presentation")
				}
				res := jsonResponse(r, 204, "")
				res.Header.Set(iserver.LogoutOutcomeHeader, iserver.LogoutOtherSession)
				return res, nil
			})}
			res, err := rt.RoundTrip(req)
			if res != nil {
				defer res.Body.Close()
			}
			if restart {
				if err == nil {
					t.Fatal("expected loss")
				}
				j = newCloudTokenJar("pane", "https://fixture.invalid", j.store)
				j.hc = hc
				if err := j.retrySignOut(t.Context()); err != nil {
					t.Fatal("reopen")
				}
			}
			if j.SignOutPending() || j.storedRefresh() != "before" || (!restart && !j.LoggedIn()) {
				t.Error("named sign-out ended another session")
			}
		})
	}
}

func TestStudioPaneSwitchAndRefresh(t *testing.T) {
	for _, first := range []bool{false, true} {
		j := studioJar(t)
		old, _, _ := j.paneSession()
		rt := cloudRoundTripper{jar: j, base: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			res := jsonResponse(r, 200, `{"active_team_id":"selected"}`)
			res.Header.Add("Set-Cookie", cloudAuthCookieName+"=switched")
			return res, nil
		})}
		renewal := func() { _ = j.seedAt(cloudAuthResult{AccessToken: "oldscope", RefreshToken: "successor"}, old) }
		if first {
			renewal()
		}
		res, err := rt.RoundTrip(studioPost(t, "/api/auth/me/team/selected"))
		if err != nil {
			t.Fatal("transport")
		}
		res.Body.Close()
		if !first {
			renewal()
		}
		if j.AccessToken() != "switched" || j.storedRefresh() != "successor" {
			t.Error("concurrent renewal displaced the switched scope or lost its successor")
		}
	}
}

func TestStudioPaneCompressed401(t *testing.T) {
	for _, invalid := range []bool{false, true} {
		j := studioJar(t)
		calls := 0
		j.hc = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return jsonResponse(r, 200, `{"access_token":"renewed","restricted":false}`), nil
		})}
		var b strings.Builder
		z := gzip.NewWriter(&b)
		msg := `{"error":"expired"}`
		if invalid {
			msg = `{"error_code":"mfa_invalid"}`
		}
		_, _ = io.WriteString(z, msg)
		_ = z.Close()
		rt := cloudRoundTripper{jar: j, base: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			if calls > 1 {
				return jsonResponse(r, 200, `{"done":true}`), nil
			}
			res := jsonResponse(r, 401, b.String())
			res.Header.Set("Content-Encoding", "gzip")
			return res, nil
		})}
		req := studioPost(t, "/api/me/mfa/totp/begin")
		req.Header.Set("Accept-Encoding", "gzip")
		res, err := rt.RoundTrip(req)
		if err != nil {
			t.Fatal("transport")
		}
		body, rerr := io.ReadAll(res.Body)
		res.Body.Close()
		if invalid {
			if rerr != nil || b.String() != string(body) || res.StatusCode != 401 || calls != 1 || j.AccessToken() != "initial" {
				t.Error("compressed MFA refusal was replayed or altered")
			}
		} else if res.StatusCode != 200 || calls != 2 || j.AccessToken() != "renewed" {
			t.Error("compressed credential expiry prevented ordinary renewal")
		}
	}
}

func TestStudioPaneRemovalWarning(t *testing.T) {
	for _, path := range []string{"pane", "background", "unnamed retry", "ordinary refusal", "missing durability"} {
		t.Run(path, func(t *testing.T) {
			j := studioJar(t)
			warned := false
			j.onRemovalWarning = func() { warned = true }
			j.hc = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				status := 401
				if path == "unnamed retry" {
					status = 200
				}
				msg := `{"applied":true,"durable":false}`
				if path == "ordinary refusal" {
					msg = `{"applied":false,"durable":false}`
				}
				if path == "missing durability" {
					msg = `{"applied":true}`
				}
				return jsonResponse(r, status, msg), nil
			})}
			switch path {
			case "background":
				j.kickRefresh()
				cloudRefreshLoop(t.Context(), j, func(string) {
					if !warned {
						t.Error("expiry reached the shell before the removal warning")
					}
				})
			case "unnamed retry":
				if j.markSignOutPending() != nil || j.retrySignOut(t.Context()) != nil {
					t.Fatal("logout fixture")
				}
			default:
				rt := cloudRoundTripper{jar: j, base: roundTripFunc(func(r *http.Request) (*http.Response, error) { return jsonResponse(r, 401, `{"error":"renew"}`), nil })}
				res, err := rt.RoundTrip(studioPost(t, "/api/me/mfa/totp/begin"))
				if err != nil {
					t.Fatal("transport")
				}
				body, rerr := io.ReadAll(res.Body)
				res.Body.Close()
				if rerr != nil || res.StatusCode != 401 || string(body) != `{"error":"renew"}` {
					t.Error("a background result was attributed to the pane request")
				}
			}
			want := path != "ordinary refusal" && path != "missing durability"
			if warned != want || j.LoggedIn() {
				t.Error("wrong removal warning or session still active")
			}
		})
	}
}

type paneReadOnlyStore struct{ refreshStore }

func (paneReadOnlyStore) Set(string, string) error { return errors.New("store busy") }

func otherPaneSession(r *http.Request) *http.Response {
	res := jsonResponse(r, 204, "")
	res.Header.Set(iserver.LogoutOutcomeHeader, iserver.LogoutOtherSession)
	return res
}

func TestStudioPanePreserveOtherSession(t *testing.T) {
	for _, step := range []string{"prepare", "close", "renew before", "renew after"} {
		t.Run(step, func(t *testing.T) {
			j := studioJar(t)
			old, _, _ := j.paneSession()
			if step == "close" {
				j.store = paneReadOnlyStore{j.store}
			}
			j.hc = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Query().Get("lineage") != "other" {
					t.Error("wrong sign-out scope")
				}
				return otherPaneSession(r), nil
			})}
			epoch, _, _, err := j.beginSignOut(logoutScope{lineage: "other"}, false)
			if (err != nil) != (step == "close") {
				t.Fatal("unexpected mark state")
			}
			want := "before"
			switch step {
			case "prepare":
				if err := j.prepareForSignIn(t.Context(), j); err != nil {
					t.Fatal("preparation")
				}
			case "close":
				_ = j.closeForPane(t.Context())
			default:
				renew := func() { _ = j.seedAt(cloudAuthResult{AccessToken: "renewed", RefreshToken: "successor"}, old) }
				if step == "renew before" {
					renew()
					if j.LoggedIn() {
						t.Error("renewal published while sign-out is pending")
					}
				}
				if err := j.clearSignOutPending(epoch); err != nil {
					t.Fatal("lift hold")
				}
				if step == "renew after" {
					renew()
				}
				want = "successor"
			}
			if !j.LoggedIn() || j.storedRefresh() != want {
				t.Error("other-session answer discarded the kept session or its renewal")
			}
		})
	}
}

func TestStudioPaneTwoNamedRequests(t *testing.T) {
	for _, current := range []string{"one", "two", "neither"} {
		t.Run(current, func(t *testing.T) {
			j := studioJar(t)
			callers := map[string]string{}
			for _, lineage := range []string{"one", "two"} {
				req := studioPost(t, "/api/auth/logout?lineage="+lineage)
				callers[lineage] = mfaclient.Stamp(req)
				rt := cloudRoundTripper{jar: j, base: roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, errors.New("offline") })}
				if _, err := rt.RoundTrip(req); err == nil {
					t.Fatal("expected loss")
				}
			}
			j = newCloudTokenJar("pane", "https://fixture.invalid", j.store)
			j.hc = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				lineage := r.URL.Query().Get("lineage")
				if callers[lineage] == "" || r.Header.Get(mfaclient.ActHeader) != callers[lineage] {
					t.Error("named request lost its reference")
				}
				delete(callers, lineage)
				if current == lineage {
					return jsonResponse(r, 204, ""), nil
				}
				return otherPaneSession(r), nil
			})}
			if j.retrySignOut(t.Context()) != nil {
				t.Fatal("retry")
			}
			if j.SignOutPending() || (j.storedRefresh() != "") != (current == "neither") || (current == "neither" && len(callers) != 0) {
				t.Error("one sign-out suppressed another")
			}
		})
	}
}

func TestStudioPaneCommittedPasswordChallenge(t *testing.T) {
	for _, refused := range []bool{false, true} {
		j := studioJar(t)
		j.hc = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return jsonResponse(r, 401, `{"error":"previous session ended"}`), nil
		})}
		message := `{"error_code":"mfa_required","challenge":{"expires_at":"` + time.Now().Add(time.Minute).UTC().Format(time.RFC3339) + `"}}`
		rt := cloudRoundTripper{jar: j, base: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if refused && !cloudRefreshRefused(j.refreshNow(r.Context())) {
				t.Fatal("expected expired session")
			}
			return jsonResponse(r, 403, message), nil
		})}
		res, err := rt.RoundTrip(studioPost(t, "/api/me/password"))
		if err != nil {
			t.Fatal("transport")
		}
		body, rerr := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != 403 || rerr != nil || string(body) != message || j.LoggedIn() || !j.waitingForDelivery() {
			t.Error("lost challenge, held the old password session or prompted over the pending proof")
		}
		rt.base = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			res := jsonResponse(r, 200, `{"restricted":false}`)
			res.Header.Add("Set-Cookie", cloudAuthCookieName+"=after")
			res.Header.Add("Set-Cookie", cloudRefreshCookieName+"=fresh")
			return res, nil
		})
		proof, err := rt.RoundTrip(studioPost(t, "/api/auth/mfa/verify"))
		if err != nil {
			t.Fatal("verify")
		}
		proof.Body.Close()
		if proof.StatusCode != 200 || j.waitingForDelivery() || !j.LoggedIn() {
			t.Error("verified delivery lost")
		}
	}
}

func TestStudioPaneRevokeAllBeforeRenewal(t *testing.T) {
	for _, status := range []int{200, 204} {
		j := studioJar(t)
		old, _, _ := j.paneSession()
		rt := cloudRoundTripper{jar: j, base: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			body := ""
			if status == 200 {
				body = `{"applied":true,"durable":false}`
			}
			res := jsonResponse(r, status, body)
			res.Header.Add("Set-Cookie", cloudAuthCookieName+"=; Max-Age=0")
			res.Header.Add("Set-Cookie", cloudRefreshCookieName+"=; Max-Age=0")
			return res, nil
		})}
		res, err := rt.RoundTrip(studioPost(t, "/api/me/sessions/revoke-all"))
		if err != nil {
			t.Fatal("transport")
		}
		res.Body.Close()
		_ = j.seedAt(cloudAuthResult{AccessToken: "after", RefreshToken: "successor"}, old)
		if res.StatusCode != status || j.LoggedIn() || j.storedRefresh() != "" {
			t.Error("revoke-all lost a race with renewal")
		}
	}
}

func TestStudioPaneStartupWarning(t *testing.T) {
	subscribed := false
	seen := 0
	signal := cloudRemovalSignal{emit: func() {
		if subscribed {
			seen++
		}
	}}
	j := studioJar(t)
	j.onRemovalWarning = signal.raise
	j.hc = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return jsonResponse(r, 401, `{"applied":true,"durable":false}`), nil
	})}
	if !cloudRefreshRefused(j.refreshNow(t.Context())) {
		t.Fatal("expected expired session")
	}
	subscribed = true
	signal.check()
	if seen != 1 {
		t.Fatal("warning lost before subscription")
	}
	signal.check()
	if seen != 2 {
		t.Fatal("checking incorrectly acknowledged the warning")
	}
	signal.seen()
	signal.check()
	if seen != 2 {
		t.Fatal("acknowledged warning repeated")
	}
	signal.raise()
	if seen != 3 {
		t.Fatal("new warning not delivered")
	}
}

func TestStudioPaneNamedLogoutWhileLocked(t *testing.T) {
	for _, entry := range []string{"named", "held", "same"} {
		for _, reopen := range []bool{false, true} {
			name := entry
			if reopen {
				name += "/reopen"
			}
			t.Run(name, func(t *testing.T) {
				store := &keychainBlip{fakeStore: newFakeStore()}
				j := newCloudTokenJar("pane", "https://fixture.invalid", store)
				req := studioPost(t, "/api/auth/logout?lineage=current")
				id := mfaclient.Stamp(req)
				old := logoutScope{lineage: "previous", act: mfaclient.Stamp(studioPost(t, "/api/auth/logout"))}
				if entry == "same" {
					old = logoutScope{lineage: "current", act: id}
				}
				encoded := encodeStoredSession(logoutScopes{old}.bind("before"), true, nil)
				if entry == "held" {
					encoded = encodeStoredSession("before", false, []string{"older"})
				}
				if store.Set(j.refreshKey(), encoded) != nil {
					t.Fatal("seed")
				}
				store.failGets.Store(1)
				seen := map[string]int{}
				transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
					lineage := r.URL.Query().Get("lineage")
					seen[lineage]++
					if lineage == "current" {
						if r.Header.Get(mfaclient.ActHeader) != id {
							t.Error("changed current reference")
						}
						if entry != "same" {
							return jsonResponse(r, 204, ""), nil
						}
					}
					return otherPaneSession(r), nil
				})
				rt := cloudRoundTripper{jar: j, base: transport}
				res, err := rt.RoundTrip(req)
				if err != nil || res.StatusCode != 503 || !j.SignOutPending() || len(seen) != 0 {
					t.Fatal("expected an offline hold")
				}
				res.Body.Close()
				j.allowKeychainRead()
				if reopen {
					if err := j.closeForPane(t.Context()); err != nil {
						t.Fatal("close")
					}
					j = newCloudTokenJar("pane", "https://fixture.invalid", store)
				}
				j.hc = &http.Client{Transport: transport}
				if err := j.retrySignOut(t.Context()); err != nil {
					t.Fatal("retry")
				}
				if seen["current"] != 1 || (entry == "named" && seen["previous"] != 1) || j.SignOutPending() || (j.storedRefresh() != "") != (entry == "same") || j.holdsSignOut() != (entry == "held") {
					t.Error("unlock lost or duplicated a named sign-out")
				}
			})
		}
	}
}

func TestStudioPaneRetiredBeforeRetry(t *testing.T) {
	j := studioJar(t)
	calls := 0
	j.hc = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		j.retire()
		return jsonResponse(r, 503, ""), nil
	})}
	_ = j.refreshNow(t.Context())
	if calls != 1 {
		t.Error("a retired jar retried renewal")
	}
}
