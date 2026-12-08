package auth

import (
	"context"
	"errors"
	"testing"
	"time"
)

// liveAccess is the identity an access token of userID carries on a REAL
// session: it writes the root of a new lineage in svc's session store, as a
// login does, and names it. An access token stands only while its session
// does (CheckStanding), so a test identity that names none is refused.
func liveAccess(t testing.TB, svc *Service, userID string) Identity {
	t.Helper()
	root, err := svc.OpenSessionForTest(context.Background(), userID)
	if err != nil {
		t.Fatalf("liveAccess(%s): open a session: %v", userID, err)
	}
	return Identity{
		UserID:            userID,
		Credential:        CredentialAccessToken,
		SessionLineage:    root.ID,
		SessionGeneration: root.Generation,
	}
}

// fixtureAccess is the identity the access token of the fixture's registered
// session carries: its lineage and generation, read from its row.
func fixtureAccess(t *testing.T, f *rotationFixture) Identity {
	t.Helper()
	sess := f.session(t, f.token)
	return Identity{
		UserID:            f.userID,
		Credential:        CredentialAccessToken,
		SessionLineage:    sess.lineage(),
		SessionGeneration: sess.Generation,
	}
}

// TestCheckStanding_AnAccessTokenNamingNoSessionIsRefused: an access token
// whose account stands but which names no session is refused by the
// standing check itself — the one every request authenticated by an access
// token runs.
func TestCheckStanding_AnAccessTokenNamingNoSessionIsRefused(t *testing.T) {
	ctx := context.Background()
	f := newRotationFixture(t, errStoreUnreachable)
	access := fixtureAccess(t, f)
	if _, err := f.svc.CheckStanding(ctx, access); err != nil {
		t.Fatalf("the access token of a live session: %v", err)
	}
	access.SessionLineage, access.SessionGeneration = "", 0
	if u, err := f.svc.CheckStanding(ctx, access); !errors.Is(err, ErrTokenInvalid) {
		t.Fatalf("an access token naming no session stands (account %q, err %v), want ErrTokenInvalid", u.ID, err)
	}
}

// TestCheckStanding_ADeletedSessionIsRefused: deleting an account's session
// rows (DeleteAccountSessions) writes no revocation record, yet the access
// token of a deleted session no longer stands.
func TestCheckStanding_ADeletedSessionIsRefused(t *testing.T) {
	ctx := context.Background()
	f := newRotationFixture(t, errStoreUnreachable)
	access := fixtureAccess(t, f)
	if _, err := f.svc.CheckStanding(ctx, access); err != nil {
		t.Fatalf("the access token of a live session: %v", err)
	}
	if n, err := f.sessions.DeleteAccountSessions(ctx, f.userID); err != nil || n == 0 {
		t.Fatalf("DeleteAccountSessions: deleted %d, err %v", n, err)
	}
	if u, err := f.svc.CheckStanding(ctx, access); !errors.Is(err, ErrSessionRevoked) {
		t.Fatalf("the access token of a deleted session stands (account %q, err %v), want ErrSessionRevoked", u.ID, err)
	}
}

// TestCheckStanding_AnInventedSessionIsRefused: an access token naming a
// lineage no row of its account holds — another account's lineage included
// — is refused, though no revocation record names it.
func TestCheckStanding_AnInventedSessionIsRefused(t *testing.T) {
	ctx := context.Background()
	f := newRotationFixture(t, errStoreUnreachable)
	stranger := liveAccess(t, f.svc, "another-account")
	for name, lineage := range map[string]string{
		"an invented lineage":       "lineage-nobody-wrote",
		"another account's lineage": stranger.SessionLineage,
	} {
		access := fixtureAccess(t, f)
		access.SessionLineage = lineage
		if u, err := f.svc.CheckStanding(ctx, access); !errors.Is(err, ErrSessionRevoked) {
			t.Fatalf("an access token naming %s stands (account %q, err %v), want ErrSessionRevoked", name, u.ID, err)
		}
	}
}

// TestCheckStanding_ALineageMidRotationStillStands: a refresh retires the
// lineage's row and fails to write its successor. The retired token is
// still the lineage's only credential — its next presentation completes the
// rotation — so the lineage's access token stands until the completion
// horizon, and no longer past it.
func TestCheckStanding_ALineageMidRotationStillStands(t *testing.T) {
	ctx := context.Background()
	f := newRotationFixture(t, errStoreUnreachable)
	access := fixtureAccess(t, f)
	f.sessions.failCreateArmed.Store(true)
	if _, err := f.svc.Refresh(ctx, f.token, "ua", "ip"); err == nil {
		t.Fatal("the refresh whose successor write failed reported success")
	}
	if got := f.session(t, f.token); got.RevokedAt == nil || len(successorsOf(t, f, f.token)) != 0 {
		t.Fatalf("the failed refresh left the row %+v and %d successor(s), want it retired with none", got, len(successorsOf(t, f, f.token)))
	}
	if _, err := f.svc.CheckStanding(ctx, access); err != nil {
		t.Fatalf("the access token of a lineage mid-rotation: %v, want it standing", err)
	}
	f.clock.Advance(f.svc.completionWithin() + time.Second)
	if _, err := f.svc.CheckStanding(ctx, access); !errors.Is(err, ErrSessionRevoked) {
		t.Fatalf("the access token of a rotation abandoned past its completion horizon: %v, want ErrSessionRevoked", err)
	}
}

// TestCheckStanding_ARotationWithoutGraceLeavesNothingStanding: with the
// reuse grace disabled, every later presentation of a retired token is
// reuse, so a lineage whose successor's write failed holds no credential.
func TestCheckStanding_ARotationWithoutGraceLeavesNothingStanding(t *testing.T) {
	ctx := context.Background()
	f := newRotationFixture(t, errStoreUnreachable)
	f.svc.refreshReuseGrace = 0
	access := fixtureAccess(t, f)
	f.sessions.failCreateArmed.Store(true)
	if _, err := f.svc.Refresh(ctx, f.token, "ua", "ip"); err == nil {
		t.Fatal("the refresh whose successor write failed reported success")
	}
	if _, err := f.svc.CheckStanding(ctx, access); !errors.Is(err, ErrSessionRevoked) {
		t.Fatalf("a lineage mid-rotation with no reuse grace: %v, want ErrSessionRevoked", err)
	}
}

// TestCheckStanding_AnAccessTokenSurvivesARefreshOfItsSession: a completed
// rotation hands the lineage to its successor, and the access tokens minted
// before it keep standing on it.
func TestCheckStanding_AnAccessTokenSurvivesARefreshOfItsSession(t *testing.T) {
	ctx := context.Background()
	f := newRotationFixture(t, errStoreUnreachable)
	access := fixtureAccess(t, f)
	res, err := f.svc.Refresh(ctx, f.token, "ua", "ip")
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	f.clock.Advance(f.svc.completionWithin() + time.Second)
	if _, err := f.svc.CheckStanding(ctx, access); err != nil {
		t.Fatalf("an access token of a refreshed session: %v", err)
	}
	if got := presentedAccess(t, f.svc, res.AccessToken).SessionLineage; got != access.SessionLineage {
		t.Fatalf("the refresh minted a token naming lineage %q, want %q", got, access.SessionLineage)
	}
}
