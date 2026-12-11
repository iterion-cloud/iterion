package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/forge"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/server/cloudpublisher"
	"github.com/iterion-cloud/iterion/pkg/webhooks/prforge"
)

// managedFreeNameShapes seeds three connections whose managed token carries
// no GitHub or GitLab prefix — a Forgejo PAT, a GitLab OAuth access token
// and a self-hosted GitLab PAT — and returns their managed secret ids with
// the value each holds.
func managedFreeNameShapes(t *testing.T, s *Server) map[string]string {
	t.Helper()
	seedForgeConnectionKind(t, s, "c-fj", forge.ProviderForgejo, forge.KindPAT, "", "sec-fj", "0f1e2d3c4b5a69788796a5b4c3d2e1f00f1e2d3c")
	seedForgeConnectionKind(t, s, "c-gloauth", forge.ProviderGitLab, forge.KindOAuthApp, "", "sec-gloauth", "a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f60718293a4b5c6d7e8f90")
	seedManagedConnection(t, s, "c-glself", forge.ProviderGitLab, "https://gitlab.corp.example", "stored-token", "sec-glself", "selfhostedunprefixedtoken")
	return map[string]string{
		"sec-fj":      "0f1e2d3c4b5a69788796a5b4c3d2e1f00f1e2d3c",
		"sec-gloauth": "a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f60718293a4b5c6d7e8f90",
		"sec-glself":  "selfhostedunprefixedtoken",
	}
}

// A connection's managed token resolved under a name that is no clone
// credential name is refused by provenance, whatever its value's shape
// (no prefix a value scan sees), whatever the lane, model-driven or not:
// under an admin binding's free name, and under its own stored name as a
// member's inline workflow declares it at team tier. Under forge_token the
// same records are served (the run's forge credential).
func TestRunForgeSecretsVetterRefusesAManagedTokenUnderAFreeName(t *testing.T) {
	s := newEgressServer(t)
	shapes := managedFreeNameShapes(t, s)
	for secretID, value := range shapes {
		for _, lane := range []string{"github", "gitlab", ""} {
			for _, sec := range []cloudpublisher.RunForgeSecret{
				{Name: "deploy_key", SecretID: secretID, Value: value, Scope: "binding"},
				{Name: "forge_forgejo_c-fj", SecretID: secretID, Value: value, Scope: "team"},
			} {
				for _, modelDriven := range []bool{false, true} {
					_, err := vetSecret(t, s, modelDriven, lane, sec)
					if !errors.Is(err, cloudpublisher.ErrRunForgeCredentialRefused) || !strings.Contains(err.Error(), "resolved under a name that is no clone credential name") {
						t.Fatalf("%s as %s (%s tier) on lane %q, model-driven %v: err = %v, want the typed refusal of a managed token under a free name",
							secretID, sec.Name, sec.Scope, lane, modelDriven, err)
					}
					if strings.Contains(err.Error(), value) {
						t.Fatalf("the refusal echoes the token: %v", err)
					}
				}
			}
		}
	}
	// Witnesses: the same managed records as the run's forge credential.
	for secretID, value := range shapes {
		if _, err := vetSecret(t, s, false, "gitlab", cloudpublisher.RunForgeSecret{Name: "forge_token", SecretID: secretID, Value: value, Scope: "binding"}); err != nil {
			t.Fatalf("witness: %s as forge_token on a GitLab lane: %v, want served", secretID, err)
		}
	}
}

