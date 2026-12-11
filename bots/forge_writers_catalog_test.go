package bots

import (
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/catalogtest"
	"github.com/iterion-cloud/iterion/pkg/boardcaps"
	"github.com/iterion-cloud/iterion/pkg/bundle"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
)

// forgeWriterBots are the catalog bots that ship their work as a pull
// request: they push a branch of their own through the run's git gateway and
// open the pull request — and back-link the source issue — through the
// server's run-write endpoints, under the run's grant. None of them reads a
// forge, tracker or registry credential.
var forgeWriterBots = []string{
	"app-dev", "branch-improve-loop", "docs-refresh", "feature-dev",
	"instrument", "product-docs", "whole-improve-loop",
}

// forgeCredentialSpellings are the ways a bot reads a forge credential: the
// clone credential's name, a secret mount, and the environment tokens a forge
// CLI reads.
var forgeCredentialSpellings = []string{
	"forge_token",
	"/run/iterion/secrets/",
	"GH_TOKEN", "GITHUB_TOKEN", "GITLAB_TOKEN", "FORGEJO_TOKEN", "GITEA_TOKEN",
}

// workflowTexts is every text a compiled workflow executes or hands a model:
// each prompt body and each tool node's command, script and postcondition.
func workflowTexts(wf *ir.Workflow) map[string]string {
	out := map[string]string{}
	for name, p := range wf.Prompts {
		out["prompt "+name] = p.Body
	}
	for id, n := range wf.Nodes {
		if tn, ok := n.(*ir.ToolNode); ok {
			out["tool "+id] = tn.Command + "\n" + tn.Script + "\n" + tn.Postcondition
		}
	}
	return out
}

// TestForgeWritersHoldNoForgeCredential pins the writers' credential
// surface: no credential secret declared at all — the server seals the
// clone credential itself — and no prompt, tool body or skill that reads
// one.
func TestForgeWritersHoldNoForgeCredential(t *testing.T) {
	for _, bot := range forgeWriterBots {
		t.Run(bot, func(t *testing.T) {
			wf := compileBot(t, bot)
			if wf == nil {
				t.Fatalf("%s does not compile", bot)
			}
			var others []string
			for name := range wf.Secrets {
				lower := strings.ToLower(name)
				if strings.Contains(lower, "token") || strings.Contains(lower, "forge") {
					others = append(others, name)
				}
			}
			sort.Strings(others)
			if len(others) > 0 {
				t.Errorf("%s declares credential secrets %v: a writer reads the forge through the server with its run grant, and a tracker or registry token a model-driven run may not hold", bot, others)
			}
			texts := workflowTexts(wf)
			skills, err := filepath.Glob(filepath.Join(bot, "skills", "*.md"))
			if err != nil {
				t.Fatal(err)
			}
			for _, p := range skills {
				body, err := os.ReadFile(p)
				if err != nil {
					t.Fatal(err)
				}
				texts["skill "+filepath.Base(p)] = string(body)
			}
			var reads []string
			for where, text := range texts {
				for _, spelling := range forgeCredentialSpellings {
					if strings.Contains(text, spelling) {
						reads = append(reads, where+" names "+spelling)
					}
				}
			}
			sort.Strings(reads)
			if len(reads) > 0 {
				t.Errorf("%s reads or tells a model to read a forge credential:\n  %s", bot, strings.Join(reads, "\n  "))
			}
		})
	}
}

// TestForgeWritersOpenThePullRequestThroughTheServer pins the delivery: one
// open_pull node per writer, the same program in each, calling the pull-open
// endpoint under the run grant, and a manifest declaring the scopes that mint
// pull_open and issue_comment beside its push allowance.
func TestForgeWritersOpenThePullRequestThroughTheServer(t *testing.T) {
	manifests := loadCatalogManifests(t)
	var reference, referenceBot string
	for _, bot := range forgeWriterBots {
		wf := compileBot(t, bot)
		if wf == nil {
			t.Fatalf("%s does not compile", bot)
		}
		tn, ok := wf.Nodes["open_pull"].(*ir.ToolNode)
		if !ok {
			t.Errorf("%s has no open_pull tool node: its pull request would be opened by nothing", bot)
			continue
		}
		for _, want := range []string{"{{vars.forge_pull_open_url}}", "{{vars.forge_publish_token}}", "'X-Iterion-Run': tok"} {
			if !strings.Contains(tn.Command, want) {
				t.Errorf("%s/open_pull does not carry %q", bot, want)
			}
		}
		if reference == "" {
			reference, referenceBot = tn.Command, bot
		} else if tn.Command != reference {
			t.Errorf("%s/open_pull differs from %s/open_pull: copy the whole node across, or two writers open pull requests under different rules.\nFirst divergence:\n  %s\n  %s",
				bot, referenceBot, firstDifferingLine(reference, tn.Command), firstDifferingLine(tn.Command, reference))
		}
		m := manifests[bot]
		if m == nil || m.Forge == nil {
			t.Errorf("%s has no forge manifest block", bot)
			continue
		}
		for _, scope := range []string{bundle.ForgeScopeRepository, "pull_requests", "issues"} {
			if m.Forge.TokenScopes[scope] != "write" {
				t.Errorf("%s declares token_scopes.%s %q, want write: pull_open needs pull_requests and repository at write, issue_comment needs issues at write", bot, scope, m.Forge.TokenScopes[scope])
			}
		}
		if got := m.Forge.PushMode(); got != bundle.ForgePushBranches {
			t.Errorf("%s declares forge.push %q, want %q: pull_open serves only a run whose push allowance is branches", bot, got, bundle.ForgePushBranches)
		}
	}
}

