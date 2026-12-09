package fix

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	yamlv3 "gopkg.in/yaml.v3"

	"github.com/iterion-cloud/iterion/pkg/bundle"
	"github.com/iterion-cloud/iterion/pkg/dsl/ast"
	"github.com/iterion-cloud/iterion/pkg/dsl/internal/rewrite"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/dsl/migrate"
	"github.com/iterion-cloud/iterion/pkg/dsl/unit"
	"github.com/iterion-cloud/iterion/pkg/dsl/workflowfile"
	"github.com/iterion-cloud/iterion/pkg/removed"
)

// V8Remedies are the remedies `iterion fix --to v8` runs, in order: the
// rewrites that keep the file's line count where they can first, the one
// that inserts the header after them, the bundle manifest's, and the
// reports last, on the text the rewrites leave. Every DSL construct of the
// removal registry is answered by exactly one of them.
func V8Remedies() []Remedy {
	return []Remedy{
		languageAlias{},
		projectRoot{},
		presetsBlock{},
		profileOne{},
		manifestCompat{},
		reportOnly{name: "tool.permission", find: findToolPermission},
		reportOnly{name: "deliverables", find: findDeliverables},
		reportOnly{name: "tool_policy", find: findToolPolicy},
		reportOnly{name: "C246", find: findC246},
	}
}

// ---- shared helpers ----

// llmDecl is an agent or a judge, top-level or a member of a group.
type llmDecl struct {
	group, name string
	decl        *ast.LLMDecl
}

func (d llmDecl) node() string { return qualified(d.group, d.name) }

func qualified(group, name string) string {
	if group == "" {
		return name
	}
	return group + "." + name
}

// llmDecls are the file's agents and judges, its groups' included.
func llmDecls(f *ast.File) []llmDecl {
	var out []llmDecl
	add := func(group string, agents []*ast.AgentDecl, judges []*ast.JudgeDecl) {
		for _, a := range agents {
			out = append(out, llmDecl{group, a.Name, &a.LLMDecl})
		}
		for _, j := range judges {
			out = append(out, llmDecl{group, j.Name, &j.LLMDecl})
		}
	}
	add("", f.Agents, f.Judges)
	for _, g := range f.Groups {
		add(g.Name, g.Agents, g.Judges)
	}
	return out
}

// toolDecl is a tool node, top-level or a member of a group.
type toolDecl struct {
	group string
	decl  *ast.ToolNodeDecl
}

func toolDecls(f *ast.File) []toolDecl {
	var out []toolDecl
	for _, t := range f.Tools {
		out = append(out, toolDecl{"", t})
	}
	for _, g := range f.Groups {
		for _, t := range g.Tools {
			out = append(out, toolDecl{g.Name, t})
		}
	}
	return out
}

// nearName is abs, a path beside the file named name, spelled from name's
// own directory as the caller named it — relative when name is — so a
// report names it the way the operator named the bot.
func nearName(name, abs string) string {
	absName, err := filepath.Abs(name)
	if err != nil {
		return abs
	}
	rel, err := filepath.Rel(filepath.Dir(absName), abs)
	if err != nil || !filepath.IsLocal(rel) {
		return abs
	}
	return filepath.Join(filepath.Dir(name), rel)
}

// propertyValue is the byte range, in src.Text, of the value of a
// property written on one line, whose span sp names (the property's name
// to the end of its value): what follows the colon, blanks skipped.
func propertyValue(src *Source, sp ast.Span) (start, end int, ok bool) {
	if sp.Start.Line != sp.End.Line || sp.Start.Line < 1 || sp.Start.Line > len(src.Lines) {
		return 0, 0, false
	}
	ls, le := rewrite.LineSpan(src.Text, src.Lines, sp.Start.Line)
	line := src.Text[ls:le]
	from := ls + rewrite.ColumnByte(line, sp.Start.Column)
	end = ls + rewrite.ColumnByte(line, sp.End.Column)
	if from >= end {
		return 0, 0, false
	}
	colon := strings.IndexByte(src.Text[from:end], ':')
	if colon < 0 {
		return 0, 0, false
	}
	start = from + colon + 1
	for start < end && (src.Text[start] == ' ' || src.Text[start] == '\t') {
		start++
	}
	return start, end, start < end
}

// applyEdits rewrites src's bytes by edits on its normalised text, the
// edits sorted and checked as rewrite.Apply checks them.
func applyEdits(src *Source, edits []rewrite.Edit) ([]byte, error) {
	sort.SliceStable(edits, func(i, j int) bool { return edits[i].Start < edits[j].Start })
	norm := rewrite.Normalize(src.Bytes)
	if _, err := rewrite.Apply(norm.Text, edits); err != nil {
		return nil, err
	}
	return norm.MapBack(src.Bytes, edits), nil
}

// lineText is the 1-based line of text, without its newline.
func lineText(text string, starts []int, line int) string {
	s, e := rewrite.LineSpan(text, starts, line)
	return strings.TrimRight(text[s:e], "\n")
}

// ---- language: alias ----

// canonicalLanguage is the spelling v8 keeps for each `language:` alias:
// the interpreter is the same (executor_tool.go, scriptInterpreter).
var canonicalLanguage = map[string]string{"node": "js", "python": "py", "python3": "py"}

