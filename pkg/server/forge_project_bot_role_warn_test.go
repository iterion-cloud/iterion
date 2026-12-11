package server

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/forge"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// The forge sweep names, in a WARN, a minted project bot holding a wider
// role than its repository's bots call for — here one recorded without a
// role (minted Maintainer) on a repository of reviewers — with the step
// that narrows it; once per replica, not on every tick.
func TestForgeSweep_WarnsOnceAboutAnOverPrivilegedProjectBot(t *testing.T) {
	gl := &projectBotGitLab{}
	srv := gl.server()
	defer srv.Close()
	s := newProjectBotTestServer(t)
	var buf bytes.Buffer
	s.logger = iterlog.New(iterlog.LevelWarn, &buf)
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
	tctx := store.WithTenant(context.Background(), "t1")
	ri, err := s.forgeIntegrations.GetByConnRepo(tctx, "t1", conn.ID, "group/api")
	if err != nil || ri.ProjectBot == nil {
		t.Fatalf("integration: %+v, %v", ri, err)
	}
	if ri.ProjectBot.AccessLevel != forge.ProjectBotAccessLevel {
		t.Fatalf("witness: the reviewers' bot was minted at %d, want Developer", ri.ProjectBot.AccessLevel)
	}

	// A narrow bot is not named.
	s.warnOverPrivilegedProjectBotsOnce(context.Background())
	if strings.Contains(buf.String(), "holds GitLab access level") {
		t.Fatalf("a Developer bot was named over-privileged: %s", buf.String())
	}
	s.projectBotRolesChecked.Store(false)

	ri.ProjectBot.AccessLevel = 0
	if err := s.forgeIntegrations.Update(tctx, ri); err != nil {
		t.Fatal(err)
	}
	s.warnOverPrivilegedProjectBotsOnce(context.Background())
	out := buf.String()
	if !strings.Contains(out, "@"+ri.ProjectBot.Login+" of group/api") || !strings.Contains(out, "holds GitLab access level 40, its bots call for 30") || !strings.Contains(out, "disable and re-enable") {
		t.Fatalf("the sweep did not name the over-privileged bot @%s with its fix: %q", ri.ProjectBot.Login, out)
	}
	buf.Reset()
	s.warnOverPrivilegedProjectBotsOnce(context.Background())
	if strings.Contains(buf.String(), "holds GitLab access level") {
		t.Fatalf("the warning repeated on a later sweep: %s", buf.String())
	}
}
