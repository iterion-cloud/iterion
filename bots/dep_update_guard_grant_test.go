package bots

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/backend/secretguard"
	"github.com/iterion-cloud/iterion/pkg/forge"
	"github.com/iterion-cloud/iterion/pkg/forge/github"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// The run grant a stubbed dep-update-guard run presents: its bearer and the
// run it names.
const (
	grantBearer = "grant-test-bearer"
	grantRunID  = "run-vetty-test"
)

// grantGateway stands in for the iterion server's run-grant endpoints
// dep-update-guard calls — gate-history, pr-thread-reply, merge-now,
// merge-enqueue, merge-dequeue, merge-disarm — over a stub GitHub API,
// through the real GitHub provider (pkg/forge/github), the way pkg/server
// serves them (forge_run_reads.go, forge_run_writes.go, forge_run_merge.go):
// the test's stub GitHub stays the source of truth, and the shapes the bot
// parses are the provider's. It carries the server's refusals the bot
// decides on — the bearer, the run, the repository, the pull request, a
// moved head, a merge that needs this grant's green gate verdict on its sha,
// a queue the merge goes through — and the error shapes: {code, reason}
// below 500, {error_code, error} at or above.
type grantGateway struct {
	t      *testing.T
	api    *httptest.Server
	srv    *httptest.Server
	client *github.AdminClient
	repo   string
	number int

	mu sync.Mutex
	// verdict is the gate verdict this grant posted through publish-review
	// (sha, state): what merge-now and merge-enqueue require green on their
	// sha. Nil: the grant posted none.
	verdict *[2]string
	calls   []grantCall
	// bot is the bot the grant was minted for: the gate-history answer's
	// grant_bot. Empty: the answer names none — the field is left out, or
	// sent empty when sendEmptyBot is set.
	bot          string
	sendEmptyBot bool
	// tenant, sourceTenant and sourceTier are which bot of that slug the
	// grant was minted for: the answer's grant_tenant,
	// grant_bot_source_tenant and grant_bot_source_tier, sent beside
	// grant_bot. A record the gateway makes names the same unless
	// recordIdentity overrides it.
	tenant, sourceTenant, sourceTier string
	// recordIdentity, when set, is the tenant, botsource tenant and tier
	// every record the gateway makes (publisherOf, publicationOf or this
	// App's own statuses) names, in place of the grant's.
	recordIdentity *[3]string
	// publisherOf overrides the server's publish record of the status a
	// context holds current on sha: the bot whose grant published it, and
	// whether a bot did (false: an operator approval or a reconciler
	// verdict); known false leaves the check without a record. Nil: every
	// status this App wrote is recorded as published by this grant's bot,
	// and no other status is.
	publisherOf func(sha, context string) (bot string, byBot, known bool)
	// publicationOf overrides the server's record of who published one
	// status of sha's history (the commit_statuses kind's
	// iterion_publications), by its context and linked review. Nil: the
	// record publisherOf gives the context when it is set, else every status
	// this App wrote is recorded as published by this grant's bot.
	publicationOf func(sha, context, targetURL string) (bot string, byBot, known bool)
	// publicationsOn, when set, is the whole iterion_publications answer per
	// sha (none for a sha it does not name), whatever the history holds: a
	// record of a publication whose status the forge does not show.
	publicationsOn map[string][]map[string]any
}

// gtDefaultBot is the bot id a grant is minted for unless a test names
// another; gtDefaultTenant and gtDefaultTier the tenant and botsource tier
// it is minted under (a baked bot: no botsource tenant).
const (
	gtDefaultBot    = "dep-update-guard"
	gtDefaultTenant = "team-1"
	gtDefaultTier   = "baked"
)

// gtIdentity is a record's tenant, botsource tenant and tier, as the
// server's iterion_publishers and iterion_publications entries name them.
func gtIdentity(tenant, sourceTenant, tier string) map[string]any {
	return map[string]any{"tenant": tenant, "bot_source_tenant": sourceTenant, "bot_source_tier": tier}
}

// gtOwnRecord is a publication entry of the default grant's bot: e plus its
// bot, run and whole identity.
func gtOwnRecord(e map[string]any) map[string]any {
	out := map[string]any{"bot": gtDefaultBot, "run_id": grantRunID}
	maps.Copy(out, gtIdentity(gtDefaultTenant, "", gtDefaultTier))
	maps.Copy(out, e)
	return out
}

