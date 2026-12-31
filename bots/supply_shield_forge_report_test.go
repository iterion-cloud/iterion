package bots

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/iterion-cloud/iterion/internal/catalogtest"
	"github.com/iterion-cloud/iterion/pkg/bundle"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
)

// The two shield bots publish their report through the server's run grant:
// forge_report is a deterministic tool node presenting the grant's bearer to
// publish-review, and neither bot holds a forge token. One case per guard,
// each on both bots.

var shieldBots = []string{"supply-shield", "supply-shield-cve"}

const (
	shieldBearer    = "grant-bearer-7f3a"
	shieldRunID     = "run-abc"
	shieldRunURL    = "https://iterion.example/studio/runs/run-abc"
	shieldPRURL     = "https://github.com/acme/widgets/pull/7"
	shieldReview    = "https://github.com/acme/widgets/pull/7#pullrequestreview-1"
	shieldBearerEnv = "__ITERION_SECRET_forge_publish_token__"
	shieldPublish   = "/api/v1/forge/publish-review"
)

// shieldTokenEnv are the forge tokens the bots used to read from their
// environment. Each run below sets them to sentinels a request must never
// carry.
var shieldTokenEnv = []string{"GH_TOKEN", "GITHUB_TOKEN", "GITLAB_TOKEN", "FORGEJO_TOKEN", "GITEA_TOKEN"}

// shieldDiff adds evil-pkg@2.1.0 to package-lock.json: the hunk's new side
// starts at line 10, so the "node_modules/evil-pkg" line is new-file line 13.
const shieldDiff = "### package-lock.json\n" +
	"diff --git a/package-lock.json b/package-lock.json\n" +
	"index 1111111..2222222 100644\n" +
	"--- a/package-lock.json\n" +
	"+++ b/package-lock.json\n" +
	"@@ -10,6 +10,10 @@\n" +
	"     \"node_modules/aaa\": {\n" +
	"-      \"version\": \"0.9.0\"\n" +
	"+      \"version\": \"1.0.0\"\n" +
	"     },\n" +
	"+    \"node_modules/evil-pkg\": {\n" +
	"+      \"version\": \"2.1.0\",\n" +
	"+      \"resolved\": \"https://registry.npmjs.org/evil-pkg/-/evil-pkg-2.1.0.tgz\"\n" +
	"+    },\n" +
	"     \"node_modules/zzz\": {\n"

const shieldEvilLine = 13

var shieldVerdicts = []map[string]any{
	{"ecosystem": "npm", "name": "lodash", "version": "4.17.21", "risk_level": "LOW", "summary": "clean (cached)"},
	{"ecosystem": "npm", "name": "foo", "version": "1.4.0", "risk_level": "MEDIUM", "summary": "install hook writes a cache file"},
	{"ecosystem": "npm", "name": "evil-pkg", "version": "2.1.0", "risk_level": "HIGH", "summary": "postinstall fetch-and-eval",
		"flags": []map[string]any{{"type": "install-hook", "severity": "high", "description": "postinstall fetches and evals"}}},
	{"ecosystem": "npm", "name": "ghost-pkg", "version": "3.0.0", "risk_level": "HIGH", "summary": "not in the diff"},
}

// shieldForgeScript extracts forge_report's script body from a compiled
// bundle and checks it is a deterministic python tool node.
func shieldForgeScript(t *testing.T, bot string) string {
	t.Helper()
	pr := catalogtest.ParseBotUnit(filepath.Join(bot, "main.bot"))
	if pr.File == nil {
		t.Fatalf("%s: parse produced no File", bot)
	}
	cr := ir.Compile(pr.File)
	if cr.Workflow == nil {
		t.Fatalf("%s: compile produced no Workflow", bot)
	}
	tn, ok := cr.Workflow.Nodes["forge_report"].(*ir.ToolNode)
	if !ok {
		t.Fatalf("%s: forge_report is %T, want a deterministic *ir.ToolNode", bot, cr.Workflow.Nodes["forge_report"])
	}
	if tn.Language != "py" || strings.TrimSpace(tn.Script) == "" {
		t.Fatalf("%s: forge_report is not a py script node (language %q)", bot, tn.Language)
	}
	return tn.Script
}

