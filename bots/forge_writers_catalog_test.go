package bots

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/SocialGouv/iterion/pkg/boardcaps"
	"github.com/SocialGouv/iterion/pkg/bundle"
	"github.com/SocialGouv/iterion/pkg/dsl/ir"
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
// name, no other output, no text a model or a repository wrote. Both halves
// are pinned: the node's params read only its two inputs, and the one edge
// into it maps those inputs from open_pull's board_ref and url alone.
func TestForgeWritersBackLinkPostsOnlyTheServerURL(t *testing.T) {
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
			wf := compileBot(t, bot)
			if wf == nil {
				t.Fatalf("%s does not compile", bot)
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
