package removed

// dslConstructs are the DSL constructs the v8 pruning removes (lot L4,
// #3538): the table `iterion fix --to v8` keys every rewrite and every
// report on, and the one the compiler's typed refusal reads when the units
// that remove them land. Until then the table declares only: nothing here
// refuses a construct, and every one still compiles and runs on 7.x.
//
// Name is the construct as a source spells it, one lookup key each: a
// property or block keyword (`project_root`, `presets`); a property removed
// from one declaration kind while it stays valid on others, qualified by
// that kind (`tool.permission` — an agent's `permission:` stays); a value of
// a property, joined to it by a colon (`language:node`, `dsl:1` for syntax
// profile 1, the profile of a file with no header); and a construct no
// keyword names by the diagnostic that names its shape (`C246`).
//
// `images:` and `full_access:` are not declared: their removal waits on the
// audit of decision L3-a (unit L4-11).
var dslConstructs = []Removed{
	{
		Kind:      KindDSL,
		Name:      "dsl:1",
		RemovedIn: V8,
		Remedy: "Declare `dsl: 2` as the file's first significant line: `iterion fix --to v8` writes it, re-spells every " +
			"quoted literal holding a backslash so its value does not change, removes the strict-escape directive, and " +
			"names the prompts whose blank lines now reach the model.",
		Anchor: "syntax-profile-1-dsl1",
	},
	{
		Kind:      KindDSL,
		Name:      "project_root",
		RemovedIn: V8,
		Remedy: "Drop `project_root:` from the memory block: `false` is the default and `true` beside `visibility:` adds " +
			"nothing. Where `project_root: true` stands alone, write `visibility: project`, knowing it reads the same " +
			"tree locally and resolves the team's project space in iterion.cloud, where the legacy form is refused.",
		Anchor: "memory-project_root",
	},
	{
		Kind:      KindDSL,
		Name:      "language:node",
		RemovedIn: V8,
		Remedy:    "Write `language: js`: the same interpreter, `node`.",
		Anchor:    "script-language-languagenode",
	},
	{
		Kind:      KindDSL,
		Name:      "language:python",
		RemovedIn: V8,
		Remedy:    "Write `language: py`: the same interpreter, `python3 -I`.",
		Anchor:    "script-language-languagepython",
	},
	{
		Kind:      KindDSL,
		Name:      "language:python3",
		RemovedIn: V8,
		Remedy:    "Write `language: py`: the same interpreter, `python3 -I`.",
		Anchor:    "script-language-languagepython3",
	},
	{
		Kind:      KindDSL,
		Name:      "presets",
		RemovedIn: V8,
		Remedy: "Move each preset to the bundle's `presets/<name>.md`, its values under the frontmatter's `vars:`: " +
			"`iterion fix --to v8` moves the presets whose values read the same there.",
		Anchor: "the-presets-block",
	},
	{
		Kind:      KindDSL,
		Name:      "compat",
		RemovedIn: V8,
		Remedy:    "Drop the `compat:` key of the bundle manifest: nothing reads it.",
		Anchor:    "manifest-compat",
	},
	{
		Kind:      KindDSL,
		Name:      "tool.permission",
		RemovedIn: V8,
		Remedy: "Remove `permission:` from the tool node, where it was never enforced (C112): gate the agent nodes " +
			"instead, and a Verified Action's recovery agent through the workflow's `permission:`/`allow:`/`ask:`/`deny:`.",
		Anchor: "tool-node-toolpermission",
	},
	{
		Kind:      KindDSL,
		Name:      "deliverables",
		RemovedIn: V8,
		Remedy: "Have the node that produces the file print an `[iterion] attachment=<path>` line: the run collects " +
			"and serves it the same way.",
		Anchor: "node-deliverables",
	},
	{
		Kind:      KindDSL,
		Name:      "tool_policy",
		RemovedIn: V8,
		Remedy: "Restrict what a node may call with its `tools:` list, and gate the calls with the workflow's " +
			"`permission:`/`allow:`/`ask:`/`deny:` rules.",
		Anchor: "the-tool_policy-property",
	},
	{
		Kind:      KindDSL,
		Name:      "C246",
		RemovedIn: V8,
		Remedy: "Mark the intended collector `await: wait_all` or `await: best_effort`; a node left unmarked keeps " +
			"executing once per branch, and the C246 warning that says so leaves.",
		Anchor: "implicit-collector-c246",
	},
}