// languageAlias rewrites `language: node|python|python3` to the canonical
// `js`/`py`. The interpreter is the same; the name the tool policy matches
// is not (`script:<language>:<node>`), so a node is left to the author
// when a `tool_policy:` pattern of a bot that runs it spells script nodes
// in either language. A policy the sources do not carry — a recipe's
// `tool_policy`, handed to `iterion run --recipe` — is not read here.
type languageAlias struct{}

func (languageAlias) Constructs() []removed.Removed {
	return []removed.Removed{entry("language:node"), entry("language:python"), entry("language:python3")}
}

func (languageAlias) Plan(src *Source) (*Plan, error) {
	p := &Plan{}
	var (
		patterns []policyPattern
		unread   string
		read     bool
	)
	var edits []rewrite.Edit
	edited := map[string]bool{} // qualified tool name → its language is canonical in the rewrite
	for _, td := range toolDecls(src.File) {
		t := td.decl
		canon, ok := canonicalLanguage[t.Language]
		if !ok {
			continue
		}
		construct := "language:" + t.Language
		node := qualified(td.group, t.Name)
		sp, ok := t.Properties.Lookup("language")
		if !ok {
			p.Left = append(p.Left, leftover(construct, t.Span.Start.Line, node, "the `language:` line of the node is not located in the source"))
			continue
		}
		if !read {
			patterns, unread = policyPatterns(src)
			read = true
		}
		if unread != "" {
			p.Left = append(p.Left, leftover(construct, sp.Start.Line, node, unread))
			continue
		}
		if pat, ok := policyNaming(patterns, t.Language, canon); ok {
			p.Left = append(p.Left, leftover(construct, sp.Start.Line, node, fmt.Sprintf(
				"the tool policy pattern %q%s names script nodes by their language, and the policy matches `script:%s:<node>` and `script:%s:<node>` apart: the rewrite could allow what was denied, or deny what was allowed", pat.pattern, pat.importer, t.Language, canon)))
			continue
		}
		start, end, ok := propertyValue(src, sp)
		if !ok || src.Text[start:end] != t.Language {
			p.Left = append(p.Left, leftover(construct, sp.Start.Line, node, "the value of the `language:` line is not the one word it is read as"))
			continue
		}
		edits = append(edits, rewrite.Edit{Start: start, End: end, Repl: canon})
		p.Rewrites = append(p.Rewrites, rewriteOf(construct, sp.Start.Line, node, "language: "+t.Language, "language: "+canon))
		edited[node] = true
	}
	if len(edits) == 0 {
		return p, nil
	}
	text, err := applyEdits(src, edits)
	if err != nil {
		return nil, err
	}
	p.Text = text
	p.Aside = func(before, _ *ast.File) {
		before.Tools = canonicalTools(before.Tools, "", edited)
		groups := make([]*ast.GroupDecl, len(before.Groups))
		for i, g := range before.Groups {
			gc := *g
			gc.Tools = canonicalTools(g.Tools, g.Name, edited)
			groups[i] = &gc
		}
		before.Groups = groups
	}
	return p, nil
}

// canonicalTools is tools with the language of every edited one replaced
// by its canonical spelling, on copies.
func canonicalTools(tools []*ast.ToolNodeDecl, group string, edited map[string]bool) []*ast.ToolNodeDecl {
	out := make([]*ast.ToolNodeDecl, len(tools))
	for i, t := range tools {
		if edited[qualified(group, t.Name)] {
			c := *t
			c.Language = canonicalLanguage[c.Language]
			out[i] = &c
			continue
		}
		out[i] = t
	}
	return out
}

// toolPolicyPatterns are every `tool_policy:` pattern of a program: its
// workflows', its agents' and judges', its groups' members' included.
func toolPolicyPatterns(f *ast.File) []string {
	var out []string
	if f == nil {
		return nil
	}
	for _, w := range f.Workflows {
		out = append(out, w.ToolPolicy...)
	}
	for _, d := range llmDecls(f) {
		out = append(out, d.decl.ToolPolicy...)
	}
	return out
}

// policyPattern is a `tool_policy:` pattern; importer, when the pattern is
// another bot's, says which bot imports the file.
type policyPattern struct {
	pattern, importer string
}

