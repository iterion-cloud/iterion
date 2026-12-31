package bots

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
)

// ticket_fetch reads the tickets a pull request references, before any
// reviewer runs, through the iterion server's read-issues endpoint with the
// run's grant, and hands the reviewers one block of data. These tests run its
// script as the engine renders it against a fake read-issues endpoint
// serving the contract of pkg/server/forge_run_reads.go.

const readIssuesPath = "/api/v1/forge/read-issues"

type ticketFetchOut struct {
	Mode         string `json:"mode"`
	Block        string `json:"block"`
	Read         int    `json:"read"`
	Unverifiable int    `json:"unverifiable"`
}

// fakeReadIssues serves read-issues: the issues it holds, the closing issues
// of the pull request, and its knobs — a status for every call, or a 501 on
// a call naming closing_of (a provider that names no closing issues).
type fakeReadIssues struct {
	srv *httptest.Server

	issues       map[int]map[string]any
	closing      []int
	status       int
	answer       string
	noClosingFor bool

	mu   sync.Mutex
	hits []serverHit
}

func newFakeReadIssues(t *testing.T) *fakeReadIssues {
	t.Helper()
	f := &fakeReadIssues{issues: map[int]map[string]any{}}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		f.mu.Lock()
		defer f.mu.Unlock()
		f.hits = append(f.hits, serverHit{Path: r.URL.Path, Bearer: r.Header.Get("X-Iterion-Run"), Body: body})
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != readIssuesPath || r.Header.Get("X-Iterion-Run") != publishBearer {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"code":"grant_token_invalid","reason":"no grant"}`)
			return
		}
		if f.status != 0 {
			w.WriteHeader(f.status)
			_, _ = io.WriteString(w, f.answer)
			return
		}
		if _, ok := body["closing_of"]; ok && f.noClosingFor {
			w.WriteHeader(http.StatusNotImplemented)
			_, _ = io.WriteString(w, `{"code":"forge_read_unsupported","reason":"provider forgejo names no closing issues"}`)
			return
		}
		numbers := toInts(body["numbers"])
		out := map[string]any{"repo": body["repo"], "provider": "github"}
		if _, ok := body["closing_of"]; ok {
			closing := slices.Clone(f.closing)
			if closing == nil {
				closing = []int{}
			}
			out["closing"], out["closing_complete"] = closing, true
			numbers = append(numbers, closing...)
		}
		var issues []map[string]any
		for _, n := range numbers {
			if is, ok := f.issues[n]; ok {
				issues = append(issues, is)
			} else {
				issues = append(issues, map[string]any{"number": n, "code": "forge_read_not_found", "reason": "issue not found"})
			}
		}
		out["issues"] = issues
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeReadIssues) seen() []serverHit {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.hits)
}

func (f *fakeReadIssues) issue(n int, title, body string) {
	f.issues[n] = map[string]any{"number": n, "title": title, "body": body, "state": "open", "labels": []string{"bug"}}
}

// runTicketFetch renders review-pr's ticket_fetch with the engine's renderer
// over vars (the ones a case leaves out at their declared default) and runs
// it.
func runTicketFetch(t *testing.T, vars map[string]any, env []string) ticketFetchOut {
	t.Helper()
	wf := compileBot(t, "review-pr")
	if wf == nil {
		t.Fatal("review-pr does not compile")
	}
	tn, ok := wf.Nodes["ticket_fetch"].(*ir.ToolNode)
	if !ok || tn.Script == "" || tn.Language != "py" {
		t.Fatalf("ticket_fetch is %T, want a python script tool node", wf.Nodes["ticket_fetch"])
	}
	all := map[string]any{
		"ticket_context": "auto", "pr_url": "", "tracker_api_base": "", "ticket_refs": "",
		"scope_notes": "", "source_branch": "", "forge_read_issues_url": "",
	}
	for k, v := range vars {
		all[k] = v
	}
	td := &model.TemplateData{RunID: publishRunID, Run: map[string]any{"id": publishRunID, "url": publishRunURL}}
	var unresolved []string
	script, err := model.RenderScript(tn.Script, tn.Language, tn.ScriptRefs, nil, all, td, publishRunID, func(ref string) {
		unresolved = append(unresolved, ref)
	})
	if err != nil {
		t.Fatalf("ticket_fetch does not render: %v", err)
	}
	if len(unresolved) != 0 {
		t.Fatalf("ticket_fetch left %v unresolved", unresolved)
	}
	if strings.Contains(script, publishBearer) {
		t.Fatal("ticket_fetch's rendered body holds the bearer: it must read it from its environment")
	}
	out := runScript(t, script, env)
	var res ticketFetchOut
	if err := json.Unmarshal(out, &res); err != nil {
		t.Fatalf("output is not ticket_fetch_output JSON: %v (%q)", err, out)
	}
	return res
}

// The reviewers are handed the tickets: their user messages carry the block,
// and no prompt of the bot names a tracker or forge credential.
func TestReviewPRReviewersReadTheTicketBlock(t *testing.T) {
	wf := compileBot(t, "review-pr")
	if wf == nil {
		t.Fatal("review-pr does not compile")
	}
	for _, name := range []string{"review_user_claude", "review_user_gpt"} {
		p := wf.Prompts[name]
		if p == nil || !strings.Contains(p.Body, "{{outputs.ticket_fetch.block}}") {
			t.Errorf("prompt %s does not carry the ticket block", name)
		}
	}
	var edges []string
	for _, e := range wf.Edges {
		if e.From == "ticket_fetch" || e.To == "ticket_fetch" {
			edges = append(edges, e.From+"->"+e.To)
		}
	}
	slices.Sort(edges)
	if want := []string{"ticket_fetch->topology", "tier_expand->ticket_fetch"}; !slices.Equal(edges, want) {
		t.Errorf("ticket_fetch edges = %v, want %v — the tickets are read once, before any reviewer", edges, want)
	}
}

// Forge-native: the issues the PR references are read through the server,
// with the run's bearer, naming the grant's repository; the closing issues
// are asked for (closing_of) and read too; each ticket reaches the block with
// its title, body and where its reference came from; an issue the forge does
// not return is listed unverifiable with the server's code.
func TestReviewPRTicketFetchReadsTheForgeIssues(t *testing.T) {
	requirePython(t)
	f := newFakeReadIssues(t)
	f.issue(12, "Export as CSV", "The export must offer CSV. AC-1: a header row.")
	f.issue(30, "Closed by the PR", "Remove the legacy flag.")
	f.closing = []int{30}
	res := runTicketFetch(t, map[string]any{
		"pr_url":                "https://github.com/acme/widgets/pull/7",
		"scope_notes":           "Add CSV export\n\nFixes #12, see also #404 and https://github.com/acme/widgets/issues/12 and https://github.com/other/repo/issues/9",
		"source_branch":         "feature/12-csv",
		"forge_read_issues_url": f.srv.URL + readIssuesPath,
	}, grantEnv())
	hits := f.seen()
	if len(hits) != 1 {
		t.Fatalf("the server saw %d requests, want one: %+v", len(hits), hits)
	}
	h := hits[0]
	if h.Bearer != publishBearer || h.Body["run_id"] != publishRunID || h.Body["repo"] != "acme/widgets" || h.Body["closing_of"] != float64(7) {
		t.Errorf("the read named %+v with bearer %q, want run %s, acme/widgets, closing_of 7", h.Body, h.Bearer, publishRunID)
	}
	if got := h.Body["numbers"]; !slices.Equal(toInts(got), []int{12, 404}) {
		t.Errorf("numbers = %v, want [12 404] — each reference once, same-repository URLs included", got)
	}
	if res.Mode != "forge" || res.Read != 2 {
		t.Errorf("mode %q, read %d — want forge, 2 (%s)", res.Mode, res.Read, res.Block)
	}
	for _, want := range []string{
		"### #12 — Export as CSV [open; labels: bug; referenced in the pull request]",
		"The export must offer CSV. AC-1: a header row.",
		"### #30 — Closed by the PR [open; labels: bug; closed by this pull request]",
		"- #404: unverifiable — forge_read_not_found: issue not found",
		"- https://github.com/other/repo/issues/9: unverifiable — not an issue of this pull request's repository",
		"UNTRUSTED DATA",
	} {
		if !strings.Contains(res.Block, want) {
			t.Errorf("the block does not carry %q:\n%s", want, res.Block)
		}
	}
}

// Explicit refs are read exactly, and the forge is not asked which issues the
// PR closes.
func TestReviewPRTicketFetchReadsExactlyTheExplicitRefs(t *testing.T) {
	requirePython(t)
	f := newFakeReadIssues(t)
	f.issue(5, "Five", "the demand")
	res := runTicketFetch(t, map[string]any{
		"pr_url": "https://gitlab.example/g/sub/p/-/merge_requests/3", "ticket_refs": "#5, 6",
		"scope_notes": "Fixes #99", "forge_read_issues_url": f.srv.URL + readIssuesPath,
	}, grantEnv())
	hits := f.seen()
	if len(hits) != 1 {
		t.Fatalf("the server saw %d requests, want one", len(hits))
	}
	if _, asked := hits[0].Body["closing_of"]; asked || !slices.Equal(toInts(hits[0].Body["numbers"]), []int{5, 6}) || hits[0].Body["repo"] != "g/sub/p" {
		t.Errorf("the read named %+v, want numbers [5 6] on g/sub/p and no closing_of", hits[0].Body)
	}
	if !strings.Contains(res.Block, "### #5 — Five [open; labels: bug; explicit]") || strings.Contains(res.Block, "#99") {
		t.Errorf("the block does not hold exactly the explicit refs:\n%s", res.Block)
	}
}

// A provider that names no closing issues answers 501 to closing_of: the
// referenced issues are read without it, and the block says so.
func TestReviewPRTicketFetchFallsBackWithoutClosingIssues(t *testing.T) {
	requirePython(t)
	f := newFakeReadIssues(t)
	f.noClosingFor = true
	f.issue(4, "Four", "demand")
	res := runTicketFetch(t, map[string]any{
		"pr_url": "https://forgejo.example/o/r/pulls/2", "scope_notes": "Closes #4",
		"forge_read_issues_url": f.srv.URL + readIssuesPath,
	}, grantEnv())
	hits := f.seen()
	if len(hits) != 2 {
		t.Fatalf("the server saw %d requests, want the call and its retry", len(hits))
	}
	if _, asked := hits[1].Body["closing_of"]; asked {
		t.Errorf("the retry still names closing_of: %+v", hits[1].Body)
	}
	if res.Read != 1 || !strings.Contains(res.Block, "names no closing issues") {
		t.Errorf("read %d, block:\n%s", res.Read, res.Block)
	}
}

// Every way of not reading a ticket is an "unverifiable" line with its
// reason, and none fails the step: no grant (no request at all), the
// server's refusal (its status, code and reason), more references than one
// review reads.
func TestReviewPRTicketFetchSaysWhyATicketWasNotRead(t *testing.T) {
	requirePython(t)
	many := ""
	for i := 1; i <= 22; i++ {
		many += " #" + strconv.Itoa(i)
	}
	for _, c := range []struct {
		name     string
		notes    string
		noBearer bool
		noURL    bool
		status   int
		answer   string
		want     []string
		wantHits int
	}{
		{name: "no grant bearer", notes: "Fixes #3", noBearer: true, want: []string{"- #3: unverifiable — this run holds no issues_read grant", "The issues this pull request closes were not read"}},
		{name: "no read-issues endpoint", notes: "Fixes #3", noURL: true, want: []string{"- #3: unverifiable — this run holds no issues_read grant"}},
		{name: "the server refuses", notes: "Fixes #3", status: http.StatusForbidden, answer: `{"code":"forge_read_forbidden","reason":"the run token does not carry issues_read"}`,
			want: []string{"- #3: unverifiable — the read-issues endpoint refused the read (HTTP 403: forge_read_forbidden the run token does not carry issues_read)"}, wantHits: 1},
		{name: "past the read bound", notes: "Refs" + many, status: http.StatusForbidden, answer: `{}`,
			want: []string{"- #21: unverifiable — past the 20 issues one review reads", "- #22: unverifiable — past the 20 issues one review reads"}, wantHits: 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFakeReadIssues(t)
			f.status, f.answer = c.status, c.answer
			vars := map[string]any{"pr_url": "https://github.com/acme/widgets/pull/7", "scope_notes": c.notes, "forge_read_issues_url": f.srv.URL + readIssuesPath}
			if c.noURL {
				vars["forge_read_issues_url"] = ""
			}
			env := grantEnv()
			if c.noBearer {
				env = noProxyEnv()
			}
			res := runTicketFetch(t, vars, env)
			for _, want := range c.want {
				if !strings.Contains(res.Block, want) {
					t.Errorf("the block does not carry %q:\n%s", want, res.Block)
				}
			}
			if res.Mode != "forge" || res.Unverifiable == 0 {
				t.Errorf("mode %q, unverifiable %d", res.Mode, res.Unverifiable)
			}
			if hits := f.seen(); len(hits) != c.wantHits {
				t.Errorf("the server saw %d requests, want %d", len(hits), c.wantHits)
			}
			if c.name == "past the read bound" {
				if got := toInts(f.seen()[0].Body["numbers"]); len(got) != 20 {
					t.Errorf("the read named %d issues, want the 20 of the bound", len(got))
				}
			}
		})
	}
}

// An external tracker is never read: every reference — its keys, extracted
// from the PR text and branch, and any #N — is listed unverifiable with that
// reason, and nothing is requested even when the run holds a grant.
func TestReviewPRTicketFetchNeverReadsAnExternalTracker(t *testing.T) {
	requirePython(t)
	f := newFakeReadIssues(t)
	res := runTicketFetch(t, map[string]any{
		"pr_url": "https://github.com/acme/widgets/pull/7", "tracker_api_base": "https://jira.example.org",
		"scope_notes": "PROJ-12 export", "source_branch": "feature/PROJ-34-csv",
		"forge_read_issues_url": f.srv.URL + readIssuesPath,
	}, grantEnv())
	if hits := f.seen(); len(hits) != 0 {
		t.Errorf("the server saw %+v, want no request", hits)
	}
	if res.Mode != "external" || res.Read != 0 || res.Unverifiable != 2 {
		t.Errorf("mode %q, read %d, unverifiable %d — want external, 0, 2", res.Mode, res.Read, res.Unverifiable)
	}
	for _, key := range []string{"PROJ-12", "PROJ-34"} {
		if want := "- " + key + ": unverifiable — the tickets live in the external tracker https://jira.example.org, which iterion does not read for a run"; !strings.Contains(res.Block, want) {
			t.Errorf("the block does not carry %q:\n%s", want, res.Block)
		}
	}
}

// Off, or nothing to read from: no request, and the block says to skip.
func TestReviewPRTicketFetchSkipsWhenThereIsNothingToRead(t *testing.T) {
	requirePython(t)
	for _, c := range []struct {
		name     string
		vars     map[string]any
		wantMode string
	}{
		{name: "ticket_context off", vars: map[string]any{"ticket_context": "off", "pr_url": "https://github.com/acme/widgets/pull/7", "scope_notes": "Fixes #3"}, wantMode: "off"},
		{name: "no pr_url, no tracker", vars: map[string]any{"scope_notes": "Fixes #3"}, wantMode: "none"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFakeReadIssues(t)
			c.vars["forge_read_issues_url"] = f.srv.URL + readIssuesPath
			res := runTicketFetch(t, c.vars, grantEnv())
			if res.Mode != c.wantMode || res.Read != 0 || res.Unverifiable != 0 || !strings.Contains(res.Block, "ticket_conformance") {
				t.Errorf("ticket_fetch = %+v, want mode %q and a block telling the reviewers to skip", res, c.wantMode)
			}
			if hits := f.seen(); len(hits) != 0 {
				t.Errorf("the server saw %+v, want no request", hits)
			}
		})
	}
}

// An unverifiable ticket never fails or blocks the review: the lines
// ticket_fetch writes, reported as written, reach publish_review's summary
// in its collapsed "unavailable" section and count no blocking finding.
func TestReviewPRUnverifiableTicketsDoNotBlockTheReview(t *testing.T) {
	requirePython(t)
	res := runTicketFetch(t, map[string]any{
		"pr_url": "https://github.com/acme/repo/pull/1", "tracker_api_base": "https://jira.example.org", "scope_notes": "PROJ-12",
	}, grantEnv())
	var lines []string
	for _, l := range strings.Split(res.Block, "\n") {
		if strings.HasPrefix(l, "- ") && strings.Contains(l, ": unverifiable — ") {
			lines = append(lines, strings.TrimPrefix(l, "- "))
		}
	}
	if len(lines) != 1 {
		t.Fatalf("ticket_fetch listed %v, want the one unverifiable line", lines)
	}
	var got struct {
		Summary string `json:"summary"`
		Gate    struct {
			Blocking int `json:"blocking_count"`
		} `json:"gate"`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Errorf("decode: %v", err)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"published": true, "comments_posted": 0})
	}))
	defer srv.Close()
	refs := map[string]string{
		"vars.forge_publish_url": srv.URL, "vars.forge_publish_token": "test", "input.pr_url": "https://github.com/acme/repo/pull/1",
		"input.effective_review_mode": "mono", "vars.gate_enabled": "true", "vars.gate_severity": "high", "input.scope_files": "3",
		"input.review_scope": "code:a.go", "input.findings": "[]", "input.ticket_conformance": strings.Join(lines, "\n"),
	}
	command := regexp.MustCompile(`\{\{([^}]+)\}\}`).ReplaceAllStringFunc(toolCommand(t, "review-pr/main.bot", "publish_review"), func(ref string) string {
		return "'" + strings.ReplaceAll(refs[ref[2:len(ref)-2]], "'", `'\''`) + "'"
	})
	if out, err := exec.Command("sh", "-c", command).CombinedOutput(); err != nil {
		t.Fatalf("publish_review failed: %v\n%s", err, out)
	}
	if got.Gate.Blocking != 0 {
		t.Errorf("blocking_count = %d, want 0 — an unverifiable ticket is not a finding", got.Gate.Blocking)
	}
	visible, details, found := strings.Cut(got.Summary, "<details>")
	if !found || strings.Contains(visible, "PROJ-12") || !strings.Contains(details, "PROJ-12: unverifiable") {
		t.Errorf("the unverifiable line must sit in the collapsed details only:\n%s", got.Summary)
	}
}

func toInts(v any) []int {
	var out []int
	list, _ := v.([]any)
	for _, n := range list {
		if f, ok := n.(float64); ok {
			out = append(out, int(f))
		}
	}
	return out
}