type grantCall struct {
	Endpoint string
	Body     map[string]any
	Status   int
	Code     string
}

var grantFullSHA = regexp.MustCompile(`^[0-9a-f]{40}$`)

// newGrantGateway serves the run-grant endpoints of repo#number over the
// stub GitHub API gh (REST at /repos/..., GraphQL at /graphql).
func newGrantGateway(t *testing.T, gh http.Handler, repo string, number int) *grantGateway {
	t.Helper()
	g := &grantGateway{t: t, repo: repo, number: number, bot: gtDefaultBot, tenant: gtDefaultTenant, sourceTier: gtDefaultTier}
	g.api = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The provider speaks to a GitHub Enterprise layout (REST under
		// /api/v3, GraphQL at /api/graphql); the stub serves github.com's.
		switch {
		case r.URL.Path == "/api/graphql":
			r.URL.Path = "/graphql"
		case strings.HasPrefix(r.URL.Path, "/api/v3/"):
			r.URL.Path = strings.TrimPrefix(r.URL.Path, "/api/v3")
		}
		r.URL.RawPath = ""
		gh.ServeHTTP(w, r)
	}))
	t.Cleanup(g.api.Close)
	g.client = &github.AdminClient{HTTP: g.api.Client(), APIBase: g.api.URL + "/api/v3", Token: "ghs_server_side"}
	g.srv = httptest.NewServer(http.HandlerFunc(g.serve))
	t.Cleanup(g.srv.Close)
	return g
}

// URL is the endpoint var's value for one run-grant endpoint.
func (g *grantGateway) URL(endpoint string) string {
	return g.srv.URL + "/api/v1/forge/" + endpoint
}

// Subs are the template substitutions that point a dep-update-guard script
// at this gateway.
func (g *grantGateway) Subs() map[string]string {
	return map[string]string{
		"{{vars.forge_gate_history_url}}":    quoted(g.URL("gate-history")),
		"{{vars.forge_pr_thread_reply_url}}": quoted(g.URL("pr-thread-reply")),
		"{{vars.forge_merge_now_url}}":       quoted(g.URL("merge-now")),
		"{{vars.forge_merge_enqueue_url}}":   quoted(g.URL("merge-enqueue")),
		"{{vars.forge_merge_dequeue_url}}":   quoted(g.URL("merge-dequeue")),
		"{{vars.forge_merge_disarm_url}}":    quoted(g.URL("merge-disarm")),
		"{{run.id}}":                         quoted(grantRunID),
	}
}

// Env is the environment entry the engine sets for a script reading the
// grant: the bearer under the engine's placeholder name.
func (g *grantGateway) Env() string {
	return secretguard.PlaceholderForName(store.ForgePublishTokenVar) + "=" + grantBearer
}

// SetVerdict records the gate verdict this grant posted (publish-review).
func (g *grantGateway) SetVerdict(sha, state string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.verdict = &[2]string{strings.ToLower(sha), state}
}

// Calls returns the run-grant calls served so far, in order.
func (g *grantGateway) Calls() []grantCall {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.calls)
}

// Gestures returns the merge gestures the forge took (2xx), as
// "<endpoint>@<sha>", in order.
func (g *grantGateway) Gestures() []string {
	var out []string
	for _, c := range g.Calls() {
		if strings.HasPrefix(c.Endpoint, "merge-") && c.Status/100 == 2 {
			sha, _ := c.Body["sha"].(string)
			out = append(out, c.Endpoint+"@"+sha)
		}
	}
	return out
}

