package fix

import (
	"bytes"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/iterion-cloud/iterion/pkg/dsl/ast"
	"github.com/iterion-cloud/iterion/pkg/dsl/internal/rewrite"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/dsl/migrate"
	"github.com/iterion-cloud/iterion/pkg/dsl/unit"
	"github.com/iterion-cloud/iterion/pkg/removed"
)

// TargetV8 is the one target `iterion fix --to` takes: the constructs the
// v8 pruning release removes (pkg/removed, KindDSL).
const TargetV8 = "v8"

// Options tunes a rewrite toward a target.
type Options struct {
	// StrictPrompts leaves profile 1 to the author when a named prompt's
	// rendering changes under profile 2 (migrate.Options.StrictPrompts).
	StrictPrompts bool
}

// Rewrite is one place the rewrite changed, for the report.
type Rewrite struct {
	// Construct is the registry name of the construct rewritten.
	Construct string `json:"construct"`
	// Link is the construct's section of the migration page.
	Link string `json:"link"`
	// Line is the line of the ORIGINAL file the rewrite changed — 0 for a
	// line an earlier rewrite of the same run wrote — or, with File set,
	// the line of that file.
	Line int    `json:"line"`
	Node string `json:"node,omitempty"`
	// From and To are the text before and after; To is empty for a
	// removal.
	From string `json:"from,omitempty"`
	To   string `json:"to,omitempty"`
	// File is the file the rewrite edits when it is not the bot (the
	// bundle manifest); Line is then that file's.
	File string `json:"file,omitempty"`
	// Writes is the file beside the bot that carries what the rewrite
	// takes out of the bot (a preset): the one it creates, or the one that
	// carries it already, byte for byte.
	Writes string `json:"writes,omitempty"`
}

// Leftover is a construct the rewrite leaves to the author.
type Leftover struct {
	Construct string `json:"construct"`
	Link      string `json:"link"`
	// Line is the line of the ORIGINAL file the construct sits on, 0 when
	// it has none (a construct of the whole file).
	Line   int    `json:"line,omitempty"`
	Node   string `json:"node,omitempty"`
	Why    string `json:"why"`
	Remedy string `json:"remedy"`
}

// SideFile is a file the rewrite writes beside the bot; nothing has been
// written.
type SideFile struct {
	Path string `json:"path"`
	// Construct is the registry name of the construct the file carries.
	Construct string `json:"construct"`
	// Original is the file's bytes as the rewrite read them; nil when the
	// rewrite creates it.
	Original []byte `json:"-"`
	Content  []byte `json:"-"`
}

// TargetResult is one file's outcome; nothing has been written.
type TargetResult struct {
	Name     string
	Original []byte
	Fixed    []byte
	// Changed reports whether Fixed differs from Original or a side file
	// is written.
	Changed  bool
	Rewrites []Rewrite
	Left     []Leftover
	Files    []SideFile
	// Prompts are the named prompts whose blank lines reach the model once
	// the file reads in profile 2, at their lines in the ORIGINAL file.
	Prompts []migrate.PromptChange
	// ProfileMoved reports whether the file moved to profile 2: the bundle
	// that owns it needs the engine that reads the profile.
	ProfileMoved bool
	// Fixes are the compile diagnostics the kept rewrites remove, as the
	// text each rewrite was planned on read them: the file's own
	// diagnostics once Fixed is in place are its diagnostics before, minus
	// these. A caller that compiles the rewrite again holds it to that.
	Fixes []ir.Diagnostic
}

// Source is one state of a file the rewrite reads: its bytes, its own
// parse, and its unit compiled whole.
type Source struct {
	// Name is the file's path.
	Name  string
	Bytes []byte
	// Text is Bytes as the lexer reads them (BOM stripped, CRLF folded);
	// every AST position is in it, and Lines are its line starts.
	Text  string
	Lines []int
	// File is the file's own parse, as its unit's loader read it.
	File *ast.File
	// Main is the main.bot the file's unit is read from, and Rel the file's
	// slash path under that main's directory.
	Main, Rel string
	// Unit is the unit with this text in place of the file's disk bytes;
	// Merged its program.
	Unit *unit.Unit
	// Workflow is the unit compiled; nil when it compiles to none.
	Workflow *ir.Workflow
	// Diagnostics are the compile diagnostics attributed to this file;
	// UnitDiagnostics are all of the unit's, the global ones (no file)
	// included.
	Diagnostics     []ir.Diagnostic
	UnitDiagnostics []ir.Diagnostic
	Opts            Options
}

