package envspec

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// classes and types are every Class and every Type, in declaration order.
var (
	classes = []Class{Process, Guard, RunSetting, EngineChild, Credential, Harness, NotEnv, BuildMetadata}
	types   = []Type{String, Int, Uint, Float, Bool, Duration, CSV, URL, Path, Enum}
)

var (
	exactName  = regexp.MustCompile(`^ITERION_[A-Z0-9_]*[A-Z0-9]$`)
	familyName = regexp.MustCompile(`^ITERION_[A-Z0-9_]*_$`)
)

func TestEveryRowIsWellFormed(t *testing.T) {
	if len(registryRows) == 0 {
		t.Fatal("the registry has no row")
	}
	for i, v := range registryRows {
		switch {
		case v.Family && !familyName.MatchString(v.Name):
			t.Errorf("%q is a Family row and is not an ITERION_ prefix ending in an underscore", v.Name)
		case !v.Family && !exactName.MatchString(v.Name):
			t.Errorf("%q is not a whole ITERION_ name (a prefix ending in an underscore is a Family row)", v.Name)
		}
		if !slices.Contains(classes, v.Class) {
			t.Errorf("%s: class %q is none of %v", v.Name, v.Class, classes)
		}
		if !slices.Contains(types, v.Type) {
			t.Errorf("%s: type %q is none of %v", v.Name, v.Type, types)
		}
		if (v.Fate.In == "") != (v.Fate.Unit == "") {
			t.Errorf("%s: fate %+v names a release without a unit, or a unit without a release", v.Name, v.Fate)
		}
		if v.Note != strings.TrimSpace(v.Note) {
			t.Errorf("%s: note %q has surrounding blanks", v.Name, v.Note)
		}
		if i > 0 && registryRows[i-1].Name >= v.Name {
			t.Errorf("%s follows %s: the rows are sorted by name, one row a name", v.Name, registryRows[i-1].Name)
		}
	}
}

// registryVarPrefix is the prefix pkg/platformcfg's census blanks in
// registry.go: the registry declaration's name must carry it, or that census
// reads every row as a name the engine reads.
const registryVarPrefix = "registry"

// The one declaration rule: no string literal of a non-test file of this
// package holds ITERION_ outside registryRows, and registryRows carries the
// prefix pkg/platformcfg's classificationTables blanks for registry.go.
func TestOnlyTheRegistryDeclarationSpellsNames(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	declarations := 0
	read := 0
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || filepath.Ext(name) != ".go" || strings.HasSuffix(name, "_test.go") {
			continue
		}
		read++
		file, err := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		inside := func(token.Pos) bool { return false }
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.VAR {
				continue
			}
			for _, spec := range gen.Specs {
				vs := spec.(*ast.ValueSpec)
				if !spellsAName(vs) {
					continue
				}
				declarations++
				if len(vs.Names) != 1 || vs.Names[0].Name != "registryRows" {
					t.Errorf("%s: the declaration of %v spells a name: registryRows is the only declaration that does", fset.Position(vs.Pos()), vs.Names)
					continue
				}
				start, end := vs.Pos(), vs.End()
				inside = func(pos token.Pos) bool { return pos >= start && pos < end }
			}
		}
		ast.Inspect(file, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if ok && lit.Kind == token.STRING && strings.Contains(lit.Value, "ITERION_") && !inside(lit.Pos()) {
				t.Errorf("%s: %s spells a name outside registryRows", fset.Position(lit.Pos()), lit.Value)
			}
			return true
		})
	}
	if read < 3 || declarations != 1 {
		t.Fatalf("read %d non-test files and found %d declarations spelling a name: want doc.go, envspec.go, registry.go and exactly registryRows", read, declarations)
	}
	if !strings.HasPrefix("registryRows", registryVarPrefix) {
		t.Fatalf("registryRows does not carry the prefix %q pkg/platformcfg's census blanks", registryVarPrefix)
	}
	if got := platformcfgBlankPrefix(t); got != registryVarPrefix {
		t.Fatalf("pkg/platformcfg's classificationTables blanks %q in registry.go, want %q: its census would read the rows as names the engine reads", got, registryVarPrefix)
	}
}