type shieldRun struct {
	prURL, pubURL, runURL, runID, marker string
	withBearer                           bool
}

func defaultShieldRun(pubURL string) shieldRun {
	return shieldRun{prURL: shieldPRURL, pubURL: pubURL, runURL: shieldRunURL, runID: shieldRunID, marker: "", withBearer: true}
}

// runShieldForgeReport renders the script as the engine does (every ref a
// JSON literal) and runs it under `python3 -I` with the bearer in its
// environment, beside sentinel forge tokens.
func runShieldForgeReport(t *testing.T, bot string, r shieldRun) map[string]any {
	t.Helper()
	enc := func(v any) string {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	marker := r.marker
	if marker == "" {
		marker = bot
	}
	subs := map[string]string{
		"{{input.verdicts}}":         enc(shieldVerdicts),
		"{{input.summary}}":          enc("⚠ Coverage: js-x-ray ran. One HIGH package."),
		"{{input.diff_text}}":        enc(shieldDiff),
		"{{input.sarif_path}}":       enc("/scratch/" + bot + ".sarif.json"),
		"{{input.report_path}}":      enc("/scratch/" + bot + "-findings.md"),
		"{{input.forge_marker}}":     enc(marker),
		"{{vars.pr_url}}":            enc(r.prURL),
		"{{vars.forge_publish_url}}": enc(r.pubURL),
		"{{vars.forge_provider}}":    enc("github"),
		"{{run.url}}":                enc(r.runURL),
		"{{run.id}}":                 enc(r.runID),
	}
	body := shieldForgeScript(t, bot)
	for ref, val := range subs {
		body = strings.ReplaceAll(body, ref, val)
	}
	if i := strings.Index(body, "{{"); i >= 0 {
		t.Fatalf("%s: unsubstituted ref near %q", bot, body[i:min(len(body), i+40)])
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "forge_report.py")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("python3", "-I", path)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "NO_PROXY=*", "no_proxy=*"}
	for _, k := range shieldTokenEnv {
		cmd.Env = append(cmd.Env, k+"=leak-"+strings.ToLower(k))
	}
	if r.withBearer {
		cmd.Env = append(cmd.Env, shieldBearerEnv+"="+shieldBearer)
	}
	raw, err := cmd.Output()
	if err != nil {
		t.Fatalf("%s: forge_report: %v: %s", bot, err, raw)
	}
	var res map[string]any
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatalf("%s: forge_report output is not JSON: %v (%q)", bot, err, raw)
	}
	for _, k := range []string{"posted", "mode", "comment_ref", "sarif_uploaded", "sarif_reason", "inline_comments", "summary"} {
		if _, ok := res[k]; !ok {
			t.Fatalf("%s: forge_report_output lacks %q: %v", bot, k, res)
		}
	}
	if res["sarif_uploaded"] != false || !strings.Contains(res["sarif_reason"].(string), "no run-grant capability uploads SARIF") {
		t.Fatalf("%s: the SARIF upload must be reported as not done, with its reason: %v", bot, res)
	}
	return res
}

// shieldRecorder is a stub iterion endpoint recording every request.
type shieldRecorder struct {
	mu   sync.Mutex
	hits []shieldHit
}

type shieldHit struct {
	method, path string
	header       http.Header
	body         []byte
}

