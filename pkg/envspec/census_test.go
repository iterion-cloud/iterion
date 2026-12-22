package envspec

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/iterion-cloud/iterion/internal/gittest"
)

// The census holds the registry to the tree: every ITERION_ name the engine
// spells has exactly one row, and every row names something the engine
// spells. It reads what pkg/platformcfg's engineEnvNames reads — the Go
// source under pkg/, cmd/ and internal/ (tests excluded) with the same
// literal pattern, and the manifests and scripts the engine embeds under pkg
// with the same bare pattern, with the same skipped directories and the same
// classification tables blanked — plus the chart's templates and the ENV
// lines of the tracked Dockerfiles. It never reads this package, so the
// registry cannot certify itself.

// repoRoot is the repository root, seen from this package's directory.
const repoRoot = "../.."

// selfDir is this package's directory: the census never reads it.
const selfDir = "pkg/envspec"

// goRoots are the trees whose Go source the census reads.
var goRoots = []string{"pkg", "cmd", "internal"}

// configRoot is the tree whose embedded manifests and scripts the census
// reads, and configExts their extensions.
const configRoot = "pkg"

var configExts = []string{".yaml", ".yml", ".js", ".mjs", ".cjs", ".json"}

// chartTemplates is the chart's template tree.
const chartTemplates = "charts/iterion/templates"

// buildOutputs are the gitignored trees a local build writes under pkg, which
// the scan skips so its answer does not depend on whether a build ran first:
// the dispatch copies of the catalog bots and the studio bundle.
var buildOutputs = []string{"pkg/cli/templates/dispatch_bots", "pkg/server/static"}

// classificationTables are the declarations whose spellings are cut out of a
// file before the scan reads it, keyed by file, valued by the prefix of the
// variables to blank: envtrust's operator-grade inventory and the image
// screen's rows for the engine's namespace. A name a classification spells is
// not a name the engine reads. The registry is not here: the census does not
// read this package at all.
var classificationTables = map[string]string{
	"internal/envtrust/operator.go":                "operatorInfra",
	"pkg/sandbox/devcontainer/image_env_engine.go": "engineEnv",
}

var (
	// goLiteral is a Go string literal that is a name, or the head of an
	// assignment ("ITERION_SHARD_INDEX=%d"); a literal ending in an
	// underscore is a family prefix.
	goLiteral = regexp.MustCompile(`"(ITERION_[A-Z0-9_]+)["=]`)
	// bareName is a whole name in a manifest, a script or a template.
	bareName = regexp.MustCompile(`\bITERION_[A-Z0-9_]*[A-Z0-9]\b`)
	// templateFamily is a template composing names under a prefix
	// (printf "ITERION_RUNS_POOL_%s").
	templateFamily = regexp.MustCompile(`"(ITERION_[A-Z0-9_]*_)%`)
	// dockerEnv is the argument of a Dockerfile ENV instruction, whose
	// keyword Docker reads in any case; dockerAssign is one ITERION_
	// assignment of its KEY=value form, dockerLegacy the name of its
	// KEY value form.
	dockerEnv    = regexp.MustCompile(`(?mi)^[ \t]*ENV[ \t]+(.*)$`)
	dockerAssign = regexp.MustCompile(`\b(ITERION_[A-Z0-9_]+)=`)
	dockerLegacy = regexp.MustCompile(`^(ITERION_[A-Z0-9_]+)$`)
)

// spellings maps each name the scan found to the files that spell it, in
// scan order.
type spellings map[string][]string

func (s spellings) note(name, file string) {
	if !slices.Contains(s[name], file) {
		s[name] = append(s[name], file)
	}
}