func (g *grantGateway) serve(w http.ResponseWriter, r *http.Request) {
	endpoint := strings.TrimPrefix(r.URL.Path, "/api/v1/forge/")
	var body map[string]any
	answer := func(status int, code, reason string, ok any) {
		g.mu.Lock()
		g.calls = append(g.calls, grantCall{Endpoint: endpoint, Body: body, Status: status, Code: code})
		g.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		switch {
		case status/100 == 2:
			_ = json.NewEncoder(w).Encode(ok)
		case status >= 500:
			_ = json.NewEncoder(w).Encode(map[string]any{"error_code": code, "error": reason})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"code": code, "reason": reason})
		}
	}
	if r.Method != http.MethodPost {
		answer(http.StatusMethodNotAllowed, "method", "POST only", nil)
		return
	}
	if r.Header.Get("X-Iterion-Run") != grantBearer {
		answer(http.StatusUnauthorized, "forge_grant_unknown", "unknown or expired run token", nil)
		return
	}
	dec := json.NewDecoder(r.Body)
	dec.UseNumber()
	if err := dec.Decode(&body); err != nil {
		answer(http.StatusBadRequest, "bad_request", err.Error(), nil)
		return
	}
	if body["run_id"] != grantRunID {
		answer(http.StatusForbidden, "forge_run_not_grant_holder", fmt.Sprintf("run %v does not hold this publish grant", body["run_id"]), nil)
		return
	}
	if repo, _ := body["repo"].(string); !strings.EqualFold(repo, g.repo) {
		answer(http.StatusForbidden, "forge_repo_outside_grant", fmt.Sprintf("the run token is scoped to repository %q, not %q", g.repo, repo), nil)
		return
	}
	if n, _ := body["number"].(json.Number); n.String() != fmt.Sprint(g.number) {
		answer(http.StatusForbidden, "forge_pull_outside_grant", fmt.Sprintf("the run token is scoped to pull request #%d, not #%v", g.number, body["number"]), nil)
		return
	}
	ctx := context.Background()
	sha, _ := body["sha"].(string)
	sha = strings.ToLower(strings.TrimSpace(sha))
	switch endpoint {
	case "gate-history":
		g.gateHistory(ctx, body, sha, answer)
	case "pr-thread-reply":
		text, _ := body["body"].(string)
		ref, err := g.client.ReplyPullThread(ctx, g.repo, g.number, "", text)
		if err != nil {
			answer(http.StatusBadGateway, "forge_write_forge_error", err.Error(), nil)
			return
		}
		answer(http.StatusOK, "", "", map[string]any{"repo": g.repo, "number": g.number, "id": ref.ID, "url": ref.URL, "created": true})
	case "merge-now", "merge-enqueue", "merge-dequeue", "merge-disarm":
		g.merge(ctx, endpoint, body, sha, answer)
	default:
		answer(http.StatusNotFound, "not_found", "no such run-grant endpoint: "+endpoint, nil)
	}
}

// gateHistory mirrors handleForgeGateHistory: every kind bound to the
// grant's pull request, the commit kinds to a full commit id.
func (g *grantGateway) gateHistory(ctx context.Context, body map[string]any, sha string, answer func(int, string, string, any)) {
	kind, _ := body["kind"].(string)
	out := map[string]any{"repo": g.repo, "number": g.number, "kind": kind}
	var err error
	switch kind {
	case "viewer":
		var v forge.GateViewer
		if v, err = g.client.GateViewer(ctx); err == nil {
			out["viewer"], out["count"] = v, 1
		}
	case "reviews":
		var rv []forge.GateReview
		if rv, err = g.client.PullReviewHistory(ctx, g.repo, g.number, 10); err == nil {
			if rv == nil {
				rv = []forge.GateReview{}
			}
			out["reviews"], out["count"] = rv, len(rv)
		}
	case "commit_status", "commit_statuses":
		if !grantFullSHA.MatchString(sha) {
			answer(http.StatusBadRequest, "forge_read_bad_request", "sha must be a full 40-hex commit id", nil)
			return
		}
		if kind == "commit_status" {
			var cs forge.CombinedStatus
			if cs, err = g.client.CombinedCommitStatus(ctx, g.repo, sha); err == nil {
				out["combined_status"], out["count"] = cs, len(cs.Statuses)
			}
		} else {
			var st []forge.GateStatus
			if st, err = g.client.CommitStatusHistory(ctx, g.repo, sha, 10); err == nil {
				if st == nil {
					st = []forge.GateStatus{}
				}
				out["statuses"], out["count"] = st, len(st)
			}
		}
	case "check_rollup":
		var cr forge.CheckRollup
		if cr, err = g.client.PullCheckRollup(ctx, g.repo, g.number, 20); err == nil {
			out["check_rollup"], out["count"] = cr, len(cr.Contexts)
		}
	case "merge_state":
		var st forge.PullMergeState
		if st, err = g.client.PullMergeState(ctx, g.repo, g.number); err == nil {
			out["merge_state"], out["count"] = st, 1
		}
	default:
		answer(http.StatusBadRequest, "forge_read_bad_request", "unknown kind "+kind, nil)
		return
	}
	if err == nil && (kind == "commit_status" || kind == "commit_statuses") {
		out["iterion_publishers"], err = g.publishers(ctx, sha)
	}
	if err == nil && kind == "commit_statuses" {
		out["iterion_publications"], err = g.publications(ctx, sha)
	}
	if err != nil {
		if errors.Is(err, forge.ErrIncompleteRead) {
			answer(http.StatusBadGateway, "forge_read_incomplete", err.Error(), nil)
			return
		}
		answer(http.StatusBadGateway, "forge_read_forge_error", err.Error(), nil)
		return
	}
	if g.bot != "" || g.sendEmptyBot {
		out["grant_bot"] = g.bot
		out["grant_tenant"], out["grant_bot_source_tenant"], out["grant_bot_source_tier"] = g.tenant, g.sourceTenant, g.sourceTier
	}
	answer(http.StatusOK, "", "", out)
}

