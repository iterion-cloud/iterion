package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/pat"
)

// The platform ceiling (ITERION_PAT_MAX_TTL) binds a personal access token at
// every use, against its created_at — not only at mint. Each test below
// drives one reader of the shared predicate (pat.Token.Usable /
// EffectiveExpiry) through the server, so a reader that stops passing the
// ceiling is caught by its own test.

const patTestCeiling = 24 * time.Hour

// mintAgedPAT mints a token through the real route, then rewrites its row as
// a token minted at createdAt with no expiry of its own — the shape of a row
// minted before the ceiling existed. It answers the plaintext and the id.
func mintAgedPAT(t *testing.T, p *patE2E, name string, createdAt time.Time) (string, string) {
	t.Helper()
	status, body := p.call(t, http.MethodPost, "/api/me/tokens", p.jwt, `{"name":"`+name+`","team_id":"t1"}`)
	if status != http.StatusCreated {
		t.Fatalf("mint status = %d body=%s", status, body)
	}
	var minted struct {
		PAT   pat.Token `json:"pat"`
		Token string    `json:"token"`
	}
	if err := json.Unmarshal(body, &minted); err != nil {
		t.Fatalf("decode mint: %v (%s)", err, body)
	}
	ctx := context.Background()
	row, err := p.s.pats.Get(ctx, minted.PAT.ID)
	if err != nil {
		t.Fatalf("read minted row: %v", err)
	}
	row.CreatedAt = createdAt
	row.ExpiresAt = nil
	if err := p.s.pats.Create(ctx, row); err != nil { // the memory store upserts by id
		t.Fatalf("rewrite row: %v", err)
	}
	return minted.Token, minted.PAT.ID
}

func newCeilingPATE2E(t *testing.T) *patE2E {
	t.Helper()
	p := newPATE2E(t)
	p.s.cfg.PATMaxTTL = patTestCeiling
	return p
}

func TestPATCeilingRefusesAnOldTokenOnAnOrdinaryRoute(t *testing.T) {
	p := newCeilingPATE2E(t)
	token, _ := mintAgedPAT(t, p, "old", time.Now().UTC().Add(-patTestCeiling-time.Hour))
	// GET /api/auth/me sits behind requireAuth alone: no derivation gate, so
	// only the bearer resolution (identityFromPAT) judges the token.
	status, body := p.call(t, http.MethodGet, "/api/auth/me", token, "")
	if status != http.StatusUnauthorized {
		t.Fatalf("GET /api/auth/me with a token older than the ceiling = %d, want 401; body=%s", status, body)
	}
}

func TestPATCeilingAcceptsAYoungTokenOnAnOrdinaryRoute(t *testing.T) {
	p := newCeilingPATE2E(t)
	token, _ := mintAgedPAT(t, p, "young", time.Now().UTC().Add(-patTestCeiling+time.Hour))
	status, body := p.call(t, http.MethodGet, "/api/auth/me", token, "")
	if status != http.StatusOK {
		t.Fatalf("GET /api/auth/me with a token younger than the ceiling = %d, want 200; body=%s", status, body)
	}
}

func TestPATCeilingRefusesATokenWithNoCreationInstant(t *testing.T) {
	p := newCeilingPATE2E(t)
	token, _ := mintAgedPAT(t, p, "undated", time.Time{})
	status, body := p.call(t, http.MethodGet, "/api/auth/me", token, "")
	if status != http.StatusUnauthorized {
		t.Fatalf("GET /api/auth/me with a token with no created_at = %d, want 401; body=%s", status, body)
	}
}

