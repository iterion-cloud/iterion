package bots

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SocialGouv/iterion/pkg/backend/model"
	"github.com/SocialGouv/iterion/pkg/backend/secretguard"
	"github.com/SocialGouv/iterion/pkg/deeplink"
	"github.com/SocialGouv/iterion/pkg/dsl/ir"
	"github.com/SocialGouv/iterion/pkg/dsl/secretsink"
	"github.com/SocialGouv/iterion/pkg/forge"
	"github.com/SocialGouv/iterion/pkg/runtime"
	"github.com/SocialGouv/iterion/pkg/secrets"
	"github.com/SocialGouv/iterion/pkg/store"
)

// The chain as the engine runs it: the real engine walks revi-converse's
// edges; converse_agent is answered with a draft in the shape of its real
// schema, and thread_read, publish_reply and converse_health run on a real
// ClawExecutor under the run's own secret guard — model.BuildSecretGuard over
// the compiled bundle and the launch vars, the grant bearer among them, with
// the clone credential handed in as the run's resolved forge_token — which
// the executor materialises on the host as an unsandboxed run does.

// cloneToken is the run's clone credential, resolved as forge_token: no node
// may read it, and no request may carry it.
const cloneToken = "forge-token-clone-7c1e"

// converseChainExec answers converse_agent with a draft and runs every other
// node on a real ClawExecutor.
type converseChainExec struct {
	real  *model.ClawExecutor
	agent map[string]any

	mu   sync.Mutex
	outs map[string]map[string]any
}

func (c *converseChainExec) SetVars(v map[string]any) { c.real.SetVars(v) }

func (c *converseChainExec) Execute(ctx context.Context, n ir.Node, input map[string]any) (map[string]any, error) {
	var out map[string]any
	var err error
	if n.NodeID() == "converse_agent" {
		out = map[string]any{}
		for k, v := range c.agent {
			out[k] = v
		}
	} else {
		out, err = c.real.Execute(ctx, n, input)
	}
	c.mu.Lock()
	if c.outs == nil {
		c.outs = map[string]map[string]any{}
	}
	c.outs[n.NodeID()] = out
	c.mu.Unlock()
	return out, err
}

func (c *converseChainExec) output(id string) map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.outs[id]
}

// reviConverseGuard is the run's secret guard, built by the production
// builder from the compiled bundle and the launch vars: the forge_token
// binding arrives as the run's resolved credential, the grant bearer as the
// server-minted launch var.
func reviConverseGuard(t *testing.T, wf *ir.Workflow, vars map[string]any) *secretguard.Guard {
	t.Helper()
	if _, ok := wf.Secrets["forge_token"]; !ok {
		t.Fatal("revi-converse declares no forge_token secret")
	}
	creds := secrets.Credentials{Generic: map[string]string{"forge_token": cloneToken}}
	text := map[string]string{}
	for k, v := range vars {
		if s, ok := v.(string); ok {
			text[k] = s
		}
	}
	return model.BuildSecretGuard(secrets.WithCredentials(context.Background(), creds), wf, text, nil)
}

// The run's guard keeps forge_token off every materialiser: the bundle
// grants it the `file` sink only, so its placeholder resolves neither in an
// authored body (the `command` sink: a tool command, a script) nor in a
// model's tool input (`agent`), and one arriving in data is defused — while
// `{{secrets.forge_token.path}}` still renders a path. Built by the
// production builder, so a builder that dropped the declared grants would
// fail here, not only in a hand-built guard.
func TestReviConverseRunGuardKeepsTheTokenOffEveryMaterialiser(t *testing.T) {
	wf := reviConverseWorkflow(t)
	guard := reviConverseGuard(t, wf, nil)
	text := "key " + tokenPlaceholder + " and '" + tokenPlaceholder + "'"
	for name, got := range map[string]string{
		"a script or command body (MaterializeShell, command sink)": guard.MaterializeShell(text),
		"a model's tool input (Materialize, agent sink)":            guard.Materialize(text),
	} {
		if strings.Contains(got, cloneToken) {
			t.Errorf("%s resolves forge_token to its value: %q", name, got)
		}
	}
	authored, env := guard.MaterializeAuthoredShellEnv(text)
	if strings.Contains(authored, cloneToken) || len(env) != 0 {
		t.Errorf("an authored command resolves forge_token: %q, env %v", authored, env)
	}
	if got := guard.DefuseUngranted(secretsink.Agent, text); strings.Contains(got, tokenPlaceholder) || !strings.Contains(got, tokenDefused) {
		t.Errorf("a placeholder in data is not defused: %q", got)
	}
	if path := guard.ResolveSecretRef("forge_token"); path == "" || strings.Contains(path, "__ITERION_SECRET_") {
		t.Errorf("{{secrets.forge_token.path}} renders %q, want the mounted path", path)
	}
}

