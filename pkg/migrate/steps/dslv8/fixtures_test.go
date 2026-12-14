package dslv8

import (
	"github.com/iterion-cloud/iterion/pkg/botsource"
)

// everyConstructBot is a v7 main.bot carrying every DSL construct v8
// removes: profile 1 (no header, a backslash literal, a prompt paragraph),
// the language aliases, an in-source preset, both safe project_root forms,
// and what only its author can settle — a tool permission:, deliverables:,
// tool_policy: and the implicit collector of C246. It imports a fragment.
const everyConstructBot = `## ---
## name: every-construct
## description: Every DSL construct v8 removes, in one stored bundle.
## ---

import "lib/tools.bot"

vars:
  target: string = "default-target"

presets:
  staging:
    target: "staging.example.com"

prompt sys:
  Review the change.

  Say what breaks.

schema s:
  ok: bool
  items: json

agent writer:
  model: "anthropic/claude-sonnet-4-5"
  backend: claw
  system: sys
  user: sys
  output: s
  tool_policy: ["read_file"]
  deliverables: ["report.md"]
  memory:
    enabled: true
    scope: notes
    project_root: false

judge checker:
  model: "anthropic/claude-sonnet-4-5"
  backend: claw
  system: sys
  user: sys
  output: s
  memory:
    enabled: true
    scope: shared
    visibility: project
    project_root: true

tool gen:
  language: node
  script: "console.log(JSON.stringify({ok: true, items: [1]}))"
  output: s
  permission: ask

tool collect:
  command: "printf 'a\nb'"
  output: s

tool refine:
  command: "echo"
  output: s

router items:
  mode: fan_out_each
  over: "{{outputs.gen.items}}"
  as: item

workflow every:
  worktree: none
  sandbox: none
  entry: gen
  gen -> shape
  shape -> checker
  checker -> items
  items -> writer
  writer -> collect
  collect -> refine
  refine -> refine as more(3) when ok
  refine -> done else
`

// everyConstructTools is the fragment the main imports: profile 1, a
// python alias and a backslash literal.
const everyConstructTools = `## Tools of the every-construct bundle.

schema shaped:
  ok: bool
  items: json

tool shape:
  language: python
  script: "print('{\"ok\": true, \"items\": []}')"
  output: shaped
`

// everyConstructManifest carries the reserved compat: bag.
const everyConstructManifest = "name: every-construct\nschema_version: 1\ncompat:\n  reserved: true\n"

// cleanBot is a profile-2 bot with nothing the fixer rewrites, and a tool
// permission: only its author can settle.
const cleanBot = `dsl: 2

schema out:
  ok: bool

tool gen:
  command: "echo"
  output: out
  permission: ask

workflow clean:
  worktree: none
  sandbox: none
  entry: gen
  gen -> done
`

// looseV7Bot is a profile-1 bot alone: no marker makes its directory a
// bundle, so no manifest can carry the floor profile 2 needs.
const looseV7Bot = `## A v7 bot with no manifest.

schema out:
  ok: bool

tool gen:
  command: "echo"
  output: out

workflow loose:
  worktree: none
  sandbox: none
  entry: gen
  gen -> done
`

// brokenBot does not parse.
const brokenBot = "workflow broken:\n  entry: \n  -> ->\n"

func everyConstructRow() botsource.BotSource {
	return botsource.BotSource{
		ID: "row-every", TenantID: "team-a", Slug: "every", Version: 3, Origin: "tenant",
		Files: map[string]string{
			"main.bot":       everyConstructBot,
			"lib/tools.bot":  everyConstructTools,
			"manifest.yaml":  everyConstructManifest,
			"skills/note.md": "A skill the rewrite never touches.\n",
		},
	}
}

func cleanRow() botsource.BotSource {
	return botsource.BotSource{
		ID: "row-clean", TenantID: "team-b", Slug: "clean", Version: 1, Origin: "tenant",
		Files: map[string]string{"main.bot": cleanBot, "manifest.yaml": "name: clean\nschema_version: 1\n"},
	}
}

func looseRow() botsource.BotSource {
	return botsource.BotSource{
		ID: "row-loose", TenantID: "team-b", Slug: "loose", Version: 2, Origin: "tenant",
		Files: map[string]string{"main.bot": looseV7Bot},
	}
}

func brokenRow() botsource.BotSource {
	return botsource.BotSource{
		ID: "row-broken", TenantID: "team-c", Slug: "broken", Version: 1, Origin: "tenant",
		Files: map[string]string{"main.bot": brokenBot, "manifest.yaml": "name: broken\nschema_version: 1\n"},
	}
}
