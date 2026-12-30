package server

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

type admissionReader struct {
	io.Reader
	onEOF func()
}

func (r admissionReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if err == io.EOF {
		r.onEOF()
	}
	return n, err
}

func TestRequestBodyBeforeStanding(t *testing.T) {
	for _, credential := range []string{"JWT", "PAT"} {
		t.Run(credential, func(t *testing.T) {
			var s *Server
			var bearer, owner string
			if credential == "JWT" {
				f := newAuthRouteFixture(t)
				s, bearer, owner = f.s, f.user.AccessToken, f.user.User.ID
			} else {
				server, ctx := newPATTestServer(t)
				_, bearer = createPAT(t, server, ctx, `{"name":"admission"}`)
				s, owner = server, "u1"
				s.cfg.DisableAuth = false
			}
			ended := false
			body := admissionReader{strings.NewReader("payload"), func() {
				ended = true
				status := identity.UserStatusDisabled
				if _, err := s.authStore().PatchUser(t.Context(), owner, identity.UserPatch{Status: &status}); err != nil {
					t.Fatal(err)
				}
			}}
			r := httptest.NewRequest("POST", "/api/me/password", body)
			r.Header.Set("Authorization", "Bearer "+bearer)
			w := httptest.NewRecorder()
			s.authMiddleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("dispatched before checking the post-body account") })).ServeHTTP(w, r)
			if !ended || w.Code != 401 {
				t.Fatalf("EOF=%v status=%d, want true,401", ended, w.Code)
			}
		})
	}
}

func TestRequestBodyRefusesAnonymousWithoutReading(t *testing.T) {
	f := newAuthRouteFixture(t)
	for _, path := range []string{"/api/me/password", "/api/auth/invitations/accept", "/api/webhooks/deliveries/one/retry"} {
		for _, bearer := range []string{"", "invalid", "iap_invalid"} {
			read := false
			r := httptest.NewRequest("POST", path, admissionReader{strings.NewReader(""), func() { read = true }})
			if bearer != "" {
				r.Header.Set("Authorization", "Bearer "+bearer)
			}
			w := httptest.NewRecorder()
			f.s.authMiddleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Errorf("%s reached the handler", path) })).ServeHTTP(w, r)
			if read || w.Code != 401 {
				t.Errorf("%s read=%v status=%d, want false,401", path, read, w.Code)
			}
		}
	}
}

func TestRequestBodyPublicAndExactReplay(t *testing.T) {
	f := newAuthRouteFixture(t)
	for _, tc := range []struct{ method, path string }{
		{"GET", "/api/auth/oidc/github/callback"},
		{"GET", "/api/forge/oauth/callback"},
		{"GET", "/api/auth/invitations/lookup"},
		{"POST", "/api/webhooks/github/test"},
		{"POST", "/api/auth/password/change"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			payload := []byte("a\x00b\n")
			ended := false
			r := httptest.NewRequest(tc.method, tc.path, admissionReader{bytes.NewReader(payload), func() { ended = true }})
			r.Header.Set("Authorization", "Bearer invalid")
			w := httptest.NewRecorder()
			f.s.authMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !ended {
					t.Error("handler ran before EOF")
				}
				got, err := io.ReadAll(r.Body)
				if err != nil || !bytes.Equal(got, payload) {
					t.Fatalf("body replay failed: %v", err)
				}
				w.WriteHeader(204)
			})).ServeHTTP(w, r)
			if w.Code != 204 {
				t.Fatalf("status=%d", w.Code)
			}
		})
	}
}

func TestRequestBodyTimeoutAndSize(t *testing.T) {
	t.Setenv("ITERION_REQUEST_BODY_TIMEOUT", "2s")
	s := New(Config{DisableAuth: true}, nil)
	h := s.authMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	for _, known := range []bool{false, true} {
		r := httptest.NewRequest("POST", "/api/auth/desktop/exchange", strings.NewReader(strings.Repeat("x", 4097)))
		if !known {
			r.ContentLength = -1
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 413 {
			t.Errorf("known=%v status=%d, want 413", known, w.Code)
		}
	}
	synctest.Test(t, func(t *testing.T) {
		reader, writer := io.Pipe()
		defer writer.Close()
		defer reader.Close()
		r := httptest.NewRequestWithContext(context.Background(), "GET", "/api/forge/oauth/callback", reader)
		w := httptest.NewRecorder()
		start := time.Now()
		h.ServeHTTP(w, r)
		if w.Code != 408 || time.Since(start) != 2*time.Second {
			t.Fatalf("got status %d after %v, want 408 after 2s", w.Code, time.Since(start))
		}
	})
}

func TestRequestBodyActIDAndStandingReadOnce(t *testing.T) {
	f := newAuthRouteFixture(t)
	const key = "fedcba9876543210fedcba9876543210"
	for _, id := range []string{"", key, "wrong"} {
		f.ids.fail("GetUser", 2)
		r := httptest.NewRequest("POST", "/api/me/password", http.NoBody)
		r.Header.Set("Authorization", "Bearer "+f.user.AccessToken)
		r.Header.Set("Idempotency-Key", id)
		w := httptest.NewRecorder()
		f.s.authMiddleware(f.s.requireAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got := auth.ActID(r.Context())
			if len(got) != 32 || got != w.Header().Get("Idempotency-Key") || got != w.Header().Get("act_id") || (id != "" && got != id) {
				t.Error("handler did not receive the echoed act id")
			}
			w.WriteHeader(204)
		}))).ServeHTTP(w, r)
		want := 204
		if id == "wrong" {
			want = 422
		}
		if w.Code != want {
			t.Errorf("status=%d,want %d", w.Code, want)
		}
		f.ids.disarm()
	}
}

