package ir

import (
	"bytes"
	"fmt"
	goast "go/ast"
	"go/build"
	goparser "go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/sweepwalk"
	"github.com/iterion-cloud/iterion/pkg/dsl/spec"
)

var criterionSpecPath = reflect.TypeFor[spec.PublicCriterionSpec]().PkgPath()
var criterionEntries = []string{"CompilePublicCriterion", "LookupPublicCriterion", "PublicCriteria"}

// ADR-153 clause 4. A consumer outside the DSL can obtain a criterion's
// evaluator through any of these names, even without calling it directly.
// A new carrier through the DSL must extend this check in the same change.
// Array bounds and file properties have no such evaluator entry points.
func TestContractCriteriaHaveNoRuntimeEvaluatorReference(t *testing.T) {
	t.Parallel()
	sweepwalk.GoFiles(t, sweepwalk.ModuleRoot(t), func(rel, path string) {
		if strings.HasPrefix(rel, "pkg/dsl/") || strings.HasSuffix(rel, "_test.go") {
			return
		}
		src, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		// Avoid parsing the whole repository. An identifier in a Go source
		// file always has its literal spelling, including under a dot import.
		if !slices.ContainsFunc(criterionEntries, func(name string) bool { return bytes.Contains(src, []byte(name)) }) {
			return
		}
		for _, ref := range criterionReferences(t, path, src) {
			t.Errorf("%s: %s references %s outside the DSL. Revisit the unchecked criteria warning", rel, ref, criterionSpecPath)
		}
	})
}

// Only the bindings matter. Supplying the three names in memory avoids
// compiling a consumer's dependencies or running the go command from a test.
type criterionImporter struct{}

func (criterionImporter) Import(path string) (*types.Package, error) {
	if path != criterionSpecPath {
		return nil, fmt.Errorf("unrelated import %q", path)
	}
	pkg := types.NewPackage(path, "spec")
	for _, name := range criterionEntries {
		pkg.Scope().Insert(types.NewVar(token.NoPos, pkg, name, types.Typ[types.Int]))
	}
	pkg.MarkComplete()
	return pkg, nil
}

func criterionReferences(t *testing.T, path string, src []byte) []string {
	t.Helper()
	fset := token.NewFileSet()
	file, err := goparser.ParseFile(fset, path, src, goparser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	aliases := map[string]bool{}
	for _, imp := range file.Imports {
		if p, _ := strconv.Unquote(imp.Path.Value); p == criterionSpecPath {
			name := "spec"
			if imp.Name != nil {
				name = imp.Name.Name
			}
			aliases[name] = true
		}
	}
	if len(aliases) == 0 {
		return nil
	}
	files := []*goast.File{file}
	if aliases["."] {
		// A bare identifier in a literal may be a field of a struct whose
		// type or alias lives in another file, or a reference in a map key.
		dir := filepath.Dir(path)
		pkg, err := build.Default.ImportDir(dir, 0)
		if _, excluded := err.(*build.NoGoError); err != nil && !excluded {
			t.Fatal(err)
		}
		for _, name := range append(pkg.GoFiles, pkg.CgoFiles...) {
			if name == filepath.Base(path) {
				continue
			}
			sibling, err := goparser.ParseFile(fset, filepath.Join(dir, name), nil, goparser.SkipObjectResolution)
			if err != nil {
				t.Fatal(err)
			}
			files = append(files, sibling)
		}
	}
	info := types.Info{Uses: map[*goast.Ident]types.Object{}, Defs: map[*goast.Ident]types.Object{}}
	// The candidate may target another build. Collect bindings despite
	// unrelated errors, and flag unresolved names under a dot import.
	cfg := types.Config{Importer: criterionImporter{}, Error: func(error) {}}
	_, _ = cfg.Check("consumer", fset, files, &info)
	var refs []string
	goast.PreorderStack(file, nil, func(n goast.Node, stack []goast.Node) bool {
		id, ok := n.(*goast.Ident)
		if !ok || !slices.Contains(criterionEntries, id.Name) {
			return true
		}
		if sel, ok := stack[len(stack)-1].(*goast.SelectorExpr); ok && sel.Sel == id {
			// A local named spec can shadow the import, even when the
			// type of that local is unavailable on the current platform.
			qualifier, ok := sel.X.(*goast.Ident)
			if !ok || !aliases[qualifier.Name] {
				return true
			}
			if _, imported := info.Uses[qualifier].(*types.PkgName); !imported && info.Uses[qualifier] != nil {
				return true
			}
		} else {
			if _, declared := info.Defs[id]; !aliases["."] || declared {
				return true
			}
			if obj := info.Uses[id]; obj != nil && (obj.Pkg() == nil || obj.Pkg().Path() != criterionSpecPath || obj.Parent() != obj.Pkg().Scope()) {
				return true
			}
		}
		refs = append(refs, fmt.Sprintf("line %d %s", fset.Position(id.Pos()).Line, id.Name))
		return true
	})
	return refs
}

func TestContractCriteriaAbsenceSweep(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "types.go"), []byte("package probe\ntype record struct{ PublicCriteria int }; type alias = record"), 0o600); err != nil {
		t.Fatal(err)
	}
	src := []byte(fmt.Sprintf(`package probe
import (
	%[1]q
	renamed %[1]q
	. %[1]q
)
var a = spec.CompilePublicCriterion
var b = renamed.LookupPublicCriterion
var c = PublicCriteria
var d = []alias{{PublicCriteria: 42}}
var e = map[any]int{LookupPublicCriterion: 1}
func f(spec alias, PublicCriteria int) { _ = spec.PublicCriteria + PublicCriteria }
// spec.CompilePublicCriterion
var text = "renamed.PublicCriteria"
`, criterionSpecPath))
	path := filepath.Join(dir, "probe.go")
	if err := os.WriteFile(path, src, 0o600); err != nil {
		t.Fatal(err)
	}
	want := []string{"line 7 CompilePublicCriterion", "line 8 LookupPublicCriterion", "line 9 PublicCriteria", "line 11 LookupPublicCriterion"}
	if got := criterionReferences(t, path, src); !slices.Equal(got, want) {
		t.Fatalf("references = %v, want %v", got, want)
	}
}