// spellsAName reports whether a var spec holds a string literal spelling
// ITERION_.
func spellsAName(vs *ast.ValueSpec) bool {
	found := false
	for _, v := range vs.Values {
		ast.Inspect(v, func(n ast.Node) bool {
			if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING && strings.Contains(lit.Value, "ITERION_") {
				found = true
			}
			return !found
		})
	}
	return found
}

// platformcfgBlankPrefix reads the prefix pkg/platformcfg's census blanks in
// this package's registry.go, from its classificationTables.
func platformcfgBlankPrefix(t *testing.T) string {
	t.Helper()
	const path = "../platformcfg/platformcfg_infra_test.go"
	file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	prefix := ""
	ast.Inspect(file, func(n ast.Node) bool {
		vs, ok := n.(*ast.ValueSpec)
		if !ok || len(vs.Names) != 1 || vs.Names[0].Name != "classificationTables" || len(vs.Values) != 1 {
			return true
		}
		table, ok := vs.Values[0].(*ast.CompositeLit)
		if !ok {
			return false
		}
		for _, elt := range table.Elts {
			kv, ok := elt.(*ast.KeyValueExpr)
			if !ok {
				continue
			}
			key, kok := kv.Key.(*ast.BasicLit)
			val, vok := kv.Value.(*ast.BasicLit)
			if !kok || !vok {
				continue
			}
			if k, err := strconv.Unquote(key.Value); err == nil && k == "../../pkg/envspec/registry.go" {
				prefix, _ = strconv.Unquote(val.Value)
			}
		}
		return false
	})
	if prefix == "" {
		t.Fatalf("%s: classificationTables has no entry for ../../pkg/envspec/registry.go", path)
	}
	return prefix
}

func TestAllReturnsACopy(t *testing.T) {
	all := All()
	if len(all) != len(registryRows) {
		t.Fatalf("All returned %d rows, the registry holds %d", len(all), len(registryRows))
	}
	before := registryRows[0]
	all[0].Class, all[0].Note = BuildMetadata, "edited through All"
	if registryRows[0] != before {
		t.Fatalf("editing All's result changed the registry: %+v", registryRows[0])
	}
}

func TestLookupPrefersTheExactRowThenTheLongestFamily(t *testing.T) {
	rows := []Var{
		{Name: "ITERION_A_", Family: true, Class: Process, Type: String},
		{Name: "ITERION_A_B_", Family: true, Class: Guard, Type: String},
		{Name: "ITERION_A_B_C", Class: RunSetting, Type: Int},
	}
	for _, c := range []struct {
		name  string
		want  string
		found bool
	}{
		{"ITERION_A_B_C", "ITERION_A_B_C", true},
		{"ITERION_A_B_D", "ITERION_A_B_", true},
		{"ITERION_A_X", "ITERION_A_", true},
		{"ITERION_A_B_", "ITERION_A_B_", true},
		{"ITERION_A", "", false},
		{"iterion_a_b_c", "", false},
		{"ITERION_Z", "", false},
	} {
		got, found := lookupIn(rows, c.name)
		if found != c.found || got.Name != c.want {
			t.Errorf("lookupIn(%q) = %q, %v; want %q, %v", c.name, got.Name, found, c.want, c.found)
		}
	}
}

func TestLookupReadsTheRegistry(t *testing.T) {
	for name, want := range map[string]string{
		"ITERION_PLUGIN_ID":                "ITERION_PLUGIN_ID",
		"ITERION_PLUGIN_FIRECRAWL_API_URL": "ITERION_PLUGIN_",
		"ITERION_RUNS_POOL_EGAPRO":         "ITERION_RUNS_POOL_",
		"ITERION_NATS_URL":                 "ITERION_NATS_URL",
	} {
		got, ok := Lookup(name)
		if !ok || got.Name != want {
			t.Errorf("Lookup(%q) = %q, %v; want %q", name, got.Name, ok, want)
		}
	}
	if got, ok := Lookup("ITERION_ENVSPEC_PROBE"); ok {
		t.Errorf("Lookup of a name no row covers returned %q", got.Name)
	}
}
