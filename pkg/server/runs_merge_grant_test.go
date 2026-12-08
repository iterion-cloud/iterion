package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/SocialGouv/iterion/pkg/store"
)

// The operator's merge of a run whose pinned forge secret is a repository's
// project bot pushes into the target branch under the connection's admin
// grant: the bot is minted at Developer and cannot push to a protected
// target. The grant is opened for the connection's own origin only.
func TestForgeTokenForRun_AProjectBotRunMergesWithTheConnectionsGrant(t *testing.T) {
	gl := &projectBotGitLab{}
	srv := gl.server()
	defer srv.Close()
	s := newProjectBotTestServer(t)
	ctx := superAdminCtx()
	w := httptest.NewRecorder()
	s.handleAdminRegisterForgeOAuthApp(w, forgeReq(ctx, "POST", "/api/admin/forge/oauth-apps",
		`{"provider":"gitlab","forge_base_url":"`+srv.URL+`","client_id":"cid","client_secret":"csecret"}`, ""))
	if w.Code != http.StatusOK {
		t.Fatalf("register: %d %s", w.Code, w.Body.String())
	}
	conn := oauthConnectProjectBot(t, s, srv.URL)
	w = httptest.NewRecorder()
	s.handleEnableForgeRepoBots(w, forgeReq(ctx, "POST", "/api/teams/t1/forge/repo-bots",
		`{"connection_id":"`+conn.ID+`","repo":"group/api","bot_ids":["review-pr"]}`, "t1"))
	if w.Code != http.StatusOK {
		t.Fatalf("enable: %d %s", w.Code, w.Body.String())
	}
	ri, err := s.forgeIntegrations.GetByConnRepo(store.WithTenant(context.Background(), "t1"), "t1", conn.ID, "group/api")
	if err != nil {
		t.Fatal(err)
	}
	if ri.ProjectBot == nil || ri.ManagedSecretID == "" || ri.ManagedSecretID == conn.ManagedSecretID {
		t.Fatalf("witness: the integration carries no project bot secret of its own: %+v", ri)
	}
	pinned := map[string]string{"forge_token": ri.ManagedSecretID}

	tok, err := s.forgeTokenForRun(context.Background(), &store.Run{
		ID: "run-pb", TenantID: "t1", RepoURL: srv.URL + "/group/api.git", SecretOverrides: pinned,
	})
	if err != nil {
		t.Fatalf("forgeTokenForRun: %v", err)
	}
	if tok != pbGrant {
		t.Fatalf("the merge token is %q, want the connection's grant %q (the project bot is %q)", tok, pbGrant, pbMinted)
	}

	// Another origin than the connection's: nothing is opened.
	tok, err = s.forgeTokenForRun(context.Background(), &store.Run{
		ID: "run-pb-elsewhere", TenantID: "t1", RepoURL: "https://gitlab.attacker.example/group/api.git", SecretOverrides: pinned,
	})
	if tok != "" || err == nil || !strings.Contains(err.Error(), "refusing to open its forge token") {
		t.Fatalf("a RepoURL off the connection's base: tok=%q err=%v, want a refusal and no token", tok, err)
	}
}