func TestRequestBodyStreamsAreBoundedInTheHandler(t *testing.T) {
	for _, tc := range []struct{ pattern, path string }{
		{"/api/runs/uploads", "/api/runs/uploads"},
		{"/api/v1/bots/upload", "/api/v1/bots/upload"},
		{"/api/teams/{id}/bot-sources/{slug}/import", "/api/teams/one/bot-sources/two/import"},
		{"/api/memory/import", "/api/memory/import"},
	} {
		t.Run(tc.pattern, func(t *testing.T) {
			s := &Server{cfg: Config{DisableAuth: true, MaxUploadSize: 32}, mux: newRecordingMux()}
			ended, dispatched := false, false
			s.mux.HandleFunc("POST "+tc.pattern, func(w http.ResponseWriter, r *http.Request) {
				dispatched = true
				if ended {
					t.Fatal("stream buffered before dispatch")
				}
				var tooLarge *http.MaxBytesError
				if _, err := io.ReadAll(r.Body); !errors.As(err, &tooLarge) {
					t.Fatalf("unbounded stream: %v", err)
				}
				w.WriteHeader(413)
			})
			r := httptest.NewRequest("POST", tc.path, http.NoBody)
			p := s.requestPolicy(r)
			if !p.streaming || p.limit <= 0 || p.limit > 1<<20 {
				t.Fatalf("unexpected stream policy %+v", p)
			}
			r.Body = io.NopCloser(admissionReader{strings.NewReader(strings.Repeat("x", int(p.limit+1))), func() { ended = true }})
			r.ContentLength = -1
			w := httptest.NewRecorder()
			s.authMiddleware(s.mux).ServeHTTP(w, r)
			if !dispatched || w.Code != 413 {
				t.Fatalf("dispatch=%v status=%d", dispatched, w.Code)
			}
		})
	}
}

func TestRequestBodyRestrictedOperationsAreExact(t *testing.T) {
	allowed := map[string]mfa.Operation{
		"GET /api/me/sso/{provider}/link/start":  mfa.ProveHeldFactor,
		"GET /api/me/mfa/policy":                 mfa.ReadOwnProfile,
		"GET /api/auth/me":                       mfa.ReadOwnProfile,
		"POST /api/me/sessions/revoke-all":       mfa.RevokeAccess,
		"POST /api/auth/logout":                  mfa.SignOutCurrent,
		"POST /api/auth/mfa/verify":              mfa.ProveHeldFactor,
		"POST /api/me/mfa/step-up/verify":        mfa.ProveHeldFactor,
		"POST /api/auth/mfa/email-otp":           mfa.ProveHeldFactor,
		"POST /api/me/mfa/step-up/email-otp":     mfa.ProveHeldFactor,
		"POST /api/me/mfa/totp/begin":            mfa.EnrollFactor,
		"POST /api/me/mfa/totp/finish":           mfa.EnrollFactor,
		"GET /api/me/mfa/link-proofs":            mfa.EnrollFactor,
		"POST /api/me/mfa/link-proofs":           mfa.EnrollFactor,
		"POST /api/me/tokens/{token_id}/disable": mfa.RevokeAccess,
		"POST /api/me/tokens/{token_id}/purge":   mfa.RevokeAccess,
		"DELETE /api/me/tokens/{token_id}":       mfa.RevokeAccess,
	}
	for key, want := range allowed {
		method, path := splitRoutePattern(key)
		p := admissionPolicy(method, path)
		if p.operation != want || p.public != (path == "/api/auth/logout" || path == "/api/auth/mfa/verify" || path == "/api/auth/mfa/email-otp") {
			t.Errorf("%s: %+v", key, p)
		}
		if admissionPolicy(method, path+"/other").operation != "" {
			t.Errorf("%s suffix allowed", key)
		}
	}
	f := newAuthRouteFixture(t)
	for _, r := range f.s.mux.MountedRoutes() {
		p := admissionPolicy(r.Method, r.Pattern)
		key := r.Method + " " + r.Pattern
		if p.operation != allowed[key] {
			t.Errorf("%s unexpected operation %q", key, p.operation)
		}
		if p.limit <= 0 {
			t.Errorf("%s has no byte limit", key)
		}
	}
}

func TestRequestBodyAdminRevokeAllRequiresPlatformAndTarget(t *testing.T) {
	p := admissionPolicy("POST", "/api/admin/users/{id}/sessions/revoke-all")
	if p.public || !p.write || p.category != mfa.Platform || p.landing != mfa.ScopePlatform || p.operation != "" || p.target != "id" {
		t.Errorf("unexpected platform admission %+v", p)
	}
}

func TestRequestBodyTargetReadBeforeHandler(t *testing.T) {
	f := newAuthRouteFixture(t)
	if _, err := f.s.authStore().CreateUser(t.Context(), identity.User{ID: "other", Email: "other@example.test", Status: identity.UserStatusActive}); err != nil {
		t.Fatal(err)
	}
	f.s.mux = newRecordingMux()
	dispatched := false
	f.s.mux.Handle("PATCH /api/orgs/{id}/members/{user_id}", f.s.requireAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dispatched = true
		w.WriteHeader(204)
	})))
	for _, fail := range []bool{true, false} {
		f.ids.disarm()
		if fail {
			f.ids.fail("GetUser", 2)
		}
		r := httptest.NewRequest("PATCH", "/api/orgs/o1/members/other", strings.NewReader("{}"))
		r.Header.Set("Authorization", "Bearer "+f.user.AccessToken)
		w := httptest.NewRecorder()
		f.s.authMiddleware(f.s.mux).ServeHTTP(w, r)
		if fail && (dispatched || w.Code != 500) || !fail && (!dispatched || w.Code != 204) {
			t.Errorf("fail=%v status=%d dispatch=%v", fail, w.Code, dispatched)
		}
	}
}