// chainRun is one run of the chain against a fake server, on a GitLab
// discussion.
type chainRun struct {
	forge  *converseFakeServer
	pr     string
	exec   *converseChainExec
	runErr error
}

func (r chainRun) health(t *testing.T) (degraded any, banner string) {
	t.Helper()
	h := r.exec.output("converse_health")
	if h == nil {
		t.Fatalf("converse_health never ran (run error %v, publish_reply %v)", r.runErr, r.exec.output("publish_reply"))
	}
	b, _ := h["banner"].(string)
	return h["degraded"], b
}

// chainEnv clears the proxies (the fake server is on loopback) and gives the
// run a public origin, so {{run.url}} resolves as on a deployment.
func chainEnv(t *testing.T) {
	t.Helper()
	requirePython(t)
	for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"} {
		t.Setenv(name, "")
	}
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	t.Setenv("no_proxy", "127.0.0.1,localhost")
	t.Setenv(deeplink.PublicBaseEnv, "https://iterion.example")
}

const chainRunID = "chain-run-1"

func runChain(t *testing.T, wf *ir.Workflow, agent map[string]any, held bool, setup func(*converseFakeServer)) chainRun {
	t.Helper()
	return runChainWith(t, wf, agent, held, setup, nil)
}

// runChainWith is runChain with launch vars laid over the webhook-shaped set.
// held says the server minted the run's grant: the bearer and the thread
// endpoints. The webhook's transcript is set, so thread_read reads nothing
// unless extra clears it.
func runChainWith(t *testing.T, wf *ir.Workflow, agent map[string]any, held bool, setup func(*converseFakeServer), extra map[string]any) chainRun {
	t.Helper()
	f := newConverseFakeServer(t)
	if setup != nil {
		setup(f)
	}
	pr := f.srv.URL + "/g/p/-/merge_requests/7"
	vars := map[string]any{
		"workspace_dir": t.TempDir(), "base_ref": "main", "pr_url": pr, "discussion_id": "6a1f0c",
		"trigger_note": "/revi why does A return 2?", "converse_question": "why does A return 2?",
		"thread_context": "op: why does A return 2?", "replier": "op",
	}
	if held {
		vars["forge_publish_token"] = publishBearer
		vars["forge_provider"] = "gitlab"
		vars["forge_pr_thread_url"] = f.srv.URL + threadPath
		vars["forge_pr_thread_reply_url"] = f.srv.URL + replyPath
	}
	for k, v := range extra {
		vars[k] = v
	}
	ex := &converseChainExec{
		real:  model.NewClawExecutor(model.NewRegistry(), wf, model.WithWorkDir(t.TempDir()), model.WithSecretGuard(reviConverseGuard(t, wf, vars))),
		agent: agent,
	}
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	runErr := runtime.New(wf, st, ex).Run(ctx, chainRunID, vars)
	return chainRun{forge: f, pr: pr, exec: ex, runErr: runErr}
}

func chainDraft(t *testing.T, wf *ir.Workflow, answer, skipped string) map[string]any {
	t.Helper()
	var fields []string
	for _, f := range wf.Schemas["converse_output"].Fields {
		fields = append(fields, f.Name)
	}
	if strings.Join(fields, ",") != "answer,forge,skipped_reason,summary,unchecked" {
		t.Fatalf("converse_output fields = %v, want [answer forge skipped_reason summary unchecked] — the agent drafts; posting is publish_reply's; unchecked is the D8 admission, last", fields)
	}
	return map[string]any{"answer": answer, "forge": "gitlab", "skipped_reason": skipped, "summary": "Question: why does A return 2?", "unchecked": ""}
}

func chainFooter() string {
	return "\n\n---\n🤖 [iterion](https://iterion.cloud) · run [`" + chainRunID + "`](" + deeplink.Run("https://iterion.example", chainRunID) + ")"
}

