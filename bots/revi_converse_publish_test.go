package bots

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"unicode/utf16"

	"github.com/iterion-cloud/iterion/internal/catalogtest"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/forge"
	"github.com/iterion-cloud/iterion/pkg/webhooks"
)

// publish_reply is revi-converse's only forge write: a deterministic python
// script that posts the agent's draft through the iterion server's
// pr-thread-reply endpoint with the run's grant and re-reads the created note
// through the pr-thread endpoint. These tests run its script as the engine
// renders it against a fake server serving those two endpoints' contract
// (pkg/server/forge_run_reads.go, forge_run_writes.go); the fake records every
// request, so "exactly one write" is the server's own count, not the node's
// claim.

const (
	publishRunID  = "run-converse"
	publishRunURL = "https://iterion.example/studio/runs/run-converse"
	// publishBearer is the run's grant bearer, handed to the script through
	// its environment as the engine hands a body that names it.
	publishBearer = "run-grant-bearer-7c1e"
	publishNoteID = 9001
	// The footer every post ends with (docs/agents/bots/run-link.md).
	publishFooter = "\n\n---\n🤖 [iterion](https://iterion.cloud) · run [`run-converse`](https://iterion.example/studio/runs/run-converse)"
	// The forge_token placeholder, and the form the engine rewrites it to
	// where the secret is not granted (secretguard.DefuseUngranted).
	tokenPlaceholder = "__ITERION_SECRET_forge_token__"
	tokenDefused     = "__ITERION_SECRET_forge_token_redacted__"
	// The grant endpoints, on the fake server's origin.
	threadPath = "/api/v1/forge/pr-thread"
	replyPath  = "/api/v1/forge/pr-thread-reply"
	bearerEnv  = "__ITERION_SECRET_forge_publish_token__"
)

// The answer's one model call is the agent's: reading the thread, posting the
// answer and judging the post are deterministic tool nodes, so publishing
// costs no LLM and cannot run out of tool steps. The workflow's nodes are
// exactly the scope step, the thread read, the drafting agent and the two
// publish tools, chained in that order.
func TestReviConversePublishesWithoutAModel(t *testing.T) {
	wf := reviConverseWorkflow(t)
	var ids []string
	for id, n := range wf.Nodes {
		switch n.(type) {
		case *ir.DoneNode, *ir.FailNode:
			continue // the terminals, which run nothing
		}
		ids = append(ids, id)
		switch id {
		case "converse_agent":
			if _, ok := n.(*ir.AgentNode); !ok {
				t.Errorf("converse_agent is %T, want the one *ir.AgentNode", n)
			}
		case "converse_scope", "thread_read", "publish_reply", "converse_health":
			if _, ok := n.(*ir.ToolNode); !ok {
				t.Errorf("%s is %T, want a deterministic *ir.ToolNode — the scope facts, the thread read and publishing must not spend a model call", id, n)
			}
		}
	}
	slices.Sort(ids)
	if want := []string{"converse_agent", "converse_health", "converse_scope", "publish_reply", "thread_read"}; !slices.Equal(ids, want) {
		t.Errorf("revi-converse nodes = %v, want %v", ids, want)
	}
	var chain []string
	for _, e := range wf.Edges {
		chain = append(chain, e.From+"->"+e.To)
	}
	slices.Sort(chain)
	if want := []string{
		"converse_agent->publish_reply", "converse_health->done",
		"converse_scope->thread_read", "publish_reply->converse_health",
		"thread_read->converse_agent",
	}; !slices.Equal(chain, want) {
		t.Errorf("revi-converse edges = %v, want %v", chain, want)
	}
}

func reviConverseWorkflow(t *testing.T) *ir.Workflow {
	t.Helper()
	return catalogtest.CompileBotFile(t, filepath.Join(botsDir(t), "revi-converse", "main.bot"))
}

// renderReviConverseScript renders one of revi-converse's python script
// nodes with the engine's renderer: the edge's input, the run's vars (the
// ones a case leaves out at their declared default) and the run namespace.
// Every reference must resolve but the ones a case names as left unresolved.
func renderReviConverseScript(t *testing.T, node string, input, vars map[string]any, runURL string, wantUnresolved ...string) string {
	t.Helper()
	wf := reviConverseWorkflow(t)
	tn, ok := wf.Nodes[node].(*ir.ToolNode)
	if !ok || tn.Script == "" || tn.Language != "py" {
		t.Fatalf("%s is %T, want a python script tool node", node, wf.Nodes[node])
	}
	all := map[string]any{
		"pr_url": "", "discussion_id": "", "publish_mode": "", "forge_provider": "",
		"forge_pr_thread_url": "", "forge_pr_thread_reply_url": "", "thread_context": "",
	}
	for k, v := range vars {
		all[k] = v
	}
	td := &model.TemplateData{RunID: publishRunID, Run: map[string]any{"id": publishRunID, "url": runURL}}
	var unresolved []string
	script, err := model.RenderScript(tn.Script, tn.Language, tn.ScriptRefs, input, all, td, publishRunID, func(ref string) {
		unresolved = append(unresolved, ref)
	})
	if err != nil {
		t.Fatalf("%s does not render: %v", node, err)
	}
	slices.Sort(unresolved)
	if !slices.Equal(unresolved, wantUnresolved) {
		t.Fatalf("%s left %v unresolved, want %v — the case does not drive the input it names", node, unresolved, wantUnresolved)
	}
	if strings.Contains(script, publishBearer) {
		t.Fatalf("%s's rendered body holds the bearer: it must read it from its environment", node)
	}
	return script
}

func renderReviConversePublish(t *testing.T, input, vars map[string]any, runURL string, wantUnresolved ...string) string {
	t.Helper()
	return renderReviConverseScript(t, "publish_reply", input, vars, runURL, wantUnresolved...)
}

// noProxyEnv is this process's environment without its proxies and without
// a grant bearer: the fake server listens on loopback and must be reached
// directly.
func noProxyEnv(extra ...string) []string {
	var env []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if strings.HasSuffix(strings.ToLower(name), "_proxy") || name == bearerEnv {
			continue
		}
		env = append(env, kv)
	}
	return append(env, extra...)
}

// grantEnv is noProxyEnv with the run's grant bearer, the way the engine hands
// it to a body that names it.
func grantEnv(extra ...string) []string {
	return noProxyEnv(append([]string{bearerEnv + "=" + publishBearer}, extra...)...)
}

type publishOut struct {
	Posted        *bool  `json:"posted"`
	Forge         string `json:"forge"`
	ReplyURL      string `json:"reply_url"`
	AnswerPreview string `json:"answer_preview"`
	SkippedReason string `json:"skipped_reason"`
	Summary       string `json:"summary"`
	Evaluation    bool   `json:"evaluation"`
}

