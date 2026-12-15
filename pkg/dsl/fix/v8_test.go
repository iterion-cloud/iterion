package fix

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	yamlv3 "gopkg.in/yaml.v3"

	"github.com/iterion-cloud/iterion/internal/testfs"
	"github.com/iterion-cloud/iterion/pkg/dsl/ast"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/dsl/migrate"
	"github.com/iterion-cloud/iterion/pkg/dsl/parser"
	"github.com/iterion-cloud/iterion/pkg/removed"
)

var updateV8 = flag.Bool("update", false, "rewrite the goldens under testdata/v8 from what the rewrite produces")

// A case of testdata/v8 is a tree (in/), the tree the rewrite leaves
// (out/) and the report (report.json). A `.bot` is committed as
// `.bot.txt`: the repository's own `.bot` files are held to profile 2, and
// these are the sources that are not yet.
const botSuffix = ".txt"

// v8Report is one file's outcome as a golden pins it: paths relative to
// the tree, the tree's own path replaced by <tree>.
type v8Report struct {
	File         string                 `json:"file"`
	Changed      bool                   `json:"changed"`
	ProfileMoved bool                   `json:"profile_moved,omitempty"`
	Rewrites     []Rewrite              `json:"rewrites,omitempty"`
	Left         []Leftover             `json:"left,omitempty"`
	Files        []string               `json:"files,omitempty"`
	Prompts      []migrate.PromptChange `json:"prompts,omitempty"`
}

// copyCase copies a case's in/ tree to dst, each `.bot.txt` as `.bot`.
func copyCase(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, strings.TrimSuffix(rel, botSuffix))
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		body, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, body, 0o644)
	})
	if err != nil {
		t.Fatalf("copy %s: %v", src, err)
	}
}

// treeFiles is every file under root, by slash path, a `.bot` keyed as
// the `.bot.txt` it is committed as.
func treeFiles(t *testing.T, root string, committed bool) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if !committed && strings.HasSuffix(rel, ".bot") {
			rel += botSuffix
		}
		body, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		out[rel] = string(body)
		return nil
	})
	if err != nil {
		t.Fatalf("read %s: %v", root, err)
	}
	return out
}

// rootBots are the `.bot` files at the root of a tree, main.bot first.
func rootBots(t *testing.T, root string) []string {
	t.Helper()
	ents, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range ents {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".bot") {
			out = append(out, filepath.Join(root, e.Name()))
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if filepath.Base(out[i]) == "main.bot" {
			return true
		}
		return out[i] < out[j]
	})
	return out
}