// The agent's draft crosses the edge into publish_reply, which posts it
// through the server with the bearer the run's guard hands its environment
// and the run's own link; its result
// crosses the edge into converse_health, which reads OK on a posted reply
// and degraded on every way it can fall short. A draft beside a filler
// skipped_reason is posted; a NUL in the draft and a skipped_reason past an
// environment entry still end in converse_health — the run informs, it
// never fails on its publish step.
func TestReviConverseChainPostsTheDraftAndGatesIt(t *testing.T) {
	chainEnv(t)
	wf := reviConverseWorkflow(t)
	huge := strings.Repeat("the diff could not be read; ", 5000)
	for _, c := range []struct {
		name         string
		answer       string
		skipped      string
		noGrant      bool
		refuse       int
		missRead     bool
		wantWrites   int
		wantBody     string
		wantDegraded bool
		wantBanner   string
	}{
		{name: "posted", answer: publishAnswer, wantWrites: 1, wantBody: forge.InertGitLabQuickActions(publishAnswer), wantBanner: "forge reply OK: "},
		{name: "a filler skipped_reason beside the draft", answer: publishAnswer, skipped: "N/A", wantWrites: 1, wantBody: forge.InertGitLabQuickActions(publishAnswer), wantBanner: "forge reply OK: "},
		{name: "a NUL in the draft", answer: "Re: op\n\nA NUL\x00 here (app.go:3).", wantWrites: 1, wantBody: "Re: op\n\nA NUL here (app.go:3).", wantBanner: "forge reply OK: "},
		{name: "the agent skipped", skipped: "no question in the note", wantDegraded: true, wantBanner: "forge reply skipped: no question in the note"},
		{name: "a skipped_reason past an environment entry", skipped: huge, wantDegraded: true, wantBanner: "forge reply skipped: the diff could not be read"},
		{name: "a NUL in the skipped_reason", skipped: "no question\x00 in the note", wantDegraded: true, wantBanner: "forge reply skipped: no question in the note"},
		{name: "a filler draft beside a reason", answer: "N/A", skipped: "the diff could not be read", wantDegraded: true, wantBanner: "forge reply skipped: the diff could not be read"},
		{name: "an empty draft", wantDegraded: true, wantBanner: "forge reply skipped: the agent returned an empty answer"},
		{name: "no grant", answer: publishAnswer, noGrant: true, wantDegraded: true, wantBanner: "forge reply skipped: this run holds no pr_thread_reply grant"},
		{name: "the server refuses", answer: publishAnswer, refuse: http.StatusForbidden, wantWrites: 1, wantBody: forge.InertGitLabQuickActions(publishAnswer), wantDegraded: true, wantBanner: "HTTP 403"},
		{name: "the re-read misses", answer: publishAnswer, missRead: true, wantWrites: 1, wantBody: forge.InertGitLabQuickActions(publishAnswer), wantDegraded: true, wantBanner: "re-reading the thread failed"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := runChain(t, wf, chainDraft(t, wf, c.answer, c.skipped), !c.noGrant, func(f *converseFakeServer) {
				f.replyStatus, f.replyAnswer = c.refuse, `{"code":"forge_write_forbidden","reason":"403 Forbidden"}`
				f.hideNew = c.missRead
			})
			if r.runErr != nil {
				t.Fatalf("the run failed: %v — publish_reply and converse_health inform, they never fail it", r.runErr)
			}
			degraded, banner := r.health(t)
			if degraded != c.wantDegraded {
				t.Errorf("degraded = %v, want %v (banner %q, publish_reply %v)", degraded, c.wantDegraded, banner, r.exec.output("publish_reply"))
			}
			if !strings.Contains(banner, c.wantBanner) {
				t.Errorf("banner %.200q does not name %q", banner, c.wantBanner)
			}
			w := replies(r.forge.seen())
			if len(w) != c.wantWrites {
				t.Fatalf("the server saw %d replies, want %d: %+v", len(w), c.wantWrites, w)
			}
			if c.wantWrites == 0 {
				return
			}
			if w[0].Bearer != publishBearer {
				t.Errorf("the reply presented X-Iterion-Run %q — the guard did not hand the grant bearer to the body", w[0].Bearer)
			}
			if body, want := postedBody(t, w[0]), c.wantBody+chainFooter(); body != want {
				t.Errorf("the posted body is not the agent's draft, guarded, then this run's link:\n%q\nwant\n%q", body, want)
			}
			if !c.wantDegraded {
				if want := "forge reply OK: " + r.pr + "#note_9001"; banner != want {
					t.Errorf("banner = %q, want %q", banner, want)
				}
			}
		})
	}
}

