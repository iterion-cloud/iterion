package mfagate

import (
	"go/ast"
	"go/token"
	"go/types"

	"github.com/iterion-cloud/iterion/internal/modtypes"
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
		api + "memberMutation", api + "memberWrite", service + "GrantMutation", service + "StandingWrite",
		api + "teamDoor", api + "attachmentWrite", api + "saveTrigger", api + "doorMutation", api + "commitDoor", api + "commitForgeFlow", api + "writeForgeConnection", api + "completeForgeFlow",
		api + "writeStored", api + "deleteStored", api + "oauthMutation", api + "publishBotSource",
		service + "WriteStarter", service + "PATWrite", service + "CheckStarterTarget",
		"pkg/forge.provisionGuard.write", "pkg/forge.ProvisionAuthority.Write":
		return true
	}
	return false
}

type callbacks struct {
	observed   refs
	bound      map[*ast.Ident]bool
	sinks      map[string]bool
	violations []string
}

func (c *callbacks) markBound(e ast.Expr) {
	if c.bound == nil {
		c.bound = map[*ast.Ident]bool{}
	}
	switch x := ast.Unparen(e).(type) {
	case *ast.Ident:
		c.bound[x] = true
	case *ast.SelectorExpr:
		c.bound[x.Sel] = true
	}
}

