package mfagate

import (
	"go/ast"
	"go/types"
	"testing"

	"github.com/iterion-cloud/iterion/internal/modtypes"
)

// orgProviderCreator is the one production creator of an org provider row:
// it writes the provider's trust record in the same transaction (ADR-191
// F15).
const orgProviderCreator = "(*" + module + "pkg/auth.Service).CreateOrgProvider"

// TestProviderRowCreators: no production code outside CreateOrgProvider
// creates an org provider row, through the orgsso.Store interface or any
// concrete store that implements it, so no provider exists without its
// trust record.
func TestProviderRowCreators(t *testing.T) {
	m := load(t)
	orgsso := m.Package(module + "pkg/auth/orgsso")
	if orgsso == nil {
		t.Fatal("no pkg/auth/orgsso")
	}
	iface := orgsso.Types.Scope().Lookup("Store").Type().Underlying().(*types.Interface)
	creates := map[string]bool{}
	for _, name := range orgsso.Types.Scope().Names() {
		tn, ok := orgsso.Types.Scope().Lookup(name).(*types.TypeName)
		if !ok {
			continue
		}
		typ := tn.Type()
		if !types.IsInterface(typ) && !types.Implements(types.NewPointer(typ), iface) && !types.Implements(typ, iface) {
			continue
		}
		if types.IsInterface(typ) && name != "Store" {
			continue
		}
		recv := types.Type(types.NewPointer(typ))
		if types.IsInterface(typ) {
			recv = typ
		}
		obj, _, _ := types.LookupFieldOrMethod(recv, true, orgsso.Types, "Create")
		if fn, ok := obj.(*types.Func); ok {
			creates[modtypes.Key(fn)] = true
		}
	}
	if len(creates) < 3 {
		t.Fatalf("found %d Create methods of org provider stores, want the interface and both twins", len(creates))
	}
	callers := 0
	for _, p := range m.Packages {
		if p.ImportPath == orgsso.ImportPath {
			continue
		}
		for _, f := range p.Files {
			for _, d := range f.Decls {
				fn, ok := d.(*ast.FuncDecl)
				if !ok || fn.Body == nil {
					continue
				}
				owner, _ := p.Info.Defs[fn.Name].(*types.Func)
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					sel, ok := n.(*ast.SelectorExpr)
					if !ok {
						return true
					}
					s := p.Info.Selections[sel]
					if s == nil {
						return true
					}
					target, ok := s.Obj().(*types.Func)
					if !ok || !creates[modtypes.Key(target)] {
						return true
					}
					callers++
					if owner == nil || modtypes.Key(owner) != orgProviderCreator {
						t.Errorf("%s creates an org provider row outside CreateOrgProvider", m.Fset.Position(sel.Pos()))
					}
					return true
				})
			}
		}
	}
	if callers != 1 {
		t.Fatalf("found %d references to an org provider store's Create, want CreateOrgProvider's one", callers)
	}
}
