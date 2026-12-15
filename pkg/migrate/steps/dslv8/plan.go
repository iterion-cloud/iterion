package dslv8

import (
	"bytes"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/iterion-cloud/iterion/pkg/botsource"
	"github.com/iterion-cloud/iterion/pkg/bundle"
	"github.com/iterion-cloud/iterion/pkg/dsl/fix"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/dsl/parser"
	"github.com/iterion-cloud/iterion/pkg/dsl/unit"
	"github.com/iterion-cloud/iterion/pkg/dsl/workflowfile"
)

// verdict is what the step does with one row.
type verdict int

const (
	// verdictUnchanged: the fixer rewrites nothing in the row.
	verdictUnchanged verdict = iota
	// verdictRewrite: the row is written with files.
	verdictRewrite
	// verdictHeld: the fixer rewrites the row and the step's proof of the
	// whole bundle refuses the result; why says what failed.
	verdictHeld
	// verdictRefused: the fixer refuses the bundle, or it cannot be laid
	// out; why says why.
	verdictRefused
)

// rowPlan is one live row planned.
type rowPlan struct {
	row     botsource.BotSource
	verdict verdict
	// files is the row's file map once rewritten (verdictRewrite only).
	files map[string]string
	why   string
	// changes says what the rewrite changes, one entry per file.
	changes []string
	prompts []string
	left    []leftover
	// notes are signals about the row beside its verdict.
	notes []string
	// profileOne lists the .bot files read in profile 1 once the plan is
	// carried out: the row's files as rewritten, or as they are.
	profileOne []string
}

// leftover is a construct the fixer leaves to the author, in one file.
type leftover struct {
	file string
	fix.Leftover
}

// source names the row in the report: tenant/slug and its identity.
func (p rowPlan) source() string {
	return fmt.Sprintf("%s/%s (%s v%d)", p.row.TenantID, p.row.Slug, p.row.ID, p.row.Version)
}

// scratchPrefix names the directories the plans lay rows out in.
const scratchPrefix = "iterion-migrate-" + StepID + "-"

// plan lays the row out in a scratch directory, rewrites every `.bot` of
// it with the fixer, and holds the new file map to the step's proof. It
// returns an error only when the scratch directory fails it; what is
// wrong with the row is its verdict.
func (s *Step) plan(row botsource.BotSource, floor string) (p rowPlan, err error) {
	p = rowPlan{row: row}
	if err := botsource.ValidSlug(row.Slug); err != nil {
		return p.refuse("its slug cannot name a bundle directory: %v", err), nil
	}
	scratch, err := os.MkdirTemp("", scratchPrefix)
	if err != nil {
		return p, fmt.Errorf("dslv8: scratch directory for %s: %w", p.source(), err)
	}
	defer func() {
		if rerr := removeScratch(scratch); rerr != nil && err == nil {
			err = rerr
		}
	}()
	dir := filepath.Join(scratch, row.Slug)
	if err := botsource.MaterializeStored(dir, row.Files); err != nil {
		return p.refuse("its files cannot be laid out: %v", err), nil
	}
	return s.planIn(p, dir, floor)
}

// fileFix is the fixer's outcome for one `.bot` of the row.
type fileFix struct {
	path, rel string
	res       *fix.TargetResult
}