func (c *callbacks) check(p *modtypes.Package) {
	info := p.Info
	walk(p, func(from string, body ast.Node) {
		ast.Inspect(body, func(n ast.Node) bool {
			// Policy handlers adapt their CAS callbacks locally before
			// passing the operation to the standing helper. Each conditional
			// arm independently owes its caller's transaction.
			if lit, ok := n.(*ast.FuncLit); ok && (from == api+"putRunPolicy" || from == api+"putRoutingPolicy") {
				sig := info.TypeOf(lit).Underlying().(*types.Signature)
				if sig.Params().Len() == 1 && typeName(sig.Params().At(0).Type()) == "context.Context" && sig.Results().Len() == 2 {
					c.checkBody(info, from, "localCAS", lit)
				}
			}
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) == 0 {
				return true
			}
			fn := callee(info, call.Fun)
			if fn == nil {
				return true
			}
			to := symbol(fn)
			// commitDoorWithOutcome takes its transaction callback fifth and a
			// publication-outcome observer last: the callback is still checked
			// as a standing write, and only the wrapper itself may forward its
			// own parameter into that slot.
			if to == api+"commitDoorWithOutcome" {
				if len(call.Args) != 6 {
					c.violations = append(c.violations, from+" wrong commitDoorWithOutcome arity")
					return true
				}
				writeArg := ast.Unparen(call.Args[4])
				if lit, ok := writeArg.(*ast.FuncLit); ok {
					c.checkBody(info, from, to, lit)
					return true
				}
				if id, ok := writeArg.(*ast.Ident); ok && helper(from) {
					obj := info.Uses[id]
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
				c.violations = append(c.violations, from+" -> "+to+" indirect callback")
				return true
			}
			if !helper(to) {
				return true
			}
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
			// Only these two store methods have the exact transaction-first
			// signature of saveTrigger. That helper's callback must invoke
			// the supplied method on its own transaction.
			if to == api+"saveTrigger" {
				if f := callee(info, last); f != nil && (symbol(f) == "pkg/trigger.SubscriptionStore.Create" || symbol(f) == "pkg/trigger.SubscriptionStore.Update") {
					c.markBound(last)
					c.observed.add("forward", from+" via "+to, symbol(f))
					c.sinks[symbol(f)] = true
					return true
				}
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

// A transaction callback has exactly one source of authority. Publication
// additionally supplies a typed store view for the same transaction. A raw
// context is only useful where it is derived from that exact parameter.
func transactionHandle(name string) bool {
	switch name {
	case auth + ".Write", module + "pkg/secrets.StoredWrite", module + "pkg/secrets.OAuthWrite", module + "pkg/botsource.Publication":
		return true
	}
	return false
}

func (c *callbacks) checkBody(info *types.Info, from, to string, lit *ast.FuncLit) {
	params := lit.Type.Params.List
	want := 1
	if to == api+"publishBotSource" || to == api+"saveTrigger" {
		want = 2
	}
	if len(params) != want {
		c.violations = append(c.violations, from+" wrong transaction callback arity")
		return
	}
	handles := map[types.Object]bool{}
	for _, field := range params {
		if len(field.Names) != 1 || info.Defs[field.Names[0]] == nil {
			c.violations = append(c.violations, from+" unnamed transaction parameter")
			return
		}
		obj := info.Defs[field.Names[0]]
		if typeName(obj.Type()) == "context.Context" || transactionHandle(typeName(obj.Type())) {
			handles[obj] = true
		}
	}
	// Allow only known scope adapters and views that preserve the input.
	// The adapter and its argument are inspected again as calls below.
	var bound func(ast.Expr) bool
	bound = func(e ast.Expr) bool {
		switch x := ast.Unparen(e).(type) {
		case *ast.Ident:
			return handles[info.Uses[x]]
		case *ast.CallExpr:
			fn := callee(info, x.Fun)
			if fn == nil {
				return false
			}
			switch symbol(fn) {
			case "pkg/store.WithTenant", "pkg/server.teamTenantCtx":
				return len(x.Args) == 2 && bound(x.Args[0])
			case "pkg/server.teamPathTenantCtx":
				if len(x.Args) != 1 {
					return false
				}
				arg, ok := ast.Unparen(x.Args[0]).(*ast.CallExpr)
				if !ok || len(arg.Args) != 1 {
					return false
				}
				adap := callee(info, arg.Fun)
				return adap != nil && symbol(adap) == "net/http.Request.WithContext" && bound(arg.Args[0])
			case "pkg/auth.Write.Context", "pkg/secrets.StoredWrite.Context", "pkg/secrets.OAuthWrite.Context":
				sel, ok := x.Fun.(*ast.SelectorExpr)
				return ok && len(x.Args) == 0 && bound(sel.X)
			}
		}
		return false
	}
	nBound := 0
	record := func(name string) {
		nBound++
		c.observed.add("bound", from+" via "+to, name)
		if name != "callback" && name != "pkg/store.WithTenant" && name != "net/http.Request.WithContext" {
			c.sinks[name] = true
		}
	}
	ast.Inspect(lit.Body, func(node ast.Node) bool {
		switch n := node.(type) {
		case *ast.GoStmt, *ast.DeferStmt:
			c.violations = append(c.violations, from+" deferred transaction or goroutine")
		case *ast.UnaryExpr:
			if n.Op == token.AND && bound(n.X) {
				c.violations = append(c.violations, from+" transaction parameter escaped")
			}
		case *ast.AssignStmt:
			for i, lhs := range n.Lhs {
				id, ok := lhs.(*ast.Ident)
				if !ok {
					continue
				}
				obj := info.ObjectOf(id)
				if obj == nil {
					continue
				}
				// Track a simple alias like tx := w.Context(). A later
				// reassignment must itself preserve the same authority.
				if len(n.Rhs) == len(n.Lhs) && typeName(obj.Type()) == "context.Context" && bound(n.Rhs[i]) && (info.Defs[id] != nil || preservesTenant(info, n.Rhs[i], obj)) {
					if info.Defs[id] != nil {
						handles[obj] = true
					}
					continue
				}
				if handles[obj] {
					c.violations = append(c.violations, from+" transaction parameter replaced")
				}
			}
		case *ast.CallExpr:
			f := callee(info, n.Fun)
			name := "callback"
			if f != nil {
				name = symbol(f)
			}
			// EndTeam runs its last argument under the context of its first, so
			// what a literal does there is inspected as the rest of this body.
			if name == service+"EndTeam" && len(n.Args) == 3 && bound(n.Args[0]) {
				if inner, ok := ast.Unparen(n.Args[2]).(*ast.FuncLit); ok {
					for _, field := range inner.Type.Params.List {
						for _, param := range field.Names {
							handles[info.Defs[param]] = true
						}
					}
				}
			}
			if sel, ok := n.Fun.(*ast.SelectorExpr); ok && transactionHandle(typeName(info.TypeOf(sel.X))) {
				if !bound(sel.X) {
					c.violations = append(c.violations, from+" -> "+name+" unbound store view")
				} else {
					record(name)
				}
			}
			for i, arg := range n.Args {
				typ := typeName(info.TypeOf(arg))
				if typ != "context.Context" && !transactionHandle(typ) {
					continue
				}
				if !bound(arg) {
					c.violations = append(c.violations, from+" -> "+name+" unbound context")
					continue
				}
				if i == 0 {
					c.markBound(n.Fun)
				}
				record(name)
			}
		}
		return true
	})
	if nBound == 0 {
		c.violations = append(c.violations, from+" -> "+to+" unused transaction")
	}
}

// The SSO provider writes narrow the supplied context to the tenant.
// Replacing it by a same-named context or an unrelated method is refused.
func preservesTenant(info *types.Info, expr ast.Expr, param types.Object) bool {
	call, ok := ast.Unparen(expr).(*ast.CallExpr)
	if !ok || len(call.Args) != 2 {
		return false
	}
	fn := callee(info, call.Fun)
	id, ok := ast.Unparen(call.Args[0]).(*ast.Ident)
	return fn != nil && symbol(fn) == "pkg/store.WithTenant" && ok && info.Uses[id] == param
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
