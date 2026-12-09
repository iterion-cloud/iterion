package bots

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// thread_read hands the agent the discussion the question replies to: the
// webhook's transcript as given, or the thread read through the server's
// pr-thread endpoint with the run's grant. These tests run its script as the
// engine renders it against the fake server of revi_converse_publish_test.go.

type threadReadOut struct {
	Transcript string `json:"transcript"`
	Source     string `json:"source"`
	Note       string `json:"note"`
}

func runThreadRead(t *testing.T, vars map[string]any, env []string) threadReadOut {
	t.Helper()
	script := renderReviConverseScript(t, "thread_read", nil, vars, publishRunURL)
	out := runScript(t, script, env)
	var res threadReadOut
	if err := json.Unmarshal(out, &res); err != nil {
		t.Fatalf("output is not thread_read_output JSON: %v (%q)", err, out)
	}
	return res
}

// A transcript the webhook injected is the thread: used as given, and the
// server is asked nothing.
func TestReviConverseThreadReadKeepsTheWebhookTranscript(t *testing.T) {
	requirePython(t)
	f := newConverseFakeServer(t)
	vars, _ := githubVars(f)
	vars["thread_context"] = "  op: why does A return 2?\n"
	res := runThreadRead(t, vars, grantEnv())
	if res.Transcript != "op: why does A return 2?" || res.Source != "webhook" || res.Note != "" {
		t.Errorf("thread_read = %+v, want the webhook's transcript as given", res)
	}
	if hits := f.seen(); len(hits) != 0 {
		t.Errorf("the server saw %+v, want no request", hits)
	}
}

// Without a transcript the thread is read through the server: one request,
// with the run's bearer, naming the grant's repository and pull request and
// the review thread (none on Forgejo, which names no thread by id); the
// comments come back in order, each with its author, and a thread past the
// server's bound says so.
func TestReviConverseThreadReadReadsTheThreadThroughTheServer(t *testing.T) {
	requirePython(t)
	for _, tc := range publishForgeCases() {
		t.Run(tc.name, func(t *testing.T) {
			for _, incomplete := range []bool{false, true} {
				f, pr := newCaseForge(t, tc)
				f.incomplete = incomplete
				f.hold("11", "review", "Revi: A returns 2 since this change (app.go:3).")
				f.hold("12", "review", "op: why?")
				res := runThreadRead(t, publishVars(tc, f.srv.URL, pr), grantEnv())
				hits := f.seen()
				if len(hits) != 1 || hits[0].Path != threadPath {
					t.Fatalf("the server saw %+v, want the one thread read", hits)
				}
				checkTarget(t, hits[0], tc.wantRepo, tc.wantNum, tc.wantDisc)
				if res.Source != "server" {
					t.Errorf("source = %q, want server", res.Source)
				}
				first, second := strings.Index(res.Transcript, "Revi: A returns 2"), strings.Index(res.Transcript, "op: why?")
				if first < 0 || second < first || !strings.Contains(res.Transcript, "iterion-bot") {
					t.Errorf("transcript = %q, want both comments in order with their author", res.Transcript)
				}
				if incomplete != strings.Contains(res.Note, "partial") {
					t.Errorf("thread complete=%v: note %q", !incomplete, res.Note)
				}
			}
		})
	}
}

// When the thread cannot be read, the transcript is empty and the note says
// why — no grant, an unusable pr_url, the server's refusal — and nothing
// fails: the agent states that the thread was not readable.
func TestReviConverseThreadReadSaysWhyItReadNothing(t *testing.T) {
	requirePython(t)
	for _, c := range []struct {
		name       string
		prPath     string
		noBearer   bool
		noEndpoint bool
		refuse     int
		wantNote   string
		wantHits   int
	}{
		{name: "no grant bearer", prPath: "/o/r/pull/42", noBearer: true, wantNote: "no pr_thread_read grant"},
		{name: "no thread endpoint", prPath: "/o/r/pull/42", noEndpoint: true, wantNote: "no pr_thread_read grant"},
		{name: "pr_url empty", prPath: "", wantNote: "pr_url is empty"},
		{name: "pr_url an issue", prPath: "/o/r/issues/4", wantNote: "not a pull-request URL"},
		{name: "the server refuses", prPath: "/o/r/pull/42", refuse: http.StatusForbidden, wantNote: "HTTP 403: forge_read_failed thread refused", wantHits: 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newConverseFakeServer(t)
			f.threadStatus = c.refuse
			pr := ""
			if c.prPath != "" {
				pr = f.srv.URL + c.prPath
			}
			vars := map[string]any{"pr_url": pr, "forge_pr_thread_url": f.srv.URL + threadPath}
			if c.noEndpoint {
				vars["forge_pr_thread_url"] = ""
			}
			env := grantEnv()
			if c.noBearer {
				env = noProxyEnv()
			}
			res := runThreadRead(t, vars, env)
			if res.Transcript != "" || res.Source != "none" || !strings.Contains(res.Note, c.wantNote) {
				t.Errorf("thread_read = %+v, want an empty transcript and a note naming %q", res, c.wantNote)
			}
			if hits := f.seen(); len(hits) != c.wantHits {
				t.Errorf("the server saw %d requests, want %d", len(hits), c.wantHits)
			}
		})
	}
}

// The chain as the engine runs it, the webhook's transcript missing:
// thread_read reads the thread through the server with the bearer the run's
// guard hands its environment, and the transcript reaches the agent's user
// message.
func TestReviConverseChainReadsTheThreadWhenTheWebhookCarriedNone(t *testing.T) {
	chainEnv(t)
	wf := reviConverseWorkflow(t)
	r := runChainWith(t, wf, chainDraft(t, wf, publishAnswer, ""), true, func(f *converseFakeServer) {
		f.hold("11", "review", "Revi: A returns 2 since this change (app.go:3).")
	}, map[string]any{"thread_context": ""})
	if r.runErr != nil {
		t.Fatalf("the run failed: %v", r.runErr)
	}
	out := r.exec.output("thread_read")
	if out == nil {
		t.Fatal("thread_read never ran")
	}
	if tr, _ := out["transcript"].(string); !strings.Contains(tr, "Revi: A returns 2 since this change") || out["source"] != "server" {
		t.Errorf("thread_read = %v, want the thread the server read", out)
	}
	reads := threadReads(r.forge.seen())
	if len(reads) == 0 || reads[0].Bearer != publishBearer {
		t.Fatalf("the first thread read = %+v, want one presenting the run's bearer", reads)
	}
	if b := reads[0].Body; b["run_id"] != chainRunID || b["repo"] != "g/p" || b["number"] != float64(7) || b["discussion_id"] != "6a1f0c" {
		t.Errorf("the thread read named %v, want run %s, g/p !7, discussion 6a1f0c", b, chainRunID)
	}
}