func (s *Step) planIn(p rowPlan, dir, floor string) (rowPlan, error) {
	paths, err := botFiles(dir)
	if err != nil {
		return p, fmt.Errorf("dslv8: walk %s: %w", p.source(), err)
	}
	var fixes []fileFix
	var refusals []string
	sides := map[string]fix.SideFile{}
	moved := map[string]bool{}
	for _, path := range paths {
		rel, ok := relIn(dir, path)
		if !ok {
			refusals = append(refusals, fmt.Sprintf("%s lies outside the bundle", path))
			continue
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return p, fmt.Errorf("dslv8: read %s of %s: %w", rel, p.source(), err)
		}
		res, err := s.fix()(path, raw, fix.Options{})
		if err != nil {
			refusals = append(refusals, strings.ReplaceAll(strings.ReplaceAll(err.Error(), dir+string(filepath.Separator), ""), dir, "<bundle>"))
			continue
		}
		for _, l := range res.Left {
			p.left = append(p.left, leftover{file: rel, Leftover: l})
		}
		for _, sf := range res.Files {
			if prev, dup := sides[sf.Path]; dup && !bytes.Equal(prev.Content, sf.Content) {
				refusals = append(refusals, fmt.Sprintf("two files of the bundle rewrite %s otherwise", sideRel(dir, sf.Path)))
				continue
			}
			sides[sf.Path] = sf
		}
		if res.ProfileMoved {
			if owner := bundle.OwningDir(path); owner != "" && within(dir, owner) {
				moved[owner] = true
			} else {
				p.notes = append(p.notes, fmt.Sprintf("%s moves to profile 2 and belongs to no bundle to carry requires.iterion", rel))
			}
		}
		fixes = append(fixes, fileFix{path: path, rel: rel, res: res})
	}
	if len(refusals) > 0 {
		p.profileOne = profileOneFiles(p.row.Files)
		return p.refuse("the fixer refuses it, nothing of the bundle is rewritten: %s", strings.Join(refusals, "; ")), nil
	}

	// The floor each bundle moved to profile 2 needs, read off the sources
	// as the rewrite leaves them — the decision `iterion fix --to v8`
	// takes before it writes. The manifest's own keys raise it further
	// where it is written (raiseFloor).
	dirs := slices.Sorted(maps.Keys(moved))
	need := map[string]string{}
	syntaxOf := map[string]bundle.SyntaxRequirements{}
	for _, d := range dirs {
		staged := map[string]string{}
		for _, f := range fixes {
			if !f.res.Changed || bundle.OwningDir(f.path) != d {
				continue
			}
			if rel, err := filepath.Rel(d, f.path); err == nil {
				staged[filepath.ToSlash(rel)] = string(f.res.Fixed)
			}
		}
		syntax := bundle.MaxSyntaxRequirementsDirStaged(d, staged)
		if len(syntax.Short) > 0 {
			p.profileOne = profileOneFiles(p.row.Files)
			return p.refuse("the floor its sources need cannot be told — not read whole (C256): %s", strings.Join(syntax.Short, "; ")), nil
		}
		bundleFloor := floor
		if req, _ := bundle.RequiredRelease(syntax); req != "" {
			if c, ok := bundle.CompareVersions(req, bundleFloor); !ok || c > 0 {
				bundleFloor = req
			}
		}
		need[d], syntaxOf[d] = bundleFloor, syntax
	}

	// The diagnostics of every unit as the row stands, before the rewrite
	// is laid over it.
	mains := mainsOf(dir, paths)
	before, problems := compileUnits(dir, mains)
	if len(problems) > 0 {
		p.profileOne = profileOneFiles(p.row.Files)
		return p.refuse("its units do not compile as stored: %s", strings.Join(problems, "; ")), nil
	}

	files := maps.Clone(p.row.Files)
	for _, f := range fixes {
		var constructs []string
		for _, rw := range f.res.Rewrites {
			if rw.File == "" && !slices.Contains(constructs, rw.Construct) {
				constructs = append(constructs, rw.Construct)
			}
		}
		if !bytes.Equal(f.res.Fixed, f.res.Original) {
			files[f.rel] = string(f.res.Fixed)
			p.changes = append(p.changes, fmt.Sprintf("%s [%s]", f.rel, strings.Join(constructs, " ")))
		}
		for _, pc := range f.res.Prompts {
			p.prompts = append(p.prompts, fmt.Sprintf("%s:%d prompt %s: %d blank line(s) now reach the model as paragraph breaks", f.rel, pc.Line, pc.Name, pc.BlankLines))
		}
	}
	for _, sp := range slices.Sorted(maps.Keys(sides)) {
		sf := sides[sp]
		rel, ok := relIn(dir, sp)
		if !ok {
			p.profileOne = profileOneFiles(p.row.Files)
			return p.refuse("the rewrite writes %s, outside the bundle", sp), nil
		}
		files[rel] = string(sf.Content)
		verb := "writes"
		if sf.Original != nil {
			verb = "rewrites"
		}
		p.changes = append(p.changes, fmt.Sprintf("%s %s [%s]", verb, rel, sf.Construct))
	}
	for _, d := range dirs {
		mp := manifestIn(d)
		if mp == "" {
			p.notes = append(p.notes, fmt.Sprintf("%s has no manifest to carry requires.iterion", bundleRel(dir, d)))
			continue
		}
		rel, _ := relIn(dir, mp)
		body, err := os.ReadFile(mp)
		if err != nil {
			return p, fmt.Errorf("dslv8: read %s of %s: %w", rel, p.source(), err)
		}
		if sf, ok := sides[mp]; ok {
			body = sf.Content
		}
		raised, from, to, err := raiseFloor(mp, body, need[d], syntaxOf[d])
		if err != nil {
			p.profileOne = profileOneFiles(p.row.Files)
			return p.refuse("%s: %v", rel, err), nil
		}
		if raised != nil {
			files[rel] = string(raised)
			p.changes = append(p.changes, fmt.Sprintf("%s requires.iterion %q → %q", rel, from, to))
		}
	}

	if maps.Equal(files, p.row.Files) {
		p.verdict = verdictUnchanged
		p.changes, p.prompts = nil, nil
		p.profileOne = profileOneFiles(p.row.Files)
		return p, nil
	}
	if why := s.prove(p.row, files, dir, mains, before, fixes); why != "" {
		p.verdict, p.why = verdictHeld, why
		p.profileOne = profileOneFiles(p.row.Files)
		return p, nil
	}
	p.verdict, p.files = verdictRewrite, files
	p.profileOne = profileOneFiles(files)
	return p, nil
}