// scan reads fsys, rooted at the repository, and returns every ITERION_
// spelling with its files, and how many declarations each classification
// table had blanked. dockerfiles are the Dockerfiles to read, relative to the
// root.
func scan(fsys fs.FS, dockerfiles []string) (spellings, map[string]int, error) {
	seen := spellings{}
	blanked := map[string]int{}
	walk := func(root string, keep func(name string) bool, read func(file, src string) error) error {
		return fs.WalkDir(fsys, root, func(file string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if d.Name() == "testdata" || d.Name() == "node_modules" || slices.Contains(buildOutputs, file) || file == selfDir {
					return fs.SkipDir
				}
				return nil
			}
			if !d.Type().IsRegular() || !keep(file) {
				return nil
			}
			src, err := fs.ReadFile(fsys, file)
			if err != nil {
				return err
			}
			return read(file, string(src))
		})
	}
	for _, root := range goRoots {
		err := walk(root, func(file string) bool {
			return path.Ext(file) == ".go" && !strings.HasSuffix(file, "_test.go")
		}, func(file, src string) error {
			if prefix, classifies := classificationTables[file]; classifies {
				var cut int
				var err error
				if src, cut, err = withoutDeclarations(file, src, prefix); err != nil {
					return err
				}
				blanked[file] += cut
			}
			for _, m := range goLiteral.FindAllStringSubmatch(src, -1) {
				seen.note(m[1], file)
			}
			return nil
		})
		if err != nil {
			return nil, nil, fmt.Errorf("walk %s: %w", root, err)
		}
	}
	err := walk(configRoot, func(file string) bool {
		return slices.Contains(configExts, path.Ext(file))
	}, func(file, src string) error {
		for _, name := range bareName.FindAllString(src, -1) {
			seen.note(name, file)
		}
		return nil
	})
	if err != nil {
		return nil, nil, fmt.Errorf("walk %s: %w", configRoot, err)
	}
	err = walk(chartTemplates, func(string) bool { return true }, func(file, src string) error {
		for _, name := range bareName.FindAllString(src, -1) {
			seen.note(name, file)
		}
		for _, m := range templateFamily.FindAllStringSubmatch(src, -1) {
			seen.note(m[1], file)
		}
		return nil
	})
	if err != nil {
		return nil, nil, fmt.Errorf("walk %s: %w", chartTemplates, err)
	}
	for _, file := range dockerfiles {
		raw, err := fs.ReadFile(fsys, file)
		if err != nil {
			return nil, nil, fmt.Errorf("read %s: %w", file, err)
		}
		joined := strings.ReplaceAll(string(raw), "\\\n", " ")
		for _, line := range dockerEnv.FindAllStringSubmatch(joined, -1) {
			fields := strings.Fields(line[1])
			if len(fields) > 0 && !strings.Contains(fields[0], "=") {
				if m := dockerLegacy.FindStringSubmatch(fields[0]); m != nil {
					seen.note(m[1], file)
				}
				continue
			}
			for _, m := range dockerAssign.FindAllStringSubmatch(line[1], -1) {
				seen.note(m[1], file)
			}
		}
	}
	return seen, blanked, nil
}

// withoutDeclarations blanks every var declaration of src whose name starts
// with prefix, keeping the newlines, and says how many it blanked. Parsed,
// not pattern-matched, so a list however it is written is blanked as long as
// it carries the prefix.
func withoutDeclarations(file, src, prefix string) (string, int, error) {
	fset := token.NewFileSet()
	parsed, err := parser.ParseFile(fset, file, src, parser.SkipObjectResolution)
	if err != nil {
		return "", 0, fmt.Errorf("parse %s: %w", file, err)
	}
	out := []byte(src)
	cut := 0
	for _, decl := range parsed.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.VAR {
			continue
		}
		for _, spec := range gen.Specs {
			vs := spec.(*ast.ValueSpec)
			if !slices.ContainsFunc(vs.Names, func(n *ast.Ident) bool { return strings.HasPrefix(n.Name, prefix) }) {
				continue
			}
			for i := fset.Position(vs.Pos()).Offset; i < fset.Position(vs.End()).Offset; i++ {
				if out[i] != '\n' {
					out[i] = ' '
				}
			}
			cut++
		}
	}
	return string(out), cut, nil
}