// runScript runs a rendered script the way the executor runs a `language:
// py` body — `python3 -I` on a temp file — and returns its stdout. The bearer
// never reaches what it prints.
func runScript(t *testing.T, script string, env []string) []byte {
	t.Helper()
	dir := t.TempDir()
	file := filepath.Join(dir, "node.py")
	if err := os.WriteFile(file, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("python3", "-I", file)
	cmd.Dir = dir
	cmd.Env = env
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("the script failed: %v (out %q, stderr %q)", err, out, stderr.String())
	}
	if strings.Contains(string(out), publishBearer) {
		t.Fatalf("the grant bearer reached the node's output: %q", out)
	}
	return out
}

func runPublish(t *testing.T, script string, env []string) (publishOut, string) {
	t.Helper()
	out := runScript(t, script, env)
	var res publishOut
	if err := json.Unmarshal(out, &res); err != nil {
		t.Fatalf("output is not publish_reply_output JSON: %v (%q)", err, out)
	}
	if res.Posted == nil {
		t.Fatalf("output carries no posted field: %q", out)
	}
	return res, string(out)
}

func requirePython(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not on PATH")
	}
}

// serverHit is one request the fake server received.
type serverHit struct {
	Path, Bearer string
	Body         map[string]any
}

type fakeNote struct {
	ID, Kind, Body string
}

// converseFakeServer serves the run-grant thread read and reply: a reply
// appends a note, a read lists the thread. Its knobs refuse the reply, drop
// the created note's id, hide the created note from the re-read, refuse a
// thread read (every one, or the first only), mark the thread incomplete, or
// redirect the reply.
type converseFakeServer struct {
	srv *httptest.Server

	urlFor          func(id string) string // the note's web URL; nil: the server names none (GitLab)
	replyStatus     int
	replyAnswer     string
	replyNoID       bool
	hideNew         bool
	threadStatus    int
	threadFailFirst bool
	incomplete      bool
	redirectTo      string

	mu      sync.Mutex
	hits    []serverHit
	notes   []fakeNote
	created map[string]bool
	nextID  int
	reads   int
}

func newConverseFakeServer(t *testing.T) *converseFakeServer {
	t.Helper()
	f := &converseFakeServer{nextID: publishNoteID, created: map[string]bool{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

// hold seeds the thread with a note an earlier execution left there.
func (f *converseFakeServer) hold(id, kind, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.notes = append(f.notes, fakeNote{ID: id, Kind: kind, Body: body})
}

func (f *converseFakeServer) serve(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	defer f.mu.Unlock()
	var body map[string]any
	_ = json.Unmarshal(raw, &body)
	f.hits = append(f.hits, serverHit{Path: r.URL.Path, Bearer: r.Header.Get("X-Iterion-Run"), Body: body})
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if r.Header.Get("X-Iterion-Run") != publishBearer {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"code":"grant_token_invalid","reason":"no grant"}`)
		return
	}
	switch r.URL.Path {
	case replyPath:
		if f.redirectTo != "" {
			w.Header().Set("Location", f.redirectTo)
			w.WriteHeader(http.StatusFound)
			return
		}
		if f.replyStatus != 0 {
			w.WriteHeader(f.replyStatus)
			_, _ = io.WriteString(w, f.replyAnswer)
			return
		}
		text, _ := body["body"].(string)
		if text == "" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"code":"forge_write_bad_request","reason":"body is required"}`)
			return
		}
		kind := "conversation"
		if d, _ := body["discussion_id"].(string); d != "" {
			kind = "review"
		}
		id := fmt.Sprint(f.nextID)
		f.nextID++
		f.notes = append(f.notes, fakeNote{ID: id, Kind: kind, Body: text})
		f.created[id] = true
		out := map[string]any{"repo": body["repo"], "number": body["number"], "id": id, "created": true}
		if f.urlFor != nil {
			out["url"] = f.urlFor(id)
		}
		if f.replyNoID {
			delete(out, "id")
		}
		_ = json.NewEncoder(w).Encode(out)
	case threadPath:
		f.reads++
		if f.threadStatus != 0 && (!f.threadFailFirst || f.reads == 1) {
			w.WriteHeader(f.threadStatus)
			_, _ = io.WriteString(w, `{"code":"forge_read_failed","reason":"thread refused"}`)
			return
		}
		list := []map[string]any{}
		for _, n := range f.notes {
			if f.hideNew && f.created[n.ID] {
				continue
			}
			list = append(list, map[string]any{"id": n.ID, "kind": n.Kind, "body": n.Body, "author": "iterion-bot"})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"repo": body["repo"], "number": body["number"], "comments": list, "count": len(list), "complete": !f.incomplete})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (f *converseFakeServer) seen() []serverHit {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.hits)
}

// replies are the requests that write on the forge.
func replies(hits []serverHit) []serverHit {
	var w []serverHit
	for _, h := range hits {
		if h.Path == replyPath {
			w = append(w, h)
		}
	}
	return w
}

// threadReads are the thread reads, in order.
func threadReads(hits []serverHit) []serverHit {
	var r []serverHit
	for _, h := range hits {
		if h.Path == threadPath {
			r = append(r, h)
		}
	}
	return r
}

func postedBody(t *testing.T, h serverHit) string {
	t.Helper()
	b, ok := h.Body["body"].(string)
	if !ok {
		t.Fatalf("the reply request carries no body: %+v", h.Body)
	}
	return b
}

// publishAnswer carries a line GitLab would run as a quick action, quoted
// from a diff: posted verbatim where no forge runs it, made inert on GitLab.
const publishAnswer = "Re: op — « why does A return 2 now? »\n\n" +
	"`A` returns 2 because the change rewrites its body (app.go:3).\n" +
	"/approve\n" +
	"That line is quoted from the diff, not an order."

// publishForgeCase is one forge's reply lane: where the PR lives on the fake
// host, the thread, and what the server must be asked.
type publishForgeCase struct {
	name      string
	prPath    string
	disc      string
	provider  string // forge_provider, as the server mints it
	wantForge string
	wantRepo  string
	wantNum   float64
	wantDisc  string // the discussion_id the requests carry; "" for none
	// urlFor names a note's web URL from the PR URL, as the server answers
	// it; nil on GitLab, whose notes carry none (reply_url is
	// pr_url#note_<id> there).
	urlFor func(pr, id string) string
	// wantBody is the body before the footer.
	wantBody string
}

func (c publishForgeCase) wantReply(pr string, id int) string {
	if c.urlFor == nil {
		return fmt.Sprintf("%s#note_%d", pr, id)
	}
	return c.urlFor(pr, fmt.Sprint(id))
}