// publishers is the server's publish record of the statuses current on sha
// (the commit kinds' iterion_publishers): one entry per check the server
// has a record of — context, bot, run_id, state, published_by_bot.
func (g *grantGateway) publishers(ctx context.Context, sha string) ([]map[string]any, error) {
	viewer, err := g.client.GateViewer(ctx)
	if err != nil {
		return nil, err
	}
	history, err := g.client.CommitStatusHistory(ctx, g.repo, sha, 10)
	if err != nil {
		return nil, err
	}
	out := []map[string]any{}
	seen := map[string]bool{}
	for _, st := range history {
		// The history is newest first: the first status of a context is
		// the one the forge holds current.
		if seen[st.Context] {
			continue
		}
		seen[st.Context] = true
		bot, byBot, known := "", false, false
		if g.publisherOf != nil {
			bot, byBot, known = g.publisherOf(sha, st.Context)
		} else if st.CreatorID != nil && viewer.ID != nil && *st.CreatorID == *viewer.ID {
			bot, byBot, known = g.bot, true, true
		}
		if !known {
			continue
		}
		e := map[string]any{"context": st.Context, "state": st.State, "published_by_bot": byBot}
		if bot != "" {
			e["bot"], e["run_id"] = bot, grantRunID
			maps.Copy(e, g.identityOfRecords())
		}
		out = append(out, e)
	}
	return out, nil
}

// identityOfRecords is the tenant and botsource the gateway's records name:
// recordIdentity when set, else the grant's own.
func (g *grantGateway) identityOfRecords() map[string]any {
	if g.recordIdentity != nil {
		return gtIdentity(g.recordIdentity[0], g.recordIdentity[1], g.recordIdentity[2])
	}
	return gtIdentity(g.tenant, g.sourceTenant, g.sourceTier)
}

// publications is the server's record of who published each status of
// sha's history (the commit_statuses kind's iterion_publications): one entry
// per context and linked review the history names — context, target_url,
// bot, run_id, state, published_by_bot.
func (g *grantGateway) publications(ctx context.Context, sha string) ([]map[string]any, error) {
	if g.publicationsOn != nil {
		return append([]map[string]any{}, g.publicationsOn[sha]...), nil
	}
	viewer, err := g.client.GateViewer(ctx)
	if err != nil {
		return nil, err
	}
	history, err := g.client.CommitStatusHistory(ctx, g.repo, sha, 10)
	if err != nil {
		return nil, err
	}
	out := []map[string]any{}
	seen := map[[2]string]bool{}
	for _, st := range history {
		// Newest first: the first status of a context and review is the
		// newest publication linking that review.
		key := [2]string{st.Context, st.TargetURL}
		if st.TargetURL == "" || seen[key] {
			continue
		}
		seen[key] = true
		bot, byBot, known := "", false, false
		switch {
		case g.publicationOf != nil:
			bot, byBot, known = g.publicationOf(sha, st.Context, st.TargetURL)
		case g.publisherOf != nil:
			bot, byBot, known = g.publisherOf(sha, st.Context)
		case st.CreatorID != nil && viewer.ID != nil && *st.CreatorID == *viewer.ID:
			bot, byBot, known = g.bot, true, true
		}
		if !known {
			continue
		}
		e := map[string]any{"context": st.Context, "target_url": st.TargetURL, "state": st.State, "published_by_bot": byBot}
		if bot != "" {
			e["bot"], e["run_id"] = bot, grantRunID
			maps.Copy(e, g.identityOfRecords())
		}
		out = append(out, e)
	}
	return out, nil
}