// Plan is a remedy's rewrite of one Source, with what proves it.
type Plan struct {
	// Text is the file's bytes after the rewrite; nil when the remedy
	// changes nothing in the file.
	Text []byte
	// Rewrites and Left carry lines of the Source the plan was made on.
	Rewrites []Rewrite
	Left     []Leftover
	Files    []SideFile
	Prompts  []migrate.PromptChange
	// Fixes reports whether the rewrite removes the diagnostic d of the
	// Source: the diagnostics the rewritten text is proven to compile to
	// are the Source's minus these.
	Fixes func(d ir.Diagnostic) bool
	// Aside sets aside what the rewrite changes in the document on purpose
	// (migrate.SameDocument): the two parses must read the same otherwise.
	Aside migrate.Aside
	// Prove holds what the generic proof cannot see — a side file against
	// what it replaces; after is nil when Text is nil. "" when it holds.
	Prove func(before, after *Source) string
	// moved marks the profile rewrite (TargetResult.ProfileMoved).
	moved bool
}

// Remedy rewrites, or reports, the constructs v8 removes that one
// registry family names. Plan detects the constructs in a Source and
// plans their rewrite on the file's own bytes; what it cannot rewrite
// without changing what the file means it leaves, with the reason. The
// driver proves the plan before it is kept: the rewritten text parses, it
// compiles to the Source's diagnostics minus the ones Fixes names, it
// reads as the same document once Aside is applied, its comments and its
// frontmatter are unchanged, and Prove holds. A remedy that only reports
// plans Left alone. A new removal is a new Remedy in V8Remedies, never a
// branch of the driver.
type Remedy interface {
	// Constructs are the registry entries the remedy answers.
	Constructs() []removed.Removed
	Plan(src *Source) (*Plan, error)
}

// ToV8 rewrites one file's bytes so that it carries none of the
// constructs v8 removes that have a mechanical rewrite, and lists the
// others; name is the file's path. Nothing is written.
func ToV8(name string, src []byte, opts Options) (*TargetResult, error) {
	return Apply(name, src, V8Remedies(), opts)
}

// Apply runs remedies over one file in order, each on the text the ones
// before it left, and keeps each plan its proof holds. A plan whose proof
// fails is not kept: its constructs are left to the author with the
// difference the proof found. The file is refused, nothing rewritten, when
// it cannot be read whole or does not parse.
func Apply(name string, src []byte, remedies []Remedy, opts Options) (*TargetResult, error) {
	cur, err := loadSource(name, src, opts)
	if err != nil {
		return nil, err
	}
	res := &TargetResult{Name: name, Original: src, Fixed: src}
	origin := identityLines(cur.Text)
	for _, r := range remedies {
		p, err := r.Plan(cur)
		if err != nil {
			return nil, fmt.Errorf("%w: %s: %v", ErrRefused, name, err)
		}
		var next *Source
		why := ""
		if p.Text != nil && !bytes.Equal(p.Text, cur.Bytes) {
			next, err = loadSource(name, p.Text, opts)
			if err != nil {
				why = err.Error()
			} else {
				why = proveStep(cur, next, p)
			}
		}
		if why == "" && p.Prove != nil {
			why = p.Prove(cur, next)
		}
		for _, l := range p.Left {
			l.Line = originLine(origin, l.Line)
			res.Left = append(res.Left, l)
		}
		if why != "" {
			res.Left = append(res.Left, unproven(r, p, origin, why)...)
			continue
		}
		for _, rw := range p.Rewrites {
			if rw.File == "" {
				rw.Line = originLine(origin, rw.Line)
			}
			res.Rewrites = append(res.Rewrites, rw)
		}
		for _, pc := range p.Prompts {
			pc.Line = originLine(origin, pc.Line)
			res.Prompts = append(res.Prompts, pc)
		}
		res.Files = append(res.Files, p.Files...)
		res.ProfileMoved = res.ProfileMoved || p.moved
		if p.Fixes != nil && next != nil {
			for _, d := range cur.Diagnostics {
				if p.Fixes(d) {
					res.Fixes = append(res.Fixes, d)
				}
			}
		}
		if next != nil {
			origin = relines(origin, cur.Text, next.Text)
			cur = next
		}
	}
	res.Fixed = cur.Bytes
	res.Changed = !bytes.Equal(res.Fixed, src) || len(res.Files) > 0
	return res, nil
}

// unproven is what a plan whose proof failed leaves: each construct it
// meant to rewrite, once, at the first line it meant to rewrite it on.
func unproven(r Remedy, p *Plan, origin []int, why string) []Leftover {
	var out []Leftover
	seen := map[string]bool{}
	for _, rw := range p.Rewrites {
		if seen[rw.Construct] {
			continue
		}
		seen[rw.Construct] = true
		e := entry(rw.Construct)
		line := rw.Line
		if rw.File == "" {
			line = originLine(origin, line)
		} else {
			line = 0
		}
		out = append(out, Leftover{Construct: e.Name, Link: e.Link(), Line: line, Node: rw.Node, Remedy: e.Remedy,
			Why: "the rewrite would change what the file means, so it is not mechanical here: " + why})
	}
	if len(out) == 0 {
		for _, e := range r.Constructs() {
			out = append(out, Leftover{Construct: e.Name, Link: e.Link(), Remedy: e.Remedy,
				Why: "the rewrite would change what the file means, so it is not mechanical here: " + why})
		}
	}
	return out
}