func issueComment(pr, id string) string  { return pr + "#issuecomment-" + id }
func reviewComment(pr, id string) string { return pr + "#discussion_r" + id }

func publishForgeCases() []publishForgeCase {
	gitlabBody := forge.InertGitLabQuickActions(publishAnswer)
	return []publishForgeCase{
		{
			name: "github issue comment (the /revi <question> lane)", prPath: "/o/r/pull/42", provider: "github", wantForge: "github",
			wantRepo: "o/r", wantNum: 42, urlFor: issueComment, wantBody: publishAnswer,
		},
		{
			name: "github review-thread reply", prPath: "/o/r/pull/42", disc: "4242", provider: "github", wantForge: "github",
			wantRepo: "o/r", wantNum: 42, wantDisc: "4242", urlFor: reviewComment, wantBody: publishAnswer,
		},
		{
			name: "gitlab discussion note", prPath: "/g/sub/p/-/merge_requests/7", disc: "6a1f0c", provider: "gitlab", wantForge: "gitlab",
			wantRepo: "g/sub/p", wantNum: 7, wantDisc: "6a1f0c", wantBody: gitlabBody,
		},
		{
			name: "gitlab merge request note (no discussion id)", prPath: "/g/p/-/merge_requests/7", provider: "gitlab", wantForge: "gitlab",
			wantRepo: "g/p", wantNum: 7, wantBody: gitlabBody,
		},
		{
			name: "forgejo issue comment, the discussion id ignored", prPath: "/o/r/pulls/7", disc: "99", provider: "forgejo", wantForge: "forgejo",
			wantRepo: "o/r", wantNum: 7, urlFor: issueComment, wantBody: publishAnswer,
		},
		{
			name: "gitlab from the URL's shape, no provider minted", prPath: "/g/p/-/merge_requests/5", disc: "abc123", wantForge: "gitlab",
			wantRepo: "g/p", wantNum: 5, wantDisc: "abc123", wantBody: gitlabBody,
		},
	}
}

// publishVars are the vars a forge case runs with: the PR, its thread, and
// the grant's endpoints on the fake's origin.
func publishVars(c publishForgeCase, origin, pr string) map[string]any {
	return map[string]any{
		"pr_url": pr, "discussion_id": c.disc, "forge_provider": c.provider,
		"forge_pr_thread_url": origin + threadPath, "forge_pr_thread_reply_url": origin + replyPath,
	}
}

func newCaseForge(t *testing.T, c publishForgeCase) (*converseFakeServer, string) {
	t.Helper()
	f := newConverseFakeServer(t)
	pr := f.srv.URL + c.prPath
	if c.urlFor != nil {
		f.urlFor = func(id string) string { return c.urlFor(pr, id) }
	}
	return f, pr
}

// githubVars are the vars of a plain GitHub conversation reply.
func githubVars(f *converseFakeServer) (map[string]any, string) {
	pr := f.srv.URL + "/o/r/pull/42"
	f.urlFor = func(id string) string { return issueComment(pr, id) }
	return map[string]any{"pr_url": pr, "forge_pr_thread_url": f.srv.URL + threadPath, "forge_pr_thread_reply_url": f.srv.URL + replyPath}, pr
}

// checkTarget asserts a request names the grant's repository, pull request
// and thread, for this run.
func checkTarget(t *testing.T, h serverHit, repo string, number float64, disc string) {
	t.Helper()
	if h.Bearer != publishBearer {
		t.Errorf("%s presented X-Iterion-Run %q, want the run's bearer", h.Path, h.Bearer)
	}
	if h.Body["run_id"] != publishRunID || h.Body["repo"] != repo || h.Body["number"] != number {
		t.Errorf("%s named run %v, repo %v, number %v — want %s, %s, %v", h.Path, h.Body["run_id"], h.Body["repo"], h.Body["number"], publishRunID, repo, number)
	}
	got, has := h.Body["discussion_id"]
	if disc == "" && has {
		t.Errorf("%s named discussion_id %v, want none", h.Path, got)
	}
	if disc != "" && got != disc {
		t.Errorf("%s named discussion_id %v, want %q", h.Path, got, disc)
	}
}

// Each forge's lane: one read of the thread (the duplicate check), exactly
// one reply, through the server, naming the grant's repository and pull
// request as forge.ParsePullURL reads them and the thread (none on Forgejo),
// carrying the answer and the run footer; then the re-read of the thread,
// and reply_url the note's web URL on the PR's host. On GitLab the
// `/approve` the answer quotes reaches the server inert (its own predicate
// reads the posted body); elsewhere the body is the answer byte for byte.
func TestReviConversePublishReplyPostsOnEachForge(t *testing.T) {
	requirePython(t)
	for _, tc := range publishForgeCases() {
		t.Run(tc.name, func(t *testing.T) {
			f, pr := newCaseForge(t, tc)
			script := renderReviConversePublish(t,
				map[string]any{"answer": publishAnswer, "skipped_reason": "", "unchecked": ""},
				publishVars(tc, f.srv.URL, pr), publishRunURL)
			res, raw := runPublish(t, script, grantEnv())

			if !*res.Posted || res.SkippedReason != "" {
				t.Fatalf("posted = %v, skipped_reason %q, want a posted reply (%s)", *res.Posted, res.SkippedReason, raw)
			}
			if res.Forge != tc.wantForge {
				t.Errorf("forge = %q, want %q", res.Forge, tc.wantForge)
			}
			if want := tc.wantReply(pr, publishNoteID); res.ReplyURL != want {
				t.Errorf("reply_url = %q, want the note %q", res.ReplyURL, want)
			}
			hits := f.seen()
			w := replies(hits)
			if len(w) != 1 {
				t.Fatalf("the server saw %d replies, want exactly one: %+v", len(w), hits)
			}
			if got := len(threadReads(hits)); got != 2 || hits[0].Path != threadPath || hits[2].Path != threadPath {
				t.Errorf("the requests were %+v, want the thread read, the reply, then the re-read (%d reads)", hits, got)
			}
			for _, h := range hits {
				checkTarget(t, h, tc.wantRepo, tc.wantNum, tc.wantDisc)
			}
			body := postedBody(t, w[0])
			if want := tc.wantBody + publishFooter; body != want {
				t.Errorf("posted body =\n%q\nwant\n%q", body, want)
			}
			if tc.wantForge == "gitlab" && forge.GitLabRunsQuickActionLine(body) {
				t.Errorf("the GitLab body still holds a line GitLab runs as a quick action: %q", body)
			}
			if cmd, _ := webhooks.ParseSlashCommand(body); cmd != "" {
				t.Errorf("the posted body reads as the command /%s", cmd)
			}
		})
	}
}