// judge holds rows to the spellings and returns every breach: a duplicated
// row, a spelled name with no row, a family prefix with no Family row, and a
// row that names nothing the tree spells.
func judge(rows []Var, seen spellings) []string {
	var breaches []string
	count := map[string]int{}
	for _, v := range rows {
		count[v.Name]++
	}
	for _, name := range slices.Sorted(maps.Keys(count)) {
		if count[name] > 1 {
			breaches = append(breaches, fmt.Sprintf("duplicate: %s has %d rows", name, count[name]))
		}
	}
	has := func(name string, family bool) bool {
		return slices.ContainsFunc(rows, func(v Var) bool { return v.Name == name && v.Family == family })
	}
	for _, name := range slices.Sorted(maps.Keys(seen)) {
		switch family := strings.HasSuffix(name, "_"); {
		case family && !has(name, true):
			breaches = append(breaches, fmt.Sprintf("unclassified family: %s, spelled first by %s, ends in an underscore and has no Family row", name, seen[name][0]))
		case !family && !has(name, false):
			breaches = append(breaches, fmt.Sprintf("unclassified: %s, spelled first by %s, has no row", name, seen[name][0]))
		}
	}
	for _, v := range rows {
		if _, spelled := seen[v.Name]; !spelled {
			breaches = append(breaches, fmt.Sprintf("stale: the row %s names nothing the engine spells", v.Name))
		}
	}
	return breaches
}

// trackedDockerfiles are git's tracked files whose base name spells
// dockerfile, minus vendor/ (a dependency's images) and Go source.
func trackedDockerfiles(t *testing.T) []string {
	t.Helper()
	var files []string
	for _, line := range strings.Split(gittest.Run(t, repoRoot, "ls-files"), "\n") {
		tracked := strings.TrimSpace(line)
		if tracked == "" || strings.HasPrefix(tracked, "vendor/") || path.Ext(tracked) == ".go" {
			continue
		}
		if strings.Contains(strings.ToLower(path.Base(tracked)), "dockerfile") {
			files = append(files, tracked)
		}
	}
	return files
}

// treeAnchors are names each found in the tree whose reading they prove:
// not anywhere, which a name spelled by a new list would satisfy.
var treeAnchors = map[string]string{
	"ITERION_PERMISSION":        "pkg/",
	"ITERION_SHARD_INDEX":       "cmd/",
	"ITERION_DOTENV_PLANTED":    "internal/",
	"ITERION_TOOL_INPUT":        "pkg/claw/",
	"ITERION_RTK_BIN":           "pkg/plugin/builtin/",
	"ITERION_PI_RUN_ID":         "pkg/backend/delegate/piext/asset/",
	"ITERION_BOT_VARS_ENV_PINS": chartTemplates + "/",
	"ITERION_VERSION":           "Dockerfile",
}