// merge mirrors serveMergeGesture and the four gestures of
// forge_run_merge.go.
func (g *grantGateway) merge(ctx context.Context, endpoint string, body map[string]any, sha string, answer func(int, string, string, any)) {
	if !grantFullSHA.MatchString(sha) {
		answer(http.StatusBadRequest, "forge_write_bad_request", "sha must be the full 40-hex head commit the gesture was decided on", nil)
		return
	}
	if endpoint == "merge-now" || endpoint == "merge-enqueue" {
		g.mu.Lock()
		v := g.verdict
		g.mu.Unlock()
		switch {
		case v == nil:
			answer(http.StatusConflict, "forge_merge_no_green_gate_verdict", "the grant carries no gate verdict", nil)
			return
		case v[0] != sha:
			answer(http.StatusConflict, "forge_merge_no_green_gate_verdict", "the gate verdict this grant posted is on "+v[0]+", not "+sha, nil)
			return
		case v[1] != "success":
			answer(http.StatusConflict, "forge_merge_no_green_gate_verdict", "the gate verdict this grant posted is "+v[1], nil)
			return
		}
	}
	st, err := g.client.PullMergeState(ctx, g.repo, g.number)
	if err != nil {
		answer(http.StatusBadGateway, "forge_merge_state_unreadable", err.Error(), nil)
		return
	}
	switch {
	case st.State != "open":
		answer(http.StatusConflict, "forge_merge_pull_not_open", "the pull request is "+st.State, nil)
		return
	case !strings.EqualFold(st.HeadSHA, sha):
		answer(http.StatusConflict, "forge_merge_head_moved", "the head is "+st.HeadSHA+", not "+sha, nil)
		return
	}
	out := map[string]any{"repo": g.repo, "number": g.number, "sha": sha, "gesture": endpoint}
	switch endpoint {
	case "merge-now":
		if st.MergeQueue {
			answer(http.StatusConflict, "forge_merge_queue_required", "the base merges through a merge queue", nil)
			return
		}
		if st.Mergeable != forge.MergeabilityMergeable {
			answer(http.StatusConflict, "forge_merge_not_mergeable", "the forge reports "+st.Mergeable+" ("+st.MergeStateStatus+")", nil)
			return
		}
		named, _ := body["method"].(string)
		method := forge.MergeMethod(strings.ToLower(named))
		if named == "" || !slices.Contains(st.AllowedMethods, method) {
			answer(http.StatusConflict, "forge_merge_method_not_allowed", fmt.Sprintf("method %q is not one the repository allows (%v)", named, st.AllowedMethods), nil)
			return
		}
		err = g.client.MergePullNow(ctx, g.repo, g.number, sha, method)
		out["done"], out["method"] = true, string(method)
	case "merge-enqueue":
		if !st.MergeQueue {
			answer(http.StatusConflict, "forge_merge_no_merge_queue", "the base has no merge queue", nil)
			return
		}
		if st.QueueEntry != nil {
			out["done"], out["note"] = false, "already in the merge queue"
		} else {
			err = g.client.EnqueuePull(ctx, g.repo, g.number, sha)
			out["done"] = true
		}
	case "merge-dequeue":
		if st.QueueEntry == nil {
			out["done"], out["note"] = false, "not in the merge queue"
		} else {
			err = g.client.DequeuePull(ctx, g.repo, g.number)
			out["done"] = true
		}
	case "merge-disarm":
		if st.AutoMerge == nil {
			out["done"], out["note"] = false, "no auto-merge is armed"
		} else {
			err = g.client.DisarmAutoMerge(ctx, g.repo, g.number)
			out["done"] = true
		}
	}
	if err != nil {
		switch {
		case errors.Is(err, forge.ErrStaleHead):
			answer(http.StatusConflict, "forge_merge_head_moved", err.Error(), nil)
		case errors.Is(err, forge.ErrNotMergeable):
			answer(http.StatusConflict, "forge_merge_not_mergeable", err.Error(), nil)
		default:
			answer(http.StatusBadGateway, "forge_write_forge_error", err.Error(), nil)
		}
		return
	}
	answer(http.StatusOK, "", "", out)
}