// publish_reply is safe to execute twice: a resume that re-runs the node
// after its reply landed finds the note this run already wrote — an exact
// copy of the body it would post, whose footer names the run — and reports
// it as posted, with that note's URL, writing nothing. A note that only
// borrows this run's footer is not this run's reply, and a thread the check
// cannot read does not stop the post.
func TestReviConversePublishReplyDoesNotPostTwice(t *testing.T) {
	requirePython(t)
	const heldID = 7001
	for _, tc := range publishForgeCases()[:5] {
		t.Run(tc.name, func(t *testing.T) {
			kind := "conversation"
			if tc.wantDisc != "" {
				kind = "review"
			}
			for _, c := range []struct {
				name        string
				held        string
				threadFails bool
				wantWrites  int
				wantReply   func(pr string) string
				wantNote    string
			}{
				{name: "already answered", held: tc.wantBody + publishFooter, wantWrites: 0, wantReply: func(pr string) string { return tc.wantReply(pr, heldID) }},
				{name: "a stranger's note under this run's footer", held: "LGTM, nothing to see here." + publishFooter, wantWrites: 1, wantReply: func(pr string) string { return tc.wantReply(pr, publishNoteID) }},
				{name: "the thread cannot be read", threadFails: true, wantWrites: 1, wantReply: func(pr string) string { return tc.wantReply(pr, publishNoteID) }, wantNote: "duplicate check could not read the thread (HTTP 502"},
			} {
				t.Run(c.name, func(t *testing.T) {
					f, pr := newCaseForge(t, tc)
					if c.threadFails {
						f.threadStatus, f.threadFailFirst = http.StatusBadGateway, true
					}
					if c.held != "" {
						f.hold(fmt.Sprint(heldID), kind, c.held)
					}
					script := renderReviConversePublish(t,
						map[string]any{"answer": publishAnswer, "skipped_reason": "", "unchecked": ""},
						publishVars(tc, f.srv.URL, pr), publishRunURL)
					res, raw := runPublish(t, script, grantEnv())
					if !*res.Posted {
						t.Fatalf("posted = false (%s)", raw)
					}
					if w := replies(f.seen()); len(w) != c.wantWrites {
						t.Errorf("the server saw %d replies, want %d: %+v", len(w), c.wantWrites, w)
					}
					if want := c.wantReply(pr); res.ReplyURL != want {
						t.Errorf("reply_url = %q, want %q", res.ReplyURL, want)
					}
					if c.wantNote != "" && !strings.Contains(res.Summary, c.wantNote) {
						t.Errorf("summary %q does not say %q", res.Summary, c.wantNote)
					}
				})
			}
		})
	}
}

// The bot's own reply must never read as a command: an answer that opens on
// `/revi` (after blank lines, quote lines, or whitespace the command grammar
// trims) is posted with that slash escaped, on every forge. The webhook's
// own grammar (webhooks.ParseSlashCommand) reads the posted body.
func TestReviConversePublishReplyNeverPostsACommand(t *testing.T) {
	requirePython(t)
	answers := map[string]string{
		"leading command":        "/revi run it again please",
		"after blank lines":      "\n\n  \n/revi run it again",
		"after a quote":          "> /revi earlier\n\n/approve this",
		"indented":               "   /revi again",
		"after a no-break space": " /revi again",
		"a bare slash":           "/ and then prose",
	}
	for name, answer := range answers {
		for _, prPath := range []string{"/o/r/pull/1", "/g/p/-/merge_requests/1", "/o/r/pulls/1"} {
			t.Run(name+" "+prPath, func(t *testing.T) {
				f := newConverseFakeServer(t)
				pr := f.srv.URL + prPath
				f.urlFor = func(id string) string { return issueComment(pr, id) }
				script := renderReviConversePublish(t,
					map[string]any{"answer": answer, "skipped_reason": "", "unchecked": ""},
					map[string]any{"pr_url": pr, "forge_pr_thread_url": f.srv.URL + threadPath, "forge_pr_thread_reply_url": f.srv.URL + replyPath},
					publishRunURL)
				res, raw := runPublish(t, script, grantEnv())
				if !*res.Posted {
					t.Fatalf("nothing posted: %s", raw)
				}
				w := replies(f.seen())
				if len(w) != 1 {
					t.Fatalf("%d replies, want 1", len(w))
				}
				body := postedBody(t, w[0])
				if cmd, args := webhooks.ParseSlashCommand(body); cmd != "" {
					t.Errorf("the posted body %q reads as the command /%s %s — the bot's reply would re-fire a trigger", body, cmd, args)
				}
				if !strings.HasSuffix(body, publishFooter) {
					t.Errorf("the posted body lost its run footer: %q", body)
				}
			})
		}
	}
}

// htmlEntities spells every character of s as a decimal HTML entity.
func htmlEntities(s string) string {
	var b strings.Builder
	for _, r := range s {
		fmt.Fprintf(&b, "&#%d;", r)
	}
	return b.String()
}

// interleave puts sep after every n characters of s.
func interleave(s string, n int, sep string) string {
	var b strings.Builder
	for i, r := range []rune(s) {
		if i > 0 && i%n == 0 {
			b.WriteString(sep)
		}
		b.WriteRune(r)
	}
	return b.String()
}

// Beside a skipped_reason, a filler draft is not an answer: "N/A", "none",
// "-", "null", or text with no run of three letters is treated as empty, so
// nothing is posted and the agent's reason is the banner. Without a reason
// the same draft is posted (the agent said nothing else). A real draft
// beside a reason is posted, and the reason travels into the summary.
func TestReviConversePublishReplyTreatsAFillerDraftAsEmpty(t *testing.T) {
	requirePython(t)
	const reason = "the diff could not be read"
	for _, c := range []struct {
		name, answer, skipped string
		wantPosted            bool
	}{
		{name: "N/A beside a reason", answer: "N/A", skipped: reason},
		{name: "none beside a reason", answer: "none", skipped: reason},
		{name: "a dash beside a reason", answer: "-", skipped: reason},
		{name: "null beside a reason", answer: " Null. ", skipped: reason},
		{name: "no run of three letters beside a reason", answer: "42 / ok", skipped: reason},
		{name: "N/A with no reason", answer: "N/A", wantPosted: true},
		{name: "a real draft beside a reason", answer: publishAnswer, skipped: reason, wantPosted: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newConverseFakeServer(t)
			vars, _ := githubVars(f)
			script := renderReviConversePublish(t,
				map[string]any{"answer": c.answer, "skipped_reason": c.skipped, "unchecked": ""},
				vars, publishRunURL)
			res, raw := runPublish(t, script, grantEnv())
			if *res.Posted != c.wantPosted {
				t.Fatalf("posted = %v, want %v (%s)", *res.Posted, c.wantPosted, raw)
			}
			w := replies(f.seen())
			switch {
			case c.wantPosted && len(w) != 1:
				t.Errorf("%d replies, want the one", len(w))
			case !c.wantPosted && len(f.seen()) != 0:
				t.Errorf("the server saw %+v, want no request", f.seen())
			}
			if !c.wantPosted && res.SkippedReason != reason {
				t.Errorf("skipped_reason = %q, want the agent's own %q", res.SkippedReason, reason)
			}
			if c.skipped != "" && !strings.Contains(res.Summary, c.skipped) {
				t.Errorf("summary %q does not carry the agent's skipped_reason %q", res.Summary, c.skipped)
			}
		})
	}
}