// prove holds the row's new file map to what the store and the server
// accept and to what the units compiled to: "" when it holds, else the
// first failure. It lays files over dir, where the row was laid out.
func (s *Step) prove(row botsource.BotSource, files map[string]string, dir string, mains []string, before map[string][]string, fixes []fileFix) string {
	if row.Version <= 0 {
		return "the row carries no version to write it under as an if-match, so a concurrent edit could be overwritten"
	}
	next := row
	next.Files = files
	if err := next.Validate(); err != nil {
		return fmt.Sprintf("the store refuses the rewritten bundle: %v", err)
	}
	if gap := floorGap(files); gap != "" && floorGap(row.Files) == "" {
		return fmt.Sprintf("the rewritten bundle needs an engine floor it does not declare, and the server would refuse its next write: %s", gap)
	}
	if err := botsource.MaterializeStored(dir, files); err != nil {
		return fmt.Sprintf("the rewritten bundle cannot be laid out: %v", err)
	}
	after, problems := compileUnits(dir, mains)
	if len(problems) > 0 {
		return fmt.Sprintf("the rewritten bundle does not re-parse: %s", strings.Join(problems, "; "))
	}
	var fixed []string
	for _, f := range fixes {
		for _, d := range f.res.Fixes {
			fixed = append(fixed, diagKey(dir, d))
		}
	}
	for _, main := range mains {
		want := minus(before[main], fixed)
		if got := after[main]; !slices.Equal(got, want) {
			return fmt.Sprintf("%s compiles to other diagnostics than it had minus the ones the rewrite fixes: %s", main, keyDiff(want, got))
		}
	}
	return ""
}

func (p rowPlan) refuse(format string, args ...any) rowPlan {
	p.verdict, p.why = verdictRefused, fmt.Sprintf(format, args...)
	p.files, p.changes, p.prompts = nil, nil, nil
	return p
}

