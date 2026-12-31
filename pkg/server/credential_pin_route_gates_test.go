package server

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/webhooks"
)

// The routes that re-aim a team token's channel — a webhook's update, a
// forge connection's hook-base pin — ask the derivation chokepoint the
// question the token's mint asked (auth.MintTeamToken): a personal access
// token pinned to the team re-aims nothing (403), and a live session still
// does. The personal access token here is pinned to team ta
// (patPinnedToTeamTA), so the refusal is the chokepoint's and not the team
// pin's.

// storedWebhook reads team ta's webhook webhookID as the store holds it.
func storedWebhook(t *testing.T, f *derivationFixture, webhookID string) webhooks.Config {
	t.Helper()
	cfg, err := f.s.webhookConfigs.Get(context.Background(), webhookID)
	if err != nil {
		t.Fatalf("read webhook %s: %v", webhookID, err)
	}
	return cfg
}

// TestWebhookUpdate_APersonalAccessTokenReAimsNoWebhook: the update of a
// webhook answers 403 to a personal access token pinned to the team, before
// its handler runs, whatever the body — a rename, a new forge host — and the
// stored config is untouched.
func TestWebhookUpdate_APersonalAccessTokenReAimsNoWebhook(t *testing.T) {
	f := teamTokenMintFixture(t)
	webhookID, _ := mintOneWebhookAndShare(t, f)
	before := storedWebhook(t, f, webhookID)
	patToken := patPinnedToTeamTA(t, f)

	for _, body := range []string{
		`{"name":"renamed-by-a-pat"}`,
		`{"forge_base_url":"https://forge.example"}`,
	} {
		code, _, resp := f.call(t, http.MethodPatch, "/api/teams/ta/webhooks/"+webhookID, patToken, body)
		if code != http.StatusForbidden {
			t.Fatalf("PATCH webhook %s with a personal access token: %d %s, want 403", body, code, resp)
		}
		if want := "cannot mint another credential"; !strings.Contains(resp, want) {
			t.Fatalf("PATCH webhook %s: the 403 does not carry the chokepoint's %q: %s", body, want, resp)
		}
	}
	after := storedWebhook(t, f, webhookID)
	if after.Name != before.Name || after.ForgeBaseURL != before.ForgeBaseURL {
		t.Fatalf("a personal access token's update changed the webhook: name %q→%q, forge_base_url %q→%q",
			before.Name, after.Name, before.ForgeBaseURL, after.ForgeBaseURL)
	}
}

// TestWebhookUpdate_ALiveSessionStillUpdates is the control on the same
// route: the gate refuses a credential kind, not the update.
func TestWebhookUpdate_ALiveSessionStillUpdates(t *testing.T) {
	f := teamTokenMintFixture(t)
	webhookID, _ := mintOneWebhookAndShare(t, f)
	code, _, resp := f.call(t, http.MethodPatch, "/api/teams/ta/webhooks/"+webhookID, f.user.AccessToken, `{"name":"renamed-by-a-session"}`)
	if code/100 != 2 {
		t.Fatalf("PATCH webhook with a live session: %d %s, want 2xx", code, resp)
	}
	if got := storedWebhook(t, f, webhookID).Name; got != "renamed-by-a-session" {
		t.Fatalf("the live session's update did not land: name %q", got)
	}
}

// TestWebhookUpdate_ARevokedSessionsAccessTokenUpdatesNothing: a sign-out
// everywhere ends the updates with the session (401), as it ends the mints.
func TestWebhookUpdate_ARevokedSessionsAccessTokenUpdatesNothing(t *testing.T) {
	f := teamTokenMintFixture(t)
	webhookID, _ := mintOneWebhookAndShare(t, f)
	if code, _, body := f.call(t, http.MethodPost, "/api/me/sessions/revoke-all", f.other.AccessToken, ""); code != http.StatusNoContent {
		t.Fatalf("sign out everywhere: %d %s", code, body)
	}
	f.s.authSvc.WaitRevocationPasses()
	code, _, resp := f.call(t, http.MethodPatch, "/api/teams/ta/webhooks/"+webhookID, f.user.AccessToken, `{"name":"renamed-after-revocation"}`)
	if code != http.StatusUnauthorized {
		t.Fatalf("PATCH webhook with a revoked session's access token: %d %s, want 401", code, resp)
	}
	if got := storedWebhook(t, f, webhookID).Name; got == "renamed-after-revocation" {
		t.Fatal("a revoked session's update landed")
	}
}

// storedConnectionBase reads the hook base connection connID of team ta pins.
func storedConnectionBase(t *testing.T, f *derivationFixture, connID string) string {
	t.Helper()
	conn, err := f.s.forgeConnections.Get(context.Background(), "ta", connID)
	if err != nil {
		t.Fatalf("read connection %s: %v", connID, err)
	}
	return conn.WebhookBaseURL
}

// TestForgeConnectionHookBasePin_APersonalAccessTokenPinsNone: pinning a
// connection's hook base re-aims every hook secret of the connection at the
// next reconcile, which a personal access token may run — so the pin itself
// answers 403 to a personal access token, and the base stays where it was.
func TestForgeConnectionHookBasePin_APersonalAccessTokenPinsNone(t *testing.T) {
	f, _, glURL := forgeMintFixture(t)
	connID := connectForge(t, f, f.user.AccessToken, glURL)
	patToken := patPinnedToTeamTA(t, f)

	code, _, resp := f.call(t, http.MethodPatch, "/api/teams/ta/forge/connections/"+connID, patToken, `{"webhook_base_url":"https://hooks.example"}`)
	if code != http.StatusForbidden {
		t.Fatalf("pin a hook base with a personal access token: %d %s, want 403", code, resp)
	}
	if want := "cannot mint another credential"; !strings.Contains(resp, want) {
		t.Fatalf("the 403 does not carry the chokepoint's %q: %s", want, resp)
	}
	if got := storedConnectionBase(t, f, connID); got != "" {
		t.Fatalf("a personal access token pinned the hook base %q", got)
	}
}

// TestForgeConnectionHookBasePin_ALiveSessionPinsAndATokenClears is the
// control on the same route: a live session pins, and clearing the pin —
// which hands the hooks back to the deployment's own public URL — stays
// open to a personal access token.
func TestForgeConnectionHookBasePin_ALiveSessionPinsAndATokenClears(t *testing.T) {
	f, _, glURL := forgeMintFixture(t)
	connID := connectForge(t, f, f.user.AccessToken, glURL)
	patToken := patPinnedToTeamTA(t, f)

	code, _, resp := f.call(t, http.MethodPatch, "/api/teams/ta/forge/connections/"+connID, f.user.AccessToken, `{"webhook_base_url":"https://hooks.example"}`)
	if code != http.StatusOK {
		t.Fatalf("pin a hook base with a live session: %d %s, want 200", code, resp)
	}
	if got := storedConnectionBase(t, f, connID); got != "https://hooks.example" {
		t.Fatalf("the live session's pin did not land: %q", got)
	}
	code, _, resp = f.call(t, http.MethodPatch, "/api/teams/ta/forge/connections/"+connID, patToken, `{"webhook_base_url":""}`)
	if code != http.StatusOK {
		t.Fatalf("clear the pin with a personal access token: %d %s, want 200", code, resp)
	}
	if got := storedConnectionBase(t, f, connID); got != "" {
		t.Fatalf("the personal access token's clear did not land: %q", got)
	}
}