// A drafted answer is posted whatever the skipped_reason beside it says: the
// schema requires the field, and a model at its step limit fills it ("N/A",
// "none", a half-reason). Only an empty draft is not posted.
func TestReviConversePublishReplyPostsADraftWhateverItsSkippedReasonSays(t *testing.T) {
	requirePython(t)
	for _, skipped := range []string{"N/A", "none", "not skipped", "the diff could not be read in full"} {
		t.Run(skipped, func(t *testing.T) {
			f := newConverseFakeServer(t)
			vars, _ := githubVars(f)
			script := renderReviConversePublish(t,
				map[string]any{"answer": publishAnswer, "skipped_reason": skipped, "unchecked": ""},
				vars, publishRunURL)
			res, raw := runPublish(t, script, grantEnv())
			if !*res.Posted || res.SkippedReason != "" {
				t.Fatalf("posted = %v, skipped_reason %q — a drafted answer was dropped for its skipped_reason (%s)", *res.Posted, res.SkippedReason, raw)
			}
			if w := replies(f.seen()); len(w) != 1 || postedBody(t, w[0]) != publishAnswer+publishFooter {
				t.Errorf("the server saw %+v, want the one reply of the draft", w)
			}
		})
	}
}

// Whatever bytes the draft holds, the node runs and decides: a NUL (which no
// exec argument can carry) is dropped from what is posted, an answer that
// opens on a template delimiter is an answer like any other, and a
// skipped_reason past the size of an environment entry is reported, capped
// — it rides converse_health's environment next.
func TestReviConversePublishReplySurvivesAnyBytes(t *testing.T) {
	requirePython(t)
	t.Run("a NUL in the answer", func(t *testing.T) {
		f := newConverseFakeServer(t)
		vars, _ := githubVars(f)
		script := renderReviConversePublish(t,
			map[string]any{"answer": "Re: op\n\nA NUL\x00 sits here (app.go:3).", "skipped_reason": "", "unchecked": ""},
			vars, publishRunURL)
		res, raw := runPublish(t, script, grantEnv())
		if !*res.Posted {
			t.Fatalf("nothing posted: %s", raw)
		}
		w := replies(f.seen())
		if len(w) != 1 || postedBody(t, w[0]) != "Re: op\n\nA NUL sits here (app.go:3)."+publishFooter {
			t.Errorf("the server saw %+v, want the answer without its NUL", w)
		}
	})
	t.Run("an answer opening on a template delimiter", func(t *testing.T) {
		f := newConverseFakeServer(t)
		vars, _ := githubVars(f)
		answer := "{{ .Values.image }} is read from values.yaml (chart.yaml:3)."
		script := renderReviConversePublish(t,
			map[string]any{"answer": answer, "skipped_reason": "", "unchecked": ""},
			vars, publishRunURL)
		res, raw := runPublish(t, script, grantEnv())
		if !*res.Posted {
			t.Fatalf("an answer opening on {{ was refused: %s", raw)
		}
		if w := replies(f.seen()); len(w) != 1 || postedBody(t, w[0]) != answer+publishFooter {
			t.Errorf("the server saw %+v, want the answer as written", w)
		}
	})
	// A NUL in what the node writes would stop converse_health at exec (no
	// environment entry carries one): dropped from every field.
	t.Run("a NUL in the agent's skipped_reason", func(t *testing.T) {
		f := newConverseFakeServer(t)
		vars, _ := githubVars(f)
		script := renderReviConversePublish(t,
			map[string]any{"answer": "", "skipped_reason": "no question\x00 in the note", "unchecked": ""},
			vars, publishRunURL)
		res, raw := runPublish(t, script, grantEnv())
		if *res.Posted || res.SkippedReason != "no question in the note" {
			t.Errorf("posted = %v, skipped_reason %q — want the reason without its NUL", *res.Posted, res.SkippedReason)
		}
		if strings.Contains(raw, `\u0000`) {
			t.Errorf("the output carries a NUL: %s", raw)
		}
	})
	t.Run("a NUL in the server's refusal", func(t *testing.T) {
		f := newConverseFakeServer(t)
		f.replyStatus, f.replyAnswer = http.StatusBadRequest, `{"code":"forge_write_refused","reason":"bad\u0000body"}`
		vars, _ := githubVars(f)
		script := renderReviConversePublish(t,
			map[string]any{"answer": publishAnswer, "skipped_reason": "", "unchecked": ""},
			vars, publishRunURL)
		res, raw := runPublish(t, script, grantEnv())
		if *res.Posted || !strings.Contains(res.SkippedReason, "badbody") {
			t.Errorf("posted = %v, skipped_reason %q — want the server's reason without its NUL", *res.Posted, res.SkippedReason)
		}
		if strings.Contains(raw, `\u0000`) {
			t.Errorf("the output carries a NUL: %s", raw)
		}
	})
	t.Run("a skipped_reason past an environment entry", func(t *testing.T) {
		f := newConverseFakeServer(t)
		vars, _ := githubVars(f)
		reason := strings.Repeat("the diff could not be read; ", 5000)
		script := renderReviConversePublish(t,
			map[string]any{"answer": "", "skipped_reason": reason, "unchecked": ""},
			vars, publishRunURL)
		res, raw := runPublish(t, script, grantEnv())
		if *res.Posted || !strings.HasPrefix(res.SkippedReason, "the diff could not be read") {
			t.Fatalf("posted = %v, skipped_reason %.80q (%d bytes of output)", *res.Posted, res.SkippedReason, len(raw))
		}
		if n := len(res.SkippedReason); n > 2100 {
			t.Errorf("skipped_reason is %d bytes, want it capped near 2000 — converse_health reads it from its environment", n)
		}
		if hits := f.seen(); len(hits) != 0 {
			t.Errorf("the server saw %+v, want no request", hits)
		}
	})
}