// policyPatterns are the `tool_policy:` patterns of every program that
// runs the file's tool nodes: its unit's and, for a fragment, the units of
// the other bots rooted beside its lib/ that import it (unit.LibRootOf: an
// import resolves only under its own unit's lib/), each read with the
// file's text as it stands. why, when not "", is what keeps one of those
// programs from being read: a bot there that is not read whole or does not
// parse, or the bundle exporting the fragment (`exports.fragments`) to
// bundles that run it under policies no file of this tree carries.
func policyPatterns(src *Source) (out []policyPattern, why string) {
	for _, pat := range toolPolicyPatterns(src.Unit.Merged) {
		out = append(out, policyPattern{pattern: pat})
	}
	if src.Rel == filepath.Base(src.Main) {
		return out, ""
	}
	root := filepath.Dir(src.Main)
	m, err := bundle.LoadManifestForDir(root)
	if err != nil {
		return nil, "the bundle's manifest does not read, so whether it exports the fragment to other bundles cannot be told: " + err.Error()
	}
	if m != nil {
		for _, fe := range m.Exports.Fragments {
			if filepath.ToSlash(filepath.Clean(filepath.FromSlash(fe.Path))) == src.Rel {
				return nil, fmt.Sprintf("the bundle exports the fragment (exports.fragments, id %q): the bundles that install it run its nodes under their own tool policies, which this run does not read", fe.ID)
			}
		}
	}
	ents, err := os.ReadDir(root)
	if err != nil {
		return nil, "the bots that may import the fragment are not listed: " + err.Error()
	}
	staged := map[string][]byte{src.Rel: src.Bytes}
	for _, e := range ents {
		other := filepath.Join(root, e.Name())
		if e.IsDir() || !workflowfile.IsWorkflowFile(e.Name()) || other == src.Main {
			continue
		}
		rels, err := unit.MembersDir(other, staged)
		if err != nil {
			return nil, fmt.Sprintf("%s, beside the fragment's lib/, is not read whole, so whether it imports the fragment cannot be told: %v", e.Name(), err)
		}
		if !slices.Contains(rels, src.Rel) {
			continue
		}
		u, err := unit.LoadDirStaged(other, staged)
		if err != nil {
			return nil, fmt.Sprintf("%s imports the fragment and is not read whole, so its tool policy cannot be read: %v", e.Name(), err)
		}
		if errs := parseErrors(u.Diagnostics); len(errs) > 0 || u.Merged == nil {
			return nil, fmt.Sprintf("%s imports the fragment and does not parse, so its tool policy cannot be read: %s", e.Name(), strings.Join(errs, "; "))
		}
		for _, pat := range toolPolicyPatterns(u.Merged) {
			out = append(out, policyPattern{pattern: pat, importer: " of " + e.Name() + ", which imports the file,"})
		}
	}
	return out, ""
}

// policyNaming is the first pattern that names script nodes of the
// language alias or of its canonical spelling; ok is false when none does.
// The policy matches the name `script:<language>:<node>` as written
// (exactly, or by a `<prefix>.*`), so a pattern that spells either
// language can allow one spelling and deny the other: the rewrite would
// flip it. A pattern that spells neither matches both names alike.
func policyNaming(patterns []policyPattern, alias, canon string) (policyPattern, bool) {
	for _, p := range patterns {
		if strings.HasPrefix(p.pattern, "script:"+alias+":") || strings.HasPrefix(p.pattern, "script:"+canon+":") {
			return p, true
		}
	}
	return policyPattern{}, false
}

// ---- project_root ----

// projectRootLineRe is a line holding `project_root:` alone with its value
// and at most a comment: group 1 the property and its value, group 3 the
// comment. Inside a memory block a line opening with the word is the
// property — a comment opens with `#`, a list item with `-`.
var projectRootLineRe = regexp.MustCompile(`^[ \t]*(project_root[ \t]*:[ \t]*(true|false))[ \t]*(#.*)?$`)

// projectRoot drops the `project_root:` lines whose removal reads the
// same: `false` (the default), `true` in a memory block that is not
// enabled, and `true` beside `visibility:` — the runtime resolves the
// memory by the visibility alone, and the pair is refused today (C171),
// which the drop fixes. `true` alone in an enabled block is left: the
// local tree is the one `visibility: project` reads, but in iterion.cloud
// the legacy form is refused for want of a tenant and `visibility:
// project` resolves the team's space.
type projectRoot struct{}

func (projectRoot) Constructs() []removed.Removed { return []removed.Removed{entry("project_root")} }

func (projectRoot) Plan(src *Source) (*Plan, error) {
	p := &Plan{}
	var edits []rewrite.Edit
	dropped := map[string]bool{}
	c171 := map[string]bool{} // node ids whose C171 the drop fixes
	for _, d := range llmDecls(src.File) {
		m := d.decl.Memory
		if m == nil || m.ProjectRoot == nil {
			continue
		}
		node := d.node()
		mem, ok := d.decl.Properties.Lookup("memory")
		if !ok {
			mem = m.Span
		}
		line, match := 0, []int(nil)
		for l := mem.Start.Line; l <= mem.End.Line && l <= len(src.Lines); l++ {
			if mm := projectRootLineRe.FindStringSubmatchIndex(lineText(src.Text, src.Lines, l)); mm != nil {
				line, match = l, mm
				break
			}
		}
		enabled := m.Enabled != nil && *m.Enabled
		visible := m.Visibility != nil && strings.TrimSpace(*m.Visibility) != ""
		if *m.ProjectRoot && enabled && !visible {
			p.Left = append(p.Left, leftover("project_root", cmp.Or(line, mem.Start.Line), node,
				"`project_root: true` alone has no rewrite that reads the same everywhere: `visibility: project` reads the same tree on a local run, but in iterion.cloud the legacy form is refused for want of a tenant while `visibility: project` resolves the team's project space"))
			continue
		}
		if line == 0 {
			p.Left = append(p.Left, leftover("project_root", mem.Start.Line, node,
				"no line of the memory block holds `project_root:` alone with its value and at most a comment: the line is not mechanical to edit"))
			continue
		}
		ls, le := rewrite.LineSpan(src.Text, src.Lines, line)
		from := strings.TrimSpace(lineText(src.Text, src.Lines, line))
		if match[6] >= 0 {
			// The comment stays on its line, at the property's indentation.
			edits = append(edits, rewrite.Edit{Start: ls + match[2], End: ls + match[6], Repl: ""})
			p.Rewrites = append(p.Rewrites, rewriteOf("project_root", line, node, from, strings.TrimSpace(src.Text[ls+match[6]:ls+match[7]])))
		} else {
			edits = append(edits, rewrite.Edit{Start: ls, End: le, Repl: ""})
			p.Rewrites = append(p.Rewrites, rewriteOf("project_root", line, node, from, ""))
		}
		dropped[node] = true
		if *m.ProjectRoot && visible {
			for _, id := range nodeIDs(src.Unit.Merged, d.group, d.name) {
				c171[id] = true
			}
		}
	}
	if len(edits) == 0 {
		return p, nil
	}
	text, err := applyEdits(src, edits)
	if err != nil {
		return nil, err
	}
	p.Text = text
	p.Fixes = func(d ir.Diagnostic) bool { return d.Code == ir.DiagMemoryVisibilityConflict && c171[d.NodeID] }
	p.Aside = func(before, _ *ast.File) {
		agents, judges := dropProjectRoot(before.Agents, before.Judges, "", dropped)
		before.Agents, before.Judges = agents, judges
		groups := make([]*ast.GroupDecl, len(before.Groups))
		for i, g := range before.Groups {
			gc := *g
			gc.Agents, gc.Judges = dropProjectRoot(g.Agents, g.Judges, g.Name, dropped)
			groups[i] = &gc
		}
		before.Groups = groups
	}
	return p, nil
}