// libBots are the `.bot` fragments under the lib/ of a tree, by path.
func libBots(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(filepath.Join(root, "lib"), func(path string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return filepath.SkipDir
		}
		if err != nil {
			return err
		}
		if !d.IsDir() && strings.HasSuffix(path, ".bot") {
			out = append(out, path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(out)
	return out
}

// fixTree rewrites every root `.bot` of tree toward v8, then every lib/
// fragment, and writes what the rewrite plans, the way the CLI does; it
// returns the results by file.
func fixTree(t *testing.T, tree string) []*TargetResult {
	t.Helper()
	var out []*TargetResult
	for _, path := range append(rootBots(t, tree), libBots(t, tree)...) {
		src, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		res, err := ToV8(path, src, Options{})
		if err != nil {
			t.Fatalf("ToV8(%s): %v", path, err)
		}
		if res.Changed {
			if err := os.WriteFile(path, res.Fixed, 0o644); err != nil {
				t.Fatal(err)
			}
			for _, f := range res.Files {
				if err := os.MkdirAll(filepath.Dir(f.Path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(f.Path, f.Content, 0o644); err != nil {
					t.Fatal(err)
				}
			}
		}
		out = append(out, res)
	}
	return out
}

func reportOf(t *testing.T, tree string, res *TargetResult) v8Report {
	t.Helper()
	rel := func(p string) string {
		r, err := filepath.Rel(tree, p)
		if err != nil {
			t.Fatal(err)
		}
		return filepath.ToSlash(r)
	}
	r := v8Report{File: rel(res.Name), Changed: res.Changed, ProfileMoved: res.ProfileMoved, Left: res.Left, Prompts: res.Prompts}
	for _, rw := range res.Rewrites {
		if rw.File != "" {
			rw.File = rel(rw.File)
		}
		if rw.Writes != "" {
			rw.Writes = rel(rw.Writes)
		}
		r.Rewrites = append(r.Rewrites, rw)
	}
	for _, f := range res.Files {
		r.Files = append(r.Files, rel(f.Path))
	}
	return r
}

func caseDirs(t *testing.T) []string {
	t.Helper()
	dirs, err := filepath.Glob(filepath.Join("testdata", "v8", "*"))
	if err != nil || len(dirs) == 0 {
		t.Fatalf("no case under testdata/v8 (%v)", err)
	}
	sort.Strings(dirs)
	return dirs
}

// Each case of testdata/v8 rewrites to its golden tree and report, and a
// second run over the rewritten tree changes nothing and leaves the same
// constructs: the rewrite is idempotent.
func TestV8Goldens(t *testing.T) {
	for _, dir := range caseDirs(t) {
		t.Run(filepath.Base(dir), func(t *testing.T) {
			tree := filepath.Join(t.TempDir(), "tree")
			copyCase(t, filepath.Join(dir, "in"), tree)
			results := fixTree(t, tree)
			var reports []v8Report
			for _, res := range results {
				reports = append(reports, reportOf(t, tree, res))
			}
			gotReport, err := json.MarshalIndent(reports, "", "  ")
			if err != nil {
				t.Fatal(err)
			}
			gotReport = append(bytes.ReplaceAll(gotReport, []byte(tree), []byte("<tree>")), '\n')
			gotTree := treeFiles(t, tree, false)
			if *updateV8 {
				// The golden tree is this case's own, under testdata/v8.
				out := filepath.Join(dir, "out")
				testfs.RemoveAll(t, dir, out)
				for rel, body := range gotTree {
					p := filepath.Join(out, filepath.FromSlash(rel))
					if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(filepath.Join(dir, "report.json"), gotReport, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			wantReport, err := os.ReadFile(filepath.Join(dir, "report.json"))
			if err != nil {
				t.Fatalf("read the golden report (go test -run TestV8Goldens -update writes it): %v", err)
			}
			if !bytes.Equal(gotReport, wantReport) {
				t.Errorf("report:\n%s\nwant:\n%s", gotReport, wantReport)
			}
			wantTree := treeFiles(t, filepath.Join(dir, "out"), true)
			for rel, want := range wantTree {
				if got, ok := gotTree[rel]; !ok {
					t.Errorf("%s: not in the rewritten tree", rel)
				} else if got != want {
					t.Errorf("%s:\n%s\nwant:\n%s", rel, got, want)
				}
			}
			for rel := range gotTree {
				if _, ok := wantTree[rel]; !ok {
					t.Errorf("%s: in the rewritten tree, not in the golden", rel)
				}
			}

			// Idempotence: the rewritten tree has nothing left to rewrite, and
			// what is left to the author is what the first run left.
			for i, res := range fixTree(t, tree) {
				if res.Changed || len(res.Rewrites) > 0 || len(res.Files) > 0 {
					t.Errorf("%s: a second run rewrites again: %+v", res.Name, res.Rewrites)
				}
				if got, want := leftKeys(res.Left), leftKeys(results[i].Left); !slices.Equal(got, want) {
					t.Errorf("%s: a second run leaves %q, the first left %q", res.Name, got, want)
				}
			}
		})
	}
}

func leftKeys(left []Leftover) []string {
	var out []string
	for _, l := range left {
		out = append(out, l.Construct+"@"+l.Node)
	}
	sort.Strings(out)
	return out
}

// runCase runs the rewrite over a copy of a case's in/ tree and returns
// the tree and the result of its one root `.bot`.
func runCase(t *testing.T, name string) (string, *TargetResult) {
	t.Helper()
	tree := filepath.Join(t.TempDir(), "tree")
	copyCase(t, filepath.Join("testdata", "v8", name, "in"), tree)
	results := fixTree(t, tree)
	if len(results) == 0 {
		t.Fatalf("case %s: no .bot at its root", name)
	}
	return tree, results[0]
}

func leftOf(res *TargetResult, construct string) []Leftover {
	var out []Leftover
	for _, l := range res.Left {
		if l.Construct == construct {
			out = append(out, l)
		}
	}
	return out
}

func rewritesOf(res *TargetResult, construct string) []Rewrite {
	var out []Rewrite
	for _, rw := range res.Rewrites {
		if rw.Construct == construct {
			out = append(out, rw)
		}
	}
	return out
}

// The aliases of `language:` are rewritten to the spelling v8 keeps — the
// same interpreter — top-level and in a group, the comment on the line
// kept; `sh` is no alias and stays.
func TestV8LanguageAliasesRewritten(t *testing.T) {
	_, res := runCase(t, "language")
	f := parseBytes(t, res.Fixed)
	got := map[string]string{}
	for _, td := range toolDecls(f) {
		got[qualified(td.group, td.decl.Name)] = td.decl.Language
	}
	want := map[string]string{"js_step": "js", "py_step": "py", "py3_step": "py", "sh_step": "sh", "pair.inner": "js"}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: language %q, want %q", k, got[k], v)
		}
	}
	if !strings.Contains(string(res.Fixed), "language: js   # the alias") {
		t.Errorf("the rewrite does not keep the line's comment:\n%s", res.Fixed)
	}
	if len(res.Left) != 0 {
		t.Errorf("left: %+v", res.Left)
	}
}

// A `tool_policy:` matches script nodes by the language as spelled: a
// pattern that spells the alias or its canonical form makes the rewrite
// flip what the policy allows, so the node is left, the source unchanged.
func TestV8LanguageAliasLeftWhereAPolicySpellsTheLanguage(t *testing.T) {
	_, res := runCase(t, "language-policy")
	if !bytes.Equal(res.Fixed, res.Original) {
		t.Fatalf("the file was rewritten:\n%s", res.Fixed)
	}
	var nodes []string
	for _, l := range res.Left {
		if !strings.HasPrefix(l.Construct, "language:") {
			continue
		}
		if !strings.Contains(l.Why, "tool policy") {
			t.Errorf("unexpected left: %+v", l)
		}
		nodes = append(nodes, l.Node)
	}
	if !slices.Equal(nodes, []string{"hello", "other"}) {
		t.Fatalf("left nodes %q, want hello (the policy spells node) and other (the policy spells py)", nodes)
	}
}

// A node of a lib/ fragment runs under the policy of every bot beside
// that lib/ that imports it: a sibling entry's policy that spells the
// language keeps the node as it is, though the fragment's own main carries
// no policy; a bot there that does not import the fragment does not.
func TestV8LanguageAliasInAFragmentReadsEveryImporterPolicy(t *testing.T) {
	tree := filepath.Join(t.TempDir(), "tree")
	copyCase(t, filepath.Join("testdata", "v8", "language-fragment", "in"), tree)
	frag := filepath.Join(tree, "lib", "tools.bot")
	fixFrag := func(t *testing.T) *TargetResult {
		t.Helper()
		src, err := os.ReadFile(frag)
		if err != nil {
			t.Fatal(err)
		}
		res, err := ToV8(frag, src, Options{})
		if err != nil {
			t.Fatalf("ToV8(%s): %v", frag, err)
		}
		return res
	}

	res := fixFrag(t)
	if !bytes.Equal(res.Fixed, res.Original) {
		t.Fatalf("the fragment was rewritten though extend.bot's policy spells script:js:\n%s", res.Fixed)
	}
	if l := leftOf(res, "language:node"); len(l) != 1 || l[0].Node != "hello" || !strings.Contains(l[0].Why, `"script:js:hello" of extend.bot, which imports the file, names`) {
		t.Fatalf("language:node left: %+v", l)
	}

	// extend.bot no longer imports the fragment: solo.bot's policy, which
	// spells script:node: but runs none of its nodes, keeps nothing.
	noImport := "dsl: 2\n\nworkflow extend_flow:\n  worktree: none\n  sandbox: none\n  tool_policy: [\"script:js:hello\"]\n  entry: done\n"
	if err := os.WriteFile(filepath.Join(tree, "extend.bot"), []byte(noImport), 0o644); err != nil {
		t.Fatal(err)
	}
	res = fixFrag(t)
	if rw := rewritesOf(res, "language:node"); len(rw) != 1 || len(res.Left) != 0 {
		t.Fatalf("with no importer spelling the language, rewrites %+v, left %+v", res.Rewrites, res.Left)
	}

	// A bundle that exports the fragment hands it to bundles whose
	// policies no file of the tree carries: the node is left.
	manifest := "name: language-fragment\nschema_version: 1\nexports:\n  fragments:\n    - id: tools\n      path: lib/tools.bot\n"
	if err := os.WriteFile(filepath.Join(tree, "manifest.yaml"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	res = fixFrag(t)
	if l := leftOf(res, "language:node"); len(l) != 1 || !strings.Contains(l[0].Why, "exports the fragment") || !bytes.Equal(res.Fixed, res.Original) {
		t.Fatalf("an exported fragment: left %+v, fixed:\n%s", l, res.Fixed)
	}
}

// project_root goes where its removal reads the same — false, false with a
// comment (the comment stays), true beside visibility (its C171 is
// fixed), true in a memory block that is not enabled — and the file then
// moves to profile 2.
func TestV8ProjectRootDroppedWhereItReadsTheSame(t *testing.T) {
	_, res := runCase(t, "project-root")
	for _, tok := range parser.NewLexer("flow.bot", string(res.Fixed)).All() {
		if tok.Type == parser.TokenProjectRoot {
			t.Fatalf("project_root left in at line %d:\n%s", tok.Line, res.Fixed)
		}
	}
	if !strings.Contains(string(res.Fixed), "    # the default, said aloud\n") {
		t.Errorf("the comment of the dropped line is not kept:\n%s", res.Fixed)
	}
	if n := len(rewritesOf(res, "project_root")); n != 4 {
		t.Errorf("%d project_root rewrites, want 4: %+v", n, res.Rewrites)
	}
	if !res.ProfileMoved || len(res.Left) != 0 {
		t.Errorf("profile moved %v, left %+v", res.ProfileMoved, res.Left)
	}
	for _, d := range compileFixed(t, res) {
		if d.Code == ir.DiagMemoryVisibilityConflict {
			t.Errorf("C171 survives: %s", d.Message)
		}
	}
}

// The result names the diagnostics its kept rewrites remove: the C171 of
// the node whose project_root: true sat beside visibility, and nothing a
// rewrite left in place. A file no rewrite fixes a diagnostic of names
// none.
func TestV8ResultNamesTheDiagnosticsTheRewritesFix(t *testing.T) {
	_, res := runCase(t, "project-root")
	if len(res.Fixes) != 1 || res.Fixes[0].Code != ir.DiagMemoryVisibilityConflict || res.Fixes[0].NodeID != "both" {
		t.Fatalf("fixes = %+v, want the C171 of node both alone", res.Fixes)
	}
	_, left := runCase(t, "project-root-left")
	if len(left.Fixes) != 0 {
		t.Fatalf("a file left as it is names fixes %+v", left.Fixes)
	}
}

// project_root: true alone in an enabled block has no rewrite that reads
// the same in iterion.cloud: it is left, and the profile with it — profile
// 2 does not read the property.
func TestV8ProjectRootTrueAloneIsLeft(t *testing.T) {
	_, res := runCase(t, "project-root-left")
	if !bytes.Equal(res.Fixed, res.Original) {
		t.Fatalf("the file was rewritten:\n%s", res.Fixed)
	}
	pr := leftOf(res, "project_root")
	if len(pr) != 1 || pr[0].Node != "keeper" || pr[0].Line != 18 || !strings.Contains(pr[0].Why, "visibility: project") {
		t.Fatalf("project_root left: %+v", pr)
	}
	if prof := leftOf(res, "dsl:1"); len(prof) != 1 || !strings.Contains(prof[0].Why, "project_root") {
		t.Fatalf("profile left: %+v", prof)
	}
}

// A main.bot no marker makes a bundle has nowhere to carry presets/
// files: the block is left, with why, and the source is unchanged.
func TestV8PresetsStayWithoutABundle(t *testing.T) {
	tree, res := runCase(t, "presets-loose")
	if !bytes.Equal(res.Fixed, res.Original) || len(res.Files) != 0 {
		t.Fatalf("the presets moved: %s %+v", res.Fixed, res.Files)
	}
	if _, err := os.Stat(filepath.Join(tree, "presets")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a presets/ directory was written: %v", err)
	}
	if l := leftOf(res, "presets"); len(l) != 1 || !strings.Contains(l[0].Why, "no bundle's main.bot") {
		t.Fatalf("presets left: %+v", l)
	}
}

// A bundle with another workflow beside its main.bot would hand that one
// the presets too: the block is left, with why, nothing written.
func TestV8PresetsStayWhereTheBundleHasAnotherWorkflow(t *testing.T) {
	tree, res := runCase(t, "presets-sibling")
	if !bytes.Equal(res.Fixed, res.Original) || len(res.Files) != 0 {
		t.Fatalf("the presets moved: %s %+v", res.Fixed, res.Files)
	}
	if _, err := os.Stat(filepath.Join(tree, "presets")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a presets/ directory was written: %v", err)
	}
	if l := leftOf(res, "presets"); len(l) != 1 || !strings.Contains(l[0].Why, "serves other.bot too") {
		t.Fatalf("presets left: %+v", l)
	}
}

// A preset the compiler finds fault with does not move: a preset file is
// not checked, so the move would silence the finding. The finding is the
// unit's — a preset's diagnostic names no node — and the block stays.
func TestV8PresetsWithADiagnosticStay(t *testing.T) {
	tree := filepath.Join(t.TempDir(), "tree")
	copyCase(t, filepath.Join("testdata", "v8", "presets", "in"), tree)
	path := filepath.Join(tree, "main.bot")
	src, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	bad := bytes.Replace(src, []byte("  quick:\n    on: true\n"), []byte("  quick:\n    on: true\n    nope: 2\n"), 1)
	if bytes.Equal(bad, src) {
		t.Fatal("the fixture changed: the quick preset is not where the test edits it")
	}
	res, err := ToV8(path, bad, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Files) != 0 || !bytes.Equal(res.Fixed, bad) {
		t.Fatalf("the presets moved: %+v", res.Files)
	}
	if l := leftOf(res, "presets"); len(l) != 1 || !strings.Contains(l[0].Why, "C070") {
		t.Fatalf("presets left: %+v", l)
	}
}

// The moved presets read back, through the bundle's loader and the
// engine's reading of a var, as the in-source ones did; the preset files
// carry nothing but the values.
func TestV8PresetsMoveToFilesThatReadTheSame(t *testing.T) {
	tree, res := runCase(t, "presets")
	if res.Fixed == nil || strings.Contains(string(res.Fixed), "presets:") {
		t.Fatalf("the block is still there:\n%s", res.Fixed)
	}
	if len(res.Files) != 2 {
		t.Fatalf("files: %+v", res.Files)
	}
	before, err := loadSource(filepath.Join(tree, "main.bot"), res.Original, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if why := provePresetFiles(before, res.Files); why != "" {
		t.Fatalf("the files do not read as the block: %s", why)
	}
}

// A preset file hands the run an integer as an int, the block as an
// int64, and the expression language does not read the two alike
// (`-vars.count` negates one and refuses the other): a block that sets an
// int var stays, the proof naming the two types, nothing written.
func TestV8PresetsSettingAnIntStay(t *testing.T) {
	tree, res := runCase(t, "presets-int")
	if !bytes.Equal(res.Fixed, res.Original) || len(res.Files) != 0 {
		t.Fatalf("the presets moved: %s %+v", res.Fixed, res.Files)
	}
	if _, err := os.Stat(filepath.Join(tree, "presets")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a presets/ directory was written: %v", err)
	}
	if l := leftOf(res, "presets"); len(l) != 1 || !strings.Contains(l[0].Why, `"count" reads 3 (int64) in the block and 3 (int) in its file`) {
		t.Fatalf("presets left: %+v", l)
	}
}

// presetsTree copies a case's in/ tree, nothing rewritten, and plans the
// rewrite of its main.bot: the path, its bytes, and the plan.
func presetsTree(t *testing.T, name string) (string, []byte, *TargetResult) {
	t.Helper()
	tree := filepath.Join(t.TempDir(), "tree")
	copyCase(t, filepath.Join("testdata", "v8", name, "in"), tree)
	path := filepath.Join(tree, "main.bot")
	src, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	res, err := ToV8(path, src, Options{})
	if err != nil {
		t.Fatal(err)
	}
	return path, src, res
}

// writePresetFiles writes files where the move would write them, as a
// run stopped before its bot leaves them.
func writePresetFiles(t *testing.T, files []SideFile) {
	t.Helper()
	for _, f := range files {
		if err := os.MkdirAll(filepath.Dir(f.Path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f.Path, f.Content, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// A presets/<name>.md whose bytes are the ones the move writes is the
// preset moved already — a run stopped between its preset files and its
// bot: the preset leaves the block and no file is planned for it; the
// others move as before.
func TestV8PresetsMovedAlreadyLeaveTheBlock(t *testing.T) {
	for _, moved := range []int{1, 2} {
		t.Run(fmt.Sprintf("%d moved", moved), func(t *testing.T) {
			path, src, first := presetsTree(t, "presets")
			if len(first.Files) != 2 {
				t.Fatalf("the fixture changed: files %+v", first.Files)
			}
			writePresetFiles(t, first.Files[:moved])
			res, err := ToV8(path, src, Options{})
			if err != nil {
				t.Fatal(err)
			}
			if l := leftOf(res, "presets"); len(l) != 0 {
				t.Fatalf("presets left: %+v", l)
			}
			if !bytes.Equal(res.Fixed, first.Fixed) {
				t.Fatalf("the rerun reads otherwise than the first run:\n%s", res.Fixed)
			}
			if !slices.EqualFunc(res.Files, first.Files[moved:], func(a, b SideFile) bool { return a.Path == b.Path && bytes.Equal(a.Content, b.Content) }) {
				t.Fatalf("files planned: %+v, want the ones not moved yet: %+v", res.Files, first.Files[moved:])
			}
			if n := len(rewritesOf(res, "presets")); n != len(first.Files) {
				t.Fatalf("%d presets rewrite(s), want %d", n, len(first.Files))
			}
		})
	}
}

// A presets/<name>.md that reads otherwise than the move would write it is
// the author's, even one byte off: the block stays.
func TestV8PresetsCarriedOtherwiseStay(t *testing.T) {
	path, src, first := presetsTree(t, "presets")
	f := first.Files[0]
	f.Content = append(slices.Clone(f.Content), '\n')
	writePresetFiles(t, []SideFile{f})
	res, err := ToV8(path, src, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Files) != 0 || !strings.Contains(string(res.Fixed), "presets:") {
		t.Fatalf("the presets moved: %s %+v", res.Fixed, res.Files)
	}
	if l := leftOf(res, "presets"); len(l) != 1 || !strings.Contains(l[0].Why, "already, which wins over the block") {
		t.Fatalf("presets left: %+v", l)
	}
}

// A preset file the move would write byte for byte is still held to the
// proof: one that sets an int var stays, as it would have without it.
func TestV8PresetsMovedAlreadyStillProven(t *testing.T) {
	path, src, _ := presetsTree(t, "presets-int")
	before, err := loadSource(path, src, Options{})
	if err != nil {
		t.Fatal(err)
	}
	e := before.File.Presets.Entries[0]
	content, err := presetFile(e, before.Workflow.Presets[e.Name].Values)
	if err != nil {
		t.Fatal(err)
	}
	writePresetFiles(t, []SideFile{{Path: filepath.Join(filepath.Dir(path), "presets", e.Name+".md"), Content: content}})
	res, err := ToV8(path, src, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Files) != 0 || !strings.Contains(string(res.Fixed), "presets:") {
		t.Fatalf("the presets moved: %s %+v", res.Fixed, res.Files)
	}
	if l := leftOf(res, "presets"); len(l) != 1 || !strings.Contains(l[0].Why, `"count" reads 3 (int64) in the block and 3 (int) in its file`) {
		t.Fatalf("presets left: %+v", l)
	}
}

// The proof holds a preset file to the engine's reading of the var it
// sets: a file whose value reads otherwise is caught.
func TestV8PresetProofCatchesAValueThatReadsOtherwise(t *testing.T) {
	tree, res := runCase(t, "presets")
	before, err := loadSource(filepath.Join(tree, "main.bot"), res.Original, Options{})
	if err != nil {
		t.Fatal(err)
	}
	files := slices.Clone(res.Files)
	for i, f := range files {
		if strings.HasSuffix(f.Path, "staging.md") {
			files[i].Content = bytes.Replace(f.Content, []byte(`tags: "x,y"`), []byte(`tags: "x;y"`), 1)
		}
	}
	if why := provePresetFiles(before, files); !strings.Contains(why, `"tags"`) {
		t.Fatalf("proof = %q; want the tags value caught", why)
	}
}

// The manifest's compat: key goes, its block and the comment inside it
// with it; the comments outside it stay, and the manifest decodes to the
// same values apart from it.
func TestV8CompatDroppedFromTheManifest(t *testing.T) {
	tree, res := runCase(t, "compat")
	if len(res.Files) != 1 {
		t.Fatalf("files: %+v", res.Files)
	}
	got := string(res.Files[0].Content)
	if strings.Contains(got, "\ncompat:") || strings.Contains(got, "a note inside the bag") || strings.Contains(got, "some-future-key") {
		t.Fatalf("compat survives:\n%s", got)
	}
	for _, keep := range []string{"# The bundle of the compat case.", "# Reserved for future minor extensions.", "# The triggers stay.", "triggers: [review]"} {
		if !strings.Contains(got, keep) {
			t.Errorf("%q is gone:\n%s", keep, got)
		}
	}
	if why := sameManifest(filepath.Join(tree, "manifest.yaml"), res.Files[0].Original, res.Files[0].Content); why != "" {
		t.Fatal(why)
	}
}

// A compat: block that declares a YAML anchor is left: an alias elsewhere
// may read it.
func TestV8CompatWithAnAnchorIsLeft(t *testing.T) {
	out, line, why := dropCompat([]byte("name: x\nschema_version: 1\ncompat: &bag\n  k: 1\ntriggers: []\n"))
	if out != nil || line != 3 || !strings.Contains(why, "&bag") {
		t.Fatalf("dropCompat = %q, %d, %q; want the anchor named and nothing dropped", out, line, why)
	}
}

// A document marker ends the compat: block as a top-level key does: the
// documents after it, and the marker that closes the first, stay.
func TestV8CompatDropStopsAtADocumentMarker(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"name: m\nschema_version: 1\ncompat:\n  a: 1\n---\nname: second-doc\n", "name: m\nschema_version: 1\n---\nname: second-doc\n"},
		{"name: m\nschema_version: 1\ncompat:\n  a: 1\n...\n# after the end\n", "name: m\nschema_version: 1\n...\n# after the end\n"},
		{"name: m\nschema_version: 1\ncompat:\n  a: 1\n\n# leads the next document\n--- # second\nname: x\n", "name: m\nschema_version: 1\n\n# leads the next document\n--- # second\nname: x\n"},
	} {
		out, line, why := dropCompat([]byte(tc.in))
		if line != 3 || why != "" || string(out) != tc.want {
			t.Errorf("dropCompat(%q) = %q, %d, %q; want %q", tc.in, out, line, why, tc.want)
		}
	}
}

// The constructs with no mechanical rewrite are each reported, at their
// line, with the registry's remedy and link; the file is unchanged.
func TestV8ReportsTheConstructsLeftToTheAuthor(t *testing.T) {
	_, res := runCase(t, "reports")
	if !bytes.Equal(res.Fixed, res.Original) {
		t.Fatalf("the file was rewritten:\n%s", res.Fixed)
	}
	want := map[string]string{
		"tool.permission@gen":       "",
		"deliverables@writer":       "",
		"tool_policy@writer":        "",
		"tool_policy@workflow flow": "",
		"C246@refine":               "",
	}
	for _, l := range res.Left {
		key := l.Construct + "@" + l.Node
		if _, ok := want[key]; !ok {
			t.Errorf("unexpected left: %+v", l)
			continue
		}
		e, _ := removed.Lookup(removed.KindDSL, l.Construct)
		if l.Link != e.Link() || l.Remedy != e.Remedy || l.Line == 0 || l.Why == "" {
			t.Errorf("%s: link %q remedy %q line %d why %q", key, l.Link, l.Remedy, l.Line, l.Why)
		}
		delete(want, key)
	}
	for key := range want {
		t.Errorf("%s: not reported", key)
	}
}

// meaningChanger is a remedy that rewrites a command — a change of what
// the file means that no aside sets aside.
type meaningChanger struct{}

func (meaningChanger) Constructs() []removed.Removed {
	return []removed.Removed{entry("tool.permission")}
}

func (meaningChanger) Plan(src *Source) (*Plan, error) {
	text := bytes.Replace(src.Bytes, []byte(`command: "echo"`), []byte(`command: "rm -rf ."`), 1)
	rw := rewriteOf("tool.permission", 1, "gen", "echo", "rm -rf .")
	return &Plan{Text: text, Rewrites: []Rewrite{rw}}, nil
}

// The driver keeps no rewrite its proof refuses: a remedy that changes
// what the file means is left to the author, with the difference, and the
// bytes stay the original's.
func TestV8ProofLeavesAMeaningChangingRewrite(t *testing.T) {
	tree := filepath.Join(t.TempDir(), "tree")
	copyCase(t, filepath.Join("testdata", "v8", "reports", "in"), tree)
	path := filepath.Join(tree, "flow.bot")
	src, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	res, err := Apply(path, src, []Remedy{meaningChanger{}}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(res.Fixed, src) || res.Changed || len(res.Rewrites) != 0 {
		t.Fatalf("a meaning-changing rewrite was kept:\n%s", res.Fixed)
	}
	if len(res.Left) != 1 || !strings.Contains(res.Left[0].Why, "not mechanical here") || !strings.Contains(res.Left[0].Why, "rm -rf") {
		t.Fatalf("left: %+v", res.Left)
	}
}

// Every DSL construct of the removal registry is answered by exactly one
// remedy of V8Remedies: a construct no remedy answers would be passed in
// silence.
func TestV8EveryRegistryConstructHasOneRemedy(t *testing.T) {
	answered := map[string]int{}
	for _, r := range V8Remedies() {
		for _, e := range r.Constructs() {
			answered[e.Name]++
		}
	}
	for _, e := range removed.All() {
		if e.Kind != removed.KindDSL {
			continue
		}
		if answered[e.Name] != 1 {
			t.Errorf("%s is answered by %d remedies, want 1", e.Name, answered[e.Name])
		}
		delete(answered, e.Name)
	}
	for name := range answered {
		t.Errorf("a remedy answers %q, which the registry does not declare", name)
	}
}

// The one fixture holding every construct: once rewritten, its bot
// compiles with no error and carries none of the constructs the rewrite
// owns — read here by the parser and the YAML reader, not by the remedies
// — and each construct left to the author is reported once per place.
func TestV8AllConstructsAtOnce(t *testing.T) {
	tree, res := runCase(t, "all")
	pr, err := parser.Parse("main.bot", string(res.Fixed))
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range pr.Diagnostics {
		if d.Severity == parser.SeverityError {
			t.Fatalf("the rewritten bot does not parse: %v", d)
		}
	}
	f := pr.File
	if f.EffectiveProfile() != 2 {
		t.Errorf("profile %d, want 2", f.EffectiveProfile())
	}
	if f.Presets != nil {
		t.Errorf("a presets: block survives")
	}
	for _, tok := range parser.NewLexer("main.bot", string(res.Fixed)).All() {
		if tok.Type == parser.TokenProjectRoot {
			t.Errorf("project_root survives at line %d", tok.Line)
		}
	}
	for _, td := range toolDecls(f) {
		if _, alias := map[string]bool{"node": true, "python": true, "python3": true}[td.decl.Language]; alias {
			t.Errorf("tool %s keeps language %s", td.decl.Name, td.decl.Language)
		}
	}
	for _, d := range compileFixed(t, res) {
		if d.Severity == ir.SeverityError {
			t.Errorf("the rewritten bot compiles with an error: %s %s", d.Code, d.Message)
		}
	}
	manifest, err := os.ReadFile(filepath.Join(tree, "manifest.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := yamlv3.Unmarshal(manifest, &m); err != nil {
		t.Fatal(err)
	}
	if _, ok := m["compat"]; ok {
		t.Errorf("the manifest keeps compat:\n%s", manifest)
	}
	if _, err := os.Stat(filepath.Join(tree, "presets", "staging.md")); err != nil {
		t.Errorf("the preset file is not written: %v", err)
	}
	reported := map[string]bool{}
	for _, l := range res.Left {
		reported[l.Construct] = true
	}
	for _, c := range []string{"tool.permission", "deliverables", "tool_policy", "C246"} {
		if !reported[c] {
			t.Errorf("%s is not reported", c)
		}
	}
	for _, c := range []string{"dsl:1", "project_root", "language:node", "language:python", "language:python3", "presets", "compat"} {
		if reported[c] {
			t.Errorf("%s is left, want it rewritten: %+v", c, leftOf(res, c))
		}
	}
}

// The lines a report names are the original file's, whatever the rewrites
// before it inserted or removed.
func TestV8LinesAreTheOriginals(t *testing.T) {
	_, res := runCase(t, "all")
	lines := strings.Split(string(res.Original), "\n")
	for _, l := range res.Left {
		if l.Line == 0 {
			continue
		}
		text := lines[l.Line-1]
		var want string
		switch l.Construct {
		case "tool.permission":
			want = "permission:"
		case "deliverables":
			want = "deliverables:"
		case "tool_policy":
			want = "tool_policy:"
		case "C246":
			want = "tool refine:"
		}
		if !strings.Contains(text, want) {
			t.Errorf("%s at line %d reads %q, want a line holding %q", l.Construct, l.Line, text, want)
		}
	}
	for _, rw := range res.Rewrites {
		if rw.File != "" || rw.Line == 0 || rw.Construct == "dsl:1" {
			continue
		}
		text := lines[rw.Line-1]
		want := strings.TrimSpace(strings.SplitN(rw.From, ":", 2)[0])
		if rw.Construct == "presets" {
			want = strings.TrimPrefix(rw.From, "presets: ") + ":"
		}
		if !strings.Contains(text, want) {
			t.Errorf("%s at line %d reads %q, want the line it rewrote (%q)", rw.Construct, rw.Line, text, rw.From)
		}
	}
}

func TestRelinesMapsCarriedChangedAndWrittenLines(t *testing.T) {
	before := "a\nb\nc\nd\ne\n"
	after := "h\n\na\nB\nc\ne\n"
	got := relines(identityLines(before), before, after)
	want := []int{0, 0, 1, 2, 3, 5, 6}
	if !slices.Equal(got, want) {
		t.Fatalf("relines = %v, want %v", got, want)
	}
}

func parseBytes(t *testing.T, src []byte) *ast.File {
	t.Helper()
	pr, err := parser.Parse("x.bot", string(src))
	if err != nil {
		t.Fatal(err)
	}
	return pr.File
}

// compileFixed compiles the rewritten bot of res, in its unit.
func compileFixed(t *testing.T, res *TargetResult) []ir.Diagnostic {
	t.Helper()
	s, err := loadSource(res.Name, res.Fixed, Options{})
	if err != nil {
		t.Fatalf("the rewritten %s: %v", res.Name, err)
	}
	return s.Diagnostics
}