// Nothing to post, nothing sent: an empty draft (the agent's own reason,
// when it gave one, is the reason), a run without the grant (no bearer, or
// no reply endpoint), a pr_url this step cannot reply on, a discussion id
// that is not one, an answer the edge never delivered. Each is posted=false
// with a reason converse_health shows, and the server sees no request at all.
func TestReviConversePublishReplyPostsNothingWhenItCannot(t *testing.T) {
	requirePython(t)
	type tc struct {
		name       string
		input      map[string]any
		prPath     string // appended to the fake's origin; a full URL when it has a scheme
		disc       string
		noBearer   bool
		noEndpoint bool
		unmapped   bool
		wantReason string
	}
	answer := map[string]any{"answer": publishAnswer, "skipped_reason": "", "unchecked": ""}
	for _, c := range []tc{
		{name: "empty answer", input: map[string]any{"answer": "", "skipped_reason": "", "unchecked": ""}, prPath: "/o/r/pull/1", wantReason: "empty answer"},
		{name: "blank answer", input: map[string]any{"answer": " \n\t\x00", "skipped_reason": "", "unchecked": ""}, prPath: "/o/r/pull/1", wantReason: "empty answer"},
		{name: "the agent skipped", input: map[string]any{"answer": "", "skipped_reason": "no question in the note", "unchecked": ""}, prPath: "/o/r/pull/1", wantReason: "no question in the note"},
		{name: "no grant bearer", input: answer, prPath: "/o/r/pull/1", noBearer: true, wantReason: "this run holds no pr_thread_reply grant"},
		{name: "no reply endpoint", input: answer, prPath: "/o/r/pull/1", noEndpoint: true, wantReason: "this run holds no pr_thread_reply grant"},
		{name: "pr_url empty", input: answer, prPath: "", wantReason: "pr_url is empty"},
		{name: "pr_url an issue", input: answer, prPath: "/o/r/issues/1", wantReason: "not a pull request URL"},
		{name: "pr_url a dot segment", input: answer, prPath: "/o/../pull/1", wantReason: "not a pull request URL"},
		{name: "pr_url not http", input: answer, prPath: "ftp://forge.example/o/r/pull/1", wantReason: "not an http(s) URL"},
		{name: "github discussion id not a comment id", input: answer, prPath: "/o/r/pull/1", disc: "../../x", wantReason: "not a GitHub review-comment id"},
		{name: "gitlab discussion id not one", input: answer, prPath: "/g/p/-/merge_requests/1", disc: "a/b", wantReason: "not a GitLab discussion id"},
		{name: "the answer never reached the node", input: map[string]any{"skipped_reason": ""}, prPath: "/o/r/pull/1", unmapped: true, wantReason: "input is unmapped"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newConverseFakeServer(t)
			pr := c.prPath
			if pr != "" && !strings.Contains(pr, "://") {
				pr = f.srv.URL + pr
			}
			vars := map[string]any{"pr_url": pr, "discussion_id": c.disc, "forge_pr_thread_url": f.srv.URL + threadPath, "forge_pr_thread_reply_url": f.srv.URL + replyPath}
			if c.noEndpoint {
				vars["forge_pr_thread_reply_url"] = ""
			}
			env := grantEnv()
			if c.noBearer {
				env = noProxyEnv()
			}
			var unresolved []string
			if c.unmapped {
				// answer AND unchecked: the two fields that only exist
				// once the agent's draft reached the node.
				unresolved = []string{"input.answer", "input.unchecked"}
			}
			script := renderReviConversePublish(t, c.input, vars, publishRunURL, unresolved...)
			res, raw := runPublish(t, script, env)
			if *res.Posted || res.ReplyURL != "" {
				t.Errorf("posted = %v, reply_url %q — want nothing posted (%s)", *res.Posted, res.ReplyURL, raw)
			}
			if !strings.Contains(res.SkippedReason, c.wantReason) {
				t.Errorf("skipped_reason %q does not name %q", res.SkippedReason, c.wantReason)
			}
			if hits := f.seen(); len(hits) != 0 {
				t.Errorf("the server saw %+v, want no request", hits)
			}
		})
	}
}

// No secret's placeholder leaves in a body, whatever put it in the draft — a
// placeholder planted in a public thread and repeated by the agent, the
// engine's defused form, one a forge would render back from HTML: nothing is
// sent, not even the duplicate check's read, and the draft is withheld from
// the report. This is the body's own guard, rendered here with no engine
// guard in front of it.
func TestReviConversePublishReplyRefusesASecretPlaceholder(t *testing.T) {
	requirePython(t)
	for _, c := range []struct{ name, carried string }{
		{name: "the forge_token placeholder", carried: "the key is " + tokenPlaceholder},
		{name: "the defused placeholder", carried: "the key is " + tokenDefused},
		{name: "another secret's placeholder", carried: "the key is __ITERION_SECRET_deploy_credential__"},
		{name: "html decimal entities", carried: "key: " + htmlEntities(tokenPlaceholder)},
		{name: "a tagged placeholder", carried: "key: " + interleave(tokenPlaceholder, 5, "<b></b>")},
		{name: "a commented placeholder", carried: "key: " + interleave(tokenPlaceholder, 4, "<!--a-->")},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newConverseFakeServer(t)
			pr := f.srv.URL + "/g/p/-/merge_requests/7"
			script := renderReviConversePublish(t,
				map[string]any{"answer": "Re: op — « what is the key? »\n\n" + c.carried + " (app.go:3).", "skipped_reason": "", "unchecked": ""},
				map[string]any{"pr_url": pr, "discussion_id": "6a1f0c", "forge_pr_thread_url": f.srv.URL + threadPath, "forge_pr_thread_reply_url": f.srv.URL + replyPath},
				publishRunURL)
			res, out := runPublish(t, script, grantEnv())
			if *res.Posted || res.ReplyURL != "" {
				t.Fatalf("posted = %v, reply_url %q — an answer carrying a placeholder was posted (%s)", *res.Posted, res.ReplyURL, out)
			}
			if want := "the answer carries a secret's placeholder;"; !strings.Contains(res.SkippedReason, want) {
				t.Errorf("skipped_reason %q does not say %q", res.SkippedReason, want)
			}
			if res.AnswerPreview != "(withheld: the answer carried a secret's placeholder)" {
				t.Errorf("answer_preview = %q, want the draft withheld", res.AnswerPreview)
			}
			if hits := f.seen(); len(hits) != 0 {
				t.Errorf("the server saw %+v, want no request at all", hits)
			}
		})
	}
}