// The chokepoint's reader (auth.PATState, wired by wirePATState) is asked by
// every derivation and by an open WebSocket, which asks with the expiry left
// out (auth.StandingOfOpenSocket): the row's age must refuse there too.
func TestPATCeilingRefusesAnOldTokenThroughTheStandingReader(t *testing.T) {
	p := newCeilingPATE2E(t)
	_, oldID := mintAgedPAT(t, p, "old", time.Now().UTC().Add(-patTestCeiling-time.Hour))
	_, youngID := mintAgedPAT(t, p, "young", time.Now().UTC().Add(-patTestCeiling+time.Hour))
	ctx := context.Background()
	socket := func(id string) auth.Identity {
		return auth.StandingOfOpenSocket(auth.Identity{
			UserID: "u1", TeamID: "t1", TeamPin: "t1", Credential: auth.CredentialPAT, CredentialID: id,
		})
	}
	if _, err := p.s.authSvc.CheckStanding(ctx, socket(youngID)); err != nil {
		t.Fatalf("standing of a young token: %v, want it to stand", err)
	}
	_, err := p.s.authSvc.CheckStanding(ctx, socket(oldID))
	if !errors.Is(err, auth.ErrTokenRevoked) {
		t.Fatalf("standing of a token older than the ceiling: err = %v, want ErrTokenRevoked", err)
	}
}

// The identity a token resolves to carries its effective expiry, so the
// credentials it derives (a WS ticket, an emailed invitation) expire no later.
func TestPATCeilingBoundsTheIdentityExpiry(t *testing.T) {
	p := newCeilingPATE2E(t)
	created := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	token, _ := mintAgedPAT(t, p, "derives", created)
	id, err := p.s.identityFromPAT(context.Background(), token)
	if err != nil {
		t.Fatalf("identityFromPAT: %v", err)
	}
	if want := created.Add(patTestCeiling); !id.ExpiresAt.Equal(want) {
		t.Fatalf("identity ExpiresAt = %v, want created_at + ceiling = %v", id.ExpiresAt, want)
	}
}

// The management view shows the instant the token stops authenticating.
func TestPATCeilingListShowsTheEffectiveExpiry(t *testing.T) {
	p := newCeilingPATE2E(t)
	created := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	_, id := mintAgedPAT(t, p, "listed", created)
	status, body := p.call(t, http.MethodGet, "/api/me/tokens", p.jwt, "")
	if status != http.StatusOK {
		t.Fatalf("GET /api/me/tokens = %d body=%s", status, body)
	}
	var list struct {
		Tokens []pat.Token `json:"tokens"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		t.Fatalf("decode list: %v (%s)", err, body)
	}
	for _, tk := range list.Tokens {
		if tk.ID != id {
			continue
		}
		want := created.Add(patTestCeiling)
		if tk.ExpiresAt == nil || !tk.ExpiresAt.Equal(want) {
			t.Fatalf("listed expires_at = %v, want the effective expiry %v", tk.ExpiresAt, want)
		}
		return
	}
	t.Fatalf("token %s not listed: %s", id, body)
}

// A regenerate keeps the replaced token's effective expiry: the replacement
// lives no longer than the ceiling let the original live.
func TestPATCeilingRegenerateKeepsTheEffectiveExpiry(t *testing.T) {
	p := newCeilingPATE2E(t)
	created := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	_, id := mintAgedPAT(t, p, "regen", created)
	status, body := p.call(t, http.MethodPost, "/api/me/tokens/"+id+"/regenerate", p.jwt, "")
	if status != http.StatusCreated {
		t.Fatalf("regenerate = %d body=%s", status, body)
	}
	var out struct {
		PAT pat.Token `json:"pat"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode regenerate: %v (%s)", err, body)
	}
	if want := created.Add(patTestCeiling); out.PAT.ExpiresAt == nil || !out.PAT.ExpiresAt.Equal(want) {
		t.Fatalf("replacement expires_at = %v, want the replaced token's effective expiry %v", out.PAT.ExpiresAt, want)
	}
}

// A token past the ceiling is expired for a regenerate too: its replacement
// would keep an expiry already past.
func TestPATCeilingRegenerateRefusesATokenPastTheCeiling(t *testing.T) {
	p := newCeilingPATE2E(t)
	_, id := mintAgedPAT(t, p, "regen-old", time.Now().UTC().Add(-patTestCeiling-time.Hour))
	status, body := p.call(t, http.MethodPost, "/api/me/tokens/"+id+"/regenerate", p.jwt, "")
	if status != http.StatusConflict || !strings.Contains(string(body), "pat_expired") {
		t.Fatalf("regenerate of a token past the ceiling = %d body=%s, want 409 pat_expired", status, body)
	}
}