// boardBacklinkNode is the writers' native-board back-link: a deterministic
// action node, never a model.
const boardBacklinkNode = "board_backlink"

// boardCommentHolders lists every node of wf whose effective grant holds
// board.comment, as "<kind> <id>". A model node with no `capabilities:` line
// inherits the workflow's list, so the workflow-level grant is read for it.
func boardCommentHolders(wf *ir.Workflow) []string {
	holds := func(caps []string) bool {
		for _, c := range caps {
			if strings.TrimSpace(c) == boardcaps.BoardComment {
				return true
			}
		}
		return false
	}
	effective := func(caps []string) []string {
		if caps == nil {
			return wf.Capabilities
		}
		return caps
	}
	var out []string
	for id, n := range wf.Nodes {
		switch node := n.(type) {
		case *ir.AgentNode:
			if holds(effective(node.Capabilities)) {
				out = append(out, "agent "+id)
			}
		case *ir.JudgeNode:
			if holds(effective(node.Capabilities)) {
				out = append(out, "judge "+id)
			}
		case *ir.ToolNode:
			if holds(effective(node.Capabilities)) {
				out = append(out, "tool "+id)
			}
		}
	}
	sort.Strings(out)
	return out
}

// TestForgeWritersHoldBoardCommentOnTheActionNodeAlone pins who may comment
// on the operator's board in a writer: the deterministic board_backlink
// action node, and nothing else — no agent or judge, whose input carries
// text a repository can influence, holds board.comment, and the workflow
// grants it to no node by inheritance.
func TestForgeWritersHoldBoardCommentOnTheActionNodeAlone(t *testing.T) {
	for _, bot := range forgeWriterBots {
		t.Run(bot, func(t *testing.T) {
			wf := compileBot(t, bot)
			if wf == nil {
				t.Fatalf("%s does not compile", bot)
			}
			if got, want := strings.Join(boardCommentHolders(wf), ", "), "tool "+boardBacklinkNode; got != want {
				t.Fatalf("%s: board.comment is held by [%s], want [%s] alone — a model holding board.comment can be talked into posting on the operator's board", bot, got, want)
			}
			tn := wf.Nodes[boardBacklinkNode].(*ir.ToolNode)
			if tn.Action != "board.issue.comment" {
				t.Fatalf("%s/%s runs action %q, want board.issue.comment", bot, boardBacklinkNode, tn.Action)
			}
			if got := strings.Join(tn.Capabilities, ","); got != boardcaps.BoardComment {
				t.Errorf("%s/%s declares capabilities [%s], want [%s] alone", bot, boardBacklinkNode, got, boardcaps.BoardComment)
			}
		})
	}
}

// TestForgeWritersBackLinkPostsOnlyTheServerURL pins what the back-link
// posts: on the card open_pull resolved from the launch's source, the body
// `Opened PR: <url>` with the URL the server answered open_pull — no branch
// name, no other output, no text a model or a repository wrote. All three
// links are pinned: the node's params read only its two inputs, the one edge
// into it maps those inputs from open_pull's board_ref and url alone, and
// every edge into open_pull maps source_issue_ref — the card board_ref is
// resolved from — from the launch's var, never from a model's output.
// Mutation (TestForgeWritersBackLinkGuardRefusesAModelCard): map one writer's
// source_issue_ref from an agent's output.
func TestForgeWritersBackLinkPostsOnlyTheServerURL(t *testing.T) {
	forgeWritersBackLinkGuard(t, botsDir(t))
}