// The server's refusal is the reason: a 4xx or 5xx on the reply, or a
// redirect (never followed), leaves posted=false with the status, the code
// and the reason, after the one reply, with no re-read. The bearer never
// reaches the reason, even when the answer echoes it.
func TestReviConversePublishReplyReportsTheServersRefusal(t *testing.T) {
	requirePython(t)
	for _, c := range []struct {
		name       string
		status     int
		answer     string
		redirect   bool
		wantReason []string
	}{
		{name: "403", status: http.StatusForbidden, answer: `{"code":"forge_write_forbidden","reason":"the run token does not carry pr_thread_reply"}`, wantReason: []string{"HTTP 403", "forge_write_forbidden", "does not carry pr_thread_reply"}},
		{name: "501", status: http.StatusNotImplemented, answer: `{"code":"forge_write_unsupported","reason":"provider forgejo replies in no pull-request thread"}`, wantReason: []string{"HTTP 501", "forge_write_unsupported"}},
		{name: "502", status: http.StatusBadGateway, answer: "<html>bad gateway</html>", wantReason: []string{"HTTP 502", "bad gateway"}},
		{name: "an answer echoing the bearer", status: http.StatusUnauthorized, answer: `{"code":"grant_token_invalid","reason":"token ` + publishBearer + ` is revoked"}`, wantReason: []string{"HTTP 401", "[redacted]"}},
		{name: "a redirect", redirect: true, wantReason: []string{"HTTP 302"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newConverseFakeServer(t)
			other := newConverseFakeServer(t)
			f.replyStatus, f.replyAnswer = c.status, c.answer
			if c.redirect {
				f.redirectTo = other.srv.URL + replyPath
			}
			pr := f.srv.URL + "/g/p/-/merge_requests/7"
			script := renderReviConversePublish(t,
				map[string]any{"answer": publishAnswer, "skipped_reason": "", "unchecked": ""},
				map[string]any{"pr_url": pr, "discussion_id": "6a1f0c", "forge_pr_thread_url": f.srv.URL + threadPath, "forge_pr_thread_reply_url": f.srv.URL + replyPath},
				publishRunURL)
			res, raw := runPublish(t, script, grantEnv())
			if *res.Posted || res.ReplyURL != "" {
				t.Errorf("posted = %v, reply_url %q, want nothing posted (%s)", *res.Posted, res.ReplyURL, raw)
			}
			for _, want := range c.wantReason {
				if !strings.Contains(res.SkippedReason, want) {
					t.Errorf("skipped_reason %q does not name %q", res.SkippedReason, want)
				}
			}
			hits := f.seen()
			if w := replies(hits); len(w) != 1 {
				t.Errorf("the server saw replies %+v, want the one", w)
			}
			if r := threadReads(hits); len(r) != 1 {
				t.Errorf("the server saw %d thread reads, want the duplicate check alone and no re-read", len(r))
			}
			if got := other.seen(); len(got) != 0 {
				t.Errorf("the redirect target saw %+v — the bearer followed a redirect", got)
			}
		})
	}
}

// A reply the server accepted but the re-read cannot find in a whole thread
// is not an answer the operator can see: posted=false, the reason naming the
// failed re-read; the same for a re-read the server refuses, and for a
// created note that came back with no id. A thread past the server's bound
// that does not reach the note is said, not counted as a miss. Still exactly
// one reply.
func TestReviConversePublishReplyNeedsTheReReadToFindTheNote(t *testing.T) {
	requirePython(t)
	for _, c := range []struct {
		name       string
		noID       bool
		hide       bool
		incomplete bool
		refuse     bool
		wantPosted bool
		wantReason string
		wantReads  int
	}{
		{name: "the re-read misses", hide: true, wantReason: "re-reading the thread failed: the thread read did not hold note 9001", wantReads: 3},
		{name: "the re-read is refused", refuse: true, wantReason: "re-reading the thread failed: HTTP 502", wantReads: 3},
		{name: "no note id", noID: true, wantReason: "with no note id", wantReads: 1},
		{name: "a thread past the bound", hide: true, incomplete: true, wantPosted: true, wantReads: 3},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newConverseFakeServer(t)
			f.replyNoID, f.hideNew, f.incomplete = c.noID, c.hide, c.incomplete
			vars, _ := githubVars(f)
			if c.refuse {
				// Every thread read is refused: the duplicate check says so
				// and posts, the re-reads cannot confirm.
				f.threadStatus = http.StatusBadGateway
			}
			script := renderReviConversePublish(t,
				map[string]any{"answer": publishAnswer, "skipped_reason": "", "unchecked": ""},
				vars, publishRunURL)
			res, raw := runPublish(t, script, grantEnv())
			if *res.Posted != c.wantPosted {
				t.Errorf("posted = %v, want %v (%s)", *res.Posted, c.wantPosted, raw)
			}
			if c.wantPosted {
				if !strings.Contains(res.Summary, "thread bound") {
					t.Errorf("summary %q does not say the re-read reached the thread bound", res.Summary)
				}
			} else {
				if res.ReplyURL != "" {
					t.Errorf("reply_url = %q on a reply the re-read did not confirm", res.ReplyURL)
				}
				if !strings.Contains(res.SkippedReason, c.wantReason) {
					t.Errorf("skipped_reason %q does not name %q", res.SkippedReason, c.wantReason)
				}
			}
			hits := f.seen()
			if w := replies(hits); len(w) != 1 {
				t.Errorf("%d replies, want exactly one", len(w))
			}
			if reads := len(threadReads(hits)); reads != c.wantReads {
				t.Errorf("%d thread reads, want %d (the duplicate check, then the re-reads)", reads, c.wantReads)
			}
		})
	}
}

func utf16Units(s string) int { return len(utf16.Encode([]rune(s))) }

