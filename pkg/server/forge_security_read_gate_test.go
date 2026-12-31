package server

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/forge"
)

// Switching security-read on for a GitHub-App connection mints an org-wide
// security-read installation token into the team's dependabot_tokens map,
// which every lane of the team that declares the secret then presents. So
// the switch asks the derivation chokepoint what a team token's mint asks
// (auth.MintTeamToken): a personal access token pinned to the team switches
// nothing on (403), the access token of a revoked session nothing (401), a
// live session does. Switching it off withdraws the token and stays open.

// securityReadGateFixture is the forge derivation fixture holding a
// GitHub-App connection of team ta, its security-read mint stubbed and
// counted.
func securityReadGateFixture(t *testing.T) (*derivationFixture, string, *atomic.Int32) {
	t.Helper()
	f, _, _ := forgeMintFixture(t)
	const connID = "c-app-ta"
	if err := f.s.forgeConnections.Create(context.Background(), forge.Connection{
		ID: connID, TenantID: "ta", Provider: forge.ProviderGitHub, Kind: forge.KindGitHubApp,
		Status: forge.StatusActive, AccountLogin: "iterion-forge-x[bot]",
		InstallationAccount: "SocialGouv", InstallationID: 42,
	}); err != nil {
		t.Fatalf("seed the App connection: %v", err)
	}
	minted := &atomic.Int32{}
	f.s.forgeSecurityMint = func(context.Context, forge.Connection) (string, time.Time, error) {
		minted.Add(1)
		return "ghs_minted_security_read", time.Time{}, nil
	}
	return f, connID, minted
}

// storedSecurityRead reads connection connID's security-read flag.
func storedSecurityRead(t *testing.T, f *derivationFixture, connID string) bool {
	t.Helper()
	conn, err := f.s.forgeConnections.Get(context.Background(), "ta", connID)
	if err != nil {
		t.Fatalf("read connection %s: %v", connID, err)
	}
	return conn.SecurityReadEnabled
}

func TestForgeConnectionSecurityRead_APersonalAccessTokenSwitchesNothingOn(t *testing.T) {
	f, connID, minted := securityReadGateFixture(t)
	patToken := patPinnedToTeamTA(t, f)

	code, _, resp := f.call(t, http.MethodPatch, "/api/teams/ta/forge/connections/"+connID, patToken, `{"security_read_enabled":true}`)
	if code != http.StatusForbidden {
		t.Fatalf("switch security-read on with a personal access token: %d %s, want 403", code, resp)
	}
	if !strings.Contains(resp, chokepointRefusal) {
		t.Fatalf("the 403 does not carry the chokepoint's %q: %s", chokepointRefusal, resp)
	}
	if n := minted.Load(); n != 0 {
		t.Fatalf("a personal access token minted %d security-read token(s)", n)
	}
	if storedSecurityRead(t, f, connID) {
		t.Fatal("a personal access token switched security-read on")
	}
}

func TestForgeConnectionSecurityRead_ARevokedSessionsAccessTokenSwitchesNothingOn(t *testing.T) {
	f, connID, minted := securityReadGateFixture(t)
	if code, _, body := f.call(t, http.MethodPost, "/api/me/sessions/revoke-all", f.other.AccessToken, ""); code != http.StatusNoContent {
		t.Fatalf("sign out everywhere: %d %s", code, body)
	}
	f.s.authSvc.WaitRevocationPasses()
	code, _, resp := f.call(t, http.MethodPatch, "/api/teams/ta/forge/connections/"+connID, f.user.AccessToken, `{"security_read_enabled":true}`)
	if code != http.StatusUnauthorized {
		t.Fatalf("switch security-read on with a revoked session's access token: %d %s, want 401", code, resp)
	}
	if n := minted.Load(); n != 0 || storedSecurityRead(t, f, connID) {
		t.Fatalf("a revoked session's switch landed (mints %d)", n)
	}
}

// The control on the same route: a live session switches security-read on,
// and switching it off — a withdrawal — stays open to a personal access
// token.
func TestForgeConnectionSecurityRead_ALiveSessionSwitchesOnAndATokenOff(t *testing.T) {
	f, connID, minted := securityReadGateFixture(t)
	patToken := patPinnedToTeamTA(t, f)

	code, _, resp := f.call(t, http.MethodPatch, "/api/teams/ta/forge/connections/"+connID, f.user.AccessToken, `{"security_read_enabled":true}`)
	if code != http.StatusOK {
		t.Fatalf("switch security-read on with a live session: %d %s, want 200", code, resp)
	}
	if n := minted.Load(); n != 1 || !storedSecurityRead(t, f, connID) {
		t.Fatalf("the live session's switch did not land (mints %d)", n)
	}
	code, _, resp = f.call(t, http.MethodPatch, "/api/teams/ta/forge/connections/"+connID, patToken, `{"security_read_enabled":false}`)
	if code != http.StatusOK {
		t.Fatalf("switch security-read off with a personal access token: %d %s, want 200", code, resp)
	}
	if storedSecurityRead(t, f, connID) {
		t.Fatal("the personal access token's switch-off did not land")
	}
}

// storedConnectionPayload reads the sealed token connection connID holds.
func storedConnectionPayload(t *testing.T, f *derivationFixture, connID string) string {
	t.Helper()
	conn, err := f.s.forgeConnections.Get(context.Background(), "ta", connID)
	if err != nil {
		t.Fatalf("read connection %s: %v", connID, err)
	}
	return string(conn.SealedPayload)
}

// Replacing a pat connection's token changes what every lane on the
// connection presents: a personal access token replaces nothing (403) and
// the sealed token stays; a live session replaces it.
func TestForgeConnectionTokenReplacement_APersonalAccessTokenReplacesNothing(t *testing.T) {
	f, _, glURL := forgeMintFixture(t)
	connID := connectForge(t, f, f.user.AccessToken, glURL)
	patToken := patPinnedToTeamTA(t, f)
	before := storedConnectionPayload(t, f, connID)

	code, _, resp := f.call(t, http.MethodPatch, "/api/teams/ta/forge/connections/"+connID, patToken, `{"pat":"glpat-replacement"}`)
	if code != http.StatusForbidden {
		t.Fatalf("replace the connection's token with a personal access token: %d %s, want 403", code, resp)
	}
	if !strings.Contains(resp, chokepointRefusal) {
		t.Fatalf("the 403 does not carry the chokepoint's %q: %s", chokepointRefusal, resp)
	}
	if storedConnectionPayload(t, f, connID) != before {
		t.Fatal("a personal access token replaced the connection's token")
	}

	code, _, resp = f.call(t, http.MethodPatch, "/api/teams/ta/forge/connections/"+connID, f.user.AccessToken, `{"pat":"glpat-replacement"}`)
	if code != http.StatusOK {
		t.Fatalf("replace the connection's token with a live session: %d %s, want 200", code, resp)
	}
	if storedConnectionPayload(t, f, connID) == before {
		t.Fatal("the live session's replacement did not land")
	}
}
