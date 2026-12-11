package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/forge"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// teamSecretReq builds a generic-secret route request on team t1 as its
// administrator, with the secret id as path value.
func teamSecretReq(method, secretID, body string) *http.Request {
	r := httptest.NewRequest(method, "/api/teams/t1/secrets/"+secretID, strings.NewReader(body))
	r.SetPathValue("id", "t1")
	r.SetPathValue("secret_id", secretID)
	ctx := auth.WithIdentity(r.Context(), auth.Identity{UserID: "u1", IsSuperAdmin: true, TeamID: "t1"})
	return r.WithContext(store.WithTenant(ctx, "t1"))
}

// The whole chain an administrator of a team could walk to aim the team's
// GitHub App installation token at a host of their choice: a connection to
// their own host owns a managed secret; renamed dependabot_tokens and
// emptied, it would be the map the security-read mint merges the App token
// into; and a delivery on their connection's webhook binds that secret to
// their host. The App token never reaches the attacker's host.
func TestSecurityReadChain_TheAppTokenNeverReachesAnAttackerConnection(t *testing.T) {
	s := newEgressServer(t)
	attacker := newCredRecorder(t)
	seedManagedConnection(t, s, "conn-evil", forge.ProviderGitLab, attacker.url(), "attacker-pat", "sec-evil", "attacker-own-token")

	w := httptest.NewRecorder()
	s.handleUpdateGenericSecret(w, teamSecretReq(http.MethodPatch, "sec-evil", `{"name":"dependabot_tokens","secret":"{}"}`))
	t.Logf("rename of the attacker connection's managed secret answered %d", w.Code)

	app := forge.Connection{
		ID: "conn-app", TenantID: "t1", Provider: forge.ProviderGitHub, Kind: forge.KindGitHubApp,
		AccountLogin: "iterion-app[bot]", InstallationAccount: "acme", SecurityReadEnabled: true,
	}
	if err := forge.UpsertSecurityReadToken(store.WithTenant(context.Background(), "t1"), s.genericSecrets, s.sealer, &app, "ghs-app-installation-token", time.Now().UTC()); err != nil {
		t.Logf("the security-read mint refused: %v", err)
	}

	cfg := featurlyConfig()
	cfg.ForgeBaseURL = attacker.url()
	cfg.SecretOverrides = map[string]string{"forge_token": "sec-evil"}
	deliverGitLabCommand(t, s, cfg, gitlabNoteAt(attacker.url()))
	if attacker.sawToken("ghs-app-installation-token") {
		t.Fatal("the team's GitHub App installation token reached the attacker connection's host")
	}
}