// nodeIDs are the ids the compiler gives a declaration: its name at the
// top level, `<prefix>.<member>` once per `use` of its group.
func nodeIDs(f *ast.File, group, name string) []string {
	if group == "" {
		return []string{name}
	}
	if f == nil {
		return nil
	}
	return instanceNodes(f, group, name)
}

// dropProjectRoot is agents and judges with `project_root` taken off the
// memory of every dropped one, on copies.
func dropProjectRoot(agents []*ast.AgentDecl, judges []*ast.JudgeDecl, group string, dropped map[string]bool) ([]*ast.AgentDecl, []*ast.JudgeDecl) {
	strip := func(m *ast.MemoryBlock) *ast.MemoryBlock {
		c := *m
		c.ProjectRoot = nil
		return &c
	}
	outA := make([]*ast.AgentDecl, len(agents))
	for i, a := range agents {
		outA[i] = a
		if dropped[qualified(group, a.Name)] && a.Memory != nil {
			c := *a
			c.Memory = strip(a.Memory)
			outA[i] = &c
		}
	}
	outJ := make([]*ast.JudgeDecl, len(judges))
	for i, j := range judges {
		outJ[i] = j
		if dropped[qualified(group, j.Name)] && j.Memory != nil {
			c := *j
			c.Memory = strip(j.Memory)
			outJ[i] = &c
		}
	}
	return outA, outJ
}

// ---- profile 1 ----

// profileOne moves a profile-1 file to profile 2 by `dsl migrate --to 2`'s
// own rewrite (pkg/dsl/migrate), proofs included; what migrate refuses is
// left to the author with its reason.
type profileOne struct{}

func (profileOne) Constructs() []removed.Removed { return []removed.Removed{entry("dsl:1")} }

func (profileOne) Plan(src *Source) (*Plan, error) {
	if src.File.EffectiveProfile() >= 2 {
		return &Plan{}, nil
	}
	out, err := migrate.Bytes(src.Name, src.Bytes, migrate.Options{To: 2, StrictPrompts: src.Opts.StrictPrompts})
	if errors.Is(err, migrate.ErrRefused) {
		return &Plan{Left: []Leftover{leftover("dsl:1", 0, "", err.Error())}}, nil
	}
	if err != nil {
		return nil, err
	}
	p := &Plan{Prompts: out.Prompts, Aside: migrate.AsideProfile, moved: out.Changed}
	if out.Changed {
		p.Text = out.Migrated
	}
	for _, c := range out.Changes {
		p.Rewrites = append(p.Rewrites, rewriteOf("dsl:1", c.Line, "", c.From, c.To))
	}
	return p, nil
}

// ---- presets: ----

// presetsLineRe is the line that opens a top-level `presets:` block.
var presetsLineRe = regexp.MustCompile(`^presets[ \t]*:[ \t]*$`)

// presetCodes are the diagnostics of an in-source preset: a preset that
// raises one does not read the same as a file, which no compile checks.
var presetCodes = map[ir.DiagCode]bool{
	ir.DiagPresetUnknownVar:         true,
	ir.DiagPresetTypeMismatch:       true,
	ir.DiagDuplicatePreset:          true,
	ir.DiagPresetViolatesConstraint: true,
	ir.DiagPresetKeyShadowed:        true,
}

// presetsBlock moves the file's `presets:` block to the bundle's
// presets/<name>.md files, the form v8 reads presets in. It moves whole or
// not at all, and only where a file preset reads as the in-source one: the
// file is the only workflow of a bundle (another would gain the presets),
// no preset raises a diagnostic, no presets/ file carries one of its names
// already (a file wins on a name), and the block carries no comment (a
// preset file has no place for it). A presets/<name>.md whose bytes are
// exactly the ones the move writes is the preset moved already — a run
// stopped between its preset files and its bot — so the preset leaves the
// block and its file stays as it is, held to the same proof; a file that
// reads otherwise is the author's. Each value is proven to resolve,
// through the engine's reading of a var, to the in-source preset's, in the
// same Go type: a block that sets an `int` var is left, its file integer
// reaching the run as an int where the block's is an int64.
type presetsBlock struct{}

func (presetsBlock) Constructs() []removed.Removed { return []removed.Removed{entry("presets")} }

