package bots

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// grantOpenerViolations lists why a tool node's body would present the run
// grant (X-Iterion-Run) to a host a redirect names: a Python opener that
// follows redirects (urlopen, or build_opener with a handler whose
// redirect_request neither returns None nor raises, unless exempt names it),
// python-requests, a JS fetch without
// redirect "manual" or "error", a curl with -L, or wget. Empty when the body
// presents no grant, or presents it only through openers that refuse every
// redirect.
func grantOpenerViolations(body string, exempt map[string]bool) []string {
	if !strings.Contains(body, "X-Iterion-Run") {
		return nil
	}
	var out []string
	if strings.Contains(body, "urlopen(") {
		out = append(out, "urllib urlopen follows redirects")
	}
	if regexp.MustCompile(`(?m)^\s*(import requests|from requests import)`).MatchString(body) {
		out = append(out, "python-requests follows redirects")
	}
	for _, m := range regexp.MustCompile(`build_opener\(((?:[A-Za-z_][\w.]*(?:\(\))?\s*,?\s*)*)\)`).FindAllStringSubmatch(body, -1) {
		args := strings.TrimSpace(m[1])
		if args == "" {
			out = append(out, "build_opener() with no handler follows redirects")
			continue
		}
		for _, arg := range strings.Split(args, ",") {
			name := strings.TrimSuffix(strings.TrimSpace(arg), "()")
			refuses := regexp.MustCompile(`class ` + regexp.QuoteMeta(name) +
				`\(urllib\.request\.HTTPRedirectHandler\):[ \t]*\n(?:[ \t]*#[^\n]*\n)*[ \t]*def redirect_request\([^)]*\):[ \t]*\n(?:[ \t]*#[^\n]*\n)*[ \t]*(?:return None[ \t]*\n|raise )`)
			if !refuses.MatchString(body) && !exempt[name] {
				out = append(out, "build_opener("+name+"): no handler of that name whose redirect_request refuses (returns None or raises)")
			}
		}
	}
	for _, loc := range regexp.MustCompile(`\bfetch\(`).FindAllStringIndex(body, -1) {
		call := body[loc[0]:]
		if end := strings.Index(call, ");"); end >= 0 {
			call = call[:end]
		}
		if !regexp.MustCompile(`redirect:\s*["'](manual|error)["']`).MatchString(call) {
			out = append(out, "fetch() without redirect \"manual\" or \"error\" follows redirects")
		}
	}
	for _, line := range strings.Split(body, "\n") {
		if regexp.MustCompile(`\bcurl\b`).MatchString(line) && regexp.MustCompile(`\s(-L|--location)\b|\s-[A-Za-z]*L`).MatchString(line) {
			out = append(out, "curl -L follows redirects: "+strings.TrimSpace(line))
		}
		if regexp.MustCompile(`(^|[\s;|&(])wget\s`).MatchString(line) {
			out = append(out, "wget follows redirects: "+strings.TrimSpace(line))
		}
	}
	return out
}

// grantNodeFollowingOpeners names, per grant-presenting node, the opener
// handlers that follow redirects and never carry the grant, each with why.
var grantNodeFollowingOpeners = map[string]map[string]bool{
	// _SafeRedirect reads GitHub's public advisory API with no grant,
	// validating every hop; the grant request goes through _NoRedirect.
	"vuln-watch tool confirm_versions": {"_SafeRedirect": true},
}

// TestCatalogGrantOpenersFollowNoRedirect walks every catalog bot's tool
// nodes: a node presenting the run grant (X-Iterion-Run) does so only
// through an opener that refuses every redirect. A followed redirect hands
// the grant, and the body, to whatever host the Location names — the grant
// opens pull requests, publishes verdicts and arms merges in the run's name.
//
// Mutations, each red here: restore urlopen in one writer's open_pull
// (app-dev); drop `redirect: "manual"` from rgaa-review's publish fetch; make
// review-pr's publish_review NoRedirect call super() instead of returning
// None.
func TestCatalogGrantOpenersFollowNoRedirect(t *testing.T) {
	entries, err := os.ReadDir(botsDir(t))
	if err != nil {
		t.Fatal(err)
	}
	presenting := 0
	var bad []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if _, err := os.Stat(filepath.Join(botsDir(t), e.Name(), "main.bot")); err != nil {
			continue
		}
		wf := compileBot(t, e.Name())
		if wf == nil {
			continue
		}
		for name, text := range workflowTexts(wf) {
			if !strings.HasPrefix(name, "tool ") || !strings.Contains(text, "X-Iterion-Run") {
				continue
			}
			presenting++
			for _, v := range grantOpenerViolations(text, grantNodeFollowingOpeners[e.Name()+" "+name]) {
				bad = append(bad, e.Name()+" "+name+": "+v)
			}
		}
	}
	sort.Strings(bad)
	for _, b := range bad {
		t.Errorf("%s", b)
	}
	// The walk saw the grant-presenting nodes: the seven writers' open_pull,
	// the publishers and the gate-history readers.
	if presenting < 20 {
		t.Errorf("only %d tool nodes present the run grant: the walk did not read the catalog", presenting)
	}
}

// TestGrantOpenerViolationsRecognisesEachOpener pins the classifier on the
// shapes it judges, so a guard that stops recognising one fails here rather
// than passing the catalog vacuously.
func TestGrantOpenerViolationsRecognisesEachOpener(t *testing.T) {
	const refusing = "class NoRedirect(urllib.request.HTTPRedirectHandler):\n" +
		"    # never followed\n    def redirect_request(self, *args, **kwargs):\n        return None\n"
	for _, tc := range []struct {
		name, body string
		bad        bool
	}{
		{"urlopen", "h = {'X-Iterion-Run': t}\nurllib.request.urlopen(req)\n", true},
		{"refusing opener", refusing + "h = {'X-Iterion-Run': t}\nurllib.request.build_opener(NoRedirect()).open(req)\n", false},
		{"bare build_opener", "h = {'X-Iterion-Run': t}\nurllib.request.build_opener().open(req)\n", true},
		{"following handler", "class NoRedirect(urllib.request.HTTPRedirectHandler):\n    def redirect_request(self, *a, **k):\n" +
			"        return super().redirect_request(*a, **k)\nh = {'X-Iterion-Run': t}\nurllib.request.build_opener(NoRedirect()).open(req)\n", true},
		{"requests", "import requests\nh = {'X-Iterion-Run': t}\n", true},
		{"fetch follows", `await fetch(U, { method: "POST", headers: { "X-Iterion-Run": T } });`, true},
		{"fetch manual", `await fetch(U, { method: "POST", redirect: "manual", headers: { "X-Iterion-Run": T } });`, false},
		{"curl -L", "curl -sSL -H \"X-Iterion-Run: $T\" \"$U\"\n", true},
		{"curl", "curl -sS -H \"X-Iterion-Run: $T\" \"$U\"\n", false},
		{"wget", "wget --header \"X-Iterion-Run: $T\" \"$U\"\n", true},
		{"raising opener", "class Stay(urllib.request.HTTPRedirectHandler):\n    def redirect_request(self, req, fp, code, msg, hdrs, newurl):\n" +
			"        raise urllib.error.HTTPError(req.full_url, code, msg, hdrs, fp)\nh = {'X-Iterion-Run': t}\nurllib.request.build_opener(Stay).open(req)\n", false},
		{"no grant", "urllib.request.urlopen(req)\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := grantOpenerViolations(tc.body, nil); (len(got) > 0) != tc.bad {
				t.Errorf("violations %q, want bad=%v", got, tc.bad)
			}
		})
	}
}