func TestEveryNameTheEngineSpellsHasExactlyOneRow(t *testing.T) {
	seen, blanked, err := scan(os.DirFS(repoRoot), trackedDockerfiles(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range slices.Sorted(maps.Keys(classificationTables)) {
		if blanked[file] == 0 {
			t.Fatalf("blanked no %s* declaration of %s: the classification moved or was renamed, and the census is reading its answer back as names the engine reads", classificationTables[file], file)
		}
	}
	for _, anchor := range slices.Sorted(maps.Keys(treeAnchors)) {
		tree := treeAnchors[anchor]
		if !slices.ContainsFunc(seen[anchor], func(file string) bool { return strings.HasPrefix(file, tree) }) {
			t.Fatalf("the census did not find %s under %s (found in %v): it is not reading what the engine ships", anchor, tree, seen[anchor])
		}
	}
	for _, name := range slices.Sorted(maps.Keys(seen)) {
		if !slices.ContainsFunc(seen[name], func(file string) bool { _, classifies := classificationTables[file]; return !classifies }) {
			t.Fatalf("%s is spelled only by %v, which classify names rather than read them: blank the declaration in classificationTables", name, seen[name])
		}
	}
	for _, breach := range judge(registryRows, seen) {
		t.Error(breach)
	}
}

// The build outputs the census skips must be gitignored whole (a `<dir>/*`
// line): the directories hold build outputs only.
func TestTheCensusSkipsOnlyGitignoredBuildOutputs(t *testing.T) {
	raw, err := os.ReadFile(path.Join(repoRoot, ".gitignore"))
	if err != nil {
		t.Fatalf("read .gitignore: %v", err)
	}
	lines := strings.Split(string(raw), "\n")
	for _, dir := range buildOutputs {
		if !slices.ContainsFunc(lines, func(line string) bool { return strings.TrimSpace(line) == dir+"/*" }) {
			t.Errorf("the census skips %s but .gitignore has no %q line ignoring it whole", dir, dir+"/*")
		}
	}
}

// fixtureTree is a repository holding one spelling per source the census
// reads, and one per place it must skip.
func fixtureTree() fstest.MapFS {
	file := func(s string) *fstest.MapFile { return &fstest.MapFile{Data: []byte(s)} }
	return fstest.MapFS{
		"pkg/a/a.go":                         file(`package a; var _ = "ITERION_FX_PKG"; var _ = "ITERION_FX_FAMILY_"`),
		"pkg/a/exact.go":                     file("//go:build iterion_exact\n\npackage a\n\nvar _ = \"ITERION_FX_TAGGED=%d\"\n"),
		"pkg/a/a_windows.go":                 file(`package a; var _ = "ITERION_FX_WINDOWS"`),
		"pkg/a/a_test.go":                    file(`package a; var _ = "ITERION_FX_TEST"`),
		"pkg/a/testdata/t.go":                file(`package t; var _ = "ITERION_FX_TESTDATA"`),
		"pkg/a/manifest.yaml":                file("env: [ITERION_FX_YAML]\n"),
		"pkg/a/ext.mjs":                      file(`const v = process.env.ITERION_FX_MJS;`),
		"pkg/a/notes.md":                     file("ITERION_FX_MARKDOWN\n"),
		"pkg/a/node_modules/m/m.js":          file(`process.env.ITERION_FX_NODE_MODULES`),
		"pkg/server/static/app.js":           file(`process.env.ITERION_FX_STATIC`),
		"pkg/envspec/registry.go":            file(`package envspec; var registryRows = "ITERION_FX_SELF"`),
		"cmd/c/c.go":                         file(`package c; var _ = "ITERION_FX_CMD"`),
		"internal/i/i.go":                    file(`package i; var _ = "ITERION_FX_INTERNAL"`),
		"internal/envtrust/operator.go":      file("package envtrust\n\nvar operatorInfraNames = map[string]bool{\"ITERION_FX_CLASSIFIED\": true}\n\nvar _ = \"ITERION_FX_OPERATOR\"\n"),
		"charts/iterion/templates/d.yaml":    file("- name: ITERION_FX_CHART\n  value: {{ printf \"ITERION_FX_POOL_%s\" .name | quote }}\n"),
		"charts/iterion/fixture/values.yaml": file("ITERION_FX_VALUES: 1\n"),
		"Dockerfile":                         file("ARG ITERION_FX_ARG=1\nENV ITERION_FX_DOCKER=1 \\\n    ITERION_FX_CONTINUED=2\nRUN echo ITERION_FX_RUN=3\nenv ITERION_FX_LOWER=4\nENV ITERION_FX_LEGACY a value=5\n"),
	}
}

func TestTheCensusReadsEverySourceAndSkipsTheRest(t *testing.T) {
	seen, blanked, err := scan(fixtureTree(), []string{"Dockerfile"})
	if err != nil {
		t.Fatal(err)
	}
	for name, file := range map[string]string{
		"ITERION_FX_PKG":       "pkg/a/a.go",
		"ITERION_FX_FAMILY_":   "pkg/a/a.go",
		"ITERION_FX_TAGGED":    "pkg/a/exact.go",
		"ITERION_FX_WINDOWS":   "pkg/a/a_windows.go",
		"ITERION_FX_YAML":      "pkg/a/manifest.yaml",
		"ITERION_FX_MJS":       "pkg/a/ext.mjs",
		"ITERION_FX_CMD":       "cmd/c/c.go",
		"ITERION_FX_INTERNAL":  "internal/i/i.go",
		"ITERION_FX_OPERATOR":  "internal/envtrust/operator.go",
		"ITERION_FX_CHART":     "charts/iterion/templates/d.yaml",
		"ITERION_FX_POOL_":     "charts/iterion/templates/d.yaml",
		"ITERION_FX_DOCKER":    "Dockerfile",
		"ITERION_FX_CONTINUED": "Dockerfile",
		"ITERION_FX_LOWER":     "Dockerfile",
		"ITERION_FX_LEGACY":    "Dockerfile",
	} {
		if !slices.Equal(seen[name], []string{file}) {
			t.Errorf("%s: spelled by %v, want [%s]", name, seen[name], file)
		}
	}
	for _, name := range []string{
		"ITERION_FX_TEST", "ITERION_FX_TESTDATA", "ITERION_FX_MARKDOWN", "ITERION_FX_NODE_MODULES",
		"ITERION_FX_STATIC", "ITERION_FX_SELF", "ITERION_FX_CLASSIFIED", "ITERION_FX_VALUES",
		"ITERION_FX_ARG", "ITERION_FX_RUN",
	} {
		if files, ok := seen[name]; ok {
			t.Errorf("%s: read from %v, a place the census skips", name, files)
		}
	}
	if blanked["internal/envtrust/operator.go"] != 1 {
		t.Errorf("blanked %d declarations of the fixture's operator.go, want 1", blanked["internal/envtrust/operator.go"])
	}
	if len(seen) != 15 {
		t.Errorf("scanned %d names, want the 15 above: %v", len(seen), slices.Sorted(maps.Keys(seen)))
	}
}

// The census never reads this package: a row whose only spelling is the
// registry's own is stale, whatever the registry says.
func TestTheRegistryNeverCertifiesItself(t *testing.T) {
	seen, _, err := scan(fixtureTree(), []string{"Dockerfile"})
	if err != nil {
		t.Fatal(err)
	}
	breaches := judge([]Var{{Name: "ITERION_FX_SELF", Class: Process, Type: String}}, seen)
	if !slices.Contains(breaches, "stale: the row ITERION_FX_SELF names nothing the engine spells") {
		t.Fatalf("a row spelled only by pkg/envspec/registry.go is not reported stale: %q", breaches)
	}
}

func TestJudgeReportsEveryBreach(t *testing.T) {
	seen := spellings{
		"ITERION_FX_KEPT":    {"pkg/a/a.go"},
		"ITERION_FX_LOST":    {"pkg/b/b.go", "pkg/a/a.go"},
		"ITERION_FX_FAMILY_": {"pkg/c/c.go"},
		"ITERION_FX_TWICE":   {"pkg/a/a.go"},
	}
	rows := []Var{
		{Name: "ITERION_FX_KEPT", Class: Process, Type: String},
		{Name: "ITERION_FX_FAMILY_", Class: Process, Type: String},
		{Name: "ITERION_FX_TWICE", Class: Process, Type: String},
		{Name: "ITERION_FX_TWICE", Class: Guard, Type: String},
		{Name: "ITERION_FX_GONE", Class: Process, Type: String},
	}
	want := []string{
		"duplicate: ITERION_FX_TWICE has 2 rows",
		"unclassified family: ITERION_FX_FAMILY_, spelled first by pkg/c/c.go, ends in an underscore and has no Family row",
		"unclassified: ITERION_FX_LOST, spelled first by pkg/b/b.go, has no row",
		"stale: the row ITERION_FX_GONE names nothing the engine spells",
	}
	if got := judge(rows, seen); !slices.Equal(got, want) {
		t.Fatalf("judge =\n%q\nwant\n%q", got, want)
	}
	rows[1].Family = true
	rows = rows[:3]
	rows = append(rows, Var{Name: "ITERION_FX_LOST", Class: Guard, Type: String})
	if got := judge(rows, seen); len(got) != 0 {
		t.Fatalf("judge of a registry that matches the spellings = %q, want none", got)
	}
}