// botFiles lists the `.bot` files of the bundle at dir as `iterion fix
// --to v8 <dir>` reads them: a walk that skips what every walk skips
// (workflowfile.SkipWalkDir), sorted, then the fragments each one's
// imports reach that the walk did not (unit.MembersDir).
func botFiles(dir string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if p != dir && workflowfile.SkipWalkDir(d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if workflowfile.IsWorkflowFile(p) {
			seen[p] = true
			out = append(out, p)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(out)
	for _, f := range slices.Clone(out) {
		rels, err := unit.MembersDir(f, nil)
		if err != nil || len(rels) < 2 || rels[0] != filepath.Base(f) {
			continue
		}
		for _, rel := range rels[1:] {
			name := filepath.Join(filepath.Dir(f), filepath.FromSlash(rel))
			if !seen[name] {
				seen[name] = true
				out = append(out, name)
			}
		}
	}
	return out, nil
}

// mainsOf are the files among paths that a unit is read from: every one
// that is no fragment (no `lib/` directory above it), by slash path under
// dir.
func mainsOf(dir string, paths []string) []string {
	var out []string
	for _, p := range paths {
		rel, ok := relIn(dir, p)
		if !ok {
			continue
		}
		if slices.Contains(strings.Split(path.Dir(rel), "/"), unit.FragmentDir) {
			continue
		}
		out = append(out, rel)
	}
	return out
}

// compileUnits loads and compiles the unit of each main under dir: the
// sorted keys of its compile diagnostics by main, and what kept a unit from
// loading or parsing.
func compileUnits(dir string, mains []string) (map[string][]string, []string) {
	out := map[string][]string{}
	var problems []string
	for _, rel := range mains {
		u, err := unit.LoadDir(filepath.Join(dir, filepath.FromSlash(rel)))
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", rel, err))
			continue
		}
		if u.HasErrors() {
			var errs []string
			for _, d := range u.Diagnostics {
				if d.Severity == parser.SeverityError {
					errs = append(errs, d.Message)
				}
			}
			problems = append(problems, fmt.Sprintf("%s: %s", rel, strings.Join(errs, "; ")))
			continue
		}
		if u.Merged == nil {
			problems = append(problems, fmt.Sprintf("%s carries no program", rel))
			continue
		}
		var keys []string
		for _, d := range ir.Compile(u.Merged).Diagnostics {
			keys = append(keys, diagKey(dir, d))
		}
		sort.Strings(keys)
		out[rel] = keys
	}
	return out, problems
}

// lineRe is a line number a diagnostic message names: a rewrite that moves
// lines moves it, and the message says the same thing.
var lineRe = regexp.MustCompile(`\bline \d+`)

// diagKey is what a diagnostic says, apart from where its lines fall: its
// code, file under dir, node, edge and message.
func diagKey(dir string, d ir.Diagnostic) string {
	file := d.File
	if rel, ok := relIn(dir, file); ok {
		file = rel
	}
	msg := lineRe.ReplaceAllString(strings.ReplaceAll(d.Message, dir, "<bundle>"), "line N")
	return string(d.Code) + "|" + file + "|" + d.NodeID + "|" + d.EdgeID + "|" + msg
}

// minus is the sorted keys of have with one occurrence of each key of drop
// taken out where have holds it.
func minus(have, drop []string) []string {
	out := slices.Clone(have)
	for _, k := range drop {
		if i := slices.Index(out, k); i >= 0 {
			out = slices.Delete(out, i, i+1)
		}
	}
	return out
}

// keyDiff names the first key want and got disagree on.
func keyDiff(want, got []string) string {
	for _, k := range got {
		if !slices.Contains(want, k) {
			return "it gains " + k
		}
	}
	for _, k := range want {
		if !slices.Contains(got, k) {
			return "it loses " + k
		}
	}
	return fmt.Sprintf("%d diagnostics where %d were expected", len(got), len(want))
}

// floorGap is why the server's syntax-floor admission would refuse files
// for the floor they declare (bundle.CheckSyntaxFloor, shared with
// `validate`'s C252), "" when it accepts it.
func floorGap(files map[string]string) string {
	syntax := bundle.MaxSyntaxRequirements(files)
	if len(syntax.Short) > 0 {
		return "sources not read whole (C256): " + strings.Join(syntax.Short, "; ")
	}
	pf := bundle.CheckSyntaxFloor((&botsource.BotSource{Files: files}).Manifest(), syntax)
	if pf.OK {
		return ""
	}
	if pf.Declared == "" {
		return fmt.Sprintf("it uses %s and declares no requires.iterion (needs >= %s)", pf.Uses, pf.Need)
	}
	return fmt.Sprintf("it uses %s and declares requires.iterion %q, below %s", pf.Uses, pf.Declared, pf.Need)
}

// raiseFloor is the manifest at mp, whose bytes are body, made to require
// at least floor, as `iterion fix --to v8` raises it, and at least what
// the whole rewritten bundle needs — its sources' syntax and the keys the
// manifest itself declares (bundle.RequiredReleaseOf), the floor the
// server's admission reads (floorGap) — so a raise never writes a floor
// below one a manifest key already asks for. It is nil when the declared
// floor is at or above that already. from and to are the requirement
// before and after.
func raiseFloor(mp string, body []byte, floor string, syntax bundle.SyntaxRequirements) (out []byte, from, to string, err error) {
	_, m, err := bundle.PatchManifest(mp, body, bundle.ManifestPatch{})
	if err != nil {
		return nil, "", "", err
	}
	if need, _ := bundle.RequiredReleaseOf(bundle.SubjectOf(m, syntax)); need != "" {
		if c, ok := bundle.CompareVersions(need, floor); !ok || c > 0 {
			floor = need
		}
	}
	if m != nil && m.Requires != nil {
		from = m.Requires.Iterion
	}
	if from != "" {
		have := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(from), ">="))
		if cmp, ok := bundle.CompareVersions(have, floor); ok && cmp >= 0 {
			return nil, from, "", nil
		}
	}
	to = ">= " + floor
	out, _, err = bundle.PatchManifest(mp, body, bundle.ManifestPatch{Requires: &bundle.Requires{Iterion: to}})
	if err != nil {
		return nil, "", "", err
	}
	return out, from, to, nil
}