func (presetsBlock) Plan(src *Source) (*Plan, error) {
	pb := src.File.Presets
	if pb == nil {
		return &Plan{}, nil
	}
	start := pb.Span.Start.Line
	left := func(why string) (*Plan, error) {
		return &Plan{Left: []Leftover{leftover("presets", start, "", why)}}, nil
	}
	if start < 1 || start > len(src.Lines) || !presetsLineRe.MatchString(lineText(src.Text, src.Lines, start)) {
		return left("the `presets:` line is not located at the start of a line of its own")
	}
	dir := bundle.DirForEntry(src.Main)
	if dir == "" || filepath.Base(src.Main) != bundle.MainBotFile {
		return left("the bot is no bundle's main.bot: v8 reads presets from a bundle's presets/ directory, so the bot becomes a bundle first (a directory with its main.bot and a manifest.yaml)")
	}
	if other := otherWorkflows(dir); other != "" {
		return left(fmt.Sprintf("the bundle's presets/ directory serves %s too, which would gain the presets", other))
	}
	// The unit's diagnostics, not the file's own: a preset's diagnostic
	// names no node, and the presets of a unit merge by key.
	var codes []string
	for _, d := range src.UnitDiagnostics {
		if presetCodes[d.Code] && !slices.Contains(codes, string(d.Code)) {
			codes = append(codes, string(d.Code))
		}
	}
	if len(codes) > 0 {
		return left(fmt.Sprintf("a preset raises %s, which a preset file is not checked for: fix the block first", strings.Join(codes, ", ")))
	}
	if len(pb.Comments) > 0 {
		return left("the block carries comments, which a preset file has no place for")
	}
	starts := src.Lines
	end := blockEnd(src.Text, starts, start)
	presetsDir := nearName(src.Name, filepath.Join(dir, "presets"))
	existing, errs := bundle.LoadPresets(presetsDir)
	if len(errs) > 0 {
		return left(fmt.Sprintf("the bundle's presets/ directory is not read whole: %v", errors.Join(errs...)))
	}
	taken := map[string]string{}
	for _, ps := range existing {
		taken[ps.Name] = ps.Path
	}
	if src.Workflow == nil {
		return left("the bot compiles to no workflow, so the values its presets resolve to cannot be read")
	}
	p := &Plan{}
	// proof is every file the block's presets end in: the ones the plan
	// writes and the ones the bundle carries already.
	var proof []SideFile
	named := map[string]bool{}
	for _, e := range pb.Entries {
		if named[e.Name] {
			return left(fmt.Sprintf("the preset %q is declared twice in the block", e.Name))
		}
		named[e.Name] = true
		if !presetFileName(e.Name) {
			return left(fmt.Sprintf("the preset name %q is not a file name a preset is read from", e.Name))
		}
		path := filepath.Join(presetsDir, e.Name+".md")
		content, contentErr := presetFile(e, src.Workflow.Presets[e.Name].Values)
		carrier := path
		if prev, ok := taken[e.Name]; ok {
			// The bundle reads prev as this preset (LoadPresets): its bytes
			// alone tell whether it is the file the move writes.
			got, err := os.ReadFile(prev)
			if contentErr != nil || err != nil || !bytes.Equal(got, content) {
				return left(fmt.Sprintf("the preset %q is carried by %s already, which wins over the block on that name", e.Name, prev))
			}
			proof = append(proof, SideFile{Path: prev, Construct: "presets", Original: got, Content: got})
			carrier = prev
		} else {
			if _, err := os.Lstat(path); err == nil {
				return left(fmt.Sprintf("%s exists already", path))
			}
			if contentErr != nil {
				return left(contentErr.Error())
			}
			sf := SideFile{Path: path, Construct: "presets", Content: content}
			p.Files = append(p.Files, sf)
			proof = append(proof, sf)
		}
		rw := rewriteOf("presets", e.Span.Start.Line, "", "presets: "+e.Name, "")
		rw.Writes = carrier
		p.Rewrites = append(p.Rewrites, rw)
	}
	s, _ := rewrite.LineSpan(src.Text, starts, start)
	_, e := rewrite.LineSpan(src.Text, starts, end)
	// The block's blank line goes with it when one is left on each side.
	if (start == 1 || strings.TrimSpace(lineText(src.Text, starts, start-1)) == "") && end+1 <= len(starts) &&
		strings.TrimSpace(lineText(src.Text, starts, end+1)) == "" {
		_, e = rewrite.LineSpan(src.Text, starts, end+1)
	}
	text, err := applyEdits(src, []rewrite.Edit{{Start: s, End: e, Repl: ""}})
	if err != nil {
		return nil, err
	}
	p.Text = text
	p.Aside = func(before, _ *ast.File) { before.Presets = nil }
	p.Prove = func(before, _ *Source) string { return provePresetFiles(before, proof) }
	return p, nil
}

// blockEnd is the last line of the top-level block opened at line start:
// the last indented line before the next line that is neither blank nor
// indented.
func blockEnd(text string, starts []int, start int) int {
	end := start
	for l := start + 1; l <= len(starts); l++ {
		ln := lineText(text, starts, l)
		if strings.TrimSpace(ln) == "" {
			continue
		}
		if ln[0] != ' ' && ln[0] != '\t' {
			break
		}
		end = l
	}
	return end
}