// proveStep holds a rewritten text to its Source: it keeps the catalogue
// identity, it reads as the same document once the plan's aside is
// applied, and it compiles to the same diagnostics minus the ones the plan
// fixes. "" when it holds, else the first difference.
func proveStep(before, after *Source, p *Plan) string {
	same, err := migrate.SameCatalogueIdentity(before.Name, before.Bytes, after.Bytes)
	if err != nil {
		return "the catalogue identity (the `## ---` frontmatter) cannot be told: " + err.Error()
	}
	if !same {
		return "the catalogue identity (the `## ---` frontmatter) changes"
	}
	var asides []migrate.Aside
	if p.Aside != nil {
		asides = append(asides, p.Aside)
	}
	if why := migrate.SameDocument(before.File, after.File, asides...); why != "" {
		return "the document reads otherwise: " + why
	}
	var want, got []string
	for _, d := range before.Diagnostics {
		if p.Fixes != nil && p.Fixes(d) {
			continue
		}
		want = append(want, v8DiagKey(d))
	}
	for _, d := range after.Diagnostics {
		got = append(got, v8DiagKey(d))
	}
	return proven(want, got)
}

// fileLineRe is a line number a diagnostic message names: where a rewrite
// that moves lines moves it, the message says the same thing.
var fileLineRe = regexp.MustCompile(`\bline \d+`)

// v8DiagKey is diagKey with the line numbers of the message set aside.
func v8DiagKey(d ir.Diagnostic) string {
	return string(d.Code) + "|" + d.NodeID + "|" + d.EdgeID + "|" + fileLineRe.ReplaceAllString(d.Message, "line N")
}

// loadSource reads a file's bytes as the rewrite works on them: its unit —
// read from its main, with these bytes in place of the file's — compiled
// whole, and the file's own parse as the unit's loader read it (the one
// strict door: a text a bound of the reader refused is no reading). A file
// whose unit is not read whole, that does not parse, or that its main does
// not read is refused.
func loadSource(name string, src []byte, opts Options) (*Source, error) {
	norm := rewrite.Normalize(src)
	mainPath, rel := unitOf(name)
	u, err := unit.LoadDirStaged(mainPath, map[string][]byte{rel: src})
	if err != nil {
		return nil, fmt.Errorf("%w: %s's bot is not read whole (%v)", ErrRefused, name, err)
	}
	var own *unit.File
	for i := range u.Files {
		if u.Files[i].Rel == rel {
			own = &u.Files[i]
			break
		}
	}
	if own == nil || own.AST == nil {
		return nil, fmt.Errorf("%w: %s is not read by its bot's main (%s): nothing of it compiles", ErrRefused, name, mainPath)
	}
	if errs := parseErrors(own.ParseDiagnostics); len(errs) > 0 {
		return nil, fmt.Errorf("%w: %s does not parse — fix it first: %s", ErrRefused, name, strings.Join(errs, "; "))
	}
	if errs := parseErrors(u.Diagnostics); len(errs) > 0 {
		return nil, fmt.Errorf("%w: %s's bot does not parse — fix it first: %s", ErrRefused, name, strings.Join(errs, "; "))
	}
	if u.Merged == nil {
		return nil, fmt.Errorf("%w: %s carries no program", ErrRefused, name)
	}
	cr := ir.Compile(u.Merged)
	return &Source{
		Name:            name,
		Bytes:           src,
		Text:            norm.Text,
		Lines:           rewrite.LineStarts(norm.Text),
		File:            own.AST,
		Main:            mainPath,
		Rel:             rel,
		Unit:            u,
		Workflow:        cr.Workflow,
		Diagnostics:     ownDiagnostics(cr.Diagnostics, own.Name),
		UnitDiagnostics: cr.Diagnostics,
		Opts:            opts,
	}, nil
}

// entry is the registry entry of a DSL construct; a name the registry does
// not declare is a defect of this package, which only keys on its entries.
func entry(name string) removed.Removed {
	e, ok := removed.Lookup(removed.KindDSL, name)
	if !ok {
		panic(fmt.Sprintf("fix: %q is no DSL construct of the removal registry", name))
	}
	return e
}