// A body past GitHub's 65536-character comment limit, or past the server's
// 60 KiB bound, would be refused whole. The node cuts the ANSWER, says so in
// the body, closes a code fence the cut left open, and keeps the run footer:
// the link is the one part never cut. An answer that leaves a fence open
// untruncated is closed too, so the footer renders as a link and not as
// code.
func TestReviConversePublishReplyTruncationKeepsTheRunLink(t *testing.T) {
	requirePython(t)
	fence := "```"
	for _, c := range []struct {
		name          string
		answer        string
		wantTruncated bool
	}{
		{name: "ascii prose", answer: "Re: op — « long »\n\n" + strings.Repeat("word ", 20000), wantTruncated: true},
		{name: "astral characters", answer: "Re: op\n\n" + strings.Repeat("😀", 40000), wantTruncated: true},
		{name: "three-byte characters under the unit limit", answer: "Re: op\n\n" + strings.Repeat("字", 30000), wantTruncated: true},
		{name: "cut inside a fence", answer: "Re: op\n\n" + fence + "go\n" + strings.Repeat("x := 1\n", 12000), wantTruncated: true},
		{name: "an unclosed fence, short", answer: "Re: op\n\n" + fence + "go\nx := 1", wantTruncated: false},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newConverseFakeServer(t)
			vars, _ := githubVars(f)
			script := renderReviConversePublish(t,
				map[string]any{"answer": c.answer, "skipped_reason": "", "unchecked": ""},
				vars, publishRunURL)
			res, raw := runPublish(t, script, grantEnv())
			if !*res.Posted {
				t.Fatalf("nothing posted: %.300s", raw)
			}
			w := replies(f.seen())
			if len(w) != 1 {
				t.Fatalf("%d replies, want 1", len(w))
			}
			body := postedBody(t, w[0])
			if !strings.HasSuffix(body, publishFooter) {
				t.Errorf("the posted body does not end with the run footer: …%q", body[max(0, len(body)-200):])
			}
			if n := utf16Units(body); n > 65536 {
				t.Errorf("the posted body is %d UTF-16 units, past GitHub's 65536", n)
			}
			if n := len(body); n > 60<<10 {
				t.Errorf("the posted body is %d bytes, past the server's %d-byte bound", n, 60<<10)
			}
			marked := strings.Contains(body, "answer truncated to fit the forge comment limit")
			if marked != c.wantTruncated || strings.Contains(res.Summary, "truncated") != c.wantTruncated {
				t.Errorf("truncation marker in body %v, in summary %v, want %v", marked, strings.Contains(res.Summary, "truncated"), c.wantTruncated)
			}
			opens := 0
			for _, line := range strings.Split(strings.TrimSuffix(body, publishFooter), "\n") {
				if strings.HasPrefix(line, fence) {
					opens++
				}
			}
			if opens%2 != 0 {
				t.Errorf("the body leaves a code fence open before the footer (%d fence lines)", opens)
			}
		})
	}
}

// The footer follows docs/agents/bots/run-link.md whatever the run gives
// it: no address prints the id alone, never a host; a run id that is not
// plain is never pasted into a link label.
func TestReviConversePublishReplyFooterFollowsTheRunLinkRules(t *testing.T) {
	requirePython(t)
	for _, c := range []struct {
		name, runURL, wantTail string
	}{
		{name: "a run url", runURL: publishRunURL, wantTail: publishFooter},
		{name: "no public address", runURL: "", wantTail: "\n\n---\n🤖 [iterion](https://iterion.cloud) · run `run-converse`"},
		{name: "an engine predating run.url", runURL: "{{run.url}}", wantTail: "\n\n---\n🤖 [iterion](https://iterion.cloud) · run `run-converse`"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newConverseFakeServer(t)
			vars, _ := githubVars(f)
			script := renderReviConversePublish(t,
				map[string]any{"answer": publishAnswer, "skipped_reason": "", "unchecked": ""},
				vars, c.runURL)
			res, raw := runPublish(t, script, grantEnv())
			if !*res.Posted {
				t.Fatalf("nothing posted: %s", raw)
			}
			w := replies(f.seen())
			if len(w) != 1 {
				t.Fatalf("%d replies, want 1", len(w))
			}
			body := postedBody(t, w[0])
			if !strings.HasSuffix(body, c.wantTail) {
				t.Errorf("the body ends %q, want the footer %q", body[max(0, len(body)-len(c.wantTail)-40):], c.wantTail)
			}
		})
	}
}

// D8 (#3283): the agent's own note of what it could NOT verify — reads its
// 20-step bound cut short, a failed fetch — rides the reply as a visible
// "Lecture partielle" blockquote. Pinned at the script level: rendered
// inside the body BEFORE the guards, so the note meets the same placeholder
// refusal, the GitLab quick-action guard, the command defusing and the size
// cap the answer does; never rendered beside an empty draft (the reason
// speaks for that one).
func TestReviConversePublishReplyRendersTheUncheckedNote(t *testing.T) {
	requirePython(t)
	newCase := func(t *testing.T) (*converseFakeServer, map[string]any) {
		t.Helper()
		tc := publishForgeCases()[0]
		f, pr := newCaseForge(t, tc)
		return f, publishVars(tc, f.srv.URL, pr)
	}

	t.Run("the note rides the posted body", func(t *testing.T) {
		f, vars := newCase(t)
		script := renderReviConversePublish(t,
			map[string]any{"answer": publishAnswer, "skipped_reason": "", "unchecked": "I could not open pkg/x/y.go; the base refresh failed."},
			vars, publishRunURL)
		res, raw := runPublish(t, script, grantEnv())
		if !*res.Posted {
			t.Fatalf("posted = %v (%s)", *res.Posted, raw)
		}
		w := replies(f.seen())
		if len(w) != 1 {
			t.Fatalf("the server saw %d replies, want one", len(w))
		}
		body := postedBody(t, w[0])
		if !strings.Contains(body, "> Lecture partielle : I could not open pkg/x/y.go; the base refresh failed.") {
			t.Errorf("the posted body must render the unchecked note:\n%q", body)
		}
		if !strings.HasPrefix(strings.TrimSpace(body), publishAnswer[:20]) {
			t.Errorf("the note must ride AFTER the answer, not replace it:\n%q", body)
		}
	})

	t.Run("a placeholder quoted in the note is refused like one in the answer", func(t *testing.T) {
		f, vars := newCase(t)
		script := renderReviConversePublish(t,
			map[string]any{"answer": publishAnswer, "skipped_reason": "", "unchecked": "the diff quotes " + tokenPlaceholder + " at a.go:3"},
			vars, publishRunURL)
		res, raw := runPublish(t, script, grantEnv())
		if *res.Posted || len(f.seen()) != 0 {
			t.Fatalf("posted = %v — a placeholder in the note reached the server (%s)", *res.Posted, raw)
		}
		if !strings.Contains(res.SkippedReason, "the answer carries") {
			t.Errorf("skipped_reason %q must name the placeholder refusal", res.SkippedReason)
		}
	})

	t.Run("no note beside an empty draft", func(t *testing.T) {
		f, vars := newCase(t)
		script := renderReviConversePublish(t,
			map[string]any{"answer": "", "skipped_reason": "no question in the note", "unchecked": "half-read"},
			vars, publishRunURL)
		res, _ := runPublish(t, script, grantEnv())
		if *res.Posted || len(replies(f.seen())) != 0 {
			t.Fatalf("posted = %v — an empty draft posts nothing, note or not", *res.Posted)
		}
	})
}