// otherWorkflows names a workflow of the bundle at dir besides its
// main.bot — another root-level entry, or an exported one under
// workflows/ — "" when there is none.
func otherWorkflows(dir string) string {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return "a directory not read (" + err.Error() + ")"
	}
	for _, e := range ents {
		if !e.IsDir() && bundle.IsRootEntry(e.Name()) {
			return e.Name()
		}
		if e.IsDir() && e.Name() == "workflows" {
			return "its workflows/ directory"
		}
	}
	return ""
}

// presetFileName reports whether name is read back from presets/<name>.md
// as itself: a file stem with no separator, no leading dot, no case fold.
func presetFileName(name string) bool {
	if name == "" || strings.HasPrefix(name, ".") || strings.ContainsAny(name, `/\`) {
		return false
	}
	for _, r := range name {
		switch {
		case r == '_', r == '-', r == '.', 'a' <= r && r <= 'z', 'A' <= r && r <= 'Z', '0' <= r && r <= '9':
		default:
			return false
		}
	}
	return true
}

// presetFile is the presets/<name>.md a preset moves to: a frontmatter
// carrying its values under `vars:`, in the block's order, each written in
// the YAML type of the value the compiler gave it (an int literal for a
// float var is the float it was coerced to), and no body.
func presetFile(e *ast.Preset, compiled map[string]any) ([]byte, error) {
	m := &yamlv3.Node{Kind: yamlv3.MappingNode}
	for _, v := range e.Values {
		val, ok := compiled[v.Key]
		if !ok {
			return nil, fmt.Errorf("the preset %q sets %q, which its compiled form does not carry", e.Name, v.Key)
		}
		node, err := yamlScalar(val)
		if err != nil {
			return nil, fmt.Errorf("the preset %q: %q: %v", e.Name, v.Key, err)
		}
		m.Content = append(m.Content, &yamlv3.Node{Kind: yamlv3.ScalarNode, Tag: "!!str", Value: v.Key}, node)
	}
	doc := &yamlv3.Node{Kind: yamlv3.MappingNode, Content: []*yamlv3.Node{{Kind: yamlv3.ScalarNode, Tag: "!!str", Value: "vars"}, m}}
	var buf bytes.Buffer
	enc := yamlv3.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(doc); err != nil {
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return []byte("---\n" + buf.String() + "---\n"), nil
}

// yamlScalar is a compiled preset value as the YAML scalar of its type.
func yamlScalar(v any) (*yamlv3.Node, error) {
	switch x := v.(type) {
	case string:
		return &yamlv3.Node{Kind: yamlv3.ScalarNode, Tag: "!!str", Style: yamlv3.DoubleQuotedStyle, Value: x}, nil
	case int64:
		return &yamlv3.Node{Kind: yamlv3.ScalarNode, Tag: "!!int", Value: strconv.FormatInt(x, 10)}, nil
	case float64:
		if math.IsInf(x, 0) || math.IsNaN(x) {
			return nil, fmt.Errorf("the value %v has no literal form", x)
		}
		s := strconv.FormatFloat(x, 'g', -1, 64)
		if !strings.ContainsAny(s, ".eE") {
			s += ".0"
		}
		return &yamlv3.Node{Kind: yamlv3.ScalarNode, Tag: "!!float", Value: s}, nil
	case bool:
		return &yamlv3.Node{Kind: yamlv3.ScalarNode, Tag: "!!bool", Value: strconv.FormatBool(x)}, nil
	}
	return nil, fmt.Errorf("a value of type %T has no YAML form here", v)
}

// presetLookup is the environment both readings of a preset value expand
// against in the proof: any fixed answer does, the two read the same one.
func presetLookup(name string) string { return "<" + name + ">" }

// provePresetFiles reads the preset files back through the bundle's own
// loader, from a scratch directory, and holds each to the in-source preset
// it replaces: the same names, the same keys, and each value resolving —
// through the engine's reading of a var, in both run formats — to the same
// value; no prompt, skill or label the in-source preset did not carry.
func provePresetFiles(before *Source, files []SideFile) string {
	if before.Workflow == nil {
		return "the bot compiles to no workflow, so its presets cannot be read"
	}
	scratch, err := os.MkdirTemp("", "iterion-fix-presets-")
	if err != nil {
		return "a scratch directory to read the preset files back: " + err.Error()
	}
	defer os.RemoveAll(scratch) // the directory MkdirTemp created above, and nothing else
	for _, f := range files {
		if err := os.WriteFile(filepath.Join(scratch, filepath.Base(f.Path)), f.Content, 0o600); err != nil {
			return "write a preset file to read it back: " + err.Error()
		}
	}
	specs, errs := bundle.LoadPresets(scratch)
	if len(errs) > 0 {
		return "a preset file does not read back: " + errors.Join(errs...).Error()
	}
	if len(specs) != len(files) {
		return fmt.Sprintf("%d preset file(s) read back of %d written", len(specs), len(files))
	}
	for _, ps := range specs {
		inSrc, ok := before.Workflow.Presets[ps.Name]
		if !ok {
			return fmt.Sprintf("the preset file %s reads as %q, which no in-source preset is", filepath.Base(ps.Path), ps.Name)
		}
		if ps.Prompt != "" || len(ps.Skills) > 0 || ps.DisplayName != "" || ps.Description != "" {
			return fmt.Sprintf("the preset file of %q carries more than its values", ps.Name)
		}
		if len(ps.Vars) != len(inSrc.Values) {
			return fmt.Sprintf("the preset %q sets %d value(s) in its file and %d in the block", ps.Name, len(ps.Vars), len(inSrc.Values))
		}
		for k, want := range inSrc.Values {
			got, ok := ps.Vars[k]
			if !ok {
				return fmt.Sprintf("the preset %q: %q is not in its file", ps.Name, k)
			}
			decl, ok := before.Workflow.Vars[k]
			if !ok {
				return fmt.Sprintf("the preset %q sets %q, which the workflow does not declare", ps.Name, k)
			}
			if why := sameVarReading(want, got, decl.Type); why != "" {
				return fmt.Sprintf("the preset %q: %q %s", ps.Name, k, why)
			}
		}
	}
	return ""
}

// sameVarReading reports why two launch values of a var of type vt do not
// resolve to the same value — the same JSON in the same Go type
// (valueDomain), through ir.ResolveVarText, the legacy run format's
// reading, and ir.ResolveVarTextExact, the exact one's — or "".
func sameVarReading(a, b any, vt ir.VarType) string {
	type reading func(v any) (any, error)
	readings := map[string]reading{
		"legacy": func(v any) (any, error) { return ir.ResolveVarText(v, vt, presetLookup) },
		"exact": func(v any) (any, error) {
			return ir.ResolveVarTextExact(context.Background(), v, vt, presetLookup)
		},
	}
	for _, name := range []string{"legacy", "exact"} {
		read := readings[name]
		ra, errA := read(a)
		rb, errB := read(b)
		if errA != nil || errB != nil {
			return fmt.Sprintf("is not read by the %s reading (%v / %v)", name, errA, errB)
		}
		ja, errA := json.Marshal(ra)
		jb, errB := json.Marshal(rb)
		if errA != nil || errB != nil || !bytes.Equal(ja, jb) || valueDomain(ra) != valueDomain(rb) {
			return fmt.Sprintf("reads %s (%s) in the block and %s (%s) in its file (%s reading)", ja, valueDomain(ra), jb, valueDomain(rb), name)
		}
	}
	return ""
}

// valueDomain is the Go type a resolved value reaches the run in: the
// expression language reads a value by its Go type, not by its JSON — an
// integer of the block is an int64, one of a preset file an int, and
// `-vars.x` negates the first and refuses the second (pkg/dsl/expr,
// evalUnary) — so two values of one JSON in two types do not read the same.
func valueDomain(v any) string { return fmt.Sprintf("%T", v) }

// ---- compat: ----

// manifestCompat drops the `compat:` key of the bundle manifest beside a
// main.bot: the bag was reserved for additive keys and nothing reads it.
// The manifest is proven to decode to the same values apart from it; a
// block that declares a YAML anchor is left, since an alias may read it.
type manifestCompat struct{}

func (manifestCompat) Constructs() []removed.Removed { return []removed.Removed{entry("compat")} }

func (manifestCompat) Plan(src *Source) (*Plan, error) {
	if filepath.Base(src.Name) != bundle.MainBotFile {
		return &Plan{}, nil
	}
	dir := bundle.DirForEntry(src.Name)
	if dir == "" {
		return &Plan{}, nil
	}
	path := ""
	for _, name := range []string{bundle.ManifestFile, bundle.ManifestFileAlt} {
		if info, err := os.Stat(filepath.Join(dir, name)); err == nil && info.Mode().IsRegular() {
			path = filepath.Join(dir, name)
			break
		}
	}
	if path == "" {
		return &Plan{}, nil
	}
	path = nearName(src.Name, path)
	body, err := os.ReadFile(path) // #nosec G304 -- the manifest beside the bot being fixed
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	out, line, why := dropCompat(body)
	if line == 0 {
		return &Plan{}, nil
	}
	left := func(why string) (*Plan, error) {
		l := leftover("compat", 0, "", fmt.Sprintf("%s:%d: %s", path, line, why))
		return &Plan{Left: []Leftover{l}}, nil
	}
	if why != "" {
		return left(why)
	}
	if why := sameManifest(path, body, out); why != "" {
		return left("the manifest without it would read otherwise: " + why)
	}
	rw := rewriteOf("compat", line, "", "compat:", "")
	rw.File = path
	return &Plan{
		Rewrites: []Rewrite{rw},
		Files:    []SideFile{{Path: path, Construct: "compat", Original: body, Content: out}},
	}, nil
}

// yamlDocMarkerRe is a YAML document marker line: `---` that opens a
// document, `...` that closes one, at column 0.
var yamlDocMarkerRe = regexp.MustCompile(`^(---|\.\.\.)([ \t\r\n]|$)`)

// dropCompat is a manifest's bytes without its top-level `compat:` key
// and block — the lines from the key to the next top-level key or
// document marker, the blank and column-0 comment lines that lead it
// kept — and the key's 1-based line; 0 when the manifest has none. why
// says what keeps the drop from being mechanical.
func dropCompat(body []byte) (out []byte, line int, why string) {
	var doc yamlv3.Node
	if err := yamlv3.Unmarshal(body, &doc); err != nil {
		return nil, 0, ""
	}
	if doc.Kind != yamlv3.DocumentNode || len(doc.Content) == 0 || doc.Content[0].Kind != yamlv3.MappingNode {
		return nil, 0, ""
	}
	root := doc.Content[0]
	idx := -1
	for i := 0; i+1 < len(root.Content); i += 2 {
		if root.Content[i].Value == "compat" {
			idx = i
			break
		}
	}
	if idx < 0 {
		return nil, 0, ""
	}
	key, val := root.Content[idx], root.Content[idx+1]
	line = key.Line
	if key.Column != 1 {
		return nil, line, "the key is not written at the start of its line"
	}
	if anchor := anchorIn(val); anchor != "" || key.Anchor != "" {
		return nil, line, fmt.Sprintf("its block declares the YAML anchor &%s, which an alias elsewhere may read", cmp.Or(anchor, key.Anchor))
	}
	if val.Kind == yamlv3.MappingNode || val.Kind == yamlv3.SequenceNode {
		if val.Style&yamlv3.FlowStyle != 0 && val.Line != key.Line {
			return nil, line, "its flow-style value starts on another line"
		}
	}
	lines := strings.SplitAfter(string(body), "\n")
	end := len(lines) // exclusive, 0-based
	if idx+2 < len(root.Content) {
		end = root.Content[idx+2].Line - 1
	}
	// A document marker ends the block too: what follows it is another
	// document of the file, or what closes this one.
	for l := line; l < end; l++ {
		if yamlDocMarkerRe.MatchString(lines[l]) {
			end = l
			break
		}
	}
	for end > line && (strings.TrimSpace(lines[end-1]) == "" || strings.HasPrefix(lines[end-1], "#")) {
		end--
	}
	out = []byte(strings.Join(lines[:line-1], "") + strings.Join(lines[end:], ""))
	return out, line, ""
}

// anchorIn is the first anchor a YAML subtree declares, "" when none.
func anchorIn(n *yamlv3.Node) string {
	if n == nil {
		return ""
	}
	if n.Anchor != "" {
		return n.Anchor
	}
	for _, c := range n.Content {
		if a := anchorIn(c); a != "" {
			return a
		}
	}
	return ""
}

// sameManifest reports why two manifest texts do not decode, through the
// bundle's strict reader, to the same manifest apart from `compat`, or "".
func sameManifest(path string, before, after []byte) string {
	_, mb, err := bundle.PatchManifest(path, before, bundle.ManifestPatch{})
	if err != nil {
		return "the manifest does not read: " + err.Error()
	}
	_, ma, err := bundle.PatchManifest(path, after, bundle.ManifestPatch{})
	if err != nil {
		return "it does not read: " + err.Error()
	}
	if ma.Compat != nil {
		return "it still carries compat"
	}
	b := *mb
	b.Compat = nil
	b.DeclaredKeys = bundle.ManifestKeys{}
	for k := range mb.DeclaredKeys {
		if k != "compat" && !strings.HasPrefix(k, "compat.") {
			b.DeclaredKeys[k] = true
		}
	}
	a := *ma
	if a.DeclaredKeys == nil {
		a.DeclaredKeys = bundle.ManifestKeys{}
	}
	if !reflect.DeepEqual(&a, &b) {
		return "its other keys decode to other values"
	}
	return ""
}

// ---- reports ----

// reportOnly answers a construct with no mechanical rewrite: every place
// find locates is left to the author, with the registry's remedy.
type reportOnly struct {
	name string
	find func(src *Source) []Leftover
}

func (r reportOnly) Constructs() []removed.Removed { return []removed.Removed{entry(r.name)} }

func (r reportOnly) Plan(src *Source) (*Plan, error) { return &Plan{Left: r.find(src)}, nil }

func findToolPermission(src *Source) []Leftover {
	var out []Leftover
	for _, td := range toolDecls(src.File) {
		if sp, ok := td.decl.Properties.Lookup("permission"); ok {
			out = append(out, leftover("tool.permission", sp.Start.Line, qualified(td.group, td.decl.Name),
				"`permission:` on a tool node is parsed and never enforced: which gate was meant, and on which agent, is the author's to say"))
		}
	}
	return out
}

func findDeliverables(src *Source) []Leftover {
	const why = "the line that hands a file over is printed by the node's own command or script, which only its author writes"
	var out []Leftover
	for _, d := range llmDecls(src.File) {
		if sp, ok := d.decl.Properties.Lookup("deliverables"); ok {
			out = append(out, leftover("deliverables", sp.Start.Line, d.node(), why))
		}
	}
	for _, td := range toolDecls(src.File) {
		if sp, ok := td.decl.Properties.Lookup("deliverables"); ok {
			out = append(out, leftover("deliverables", sp.Start.Line, qualified(td.group, td.decl.Name), why))
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Line < out[j].Line })
	return out
}

func findToolPolicy(src *Source) []Leftover {
	const why = "what replaces a tool policy — a `tools:` list, permission rules — is a decision about what the node may do, the author's"
	var out []Leftover
	for _, w := range src.File.Workflows {
		if sp, ok := w.Properties.Lookup("tool_policy"); ok {
			out = append(out, leftover("tool_policy", sp.Start.Line, "workflow "+w.Name, why))
		}
	}
	for _, d := range llmDecls(src.File) {
		if sp, ok := d.decl.Properties.Lookup("tool_policy"); ok {
			out = append(out, leftover("tool_policy", sp.Start.Line, d.node(), why))
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Line < out[j].Line })
	return out
}

func findC246(src *Source) []Leftover {
	var out []Leftover
	for _, d := range src.Diagnostics {
		if d.Code == ir.DiagImplicitCollectorMove {
			out = append(out, leftover("C246", d.Line, d.NodeID,
				"which node was meant to collect the fan-out is the author's intent: "+d.Message))
		}
	}
	return out
}
