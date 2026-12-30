package mfagate

import (
	"go/ast"
	"go/types"
	"testing"

	"github.com/iterion-cloud/iterion/internal/modtypes"
)

// orgProviderWriters names, per write of an org provider row, the one
// production function that makes it: each writes the provider's trust record
// in the same transaction (ADR-191 F15, §6).
var orgProviderWriters = map[string]string{
	"Create": "(*" + module + "pkg/auth.Service).CreateOrgProvider",
	"Update": "(*" + module + "pkg/auth.Service).UpdateOrgProvider",
	"Delete": "(*" + module + "pkg/auth.Service).DeleteOrgProvider",
}

// TestProviderRowCreators: no production code outside CreateOrgProvider
// creates an org provider row, none outside UpdateOrgProvider edits one and
// none outside DeleteOrgProvider deletes one, through the orgsso.Store
// interface or any concrete store that implements it: no provider exists
// without its trust record, and none moves or goes under it.
func TestProviderRowCreators(t *testing.T) {
	for method, writer := range orgProviderWriters {
		t.Run(method, func(t *testing.T) { oneRowWriter(t, method, writer) })
	}
}

func oneRowWriter(t *testing.T, method, writer string) {
	t.Helper()
	m := load(t)
	orgsso := m.Package(module + "pkg/auth/orgsso")
	if orgsso == nil {
		t.Fatal("no pkg/auth/orgsso")
	}
	iface := orgsso.Types.Scope().Lookup("Store").Type().Underlying().(*types.Interface)
	writes := map[string]bool{}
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
		obj, _, _ := types.LookupFieldOrMethod(recv, true, orgsso.Types, method)
		if fn, ok := obj.(*types.Func); ok {
			writes[modtypes.Key(fn)] = true
		}
	}
	if len(writes) < 3 {
		t.Fatalf("found %d %s methods of org provider stores, want the interface and both twins", len(writes), method)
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
					if !ok || !writes[modtypes.Key(target)] {
						return true
					}
					callers++
					if owner == nil || modtypes.Key(owner) != writer {
						t.Errorf("%s calls %s on an org provider store outside %s", m.Fset.Position(sel.Pos()), method, writer)
					}
					return true
				})
			}
		}
	}
	if callers != 1 {
		t.Fatalf("found %d references to an org provider store's %s, want the one of %s", callers, method, writer)
	}
}