// leftover is the Leftover of construct name at line.
func leftover(name string, line int, node, why string) Leftover {
	e := entry(name)
	return Leftover{Construct: e.Name, Link: e.Link(), Line: line, Node: node, Why: why, Remedy: e.Remedy}
}

// rewriteOf is the Rewrite of construct name at line.
func rewriteOf(name string, line int, node, from, to string) Rewrite {
	e := entry(name)
	return Rewrite{Construct: e.Name, Link: e.Link(), Line: line, Node: node, From: from, To: to}
}

// ErrUnknownTarget is the refusal of a `--to` this build does not rewrite
// toward.
var ErrUnknownTarget = errors.New("unknown fix target")

// CheckTarget refuses a target other than TargetV8.
func CheckTarget(to string) error {
	if to != TargetV8 {
		return fmt.Errorf("%w %q: this build rewrites toward %q only", ErrUnknownTarget, to, TargetV8)
	}
	return nil
}

// ---- lines ----

// identityLines maps each line of text to itself.
func identityLines(text string) []int {
	n := strings.Count(text, "\n") + 1
	out := make([]int, n)
	for i := range out {
		out[i] = i + 1
	}
	return out
}

// originLine is the original line of line (1-based) of a text whose lines
// origin maps; 0 for a line a rewrite wrote, or one out of range.
func originLine(origin []int, line int) int {
	if line < 1 || line > len(origin) {
		return 0
	}
	return origin[line-1]
}

// relines maps the lines of after, a rewrite of before whose lines origin
// maps, to the original lines: a line carried unchanged keeps its origin
// (the longest common subsequence of the two line lists), a line changed in
// place — a stretch of k lines replaced by k lines — keeps the origin of
// the one it replaces, and a line the rewrite wrote maps to 0.
func relines(origin []int, before, after string) []int {
	a, b := strings.Split(before, "\n"), strings.Split(after, "\n")
	out := make([]int, len(b))
	i, j := 0, 0
	pair := func(ai, bj int) {
		if ai < len(origin) {
			out[bj] = origin[ai]
		}
	}
	gap := func(ai, aEnd, bj, bEnd int) {
		if aEnd-ai == bEnd-bj {
			for k := 0; k < aEnd-ai; k++ {
				pair(ai+k, bj+k)
			}
		}
	}
	for _, m := range lcsLines(a, b) {
		gap(i, m[0], j, m[1])
		pair(m[0], m[1])
		i, j = m[0]+1, m[1]+1
	}
	gap(i, len(a), j, len(b))
	return out
}

// maxLineEdits bounds the lines lcsLines lets two texts differ by: past it
// the map is not worth its memory, and the lines a report names fall back to
// 0 (written by a rewrite) rather than to a guess.
const maxLineEdits = 2048

// lcsLines is a longest common subsequence of two line lists, as pairs of
// indices in increasing order (Myers' O(ND) diff: a rewrite changes few
// lines of a file, so D stays small); nil past maxLineEdits.
func lcsLines(a, b []string) [][2]int {
	n, m := len(a), len(b)
	maxD := min(n+m, maxLineEdits)
	offset := maxD + 1
	v := make([]int, 2*maxD+3)
	var trace [][]int
	for d := 0; d <= maxD; d++ {
		snapshot := make([]int, len(v))
		copy(snapshot, v)
		trace = append(trace, snapshot)
		for k := -d; k <= d; k += 2 {
			var x int
			if k == -d || (k != d && v[offset+k-1] < v[offset+k+1]) {
				x = v[offset+k+1]
			} else {
				x = v[offset+k-1] + 1
			}
			y := x - k
			for x < n && y < m && a[x] == b[y] {
				x++
				y++
			}
			v[offset+k] = x
			if x >= n && y >= m {
				return backtrack(trace, a, b, d, offset)
			}
		}
	}
	return nil
}

// backtrack walks the snapshots of lcsLines back from the end to collect
// the matched pairs.
func backtrack(trace [][]int, a, b []string, d, offset int) [][2]int {
	var pairs [][2]int
	x, y := len(a), len(b)
	for ; d > 0; d-- {
		v := trace[d]
		k := x - y
		var prevK int
		if k == -d || (k != d && v[offset+k-1] < v[offset+k+1]) {
			prevK = k + 1
		} else {
			prevK = k - 1
		}
		prevX := v[offset+prevK]
		prevY := prevX - prevK
		for x > prevX && y > prevY {
			x--
			y--
			pairs = append(pairs, [2]int{x, y})
		}
		x, y = prevX, prevY
	}
	for x > 0 && y > 0 {
		x--
		y--
		pairs = append(pairs, [2]int{x, y})
	}
	sort.Slice(pairs, func(i, j int) bool { return pairs[i][0] < pairs[j][0] })
	return pairs
}