// manifestIn is the manifest of the bundle at dir, "" when it has none.
func manifestIn(dir string) string {
	for _, name := range []string{bundle.ManifestFile, bundle.ManifestFileAlt} {
		p := filepath.Join(dir, name)
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

// profileOneFiles lists the `.bot` files of files read in syntax profile
// 1: no `dsl:` header, `dsl: 1`, or a header the parser refuses.
func profileOneFiles(files map[string]string) []string {
	var out []string
	for rel, content := range files {
		if !workflowfile.IsWorkflowFile(rel) {
			continue
		}
		text := strings.ReplaceAll(strings.TrimPrefix(content, "\ufeff"), "\r\n", "\n")
		if parser.ReadPreamble(text).Profile < 2 {
			out = append(out, rel)
		}
	}
	sort.Strings(out)
	return out
}

// relIn is p's slash path under dir, when p lies under it.
func relIn(dir, p string) (string, bool) {
	if p == "" {
		return "", false
	}
	rel, err := filepath.Rel(dir, p)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", false
	}
	return filepath.ToSlash(rel), true
}

// within reports whether p is dir or lies under it.
func within(dir, p string) bool {
	if filepath.Clean(p) == filepath.Clean(dir) {
		return true
	}
	_, ok := relIn(dir, p)
	return ok
}

// sideRel names a side file in the report.
func sideRel(dir, p string) string {
	if rel, ok := relIn(dir, p); ok {
		return rel
	}
	return p
}

// bundleRel names a bundle directory of the row in the report.
func bundleRel(dir, d string) string {
	if filepath.Clean(d) == filepath.Clean(dir) {
		return "the bundle"
	}
	if rel, ok := relIn(dir, d); ok {
		return rel + "/"
	}
	return d
}

// removeScratch removes a directory a plan created: absolute, directly
// under the temporary directory, named for this step. Anything else is
// refused, nothing removed.
func removeScratch(dir string) error {
	if !filepath.IsAbs(dir) || filepath.Dir(dir) != filepath.Clean(os.TempDir()) || !strings.HasPrefix(filepath.Base(dir), scratchPrefix) {
		return fmt.Errorf("dslv8: refusing to remove %q: not a scratch directory of this step", dir)
	}
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("dslv8: remove scratch directory %s: %w", dir, err)
	}
	return nil
}