// A server built with PATs and no PATMaxTTL (a caller other than the server
// binary, which never read ITERION_PAT_MAX_TTL) still runs under the default
// ceiling, at use and at mint.
func TestPATServerWithoutACeilingAppliesTheDefault(t *testing.T) {
	p := newPATE2E(t)
	if p.s.cfg.PATMaxTTL != 0 {
		t.Fatalf("fixture PATMaxTTL = %s, want it unset", p.s.cfg.PATMaxTTL)
	}
	old, _ := mintAgedPAT(t, p, "old", time.Now().UTC().Add(-pat.DefaultMaxTTL-time.Hour))
	if status, body := p.call(t, http.MethodGet, "/api/auth/me", old, ""); status != http.StatusUnauthorized {
		t.Fatalf("GET /api/auth/me with a token older than the default ceiling = %d, want 401; body=%s", status, body)
	}
	status, body := p.call(t, http.MethodPost, "/api/me/tokens", p.jwt, `{"name":"fresh","team_id":"t1"}`)
	if status != http.StatusCreated {
		t.Fatalf("mint status = %d body=%s", status, body)
	}
	var minted struct {
		PAT pat.Token `json:"pat"`
	}
	if err := json.Unmarshal(body, &minted); err != nil {
		t.Fatalf("decode mint: %v (%s)", err, body)
	}
	// The stored row, not the view: the view shows the effective expiry,
	// which the use-time ceiling fills in even when the mint clamp did not.
	row, err := p.s.pats.Get(context.Background(), minted.PAT.ID)
	if err != nil {
		t.Fatalf("read minted row: %v", err)
	}
	if row.ExpiresAt == nil {
		t.Fatalf("a token minted with no expiry under the default ceiling is stored with none, want it clamped to %s", pat.DefaultMaxTTL)
	}
	if got := time.Until(*row.ExpiresAt); got > pat.DefaultMaxTTL || got < pat.DefaultMaxTTL-time.Hour {
		t.Fatalf("stored expires_at is %s from now, want the default ceiling %s", got, pat.DefaultMaxTTL)
	}
}

// ITERION_PAT_MAX_TTL=none, read as the server binary reads it, lifts the
// ceiling end to end: an old token with no expiry of its own authenticates,
// and a mint with no expiry carries none.
func TestPATNoneLiftsTheCeilingEndToEnd(t *testing.T) {
	p := newPATE2E(t)
	maxTTL, err := pat.MaxTTLFromEnv(func(k string) string {
		if k == pat.MaxTTLEnv {
			return pat.MaxTTLNone
		}
		return ""
	})
	if err != nil {
		t.Fatalf("MaxTTLFromEnv(none): %v", err)
	}
	p.s.cfg.PATMaxTTL = maxTTL
	old, _ := mintAgedPAT(t, p, "old", time.Now().UTC().Add(-pat.DefaultMaxTTL-time.Hour))
	if status, body := p.call(t, http.MethodGet, "/api/auth/me", old, ""); status != http.StatusOK {
		t.Fatalf("GET /api/auth/me with an old token under %s=none = %d, want 200; body=%s", pat.MaxTTLEnv, status, body)
	}
	status, body := p.call(t, http.MethodPost, "/api/me/tokens", p.jwt, `{"name":"forever","team_id":"t1"}`)
	if status != http.StatusCreated {
		t.Fatalf("mint status = %d body=%s", status, body)
	}
	var minted struct {
		PAT pat.Token `json:"pat"`
	}
	if err := json.Unmarshal(body, &minted); err != nil {
		t.Fatalf("decode mint: %v (%s)", err, body)
	}
	row, err := p.s.pats.Get(context.Background(), minted.PAT.ID)
	if err != nil {
		t.Fatalf("read minted row: %v", err)
	}
	if row.ExpiresAt != nil || minted.PAT.ExpiresAt != nil {
		t.Fatalf("a token minted with no expiry under %s=none expires at %v (view %v), want none", pat.MaxTTLEnv, row.ExpiresAt, minted.PAT.ExpiresAt)
	}
}
