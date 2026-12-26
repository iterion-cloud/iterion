package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/orgusage"
	"github.com/iterion-cloud/iterion/pkg/webhooks"
	"github.com/iterion-cloud/iterion/pkg/webhooks/gitlab"
	"github.com/iterion-cloud/iterion/pkg/webhooks/prforge"
)

// A webhook pinned to a forge (forge_base_url) answers only for that forge —
// the rule the pull request and comment lanes apply at their entry — on the
// issue lane of all three forges. An issue that lives on another host is
// refused there: nothing is remembered, launched or metered.
//
// Mutations: drop the refusal from handlePRForgeIssues → red on github and
// forgejo; drop it from handleGitLabIssueEvent → red on gitlab.
func TestIssueLabeled_APinnedWebhookAnswersOnlyForItsForge(t *testing.T) {
	const elsewhere = "https://other-forge.example"
	type world struct {
		s       *Server
		runs    *laneRuns
		counter *orgusage.MemoryCounter
		w       *httptest.ResponseRecorder
	}
	// labelEvent opens the issue and applies the trigger label, both from
	// the forge's own host, on a webhook pinned to pin.
	labelEvent := map[string]func(t *testing.T, pin string) world{
		"github": func(t *testing.T, pin string) world {
			s, runs, counter := newDirectLaneServer(t)
			cfg, pt := issueConfig(t, s)
			cfg.ForgeBaseURL = pin
			w := httptest.NewRecorder()
			s.handleGitHubWebhook(w, ghReq(ghCtx(cfg), ghLabeledIssue, prforge.EventHeaderIssues, pt))
			return world{s, runs, counter, w}
		},
		"gitlab": func(t *testing.T, pin string) world {
			s, runs, counter := newDirectLaneServer(t)
			cfg := glIssueConfig()
			cfg.ForgeBaseURL = pin
			w := httptest.NewRecorder()
			s.handleGitLabWebhook(w, glReq(gitlabCtx(cfg), glLabeledIssue, gitlab.EventHeaderIssue))
			return world{s, runs, counter, w}
		},
		"forgejo": func(t *testing.T, pin string) world {
			h := newFjIssues(t)
			h.cfg.ForgeBaseURL = pin
			h.opened()
			return world{h.s, h.runs, h.counter, h.change("implement")}
		},
	}
	for _, forge := range []struct{ name, host, webhookID string }{
		{"github", "https://github.com", "ghw"},
		{"gitlab", "https://gitlab.com", "w1"},
		{"forgejo", "https://forgejo.example", "fjw"},
	} {
		t.Run(forge.name, func(t *testing.T) {
			t.Run("pinned to its own forge, the label launches", func(t *testing.T) {
				got := labelEvent[forge.name](t, forge.host)
				wantLaunched(t, got.w, "a label from the pinned forge")
			})
			t.Run("an issue on another host is refused at the lane's entry", func(t *testing.T) {
				got := labelEvent[forge.name](t, elsewhere)
				resp := laneResp(t, got.w)
				if w := got.w; w.Code != http.StatusOK || resp["status"] != webhooks.StatusFiltered ||
					!strings.Contains(resp["reason"], "does not match the webhook's pinned forge") {
					t.Fatalf("code=%d body=%s, want 200 filtered naming the pinned forge", w.Code, w.Body.String())
				}
				if n, metered := got.runs.count(), monthlyRuns(t, got.counter); n != 0 || metered != 0 {
					t.Fatalf("launches = %d, monthly runs = %d, want 0 and 0", n, metered)
				}
				var refused bool
				rows, err := got.s.webhookDeliveries.ListByWebhook(context.Background(), "t1", forge.webhookID, 10)
				if err != nil {
					t.Fatal(err)
				}
				for _, row := range rows {
					if row.Status == webhooks.StatusFiltered && strings.Contains(row.Error, "pinned forge") {
						refused = true
					}
				}
				if !refused {
					t.Fatalf("no delivery row names the refusal (rows: %+v)", rows)
				}
				if forge.name == "forgejo" {
					// Nothing of a refused delivery reaches the label memory.
					key := webhooks.IssueLabelsKey("t1", "fjw", "acme/widgets", "issue:42")
					if _, err := got.s.webhookIssueLabels.Get(context.Background(), key); !errors.Is(err, webhooks.ErrNotFound) {
						t.Fatalf("the label memory after a refused delivery: %v, want ErrNotFound", err)
					}
				}
			})
		})
	}
}
