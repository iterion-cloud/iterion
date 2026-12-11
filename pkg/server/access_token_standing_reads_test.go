package server

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/identity"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/platformcfg"
)

// countingSessions counts the two session-store reads the standing of an
// access token costs (auth.Service.CheckStanding): its revocations and its
// lineage.
type countingSessions struct {
	*auth.MemorySessionStore
	lineage atomic.Int64
	revoked atomic.Int64
}

func (c *countingSessions) LineageStanding(ctx context.Context, userID, lineageID string, w time.Duration) (auth.LineageState, error) {
	c.lineage.Add(1)
	return c.MemorySessionStore.LineageStanding(ctx, userID, lineageID, w)
}

func (c *countingSessions) SessionRevoked(ctx context.Context, s auth.Session) (bool, error) {
	c.revoked.Add(1)
	return c.MemorySessionStore.SessionRevoked(ctx, s)
}

// countingUsers counts the account reads (GetUser) the identity store serves.
type countingUsers struct {
	identity.Store
	users atomic.Int64
}

func (c *countingUsers) GetUser(ctx context.Context, id string) (identity.User, error) {
	c.users.Add(1)
	return c.Store.GetUser(ctx, id)
}

func newStandingReadsServer(t *testing.T) (*Server, *countingSessions, *countingUsers) {
	t.Helper()
	signer, err := auth.NewJWTSigner(base64.RawStdEncoding.EncodeToString(make([]byte, 32)), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	ids := &countingUsers{Store: identity.NewMemoryStore()}
	sessions := &countingSessions{MemorySessionStore: auth.NewMemorySessionStore()}
	svc, err := auth.NewService(auth.Config{Store: ids, Sessions: sessions, Signer: signer, SignupMode: auth.SignupOpen, RefreshTTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range []string{"reads-user", "other-user"} {
		if _, err := ids.CreateUser(context.Background(), identity.User{ID: u, Email: u + "@fixture", Status: identity.UserStatusActive}); err != nil {
			t.Fatal(err)
		}
	}
	s := New(Config{
		Mode:                "cloud",
		MaintenanceSettings: platformcfg.NewMemoryStore[platformcfg.Maintenance](),
		AuthService:         svc,
		AuthSigner:          signer,
	}, iterlog.Nop())
	return s, sessions, ids
}

// An access token's standing is read once per request although requireAuth
// runs twice on a route that wraps itself in it (authMiddleware around the
// mux, then the route's own wrap): three store reads, one GetUser, one
// SessionRevoked and one LineageStanding. A route behind gateDerivation
// reads the three once more, in CheckDerivation, which answers what the
// credential may derive and the expiry a derived credential must not
// outlive.
func TestAccessTokenStandingIsReadOncePerRequest(t *testing.T) {
	s, sessions, users := newStandingReadsServer(t)
	for _, tc := range []struct {
		method, path string
		wantCode     int
		wantReads    int64
	}{
		{http.MethodGet, "/api/me/maintenance", http.StatusOK, 1},
		{http.MethodPost, "/api/me/sessions/revoke-all", http.StatusNoContent, 2},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			bearer := liveBearer(t, s, auth.Identity{UserID: "reads-user"})
			sessions.lineage.Store(0)
			sessions.revoked.Store(0)
			users.users.Store(0)
			req := httptest.NewRequest(tc.method, tc.path, nil)
			req.Header.Set("Authorization", "Bearer "+bearer)
			w := httptest.NewRecorder()
			s.Handler().ServeHTTP(w, req)
			if w.Code != tc.wantCode {
				t.Fatalf("%s %s = %d %s, want %d", tc.method, tc.path, w.Code, w.Body.String(), tc.wantCode)
			}
			if n := sessions.lineage.Load(); n != tc.wantReads {
				t.Errorf("%s %s read the lineage standing %d times for one request, want %d", tc.method, tc.path, n, tc.wantReads)
			}
			if n := users.users.Load(); n != tc.wantReads {
				t.Errorf("%s %s read the account %d times for one request, want %d", tc.method, tc.path, n, tc.wantReads)
			}
			if n := sessions.revoked.Load(); n != tc.wantReads {
				t.Errorf("%s %s read the session revocations %d times for one request, want %d", tc.method, tc.path, n, tc.wantReads)
			}
		})
	}
}

// The identity a requireAuth pass established is reused only for the
// byte-identical bearer: a request whose context carries another token's
// verified identity is verified and asked its standing from scratch.
func TestAccessTokenStandingIsNeverReusedAcrossBearers(t *testing.T) {
	s, sessions, _ := newStandingReadsServer(t)
	first := liveBearer(t, s, auth.Identity{UserID: "reads-user"})
	other := liveBearer(t, s, auth.Identity{UserID: "other-user"})
	var seen auth.Identity
	h := s.requireAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen, _ = auth.FromContext(r.Context())
		w.WriteHeader(http.StatusNoContent)
	}))
	// The first pass, as authMiddleware runs it, on the first bearer.
	req := httptest.NewRequest(http.MethodGet, "/api/me/maintenance", nil)
	req.Header.Set("Authorization", "Bearer "+first)
	var carried context.Context
	s.requireAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		carried = r.Context()
	})).ServeHTTP(httptest.NewRecorder(), req)
	if carried == nil {
		t.Fatal("the first pass refused the first bearer")
	}
	// A later pass on the same request context, presenting another bearer.
	sessions.lineage.Store(0)
	req2 := httptest.NewRequest(http.MethodGet, "/api/me/maintenance", nil).WithContext(carried)
	req2.Header.Set("Authorization", "Bearer "+other)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req2)
	if w.Code != http.StatusNoContent {
		t.Fatalf("the second pass = %d %s, want 204", w.Code, w.Body.String())
	}
	if seen.UserID != "other-user" {
		t.Errorf("the second pass established %q, want other-user: the first bearer's identity was reused for another bearer", seen.UserID)
	}
	if n := sessions.lineage.Load(); n != 1 {
		t.Errorf("the second pass read the lineage standing %d times, want 1: another bearer is asked its standing", n)
	}
}