// Collateral: a repository's minted project-bot token (managed by a
// repository integration, not the connection row) is still served as the
// clone credential and refused under a free name; iterion's own
// security-read map still reaches a run.
func TestRunForgeSecretsVetterServesAProjectBotTokenOnlyAsTheCloneCredential(t *testing.T) {
	s := newEgressServer(t)
	seedForgeConnectionKind(t, s, "c-gl", forge.ProviderGitLab, forge.KindOAuthApp, forge.BotIdentityProjectToken, "sec-conn", "conn-token")
	seedGenericSecret(t, s, "sec-pbot", "forge_gitlab_pbot", "projectbotunprefixed")
	if err := s.forgeIntegrations.Create(context.Background(), forge.RepoIntegration{
		ID: "i-pbot", TenantID: "t1", ConnectionID: "c-gl", RepoFullName: "acme/widgets",
		ManagedSecretID: "sec-pbot", CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	if warnings, err := vetSecret(t, s, true, "gitlab", cloudpublisher.RunForgeSecret{Name: "gitlab_token", SecretID: "sec-pbot", Value: "projectbotunprefixed", Scope: "binding"}); err != nil || len(warnings) != 0 {
		t.Fatalf("a project-bot token as gitlab_token: warnings %v, err %v; want served", warnings, err)
	}
	if _, err := vetSecret(t, s, false, "gitlab", cloudpublisher.RunForgeSecret{Name: "deploy_key", SecretID: "sec-pbot", Value: "projectbotunprefixed", Scope: "binding"}); !errors.Is(err, cloudpublisher.ErrRunForgeCredentialRefused) {
		t.Fatalf("a project-bot token as deploy_key: err = %v, want the typed refusal", err)
	}
	const mapValue = `{"acme":"ghs_minted"}`
	seedProvenancedSecret(t, s, "sec-map", forge.SecurityReadSecretName, mapValue, "forge-security-read", "")
	if warnings, err := vetSecret(t, s, false, "github", cloudpublisher.RunForgeSecret{Name: forge.SecurityReadSecretName, SecretID: "sec-map", Value: mapValue, Scope: "team"}); err != nil || len(warnings) != 0 {
		t.Fatalf("iterion's security-read map: warnings %v, err %v; want served", warnings, err)
	}
}

// A team admin cannot bind a connection's managed token to a bot under a
// free name, by create or by patch; the same record under forge_token, and
// a hand-entered secret under the free name, bind.
func TestBotBindingRefusesAManagedTokenUnderAFreeName(t *testing.T) {
	s := newEgressServer(t)
	managedFreeNameShapes(t, s)
	seedGenericSecret(t, s, "sec-own", "deploy_key_value", "an-unmanaged-value")
	ctx := superAdminCtx()
	for _, secretID := range []string{"sec-fj", "sec-gloauth", "sec-glself"} {
		w := httptest.NewRecorder()
		s.handleCreateBotBinding(w, bindReq(ctx, "POST", bindingsBase, `{"secret_id":"`+secretID+`","secret_name_for_workflow":"deploy_key"}`, "t1", "doki", ""))
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "bindable only under a clone credential name") {
			t.Fatalf("create %s as deploy_key: code=%d body=%s, want 400 naming the clone credential names", secretID, w.Code, w.Body.String())
		}
	}
	w := httptest.NewRecorder()
	s.handleCreateBotBinding(w, bindReq(ctx, "POST", bindingsBase, `{"secret_id":"sec-own","secret_name_for_workflow":"deploy_key"}`, "t1", "doki", ""))
	if w.Code != http.StatusCreated {
		t.Fatalf("witness: a hand-entered secret as deploy_key: code=%d body=%s, want 201", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	s.handleCreateBotBinding(w, bindReq(ctx, "POST", bindingsBase, `{"secret_id":"sec-fj","secret_name_for_workflow":"forge_token"}`, "t1", "doki", ""))
	if w.Code != http.StatusCreated {
		t.Fatalf("witness: a managed secret as forge_token: code=%d body=%s, want 201", w.Code, w.Body.String())
	}
	list, err := s.botBindings.ListByTenantBot(context.Background(), "t1", "doki")
	if err != nil {
		t.Fatal(err)
	}
	var forgeBinding string
	for _, b := range list {
		if b.SecretNameForWorkflow == "forge_token" {
			forgeBinding = b.ID
		}
	}
	w = httptest.NewRecorder()
	s.handleUpdateBotBinding(w, bindReq(ctx, "PATCH", bindingsBase+"/"+forgeBinding, `{"secret_name_for_workflow":"git_deploy"}`, "t1", "doki", forgeBinding))
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "bindable only under a clone credential name") {
		t.Fatalf("patch the managed binding to git_deploy: code=%d body=%s, want 400", w.Code, w.Body.String())
	}
}

// Through the real GitHub webhook lane and the real cloud publisher: a bot
// whose binding (stored before the write refusal existed) exposes a Forgejo
// connection's unprefixed managed token as deploy_key launches nothing; the
// same bot with deploy_key bound to a hand-entered secret launches.
func TestAWebhookLaunchRefusesAManagedTokenBoundUnderAFreeName(t *testing.T) {
	const bot = "secrets:\n  deploy_key:\n    as: file\n\n" + cloneProbeBot
	setup := func(t *testing.T, boundSecret string) (*Server, *clonePublisher) {
		s, pub := newCloneLaneServer(t)
		if err := os.WriteFile(filepath.Join(s.cfg.WorkDir, "bots", "review-pr.bot"), []byte(bot), 0o644); err != nil {
			t.Fatal(err)
		}
		manageCloneLaneSecret(t, s, forge.KindGitHubApp)
		seedForgeConnectionKind(t, s, "c-fj", forge.ProviderForgejo, forge.KindPAT, "", "sec-fj", "0f1e2d3c4b5a69788796a5b4c3d2e1f00f1e2d3c")
		seedGenericSecret(t, s, "sec-own", "deploy_key_value", "an-unmanaged-value")
		if err := s.botBindings.Create(context.Background(), secrets.BotSecretBinding{
			ID: "b-free", TenantID: "t1", BotID: "review-pr", SecretID: boundSecret,
			SecretNameForWorkflow: "deploy_key", CreatedAt: time.Now(),
		}); err != nil {
			t.Fatal(err)
		}
		return s, pub
	}
	t.Run("the managed token as deploy_key", func(t *testing.T) {
		s, pub := setup(t, "sec-fj")
		cfg, pt := ghConfig(t, s)
		w := httptest.NewRecorder()
		s.handleGitHubWebhook(w, ghReq(ghCtx(cfg), ghOpenPRCloning(t, "https://github.com/acme/widgets.git"), prforge.EventHeaderPullRequest, pt))
		if n := pub.count(); n != 0 {
			t.Fatalf("published %d run(s) carrying a managed token under a free name", n)
		}
		if got := lastDeliveryError(t, s, cfg); !strings.Contains(got, "resolved under a name that is no clone credential name") {
			t.Fatalf("delivery error = %q, want the free-name refusal", got)
		}
	})
	t.Run("witness: a hand-entered secret as deploy_key", func(t *testing.T) {
		s, pub := setup(t, "sec-own")
		cfg, pt := ghConfig(t, s)
		w := httptest.NewRecorder()
		s.handleGitHubWebhook(w, ghReq(ghCtx(cfg), ghOpenPRCloning(t, "https://github.com/acme/widgets.git"), prforge.EventHeaderPullRequest, pt))
		if n := pub.count(); n != 1 {
			t.Fatalf("published %d run(s), want 1 (delivery error=%q)", n, lastDeliveryError(t, s, cfg))
		}
	})
}