// TestForgeWritersBackLinkGuardRefusesAModelCard runs the guard on a copy of
// the writers where app-dev's edge into open_pull maps source_issue_ref from
// finalize_mr, an agent: the guard must refuse it.
func TestForgeWritersBackLinkGuardRefusesAModelCard(t *testing.T) {
	tmp := t.TempDir()
	for _, bot := range forgeWriterBots {
		if err := os.CopyFS(filepath.Join(tmp, bot), os.DirFS(filepath.Join(botsDir(t), bot))); err != nil {
			t.Fatal(err)
		}
	}
	p := filepath.Join(tmp, "app-dev", "main.bot")
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	old := "    source_issue_ref: \"{{vars.source_issue_ref}}\",\n"
	if n := strings.Count(string(raw), old); n != 1 {
		t.Fatalf("mutation anchor found %d times in app-dev/main.bot, want 1", n)
	}
	mut := strings.Replace(string(raw), old, "    source_issue_ref: \"{{outputs.finalize_mr.title}}\",\n", 1)
	if err := os.WriteFile(p, []byte(mut), 0o600); err != nil {
		t.Fatal(err)
	}
	if wf := compileBotAt(t, tmp, "app-dev"); wf == nil {
		t.Fatal("the mutated app-dev does not compile: the guard would be judged on nothing")
	} else if _, ok := wf.Nodes["finalize_mr"].(*ir.AgentNode); !ok {
		t.Fatal("finalize_mr is not an agent node: the mutation reads no model output")
	}
	if errs := backLinkMappingErrors(t, tmp, "app-dev"); len(errs) == 0 {
		t.Error("the back-link guard accepts an edge into open_pull mapping source_issue_ref from a model output")
	}
}

// compileBotAt compiles dir/name/main.bot, as compileBot does for the
// catalog.
func compileBotAt(t *testing.T, dir, name string) *ir.Workflow {
	t.Helper()
	pr := catalogtest.ParseBotUnit(filepath.Join(dir, name, "main.bot"))
	if pr.File == nil {
		t.Errorf("%s: main.bot does not parse", name)
		return nil
	}
	cr := ir.Compile(pr.File)
	if cr.Workflow == nil {
		t.Errorf("%s: main.bot does not compile", name)
		return nil
	}
	return cr.Workflow
}

// backLinkMappingErrors lists how bot's edges into open_pull map
// source_issue_ref from anything but the launch's var.
func backLinkMappingErrors(t *testing.T, dir, bot string) []string {
	t.Helper()
	wf := compileBotAt(t, dir, bot)
	if wf == nil {
		return []string{bot + " does not compile"}
	}
	var errs []string
	into := 0
	for _, e := range wf.Edges {
		if e.To != "open_pull" {
			continue
		}
		into++
		got, mapped := "", false
		for _, m := range e.With {
			if m.Key == "source_issue_ref" {
				got, mapped = m.Raw, true
			}
		}
		if !mapped || got != "{{vars.source_issue_ref}}" {
			errs = append(errs, e.From+" -> open_pull maps source_issue_ref = "+strconv.Quote(got)+
				", want exactly {{vars.source_issue_ref}}: the card the back-link posts on is the launch's, never a model's choice")
		}
	}
	if into == 0 {
		errs = append(errs, "no edge reaches open_pull")
	}
	return errs
}

func forgeWritersBackLinkGuard(t *testing.T, dir string) {
	wantParams := map[string]string{
		"id":   "{{input.board_ref}}",
		"body": "Opened PR: {{input.url}}",
	}
	wantMapping := map[string]string{
		"board_ref": "{{outputs.open_pull.board_ref}}",
		"url":       "{{outputs.open_pull.url}}",
	}
	same := func(got, want map[string]string) bool {
		if len(got) != len(want) {
			return false
		}
		for k, v := range want {
			if got[k] != v {
				return false
			}
		}
		return true
	}
	for _, bot := range forgeWriterBots {
		t.Run(bot, func(t *testing.T) {
			wf := compileBotAt(t, dir, bot)
			if wf == nil {
				t.Fatalf("%s does not compile", bot)
			}
			for _, msg := range backLinkMappingErrors(t, dir, bot) {
				t.Errorf("%s: %s", bot, msg)
			}
			tn, ok := wf.Nodes[boardBacklinkNode].(*ir.ToolNode)
			if !ok {
				t.Fatalf("%s has no %s tool node", bot, boardBacklinkNode)
			}
			params := map[string]string{}
			for _, p := range tn.Params {
				params[p.Key] = p.Value
			}
			if !same(params, wantParams) {
				t.Errorf("%s/%s passes params %v, want exactly %v — the back-link posts the server's URL on the launch's card and nothing else", bot, boardBacklinkNode, params, wantParams)
			}
			var incoming []*ir.Edge
			for _, e := range wf.Edges {
				if e.To == boardBacklinkNode {
					incoming = append(incoming, e)
				}
			}
			if len(incoming) != 1 {
				t.Fatalf("%s: %d edge(s) reach %s, want the one from its fan-out", bot, len(incoming), boardBacklinkNode)
			}
			mapping := map[string]string{}
			for _, m := range incoming[0].With {
				mapping[m.Key] = m.Raw
			}
			if !same(mapping, wantMapping) {
				t.Errorf("%s: the edge into %s maps %v, want exactly %v — the card from the launch's source, the URL from the server's answer", bot, boardBacklinkNode, mapping, wantMapping)
			}
		})
	}
}
