package mfagate

import (
	"github.com/iterion-cloud/iterion/internal/modtypes"
	"go/ast"
	"go/types"
)

const api = "pkg/server.Server."
const service = "pkg/auth.Service."

func callee(info *types.Info, e ast.Expr) *types.Func {
	switch f := ast.Unparen(e).(type) {
	case *ast.Ident:
		fn, _ := info.Uses[f].(*types.Func)
		return fn
	case *ast.SelectorExpr:
		fn, _ := info.Uses[f.Sel].(*types.Func)
		return fn
	}
	return nil
}

// These wrappers accept a callback only in the last slot. Wrappers that
// forward their own argument must pass the same parameter, unmodified.
// No name or position of a local variable earns it transaction authority.
func helper(name string) bool {
	switch name {
	case api + "platformWrite", api + "platformMutation", api + "platformCAS", api + "poolWrite",
		api + "memberMutation", api + "memberWrite", service + "GrantMutation", service + "StandingWrite":
		return true
	}
	return false
}

type callbacks struct {
	observed   refs
	sinks      map[string]bool
	violations []string
}

func (c *callbacks) check(p *modtypes.Package) {
	info := p.Info
	walk(p, func(from string, body ast.Node) {
		ast.Inspect(body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) == 0 {
				return true
			}
			fn := callee(info, call.Fun)
			if fn == nil || !helper(symbol(fn)) {
				return true
			}
			to := symbol(fn)
			last := ast.Unparen(call.Args[len(call.Args)-1])
			if lit, ok := last.(*ast.FuncLit); ok {
				// Plugin filesystem effects are staged under the registry lock.
				// The standing transaction contains only the receipt and touches.
				if from == api+"pluginGuard" && to == api+"platformMutation" && receiptOnly(lit, info) {
					c.observed.add("receipt", from, to)
					return true
				}
				c.checkBody(info, from, to, lit)
				return true
			}
			if id, ok := last.(*ast.Ident); ok {
				obj := info.Uses[id]
				// A named local literal is checked identically. Refuse reassignment
				// and unfamiliar indirection, even under a familiar variable name.
				var lit *ast.FuncLit
				writes := 0
				ast.Inspect(body, func(n ast.Node) bool {
					if a, ok := n.(*ast.AssignStmt); ok {
						for i, lhs := range a.Lhs {
							if name, ok := lhs.(*ast.Ident); ok && info.ObjectOf(name) == obj {
								writes++
								if len(a.Rhs) == len(a.Lhs) {
									lit, _ = a.Rhs[i].(*ast.FuncLit)
								}
							}
						}
					}
					return true
				})
				if writes == 1 && lit != nil {
					c.checkBody(info, from, to, lit)
					return true
				}
				if writes == 0 && helper(from) && obj != nil {
					for _, def := range info.Defs {
						caller, ok := def.(*types.Func)
						if !ok || symbol(caller) != from {
							continue
						}
						params := caller.Signature().Params()
						if params.Len() > 0 && params.At(params.Len()-1) == obj {
							c.observed.add("forward", from, to)
							return true
						}
					}
				}
			}
			c.violations = append(c.violations, from+" -> "+to+" indirect callback")
			return true
		})
	})
}

// A writer may accept a raw context for the reconciler. In a request's
// transaction closure only its own context may be passed to any callee.
// This check uses object identity, including in an inner block.
func (c *callbacks) checkBody(info *types.Info, from, to string, lit *ast.FuncLit) {
	params := lit.Type.Params.List
	if len(params) != 1 || len(params[0].Names) != 1 {
		c.violations = append(c.violations, from+" unnamed transaction parameter")
		return
	}
	param := info.Defs[params[0].Names[0]]
	bound := func(e ast.Expr) bool {
		// Tenant scoping preserves the transaction context. The mapping
		// itself is visited below, so its first argument is checked too.
		if call, ok := ast.Unparen(e).(*ast.CallExpr); ok && len(call.Args) == 2 {
			if fn := callee(info, call.Fun); fn != nil && symbol(fn) == "pkg/store.WithTenant" {
				e = call.Args[0]
			}
		}
		if to == service+"StandingWrite" {
			call, ok := ast.Unparen(e).(*ast.CallExpr)
			if !ok {
				return false
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return false
			}
			fn := callee(info, call.Fun)
			if fn == nil || symbol(fn) != "pkg/auth.Write.Context" {
				return false
			}
			e = sel.X
		}
		id, ok := ast.Unparen(e).(*ast.Ident)
		return ok && param != nil && info.Uses[id] == param
	}
	nBound := 0
	ast.Inspect(lit.Body, func(node ast.Node) bool {
		switch n := node.(type) {
		case *ast.GoStmt, *ast.DeferStmt:
			c.violations = append(c.violations, from+" deferred transaction or goroutine")
		case *ast.AssignStmt:
			for _, lhs := range n.Lhs {
				if id, ok := lhs.(*ast.Ident); ok && info.ObjectOf(id) == param {
					c.violations = append(c.violations, from+" transaction parameter replaced")
				}
			}
		case *ast.CallExpr:
			f := callee(info, n.Fun)
			name := "callback"
			if f != nil {
				name = symbol(f)
			}
			for _, arg := range n.Args {
				if typeName(info.TypeOf(arg)) != "context.Context" {
					continue
				}
				if !bound(arg) {
					c.violations = append(c.violations, from+" -> "+name+" unbound context")
					continue
				}
				nBound++
				c.observed.add("bound", from+" via "+to, name)
				if f != nil && name != "pkg/store.WithTenant" && name != "net/http.Request.WithContext" {
					c.sinks[name] = true
				}
			}
		}
		return true
	})
	if nBound == 0 {
		c.violations = append(c.violations, from+" -> "+to+" unused transaction")
	}
}

// Include the other callers of each resolved writer, including the direct
// paths used by local mode and the reconciler. A detached write added next
// to an intact closure must change the inventory too.
func (c *callbacks) otherCalls(p *modtypes.Package) {
	walk(p, func(from string, body ast.Node) {
		ast.Inspect(body, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok {
				if fn, ok := p.Info.Uses[id].(*types.Func); ok && c.sinks[symbol(fn)] {
					c.observed.add("sink", from, symbol(fn))
				}
			}
			return true
		})
	})
}

func receiptOnly(l *ast.FuncLit, info *types.Info) bool {
	if len(l.Body.List) != 1 {
		return false
	}
	ret, ok := l.Body.List[0].(*ast.ReturnStmt)
	if !ok || len(ret.Results) != 1 {
		return false
	}
	id, ok := ret.Results[0].(*ast.Ident)
	return ok && info.Uses[id] == types.Universe.Lookup("nil")
}
