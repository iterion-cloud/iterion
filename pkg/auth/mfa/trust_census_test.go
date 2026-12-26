package mfa

import (
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"slices"
	"strings"
	"testing"
)

// epochWriters is fieldWriters for Epoch.
func epochWriters(t *testing.T, extra map[string]string) []string {
	return fieldWriters(t, "Epoch", extra)
}

// fieldWriters type-checks this package's production sources plus extra
// and returns the functions that write ProviderTrust.<field>: an
// assignment, an increment, an address taken, or a composite literal
// naming it.
func fieldWriters(t *testing.T, field string, extra map[string]string) []string {
	t.Helper()
	fset := token.NewFileSet()
	var files []*ast.File
	err := fs.WalkDir(packageSources, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.HasSuffix(path, "_test.go") {
			return err
		}
		src, err := packageSources.ReadFile(path)
		if err != nil {
			return err
		}
		f, err := parser.ParseFile(fset, path, src, 0)
		files = append(files, f)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	for name, src := range extra {
		f, err := parser.ParseFile(fset, name, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
	}
	info := &types.Info{Types: map[ast.Expr]types.TypeAndValue{}, Defs: map[*ast.Ident]types.Object{}, Uses: map[*ast.Ident]types.Object{}, Selections: map[*ast.SelectorExpr]*types.Selection{}}
	imports := &stdOrEmpty{std: importer.ForCompiler(fset, "source", nil), empty: map[string]*types.Package{}}
	pkg, _ := (&types.Config{Importer: imports, Error: func(error) {}}).Check("github.com/iterion-cloud/iterion/pkg/auth/mfa", fset, files, info)
	if len(imports.failed) > 0 {
		t.Fatalf("cannot type-check the standard library: %s", strings.Join(imports.failed, "; "))
	}
	obj := pkg.Scope().Lookup("ProviderTrust")
	if obj == nil {
		t.Fatal("no ProviderTrust")
	}
	var epoch *types.Var
	st := obj.Type().Underlying().(*types.Struct)
	for i := range st.NumFields() {
		if st.Field(i).Name() == field {
			epoch = st.Field(i)
		}
	}
	if epoch == nil {
		t.Fatalf("ProviderTrust has no %s", field)
	}
	isEpoch := func(e ast.Expr) bool {
		sel, ok := ast.Unparen(e).(*ast.SelectorExpr)
		return ok && info.Selections[sel] != nil && info.Selections[sel].Obj() == epoch
	}
	var writers []string
	for _, f := range files {
		for _, d := range f.Decls {
			var body ast.Node
			var name string
			switch decl := d.(type) {
			case *ast.FuncDecl:
				if decl.Body == nil {
					continue
				}
				body, name = decl.Body, funcName(decl)
			case *ast.GenDecl:
				// A package-level initializer writes too.
				body, name = decl, "package-level declaration"
			default:
				continue
			}
			ast.Inspect(body, func(n ast.Node) bool {
				hit := false
				switch x := n.(type) {
				case *ast.AssignStmt:
					hit = slices.ContainsFunc(x.Lhs, isEpoch)
				case *ast.IncDecStmt:
					hit = isEpoch(x.X)
				case *ast.UnaryExpr:
					hit = x.Op == token.AND && isEpoch(x.X)
				case *ast.CompositeLit:
					if tv, ok := info.Types[x]; ok && types.Identical(tv.Type, obj.Type()) {
						for _, el := range x.Elts {
							if kv, ok := el.(*ast.KeyValueExpr); ok {
								if id, ok := kv.Key.(*ast.Ident); ok && id.Name == field {
									hit = true
								}
							}
						}
					}
				}
				if hit {
					writers = append(writers, name)
				}
				return true
			})
		}
	}
	slices.Sort(writers)
	return slices.Compact(writers)
}

// TestTrustEpochSingleWriter: bumpEpoch is the only statement that changes
// a trust record's epoch (B4), so a void, a rebind and a delete are the
// only epoch moves and each clears what stands (B6).
func TestTrustEpochSingleWriter(t *testing.T) {
	if got := epochWriters(t, nil); !slices.Equal(got, []string{"bumpEpoch"}) {
		t.Fatalf("ProviderTrust.Epoch is written by %v, want bumpEpoch alone", got)
	}
	t.Run("StrayWriteSeen", func(t *testing.T) {
		stray := map[string]string{"stray.go": "package mfa\n\nfunc strayEpochWrite(rec *ProviderTrust) { rec.Epoch++ }\n\nfunc strayEpochLiteral() ProviderTrust { return ProviderTrust{Epoch: 2} }\n\nvar strayGlobal = ProviderTrust{Epoch: 3}\n"}
		got := epochWriters(t, stray)
		if !slices.Contains(got, "strayEpochWrite") || !slices.Contains(got, "strayEpochLiteral") || !slices.Contains(got, "package-level declaration") {
			t.Fatalf("the census missed a stray epoch write: %v", got)
		}
	})
}

// TestTrustVoidsSingleWriter: applyOutcome's void is the only statement of
// this package that counts a void (VS4); the writer's shape check refuses
// any other move a caller hands to Put.
func TestTrustVoidsSingleWriter(t *testing.T) {
	if got := fieldWriters(t, "Voids", nil); !slices.Equal(got, []string{"applyOutcome"}) {
		t.Fatalf("ProviderTrust.Voids is written by %v, want applyOutcome alone", got)
	}
}
