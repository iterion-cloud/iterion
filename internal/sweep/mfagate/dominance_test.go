package mfagate

import (
	"go/ast"
	"go/token"
	"go/types"
	"slices"

	"github.com/iterion-cloud/iterion/internal/modtypes"
)

// walkStacks runs visit on every node of p's declaration bodies with its
// census name and the nodes that enclose it, itself last. The stack is
// reused: a visitor that keeps it clones it.
func walkStacks(p *modtypes.Package, visit func(file, name string, stack []ast.Node)) {
	for i, f := range p.Files {
		for _, d := range f.Decls {
			name, body := declScope(p, d)
			if body == nil {
				continue
			}
			var stack []ast.Node
			ast.Inspect(body, func(n ast.Node) bool {
				if n == nil {
					stack = stack[:len(stack)-1]
					return true
				}
				stack = append(stack, n)
				visit(p.FileRels[i], name, stack)
				return true
			})
		}
	}
}

// innermost is the function literal that encloses the last node of stack,
// or the declaration's body.
func innermost(stack []ast.Node) ast.Node {
	for i := len(stack) - 2; i > 0; i-- {
		if lit, ok := stack[i].(*ast.FuncLit); ok {
			return lit
		}
	}
	return stack[0]
}

// dominated reports whether the last node of stack runs only once a
// condition held or a statement ran, in its innermost function: it stands
// in the branch of an if whose condition implies cond, after an if that
// leaves when cond fails, or after a statement ran accepts. cond is asked
// for an expression and the value it had. A guard the syntax does not show
// (a flag variable, a helper that panics) dominates nothing.
func dominated(stack []ast.Node, cond func(e ast.Expr, value bool) bool, ran func(ast.Stmt) bool) bool {
	if cond == nil {
		cond = func(ast.Expr, bool) bool { return false }
	}
	if ran == nil {
		ran = func(ast.Stmt) bool { return false }
	}
	for i := len(stack) - 1; i > 0; i-- {
		child := stack[i]
		if _, ok := child.(*ast.FuncLit); ok {
			return false
		}
		var before []ast.Stmt
		switch parent := stack[i-1].(type) {
		case *ast.IfStmt:
			if parent.Init != nil && child != ast.Node(parent.Init) && ran(parent.Init) {
				return true
			}
			if child == ast.Node(parent.Body) && implies(parent.Cond, true, cond) {
				return true
			}
			if parent.Else != nil && child == ast.Node(parent.Else) && implies(parent.Cond, false, cond) {
				return true
			}
		case *ast.BlockStmt:
			before = parent.List
		case *ast.CaseClause:
			before = parent.Body
		}
		for _, s := range before {
			if ast.Node(s) == child {
				break
			}
			guard, ok := s.(*ast.IfStmt)
			switch {
			case !ok:
				if ran(s) {
					return true
				}
			case guard.Init != nil && ran(guard.Init):
				return true
			case guard.Else == nil && leaves(guard.Body) && implies(guard.Cond, false, cond):
				return true
			}
		}
	}
	return false
}

// implies reports whether e having value makes cond hold.
func implies(e ast.Expr, value bool, cond func(ast.Expr, bool) bool) bool {
	switch x := ast.Unparen(e).(type) {
	case *ast.UnaryExpr:
		if x.Op == token.NOT {
			return implies(x.X, !value, cond)
		}
	case *ast.BinaryExpr:
		if x.Op == token.LAND && value || x.Op == token.LOR && !value {
			return implies(x.X, value, cond) || implies(x.Y, value, cond)
		}
	}
	return cond(ast.Unparen(e), value)
}

// leaves reports a block whose last statement returns.
func leaves(b *ast.BlockStmt) bool {
	if len(b.List) == 0 {
		return false
	}
	_, ok := b.List[len(b.List)-1].(*ast.ReturnStmt)
	return ok
}

// runs reports a statement that always calls one of the named functions
// (by symbol): a declaration, an assignment or an expression, its function
// literals and short-circuits left out.
func runs(p *modtypes.Package, names ...string) func(ast.Stmt) bool {
	return func(s ast.Stmt) bool {
		switch s.(type) {
		case *ast.AssignStmt, *ast.ExprStmt, *ast.DeclStmt:
		default:
			return false
		}
		found := false
		ast.Inspect(s, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.FuncLit:
				return false
			case *ast.BinaryExpr:
				if n.Op == token.LAND || n.Op == token.LOR {
					return false
				}
			case *ast.CallExpr:
				if fn := callee(p.Info, n.Fun); fn != nil && slices.Contains(names, symbol(fn)) {
					found = true
				}
			}
			return !found
		})
		return found
	}
}

// provenanceField names the field of a persisted account record sel
// selects, "AccountProvenance.X" or "LinkEntry.X", by the field's own
// identity; empty for any other selection.
func provenanceField(info *types.Info, sel *ast.SelectorExpr) string {
	if s := info.Selections[sel]; s != nil && s.Kind() == types.FieldVal {
		return provenanceVar(s.Obj())
	}
	return ""
}

func provenanceVar(obj types.Object) string {
	v, ok := obj.(*types.Var)
	if !ok || !v.IsField() || v.Pkg() == nil || v.Pkg().Path() != identity {
		return ""
	}
	for _, typ := range []string{"AccountProvenance", "LinkEntry"} {
		tn := v.Pkg().Scope().Lookup(typ)
		if tn == nil {
			continue
		}
		st, ok := tn.Type().Underlying().(*types.Struct)
		if !ok {
			continue
		}
		for i := range st.NumFields() {
			if st.Field(i) == v {
				return typ + "." + v.Name()
			}
		}
	}
	return ""
}
