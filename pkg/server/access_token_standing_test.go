package server

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/wsticket"
	"github.com/iterion-cloud/iterion/pkg/identity"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/platformcfg"
)

// standingUserID is the plain, active account the standing fixture seeds.
const standingUserID = "standing-user"

// failingStanding is a session store whose standing read fails once armed.
type failingStanding struct {
	*auth.MemorySessionStore
	fail bool
}

func (f *failingStanding) LineageStanding(ctx context.Context, userID, lineageID string, window time.Duration) (auth.LineageState, error) {
	if f.fail {
		return auth.LineageDead, errors.New("session store unreachable")
	}
	return f.MemorySessionStore.LineageStanding(ctx, userID, lineageID, window)
}

// standingFixture is a cloud server whose identity and session stores the
// test holds, with one plain active account that is no super-admin.
type standingFixture struct {
	s        *Server
	ids      identity.Store
	sessions *failingStanding
}

func newStandingFixture(t *testing.T) standingFixture {
	t.Helper()
	signer, err := auth.NewJWTSigner(base64.RawStdEncoding.EncodeToString(make([]byte, 32)), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	ids := identity.NewMemoryStore()
	sessions := &failingStanding{MemorySessionStore: auth.NewMemorySessionStore()}
	svc, err := auth.NewService(auth.Config{Store: ids, Sessions: sessions, Signer: signer, SignupMode: auth.SignupOpen, RefreshTTL: time.Hour})
	if err != nil {
		t.Fatalf("auth service: %v", err)
	}
	if _, err := ids.CreateUser(context.Background(), identity.User{ID: standingUserID, Email: "standing@fixture", Status: identity.UserStatusActive}); err != nil {
		t.Fatalf("seed the account: %v", err)
	}
	s := New(Config{
		Mode:                "cloud",
		MaintenanceSettings: platformcfg.NewMemoryStore[platformcfg.Maintenance](),
		WSTickets:           wsticket.NewMemoryStore(time.Minute),
		AuthService:         svc,
		AuthSigner:          signer,
	}, iterlog.Nop())
	return standingFixture{s: s, ids: ids, sessions: sessions}
}

// getOrdinary serves GET /api/me/maintenance — a route behind requireAuth
// alone, with no derivation gate and no super-admin check — through the
// whole handler chain.
func (f standingFixture) getOrdinary(bearer string) *httptest.ResponseRecorder {
	return serveNotice(f.s, http.MethodGet, maintenanceNoticePath, bearer, "")
}

// liveBearerForTest is the access token of the fixture's account on a live
// session, checked to be served (200) on the ordinary route.
func (f standingFixture) liveBearerForTest(t *testing.T) string {
	t.Helper()
	bearer := liveBearer(t, f.s, auth.Identity{UserID: standingUserID})
	if w := f.getOrdinary(bearer); w.Code != http.StatusOK {
		t.Fatalf("the access token of a live session on an ordinary route = %d %s, want 200", w.Code, w.Body.String())
	}
	return bearer
}

// TestAccessTokenStanding_ALiveSessionIsServed: the control — the access
// token of a live session of an active account reaches an ordinary route.
func TestAccessTokenStanding_ALiveSessionIsServed(t *testing.T) {
	newStandingFixture(t).liveBearerForTest(t)
}

// TestAccessTokenStanding_ATokenNamingNoSessionIsRefused: an access token
// that names no session is refused on a route that runs no derivation gate,
// whatever its account's standing.
func TestAccessTokenStanding_ATokenNamingNoSessionIsRefused(t *testing.T) {
	f := newStandingFixture(t)
	f.liveBearerForTest(t)
	bearer, _, err := f.s.signer.IssueAccess(auth.Identity{UserID: standingUserID})
	if err != nil {
		t.Fatal(err)
	}
	if w := f.getOrdinary(bearer); w.Code != http.StatusUnauthorized {
		t.Fatalf("an access token naming no session on an ordinary route = %d %s, want 401", w.Code, w.Body.String())
	}
}

// TestAccessTokenStanding_ADeletedSessionIsRefused: once the account's
// session rows are deleted — no revocation record written — the access
// token of that session is refused on an ordinary route.
func TestAccessTokenStanding_ADeletedSessionIsRefused(t *testing.T) {
	f := newStandingFixture(t)
	bearer := f.liveBearerForTest(t)
	if n, err := f.sessions.DeleteAccountSessions(context.Background(), standingUserID); err != nil || n == 0 {
		t.Fatalf("DeleteAccountSessions: deleted %d, err %v", n, err)
	}
	if w := f.getOrdinary(bearer); w.Code != http.StatusUnauthorized {
		t.Fatalf("the access token of a deleted session on an ordinary route = %d %s, want 401", w.Code, w.Body.String())
	}
}

// TestAccessTokenStanding_ADisabledAccountIsRefused: once the account is
// disabled — its sessions left as they are — its access token is refused on
// an ordinary route.
func TestAccessTokenStanding_ADisabledAccountIsRefused(t *testing.T) {
	f := newStandingFixture(t)
	bearer := f.liveBearerForTest(t)
	disabled := identity.UserStatusDisabled
	if _, err := f.ids.PatchUser(context.Background(), standingUserID, identity.UserPatch{Status: &disabled}); err != nil {
		t.Fatalf("disable the account: %v", err)
	}
	if w := f.getOrdinary(bearer); w.Code != http.StatusUnauthorized {
		t.Fatalf("the access token of a disabled account on an ordinary route = %d %s, want 401", w.Code, w.Body.String())
	}
}

// TestAccessTokenStanding_AReadThatFailsIsAFailure: a standing read that
// does not complete answers 5xx — the request is never served on an
// unchecked token.
func TestAccessTokenStanding_AReadThatFailsIsAFailure(t *testing.T) {
	f := newStandingFixture(t)
	bearer := f.liveBearerForTest(t)
	f.sessions.fail = true
	if w := f.getOrdinary(bearer); w.Code < http.StatusInternalServerError {
		t.Fatalf("an access token whose standing read failed on an ordinary route = %d %s, want 5xx", w.Code, w.Body.String())
	}
}

// TestAccessTokenStanding_AWSTicketOfATokenNamingNoSessionIsRefused: a WS
// ticket stands as the credential that minted it, so one minted from an
// access token that names no session opens nothing; a ticket of a live
// session passes the same door.
func TestAccessTokenStanding_AWSTicketOfATokenNamingNoSessionIsRefused(t *testing.T) {
	f := newStandingFixture(t)
	dial := func(id auth.Identity) *httptest.ResponseRecorder {
		t.Helper()
		ticket, err := f.s.wsTickets.Mint(context.Background(), id)
		if err != nil {
			t.Fatalf("mint a ticket: %v", err)
		}
		req := httptest.NewRequest(http.MethodGet, "/api/ws?ticket="+ticket, nil)
		w := httptest.NewRecorder()
		f.s.Handler().ServeHTTP(w, req)
		return w
	}
	if w := dial(withLiveSession(t, f.s, auth.Identity{UserID: standingUserID})); w.Code == http.StatusUnauthorized {
		t.Fatalf("the ticket of a live session = %d %s, want past the authentication", w.Code, w.Body.String())
	}
	if w := dial(auth.Identity{UserID: standingUserID, Credential: auth.CredentialAccessToken}); w.Code != http.StatusUnauthorized {
		t.Fatalf("the ticket of an access token naming no session = %d %s, want 401", w.Code, w.Body.String())
	}
}