func (rec *shieldRecorder) server(t *testing.T, answer func(w http.ResponseWriter, r *http.Request)) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		rec.mu.Lock()
		rec.hits = append(rec.hits, shieldHit{r.Method, r.URL.Path, r.Header.Clone(), b})
		rec.mu.Unlock()
		answer(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func (rec *shieldRecorder) all() []shieldHit {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	return append([]shieldHit(nil), rec.hits...)
}

func publishedAnswer(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"published":true,"provider":"github","review_url":"`+shieldReview+`","comments_posted":1,"verified":true}`)
}

// The report goes to the minted endpoint with the env bearer and the run's
// id, as one review: the summary table, the run footer, and an inline
// comment on the lockfile line that brought the HIGH package. No forge
// token from the environment rides the request.
//
// Mutations (main.bot, both copies) and the assertion each reddens: read
// GH_TOKEN instead of the grant placeholder (the X-Iterion-Run check); drop
// run_id from the payload (the run_id check); start the hunk's new side one
// line early (the anchor line check).
func TestSupplyShieldForgeReportPublishesThroughTheRunGrant(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not on PATH")
	}
	for _, bot := range shieldBots {
		t.Run(bot, func(t *testing.T) {
			rec := &shieldRecorder{}
			srv := rec.server(t, publishedAnswer)
			res := runShieldForgeReport(t, bot, defaultShieldRun(srv.URL+shieldPublish))
			hits := rec.all()
			if len(hits) != 1 {
				t.Fatalf("want exactly one call to the endpoint, got %d", len(hits))
			}
			h := hits[0]
			if h.method != http.MethodPost || h.path != shieldPublish {
				t.Fatalf("call went to %s %s, want POST %s", h.method, h.path, shieldPublish)
			}
			if got := h.header.Get("X-Iterion-Run"); got != shieldBearer {
				t.Fatalf("X-Iterion-Run = %q, want the grant bearer from %s", got, shieldBearerEnv)
			}
			wire := string(h.body)
			for k, v := range h.header {
				wire += k + ":" + strings.Join(v, ",") + "\n"
			}
			if strings.Contains(wire, "leak-") {
				t.Fatalf("a forge token from the environment rode the request: %s", wire)
			}
			var req struct {
				RunID    string `json:"run_id"`
				PRURL    string `json:"pr_url"`
				Mode     string `json:"mode"`
				Summary  string `json:"summary"`
				Comments []struct {
					Path string `json:"path"`
					Line int    `json:"line"`
					Body string `json:"body"`
				} `json:"comments"`
			}
			if err := json.Unmarshal(h.body, &req); err != nil {
				t.Fatalf("request body is not JSON: %v", err)
			}
			if req.RunID != shieldRunID {
				t.Fatalf("run_id = %q, want %q", req.RunID, shieldRunID)
			}
			if req.PRURL != shieldPRURL || req.Mode != "inline" {
				t.Fatalf("pr_url %q mode %q, want %q inline", req.PRURL, req.Mode, shieldPRURL)
			}
			if !strings.HasPrefix(req.Summary, "<!-- "+bot+" -->\n") {
				t.Fatalf("summary does not open with the marker: %q", req.Summary[:min(80, len(req.Summary))])
			}
			high, med := strings.Index(req.Summary, "`evil-pkg@2.1.0`"), strings.Index(req.Summary, "`foo@1.4.0`")
			if high < 0 || med < 0 || high > med {
				t.Fatalf("summary must list every package, HIGH before MEDIUM: %q", req.Summary)
			}
			footer := "\n\n---\n🤖 [iterion](https://iterion.cloud) · run [`" + shieldRunID + "`](" + shieldRunURL + ")"
			if !strings.HasSuffix(req.Summary, footer) {
				t.Fatalf("summary does not end with the run footer: %q", req.Summary)
			}
			if len(req.Comments) != 1 {
				t.Fatalf("want one inline comment (the HIGH package the diff brings), got %d: %+v", len(req.Comments), req.Comments)
			}
			c := req.Comments[0]
			if c.Path != "package-lock.json" || c.Line != shieldEvilLine {
				t.Fatalf("inline comment anchored at %s:%d, want package-lock.json:%d", c.Path, c.Line, shieldEvilLine)
			}
			if !strings.Contains(c.Body, "`evil-pkg@2.1.0`") || !strings.HasSuffix(c.Body, footer) {
				t.Fatalf("inline comment body lacks the package or the footer: %q", c.Body)
			}
			if res["posted"] != true || res["mode"] != "github" || res["comment_ref"] != shieldReview || res["inline_comments"] != float64(1) {
				t.Fatalf("output does not report the published review: %v", res)
			}
		})
	}
}

// Without a pull request, a grant or a bearer the node posts nothing and
// says which one is missing; it never fails the run.
//
// Mutations (main.bot, both copies): drop the pr_url check (the no-pr_url
// case posts); drop the bearer half of the grant check (the no-bearer case
// posts with an empty header).
func TestSupplyShieldForgeReportStaysLocalWithoutAGrant(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not on PATH")
	}
	for _, bot := range shieldBots {
		for _, tc := range []struct {
			name   string
			mutate func(r *shieldRun)
			reason string
		}{
			{"no pr_url", func(r *shieldRun) { r.prURL = "" }, "names no pull request"},
			{"no endpoint", func(r *shieldRun) { r.pubURL = "" }, "minted no publish grant"},
			{"no bearer", func(r *shieldRun) { r.withBearer = false }, "minted no publish grant"},
		} {
			t.Run(bot+"/"+tc.name, func(t *testing.T) {
				rec := &shieldRecorder{}
				srv := rec.server(t, publishedAnswer)
				r := defaultShieldRun(srv.URL + shieldPublish)
				tc.mutate(&r)
				res := runShieldForgeReport(t, bot, r)
				if n := len(rec.all()); n != 0 {
					t.Fatalf("the node called the endpoint %d time(s) without a grant", n)
				}
				if res["posted"] != false || res["mode"] != "local-only" {
					t.Fatalf("want posted=false mode=local-only, got %v", res)
				}
				if s, _ := res["summary"].(string); !strings.Contains(s, tc.reason) || !strings.Contains(s, "the report stays at") {
					t.Fatalf("summary does not say why (%q) and where the report stays: %q", tc.reason, s)
				}
			})
		}
	}
}

// The bearer is presented only to a publish-review endpoint.
//
// Mutation (main.bot, both copies): drop the ENDPOINT check.
func TestSupplyShieldForgeReportRefusesAForeignEndpoint(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not on PATH")
	}
	for _, bot := range shieldBots {
		t.Run(bot, func(t *testing.T) {
			rec := &shieldRecorder{}
			srv := rec.server(t, publishedAnswer)
			res := runShieldForgeReport(t, bot, defaultShieldRun(srv.URL+"/collect"))
			if n := len(rec.all()); n != 0 {
				t.Fatalf("the bearer was presented to a foreign endpoint (%d call(s))", n)
			}
			if s, _ := res["summary"].(string); res["posted"] != false || !strings.Contains(s, "is not an iterion publish-review endpoint") {
				t.Fatalf("want a local-only refusal naming the endpoint, got %v", res)
			}
		})
	}
}

// A redirect from the endpoint is not followed: the bearer never reaches the
// host the answer names, and the run reports the refusal.
//
// Mutation (main.bot, both copies): open the request with
// urllib.request.urlopen instead of the NoRedirect opener.
func TestSupplyShieldForgeReportFollowsNoRedirect(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not on PATH")
	}
	for _, bot := range shieldBots {
		t.Run(bot, func(t *testing.T) {
			elsewhere := &shieldRecorder{}
			other := elsewhere.server(t, publishedAnswer)
			rec := &shieldRecorder{}
			srv := rec.server(t, func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, other.URL+shieldPublish, http.StatusFound)
			})
			res := runShieldForgeReport(t, bot, defaultShieldRun(srv.URL+shieldPublish))
			if n := len(elsewhere.all()); n != 0 {
				t.Fatalf("the redirect was followed: the other host got %d call(s)", n)
			}
			if s, _ := res["summary"].(string); res["posted"] != false || res["mode"] != "publish-failed" || !strings.Contains(s, "HTTP 302") {
				t.Fatalf("want publish-failed naming the 302, got %v", res)
			}
		})
	}
}

// A refusal from the server is reported with its answer, never as a post.
//
// Mutation (main.bot, both copies): answer out(True, …) on an HTTPError.
func TestSupplyShieldForgeReportReportsARefusal(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not on PATH")
	}
	for _, bot := range shieldBots {
		t.Run(bot, func(t *testing.T) {
			rec := &shieldRecorder{}
			srv := rec.server(t, func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, "grant_bound_to_no_pull_request", http.StatusForbidden)
			})
			res := runShieldForgeReport(t, bot, defaultShieldRun(srv.URL+shieldPublish))
			s, _ := res["summary"].(string)
			if res["posted"] != false || res["mode"] != "publish-failed" || !strings.Contains(s, "HTTP 403") || !strings.Contains(s, "grant_bound_to_no_pull_request") {
				t.Fatalf("want publish-failed carrying the server's answer, got %v", res)
			}
		})
	}
}

// A caller-chosen run id is a link label only when plain, and no address
// means no link.
//
// Mutation (main.bot, both copies): take the run id as the label without
// the plain-id match.
func TestSupplyShieldForgeReportRunFooter(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not on PATH")
	}
	for _, bot := range shieldBots {
		for _, tc := range []struct {
			name, runURL, runID, want, absent string
		}{
			{"markdown id", shieldRunURL, "x](https://evil.example", "· run [this run](" + shieldRunURL + ")", "evil.example"},
			{"no address", "", shieldRunID, "\n\n---\n🤖 iterion · run `" + shieldRunID + "`", "]("},
		} {
			t.Run(bot+"/"+tc.name, func(t *testing.T) {
				rec := &shieldRecorder{}
				srv := rec.server(t, publishedAnswer)
				r := defaultShieldRun(srv.URL + shieldPublish)
				r.runURL, r.runID = tc.runURL, tc.runID
				runShieldForgeReport(t, bot, r)
				hits := rec.all()
				if len(hits) != 1 {
					t.Fatalf("want one call, got %d", len(hits))
				}
				var req struct {
					Summary string `json:"summary"`
				}
				if err := json.Unmarshal(hits[0].body, &req); err != nil {
					t.Fatal(err)
				}
				foot := req.Summary[strings.LastIndex(req.Summary, "\n\n---\n"):]
				if !strings.HasSuffix(req.Summary, tc.want) || strings.Contains(foot, tc.absent) {
					t.Fatalf("footer %q: want suffix %q and no %q", foot, tc.want, tc.absent)
				}
			})
		}
	}
}

// Neither bot holds a forge credential: no secret declared, no token passed
// into the sandbox, no environment read but the grant's placeholder, and a
// manifest forge section declaring no token scope, no push and no secret.
//
// Mutations (one at a time): re-add `GH_TOKEN: "${localEnv:GH_TOKEN}"` to
// the sandbox env; declare `secrets: forge_token`; read
// os.environ.get("GITHUB_TOKEN") in forge_report; add `secret: forge_token`
// to a manifest.
func TestSupplyShieldBotsHoldNoForgeToken(t *testing.T) {
	envRead := regexp.MustCompile(`os\.environ(\.get)?\s*[\[(]\s*["']([^"']*)["']`)
	for _, bot := range shieldBots {
		t.Run(bot, func(t *testing.T) {
			wf := compileBot(t, bot)
			if wf == nil {
				t.Fatal("does not compile")
			}
			if len(wf.Secrets) != 0 {
				t.Fatalf("declares secrets %v, want none", wf.Secrets)
			}
			src := string(readFileOrFail(t, filepath.Join(bot, "main.bot")))
			for _, name := range shieldTokenEnv {
				if strings.Contains(src, name) {
					t.Fatalf("main.bot names %s", name)
				}
			}
			if strings.Contains(src, "localEnv:") {
				t.Fatalf("main.bot passes a host environment variable into the sandbox")
			}
			script := shieldForgeScript(t, bot)
			reads := envRead.FindAllStringSubmatch(script, -1)
			if len(reads) != 1 || reads[0][2] != shieldBearerEnv {
				t.Fatalf("forge_report reads the environment %v, want only %s", reads, shieldBearerEnv)
			}
			m, err := bundle.LoadManifest(filepath.Join(bot, "manifest.yaml"))
			if err != nil {
				t.Fatal(err)
			}
			if m.Forge == nil {
				t.Fatal("manifest declares no forge section")
			}
			if m.Forge.Secret != "" || m.Forge.PushMode() != bundle.ForgePushNone {
				t.Fatalf("forge.secret %q push %q, want no secret and push none", m.Forge.Secret, m.Forge.PushMode())
			}
			// publish-review is served to every pull-request grant; a
			// pull_requests scope would mint the thread read and reply this
			// bot never calls.
			if len(m.Forge.TokenScopes) != 0 {
				t.Fatalf("forge.token_scopes %v, want none", m.Forge.TokenScopes)
			}
		})
	}
}