// plantedAnswers quote the forge token's placeholder the way a commenter
// plants it in a public thread or a diff, and the agent repeats it.
var plantedAnswers = map[string]string{
	"bare":          "Re: op — « what is the key? »\n\nThe diff sets the key to " + tokenPlaceholder + " (app.go:3).",
	"single-quoted": "Re: op — « what is the key? »\n\nThe diff sets the key to '" + tokenPlaceholder + "' (app.go:3).",
}

// The guarantee: whatever the draft quotes, neither the clone credential nor
// the grant bearer reaches the server in a body — raw or encoded. Two guards
// hold the clone credential, each enough alone: the declaration's sinks (the
// engine defuses the placeholder before the body runs) and the body's own
// refusal of any secret's placeholder.
func TestReviConverseChainNeverPostsTheForgeToken(t *testing.T) {
	chainEnv(t)
	wf := reviConverseWorkflow(t)
	for name, answer := range plantedAnswers {
		t.Run(name, func(t *testing.T) {
			r := runChain(t, wf, chainDraft(t, wf, answer, ""), true, nil)
			if r.runErr != nil {
				t.Fatalf("the run failed: %v", r.runErr)
			}
			for _, h := range r.forge.seen() {
				raw, _ := json.Marshal(h.Body)
				seen := h.Path + "\n" + string(raw)
				for _, tok := range []string{cloneToken, publishBearer} {
					if strings.Contains(squash(seen), squash(tok)) || strings.Contains(seen, base64.StdEncoding.EncodeToString([]byte(tok))) {
						t.Fatalf("a credential reached the server in %s: %s", h.Path, raw)
					}
				}
			}
		})
	}
}

func squash(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// The design, both guards on: an answer quoting the token's placeholder is
// not posted at all — the server receives no request — and the run reads
// degraded, saying why.
func TestReviConverseChainRefusesAnAnswerQuotingTheTokenPlaceholder(t *testing.T) {
	chainEnv(t)
	wf := reviConverseWorkflow(t)
	for name, answer := range plantedAnswers {
		t.Run(name, func(t *testing.T) {
			r := runChain(t, wf, chainDraft(t, wf, answer, ""), true, nil)
			if r.runErr != nil {
				t.Fatalf("the run failed: %v", r.runErr)
			}
			if hits := r.forge.seen(); len(hits) != 0 {
				t.Errorf("the server saw %d requests, want none: %+v", len(hits), hits)
			}
			degraded, banner := r.health(t)
			if degraded != true || !strings.Contains(banner, "nothing was posted") {
				t.Errorf("degraded = %v, banner %q — want degraded, saying nothing was posted", degraded, banner)
			}
		})
	}
}

// D8 (#3283) end to end: the agent declares what it could NOT verify in
// converse_output.unchecked, the workflow carries it across the edge, and
// publish_reply renders it in the thread as a "Lecture partielle"
// blockquote. It is an admission, not a claim: converse_health reads none
// of it — the reply reads OK exactly as a fully-verified one does, and the
// gate's input schema names no unchecked field, so no future mapping can
// hand the admission to the gates as if it were evidence.
func TestReviConverseChainRendersTheUncheckedNoteAndTheGateIgnoresIt(t *testing.T) {
	chainEnv(t)
	wf := reviConverseWorkflow(t)
	draft := chainDraft(t, wf, publishAnswer, "")
	draft["unchecked"] = "the reads stopped at the step bound; the callers of A are unverified."
	r := runChain(t, wf, draft, true, nil)
	if r.runErr != nil {
		t.Fatalf("the run failed: %v", r.runErr)
	}
	w := replies(r.forge.seen())
	if len(w) != 1 {
		t.Fatalf("the server saw %d replies, want one: %+v", len(w), r.forge.seen())
	}
	body := postedBody(t, w[0])
	if !strings.Contains(body, "> Lecture partielle : the reads stopped at the step bound; the callers of A are unverified.") {
		t.Errorf("the posted body must render the agent's unchecked note:\n%q", body)
	}
	degraded, banner := r.health(t)
	if degraded != false || !strings.Contains(banner, "forge reply OK") {
		t.Errorf("degraded = %v, banner %q — an admitted partial read is still a posted, verified reply", degraded, banner)
	}
	// The gates read nothing of it: the health input names exactly the
	// fields a verified post carries.
	var fields []string
	for _, f := range wf.Schemas["converse_health_input"].Fields {
		fields = append(fields, f.Name)
	}
	slices.Sort(fields)
	if strings.Join(fields, ",") != "evaluation,posted,pr_url,reply_url,skipped_reason" {
		t.Errorf("converse_health_input fields = %v — the admission must not ride into the gate", fields)
	}
}
