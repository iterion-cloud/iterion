package epoch_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/migrate/steps/pairorder"
)

// typeKey names a declared type by its package path and name.
type typeKey struct{ pkg, name string }

// storedField is a bson-tagged field of a struct type and the declared
// types its type names (through pointers, slices, arrays and map values).
type storedField struct {
	name string
	refs []typeKey
}

var policyKey = typeKey{module + "pkg/llmroute", "Policy"}

// storedFields reads, for every struct type the files declare, its
// bson-tagged fields ("-" excluded) and the types each names.
func storedFields(files map[string]*ast.File) map[typeKey][]storedField {
	// The package name of each first-party directory, so an unaliased
	// import resolves to the name its files declare.
	pkgName := map[string]string{}
	for rel, f := range files {
		pkgName[module+path.Dir(rel)] = f.Name.Name
	}
	out := map[typeKey][]storedField{}
	for rel, f := range files {
		self := module + path.Dir(rel)
		imports := map[string]string{}
		for _, imp := range f.Imports {
			p, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				continue
			}
			name := path.Base(p)
			if n, ok := pkgName[p]; ok {
				name = n
			}
			if imp.Name != nil {
				name = imp.Name.Name
			}
			imports[name] = p
		}
		var refsOf func(ast.Expr) []typeKey
		refsOf = func(e ast.Expr) []typeKey {
			switch x := e.(type) {
			case *ast.StarExpr:
				return refsOf(x.X)
			case *ast.ArrayType:
				return refsOf(x.Elt)
			case *ast.MapType:
				return refsOf(x.Value)
			case *ast.Ident:
				return []typeKey{{self, x.Name}}
			case *ast.SelectorExpr:
				if id, ok := x.X.(*ast.Ident); ok {
					if p, ok := imports[id.Name]; ok {
						return []typeKey{{p, x.Sel.Name}}
					}
				}
			}
			return nil
		}
		for _, d := range f.Decls {
			gd, ok := d.(*ast.GenDecl)
			if !ok || gd.Tok != token.TYPE {
				continue
			}
			for _, sp := range gd.Specs {
				ts := sp.(*ast.TypeSpec)
				st, ok := ts.Type.(*ast.StructType)
				if !ok {
					continue
				}
				key := typeKey{self, ts.Name.Name}
				for _, fl := range st.Fields.List {
					if fl.Tag == nil {
						continue
					}
					tag, err := strconv.Unquote(fl.Tag.Value)
					if err != nil {
						continue
					}
					b, ok := reflect.StructTag(tag).Lookup("bson")
					if !ok || strings.Split(b, ",")[0] == "-" {
						continue
					}
					names := []string{types(fl.Type)}
					if len(fl.Names) > 0 {
						names = names[:0]
						for _, n := range fl.Names {
							names = append(names, n.Name)
						}
					}
					for _, n := range names {
						out[key] = append(out[key], storedField{name: n, refs: refsOf(fl.Type)})
					}
				}
			}
		}
	}
	return out
}

// types names an embedded field by its type's name.
func types(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.StarExpr:
		return types(x.X)
	case *ast.SelectorExpr:
		return x.Sel.Name
	case *ast.Ident:
		return x.Name
	}
	return "?"
}

// policySeats are the stored homes of a routing policy the files declare,
// as "<package path>.<type>.<field>": every bson-tagged field naming
// llmroute.Policy, and every bson-tagged field naming a type that already
// stores one — a document nesting a seat's type is one more home of a
// policy.
func policySeats(files map[string]*ast.File) []string {
	fields := storedFields(files)
	holders := map[typeKey]bool{policyKey: true}
	found := map[string]bool{}
	for grew := true; grew; {
		grew = false
		for key, fs := range fields {
			for _, f := range fs {
				if !slices.ContainsFunc(f.refs, func(r typeKey) bool { return holders[r] }) {
					continue
				}
				if seat := key.pkg + "." + key.name + "." + f.name; !found[seat] {
					found[seat] = true
					grew = true
				}
				if !holders[key] {
					holders[key] = true
					grew = true
				}
			}
		}
	}
	out := make([]string, 0, len(found))
	for s := range found {
		out = append(out, s)
	}
	slices.Sort(out)
	return out
}

// stepSeats are the pair-order step's seats in the same spelling.
func stepSeats() []string {
	var out []string
	for _, s := range pairorder.Seats() {
		out = append(out, s.PkgPath+"."+s.Type+"."+s.Field)
	}
	slices.Sort(out)
	return out
}

// The pair-order step rewrites every stored routing policy: its seat list
// is every bson-tagged field of the tree that holds an llmroute.Policy,
// directly or through a type that does. A new stored policy without its
// seat in the step is red here, and so is a seat whose field is gone.
func TestThePairOrderStepSeatsEveryStoredPolicy(t *testing.T) {
	got, want := policySeats(productionFiles(t)), stepSeats()
	if !slices.Equal(got, want) {
		t.Fatalf("the tree stores a routing policy at\n  %s\nthe pair-order step seats\n  %s\nadd the missing seat to pkg/migrate/steps/pairorder (seats.go), or drop the gone one",
			strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
	if len(got) < 8 {
		t.Fatalf("the scan found %d stored policies, the tree holds eight: is it still looking?", len(got))
	}
}

// The guard sees an eighth seat: a new document type storing a policy, and
// one nesting a seat's document type; a field the JSON wire alone carries
// is not stored and is no seat.
func TestThePairOrderSeatGuardSeesAnEighthSeat(t *testing.T) {
	files := productionFiles(t)
	const fixture = `package fixture

import (
	"github.com/iterion-cloud/iterion/pkg/llmroute"
	hooks "github.com/iterion-cloud/iterion/pkg/webhooks"
)

type Eighth struct {
	Routing *llmroute.Policy ` + "`bson:\"routing,omitempty\"`" + `
}

type Nested struct {
	Snapshots []hooks.Config ` + "`bson:\"snapshots\"`" + `
}

type Wire struct {
	Routing *llmroute.Policy ` + "`json:\"routing\"`" + `
	Hidden  *llmroute.Policy ` + "`bson:\"-\"`" + `
}
`
	f, err := parser.ParseFile(token.NewFileSet(), "fixture.go", fixture, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	files["pkg/fixture/fixture.go"] = f
	got := policySeats(files)
	for _, seat := range []string{module + "pkg/fixture.Eighth.Routing", module + "pkg/fixture.Nested.Snapshots"} {
		if !slices.Contains(got, seat) {
			t.Errorf("the guard does not see %s: %v", seat, got)
		}
	}
	for _, s := range got {
		if strings.Contains(s, "fixture.Wire") {
			t.Errorf("the guard names %s, which is never stored", s)
		}
	}
	if slices.Equal(got, stepSeats()) {
		t.Fatal("the guard holds the seat list equal with an eighth seat in the tree")
	}
}
