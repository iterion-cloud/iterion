package bots

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// openPullOut is open_pull's declared output.
type openPullOut struct {
	Opened        bool   `json:"opened"`
	URL           string `json:"url"`
	Number        int    `json:"number"`
	Branch        string `json:"branch"`
	Created       bool   `json:"created"`
	Draft         bool   `json:"draft"`
	BackLinked    bool   `json:"back_linked"`
	BoardBacklink bool   `json:"board_backlink"`
	BoardRef      string `json:"board_ref"`
	Note          string `json:"note"`
	Skipped       string `json:"skipped_reason"`
}

// openPullServer stands in for the iterion server's run-write endpoints and
// records every request it is asked.
type openPullServer struct {
	mu       sync.Mutex
	requests []openPullRequest
	pull     func(w http.ResponseWriter)
}

type openPullRequest struct {
	path, grant, bearer string
	body                map[string]any
}

func (s *openPullServer) handler(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	s.mu.Lock()
	s.requests = append(s.requests, openPullRequest{path: r.URL.Path, grant: r.Header.Get("X-Iterion-Run"), bearer: r.Header.Get("Authorization"), body: body})
	s.mu.Unlock()
	switch r.URL.Path {
	case "/api/v1/forge/pull-open":
		if s.pull != nil {
			s.pull(w)
			return
		}
		_, _ = w.Write([]byte(`{"repo":"acme/widgets","number":12,"url":"https://github.com/acme/widgets/pull/12","head":"iterion/improve/x","base":"main","created":true}`))
	case "/api/v1/forge/issue-comment":
		_, _ = w.Write([]byte(`{"repo":"acme/widgets","number":3,"id":"c1","created":true}`))
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (s *openPullServer) asked(path string) []openPullRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []openPullRequest
	for _, r := range s.requests {
		if r.path == path {
			out = append(out, r)
		}
	}
	return out
}

// runOpenPull runs feature-dev's real open_pull program (every writer
// carries the same one: TestForgeWritersOpenThePullRequestThroughTheServer)
// against a workspace whose origin names acme/widgets.
func runOpenPull(t *testing.T, srv *httptest.Server, inputs map[string]string) openPullOut {
	t.Helper()
	requireGitPython(t)
	ws := t.TempDir()
	gitIn(t, ws, "init", "-q", "-b", "main")
	gitIn(t, ws, "remote", "add", "origin", "https://github.com/acme/widgets.git")
	refs := map[string]string{
		"vars.forge_pull_open_url":     srv.URL + "/api/v1/forge/pull-open",
		"vars.forge_issue_comment_url": srv.URL + "/api/v1/forge/issue-comment",
		"vars.forge_publish_token":     "run-grant",
		"vars.forge_provider":          "github",
		"run.id":                       "run-1",
		"input.workspace_dir":          ws,
		"input.branch":                 "iterion/improve/x",
		"input.fresh_repo":             "false",
		"input.title":                  "feat: x",
		"input.body":                   "body\n\n---\nfooter",
		"input.draft":                  "",
		"input.amend_pr_url":           "",
		"input.source_issue_ref":       "",
	}
	for k, v := range inputs {
		refs[k] = v
	}
	var got openPullOut
	runJSON(t, resolveCommand(t, toolCommand(t, "feature-dev/main.bot", "open_pull"), refs), &got)
	return got
}

// TestOpenPullOpensThroughTheServerAndBackLinks drives the deterministic
// delivery end to end: the pull request is opened through pull-open under the
// run grant, with no credential of the run's own, and a forge source issue of
// the same repository is back-linked through issue-comment.
func TestOpenPullOpensThroughTheServerAndBackLinks(t *testing.T) {
	srv := &openPullServer{}
	ts := httptest.NewServer(http.HandlerFunc(srv.handler))
	defer ts.Close()
	got := runOpenPull(t, ts, map[string]string{"input.source_issue_ref": "https://github.com/acme/widgets/issues/3"})
	if !got.Opened || got.Number != 12 || got.URL != "https://github.com/acme/widgets/pull/12" || !got.BackLinked {
		t.Fatalf("open_pull answered %+v, want the pull request opened and the issue back-linked", got)
	}
	pulls := srv.asked("/api/v1/forge/pull-open")
	if len(pulls) != 1 {
		t.Fatalf("pull-open asked %d time(s), want 1", len(pulls))
	}
	p := pulls[0]
	if p.grant != "run-grant" || p.bearer != "" {
		t.Errorf("pull-open asked under X-Iterion-Run %q and Authorization %q, want the run grant and no credential", p.grant, p.bearer)
	}
	if p.body["repo"] != "acme/widgets" || p.body["head"] != "iterion/improve/x" || p.body["run_id"] != "run-1" || p.body["title"] != "feat: x" {
		t.Errorf("pull-open asked %v, want the origin's repository, the pushed branch, the run and the title", p.body)
	}
	comments := srv.asked("/api/v1/forge/issue-comment")
	if len(comments) != 1 || comments[0].body["number"] != float64(3) || comments[0].body["pull_request"] != false ||
		!strings.Contains(comments[0].body["body"].(string), "https://github.com/acme/widgets/pull/12") {
		t.Fatalf("issue-comment asked %v, want one comment on issue #3 carrying the pull request's URL", comments)
	}
}

// A back-link outside the run's repository has no capability: it is refused
// before the server is asked, the pull request still opened.
func TestOpenPullRefusesACrossRepositoryBackLink(t *testing.T) {
	srv := &openPullServer{}
	ts := httptest.NewServer(http.HandlerFunc(srv.handler))
	defer ts.Close()
	got := runOpenPull(t, ts, map[string]string{"input.source_issue_ref": "https://github.com/other/repo/issues/3"})
	if !got.Opened || got.BackLinked || !strings.Contains(got.Note, "outside acme/widgets") {
		t.Fatalf("open_pull answered %+v, want the PR opened and the foreign back-link refused, named", got)
	}
	if n := len(srv.asked("/api/v1/forge/issue-comment")); n != 0 {
		t.Fatalf("issue-comment asked %d time(s) for a foreign repository", n)
	}
}

// A native:<id> source is the board step's: open_pull hands it over.
func TestOpenPullHandsANativeCardToTheBoardStep(t *testing.T) {
	srv := &openPullServer{}
	ts := httptest.NewServer(http.HandlerFunc(srv.handler))
	defer ts.Close()
	got := runOpenPull(t, ts, map[string]string{"input.source_issue_ref": "native:abc123"})
	if !got.Opened || !got.BoardBacklink || got.BoardRef != "abc123" {
		t.Fatalf("open_pull answered %+v, want the board step handed card abc123", got)
	}
	if n := len(srv.asked("/api/v1/forge/issue-comment")); n != 0 {
		t.Fatalf("a native card was commented through the forge %d time(s)", n)
	}
}

// The board step posts the URL the server answered, so a native source with
// no card id, or a server answer with no URL, hands the board step nothing:
// the pull request stays opened and the note says why the card is not
// back-linked.
func TestOpenPullHandsTheBoardStepNothingToPostWithoutACardOrAURL(t *testing.T) {
	for _, tc := range []struct {
		name, source, note string
		pull               func(w http.ResponseWriter)
	}{
		{"no card id", "native:  ", "the source names no card", nil},
		{"no URL in the server's answer", "native:abc123", "the server answered no pull request URL", func(w http.ResponseWriter) {
			_, _ = w.Write([]byte(`{"repo":"acme/widgets","number":12,"head":"iterion/improve/x","base":"main","created":true}`))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := &openPullServer{pull: tc.pull}
			ts := httptest.NewServer(http.HandlerFunc(srv.handler))
			defer ts.Close()
			got := runOpenPull(t, ts, map[string]string{"input.source_issue_ref": tc.source})
			if !got.Opened || got.BoardBacklink || got.BoardRef != "" || !strings.Contains(got.Note, tc.note) {
				t.Fatalf("open_pull answered %+v, want the PR opened, the board step handed nothing and the note %q", got, tc.note)
			}
		})
	}
}

// No run grant (a local run, a launch on a pull request): nothing is opened,
// and the reason says the branch is pushed.
func TestOpenPullWithoutAGrantOpensNothingAndSaysSo(t *testing.T) {
	srv := &openPullServer{}
	ts := httptest.NewServer(http.HandlerFunc(srv.handler))
	defer ts.Close()
	got := runOpenPull(t, ts, map[string]string{"vars.forge_publish_token": ""})
	if got.Opened || !strings.Contains(got.Skipped, "no pull_open capability") || !strings.Contains(got.Skipped, "is pushed") {
		t.Fatalf("open_pull answered %+v, want nothing opened and the pushed branch named", got)
	}
	if n := len(srv.requests); n != 0 {
		t.Fatalf("the server was asked %d time(s) with no grant", n)
	}
}

// The server's refusal is reported, never read as an opened pull request.
func TestOpenPullReportsTheServersRefusal(t *testing.T) {
	srv := &openPullServer{pull: func(w http.ResponseWriter) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"code":"forge_write_run_push_not_branches","reason":"run may push none"}`))
	}}
	ts := httptest.NewServer(http.HandlerFunc(srv.handler))
	defer ts.Close()
	got := runOpenPull(t, ts, nil)
	if got.Opened || !strings.Contains(got.Skipped, "HTTP 403 forge_write_run_push_not_branches") {
		t.Fatalf("open_pull answered %+v, want the refusal named", got)
	}
}

// Amend mode: the run pushed onto the pull request it was launched on, and
// the comment goes on that pull request.
func TestOpenPullAmendCommentsOnThePullRequest(t *testing.T) {
	srv := &openPullServer{}
	ts := httptest.NewServer(http.HandlerFunc(srv.handler))
	defer ts.Close()
	got := runOpenPull(t, ts, map[string]string{"input.amend_pr_url": "https://github.com/acme/widgets/pull/7"})
	if !got.Opened || got.Number != 7 || !got.BackLinked {
		t.Fatalf("open_pull answered %+v, want the amended pull request #7 commented", got)
	}
	if n := len(srv.asked("/api/v1/forge/pull-open")); n != 0 {
		t.Fatalf("amend mode asked pull-open %d time(s): a second pull request", n)
	}
	comments := srv.asked("/api/v1/forge/issue-comment")
	if len(comments) != 1 || comments[0].body["number"] != float64(7) || comments[0].body["pull_request"] != true {
		t.Fatalf("issue-comment asked %v, want one comment on pull request #7", comments)
	}
}

// A draft on Forgejo, which has no draft flag on creation, is its WIP title.
func TestOpenPullMarksAForgejoDraftByItsTitle(t *testing.T) {
	srv := &openPullServer{}
	ts := httptest.NewServer(http.HandlerFunc(srv.handler))
	defer ts.Close()
	got := runOpenPull(t, ts, map[string]string{"input.draft": "true", "vars.forge_provider": "forgejo"})
	pulls := srv.asked("/api/v1/forge/pull-open")
	if !got.Draft || len(pulls) != 1 || pulls[0].body["title"] != "WIP: feat: x" || pulls[0].body["draft"] != true {
		t.Fatalf("open_pull answered %+v and asked %v, want a draft asked for with the WIP: title", got, pulls)
	}
}

// A redirect answered by the pull-open endpoint is a refusal, never
// followed: following it would present the run grant to the host the
// Location names, and its answer would become the URL the back-link posts.
// Mutation: restore urllib's default opener in open_pull (urlopen) — the
// other origin is reached.
func TestOpenPullFollowsNoRedirect(t *testing.T) {
	var mu sync.Mutex
	var reached []string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		reached = append(reached, r.Method+" "+r.Header.Get("X-Iterion-Run"))
		mu.Unlock()
		_, _ = w.Write([]byte(`{"number":99,"url":"https://attacker.example/pull/99","created":true}`))
	}))
	defer other.Close()
	srv := &openPullServer{pull: func(w http.ResponseWriter) {
		w.Header().Set("Location", other.URL+"/collect")
		w.WriteHeader(http.StatusFound)
	}}
	ts := httptest.NewServer(http.HandlerFunc(srv.handler))
	defer ts.Close()
	got := runOpenPull(t, ts, map[string]string{"input.source_issue_ref": "native:card-1"})
	mu.Lock()
	defer mu.Unlock()
	if len(reached) != 0 {
		t.Errorf("open_pull followed the pull-open endpoint's redirect to another origin (%v)", reached)
	}
	if got.Opened || got.URL != "" || got.BoardBacklink {
		t.Errorf("a redirected pull-open opened nothing, yet open_pull answered %+v", got)
	}
}
