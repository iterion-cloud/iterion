package forgeegress

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"path"
	"sort"
	"strings"
	"testing"

	"github.com/SocialGouv/iterion/internal/modtypes"
	"github.com/SocialGouv/iterion/internal/sweepwalk"
)

const (
	modulePath = "github.com/SocialGouv/iterion"
	serverPkg  = modulePath + "/pkg/server"
	// egressFile is the chokepoint's own file in pkg/server: the only one
	// that builds or edits a boundForgeCredential.
	egressFile = "forge_egress.go"

	forgeEgressClient           = "(*" + serverPkg + ".Server).forgeEgressClient"
	forgeConnectionEgressClient = "(*" + serverPkg + ".Server).forgeConnectionEgressClient"
	forgeHTTPClient             = "(*" + serverPkg + ".Server).forgeHTTPClient"
	installationClient          = modulePath + "/pkg/forge.InstallationClient"
	boundForgeCredential        = serverPkg + ".boundForgeCredential"
)

// publicClientCalls are the forge calls whose *http.Client is the plain
// forge client (s.forgeHTTPClient()) on purpose, by callee, with why no
// forge credential crosses them. Any other client there is a violation.
var publicClientCalls = map[string]string{
	"(*" + modulePath + "/pkg/forge/gitlab.AdminClient).WithPublicHTTP": "the GitLab client's credential-less public requests (the Gravatar probe); it never carries the client's token",
	modulePath + "/pkg/forge/github.ConvertManifest":                    "the App-manifest conversion presents no forge credential: it receives the new App's",
}

// tokenOnlyCalls are the forge functions pkg/server hands a forge token
// without an *http.Client, by callee, with why no request carries it.
var tokenOnlyCalls = map[string]string{
	modulePath + "/pkg/forge.RewriteManagedSecret":    "seals the token into the connection's managed secret: no request",
	modulePath + "/pkg/forge.UpsertSecurityReadToken": "seals the security-read token into its secret: no request",
}

// publicClientField is the client field of a forge client that only sends
// credential-less public requests (pkg/forge/gitlab.AdminClient): optional,
// and the plain forge client when set.
const publicClientField = "PublicHTTP"

// publicClientLiterals are the forge client literals whose HTTP is the plain
// forge client on purpose, by "type|enclosing function", with why.
var publicClientLiterals = map[string]string{
	modulePath + "/pkg/forge/gitlab.OAuthApp|(*" + serverPkg + ".Server).forgeOAuthClientFromRecord":  "an OAuth app's secret goes to its own record's base (docs/forge-integrations.md lists the exception)",
	modulePath + "/pkg/forge/github.OAuthApp|(*" + serverPkg + ".Server).forgeOAuthClientFromRecord":  "an OAuth app's secret goes to its own record's base (docs/forge-integrations.md lists the exception)",
	modulePath + "/pkg/forge/forgejo.OAuthApp|(*" + serverPkg + ".Server).forgeOAuthClientFromRecord": "an OAuth app's secret goes to its own record's base (docs/forge-integrations.md lists the exception)",
}

// exemptFunctions are the functions of pkg/server allowed to build a forge
// client outside the chokepoint, by "function key@file", with why no stored
// credential is involved.
var exemptFunctions = map[string]string{
	serverPkg + ".ImportForgeIssues@pkg/server/board_forge.go": "the `iterion issue import` CLI: the caller's own token for the base the caller names, in the caller's own process",
}

// plaintextReaders are the functions of pkg/server that read a forge
// credential's plaintext, by reader primitive, as "file:function": a new
// site is a decision, made here.
var plaintextReaders = map[string][]string{
	modulePath + "/pkg/secrets.ResolveGenericWithBindings": {
		"pkg/server/forge_egress.go:resolveBotForgeCredential",
	},
	modulePath + "/pkg/secrets.ResolveGenericWithBindingsReport": nil,
	modulePath + "/pkg/secrets.ResolveGeneric":                   nil,
	modulePath + "/pkg/secrets.OpenGenericSecret":                nil,
	modulePath + "/pkg/secrets.UseGenericSecret": {
		// The plugin-source fetcher's read credential: opened only after
		// cred.permits(git_url) passed on its bound origins, for git's
		// askpass helper (the fetcher runs git without redirects).
		"pkg/server/forge_egress.go:bindPluginSourceSecret",
		"pkg/server/forge_clients.go:forgeWriterFor",
		"pkg/server/forge_delivery_preflight.go:handleForgeDeliveryPreflight",
		"pkg/server/runs_merge.go:forgeTokenForRun",
		// A per-run installation token, opened only to revoke it at the
		// origin its record names (revokeRunCloneValue binds the request
		// through forgeCredentialForConnection).
		"pkg/server/run_clone_token.go:retireRunCloneToken",
	},
	modulePath + "/pkg/connection.ForgeAdminToken": {
		"pkg/server/forge_clients.go:forgeAdminFor",
		"pkg/server/forge_oauth_app_routes.go:autoCreateForgeOAuthApp",
		"pkg/server/org_sso_routes.go:teamControlsGitHubOrg",
		// The operator's merge of a run whose pinned secret is a project
		// bot's: the connection's grant, opened only after cred.permits(RepoURL)
		// passed on the owning connection's base, for git's extraHeader
		// scoped to that origin (gitlib.AuthEnv).
		"pkg/server/runs_merge.go:forgeTokenForRun",
	},
}

func unparen(e ast.Expr) ast.Expr {
	for {
		p, ok := e.(*ast.ParenExpr)
		if !ok {
			return e
		}
		e = p.X
	}
}

// inSinkPackage reports whether p is a package whose clients carry a forge
// credential: pkg/forge and pkg/webhooks, with their subpackages.
func inSinkPackage(p *types.Package) bool {
	if p == nil {
		return false
	}
	for _, root := range []string{modulePath + "/pkg/forge", modulePath + "/pkg/webhooks"} {
		if p.Path() == root || strings.HasPrefix(p.Path(), root+"/") {
			return true
		}
	}
	return false
}

func isHTTPClient(t types.Type) bool {
	ptr, ok := types.Unalias(t).(*types.Pointer)
	if !ok {
		return false
	}
	named, ok := types.Unalias(ptr.Elem()).(*types.Named)
	return ok && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == "net/http" && named.Obj().Name() == "Client"
}

func isString(t types.Type) bool {
	b, ok := types.Unalias(t).Underlying().(*types.Basic)
	return ok && b.Kind() == types.String
}

// namedOf is t's named type, through one pointer.
func namedOf(t types.Type) *types.Named {
	t = types.Unalias(t)
	if p, ok := t.(*types.Pointer); ok {
		t = types.Unalias(p.Elem())
	}
	n, _ := t.(*types.Named)
	return n
}

func typeKey(n *types.Named) string {
	if n == nil || n.Obj().Pkg() == nil {
		return ""
	}
	return n.Obj().Pkg().Path() + "." + n.Obj().Name()
}

// sinkStruct is t's struct when t (or *t) is a struct type of a sink
// package with an *http.Client field.
func sinkStruct(t types.Type) (*types.Named, *types.Struct) {
	n := namedOf(t)
	if n == nil || !inSinkPackage(n.Obj().Pkg()) {
		return nil, nil
	}
	st, ok := n.Underlying().(*types.Struct)
	if !ok {
		return nil, nil
	}
	for i := 0; i < st.NumFields(); i++ {
		if isHTTPClient(st.Field(i).Type()) {
			return n, st
		}
	}
	return nil, nil
}

// clientParams are the indices of sig's *http.Client parameters and of its
// string parameter named token (-1 when none).
func clientParams(sig *types.Signature) (httpIdx []int, tokenIdx int) {
	tokenIdx = -1
	for i := 0; i < sig.Params().Len(); i++ {
		p := sig.Params().At(i)
		switch {
		case isHTTPClient(p.Type()):
			httpIdx = append(httpIdx, i)
		case p.Name() == "token" && isString(p.Type()):
			tokenIdx = i
		}
	}
	return httpIdx, tokenIdx
}

// egressSweep holds what the rules read of one package.
type egressSweep struct {
	fset       *token.FileSet
	p          *modtypes.Package
	assigns    map[*types.Var][]ast.Expr // every value a local variable is given (nil = one the sweep cannot read)
	violations []string
	sites      int // forge client constructions read
}

func (w *egressSweep) calleeOf(fun ast.Expr) *types.Func {
	fun = unparen(fun)
	if ix, ok := fun.(*ast.IndexExpr); ok {
		fun = ix.X
	}
	if ix, ok := fun.(*ast.IndexListExpr); ok {
		fun = ix.X
	}
	var obj types.Object
	switch f := fun.(type) {
	case *ast.Ident:
		obj = w.p.Info.Uses[f]
	case *ast.SelectorExpr:
		if sel, ok := w.p.Info.Selections[f]; ok {
			obj = sel.Obj()
		} else {
			obj = w.p.Info.Uses[f.Sel]
		}
	}
	fn, _ := obj.(*types.Func)
	return fn
}

func (w *egressSweep) calleeKey(fun ast.Expr) string {
	if fn := w.calleeOf(fun); fn != nil {
		return modtypes.Key(fn)
	}
	return ""
}

// egressOf reads e as a client the chokepoint built: cred is the bound
// credential's expression (forgeEgressClient's argument), tokenless when the
// client is a connection's App-identity client, which carries no token.
func (w *egressSweep) egressOf(e ast.Expr, depth int) (cred string, tokenless, ok bool) {
	if depth > 8 {
		return "", false, false
	}
	switch x := unparen(e).(type) {
	case *ast.CallExpr:
		switch w.calleeKey(x.Fun) {
		case forgeEgressClient:
			if len(x.Args) == 1 {
				return types.ExprString(x.Args[0]), false, true
			}
		case forgeConnectionEgressClient:
			return "", true, true
		case installationClient:
			if len(x.Args) >= 1 {
				return w.egressOf(x.Args[0], depth+1)
			}
		}
	case *ast.Ident:
		v, isVar := w.p.Info.Uses[x].(*types.Var)
		if !isVar || v.Parent() == nil || v.Parent() == v.Pkg().Scope() {
			return "", false, false
		}
		values := w.assigns[v]
		if len(values) == 0 {
			return "", false, false
		}
		for i, val := range values {
			if val == nil {
				return "", false, false
			}
			c, tl, good := w.egressOf(val, depth+1)
			if !good || (i > 0 && (c != cred || tl != tokenless)) {
				return "", false, false
			}
			cred, tokenless = c, tl
		}
		return cred, tokenless, true
	}
	return "", false, false
}

func (w *egressSweep) isForgeHTTPClientCall(e ast.Expr) bool {
	call, ok := unparen(e).(*ast.CallExpr)
	return ok && w.calleeKey(call.Fun) == forgeHTTPClient
}

// collectAssigns records every value each local variable of the package is
// given; a variable given a value the sweep cannot attribute (a tuple from
// one call, a range, an address taken) records nil.
func (w *egressSweep) collectAssigns() {
	w.assigns = map[*types.Var][]ast.Expr{}
	record := func(id *ast.Ident, val ast.Expr) {
		obj := w.p.Info.Defs[id]
		if obj == nil {
			obj = w.p.Info.Uses[id]
		}
		if v, ok := obj.(*types.Var); ok {
			w.assigns[v] = append(w.assigns[v], val)
		}
	}
	for _, f := range w.p.Files {
		ast.Inspect(f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.AssignStmt:
				for i, lhs := range x.Lhs {
					id, ok := unparen(lhs).(*ast.Ident)
					if !ok {
						continue
					}
					var val ast.Expr
					if len(x.Rhs) == len(x.Lhs) && x.Tok != 0 {
						val = x.Rhs[i]
					}
					record(id, val)
				}
			case *ast.ValueSpec:
				for i, id := range x.Names {
					var val ast.Expr
					if len(x.Values) == len(x.Names) {
						val = x.Values[i]
					}
					record(id, val)
				}
			case *ast.RangeStmt:
				for _, e := range []ast.Expr{x.Key, x.Value} {
					if id, ok := e.(*ast.Ident); ok {
						record(id, nil)
					}
				}
			case *ast.UnaryExpr:
				if id, ok := unparen(x.X).(*ast.Ident); ok && x.Op.String() == "&" {
					record(id, nil)
				}
			}
			return true
		})
	}
}

func (w *egressSweep) report(where, format string, args ...any) {
	w.violations = append(w.violations, where+": "+fmt.Sprintf(format, args...))
}

// sweepEgress applies the construction rules to every production file of p.
func sweepEgress(fset *token.FileSet, p *modtypes.Package) *egressSweep {
	w := &egressSweep{fset: fset, p: p}
	if p.Info == nil {
		return w
	}
	w.collectAssigns()
	for i, f := range p.Files {
		rel := p.FileRels[i]
		if strings.HasSuffix(rel, "_test.go") {
			continue
		}
		for _, decl := range f.Decls {
			encl := "package-level declarations"
			if fd, ok := decl.(*ast.FuncDecl); ok {
				if fn, ok := p.Info.Defs[fd.Name].(*types.Func); ok {
					encl = modtypes.Key(fn)
				}
			}
			_, exempt := exemptFunctions[encl+"@"+rel]
			w.sweepDecl(decl, rel, encl, exempt)
		}
	}
	return w
}

func (w *egressSweep) sweepDecl(decl ast.Decl, rel, encl string, exempt bool) {
	info := w.p.Info
	inEgressFile := path.Base(rel) == egressFile
	pos := func(n ast.Node) string {
		return fmt.Sprintf("%s:%d (%s)", rel, w.fset.Position(n.Pos()).Line, encl)
	}
	// called holds every callee expression; selName every identifier that
	// is the name half of a selector, judged with its selector.
	called := map[ast.Expr]bool{}
	selName := map[*ast.Ident]bool{}
	ast.Inspect(decl, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.CallExpr:
			fun := unparen(x.Fun)
			if ix, ok := fun.(*ast.IndexExpr); ok {
				fun = unparen(ix.X)
			}
			called[fun] = true
		case *ast.SelectorExpr:
			selName[x.Sel] = true
		}
		return true
	})
	// sinkFuncRef reports a reference to a forge function taking an
	// *http.Client that is not a call: a function value escapes the rules.
	sinkFuncRef := func(e ast.Expr, fn *types.Func) {
		if fn == nil || !inSinkPackage(fn.Pkg()) || called[e] {
			return
		}
		if h, tok := clientParams(fn.Type().(*types.Signature)); len(h) == 0 && tok < 0 {
			return
		}
		w.report(pos(e), "takes %s as a function value: a forge client constructor called through a value escapes the egress rules", modtypes.Key(fn))
	}
	ast.Inspect(decl, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.SelectorExpr:
			var fn *types.Func
			if sel, ok := info.Selections[x]; ok {
				fn, _ = sel.Obj().(*types.Func)
			} else {
				fn, _ = info.Uses[x.Sel].(*types.Func)
			}
			sinkFuncRef(x, fn)
		case *ast.Ident:
			if fn, ok := info.Uses[x].(*types.Func); ok && !selName[x] {
				sinkFuncRef(x, fn)
			}
		case *ast.CompositeLit:
			w.sweepLiteral(x, rel, encl, exempt, inEgressFile, pos)
		case *ast.CallExpr:
			w.sweepCall(x, encl, exempt, inEgressFile, pos)
		case *ast.AssignStmt:
			for _, lhs := range x.Lhs {
				sel, ok := unparen(lhs).(*ast.SelectorExpr)
				if !ok {
					continue
				}
				s, ok := info.Selections[sel]
				if !ok || s.Kind() != types.FieldVal {
					continue
				}
				field := s.Obj().(*types.Var)
				recv := namedOf(s.Recv())
				if typeKey(recv) == boundForgeCredential && !inEgressFile {
					w.report(pos(sel), "writes boundForgeCredential.%s outside %s: a binding is decided by its constructors only", field.Name(), egressFile)
					continue
				}
				if named, _ := sinkStruct(s.Recv()); named != nil && (isHTTPClient(field.Type()) || field.Name() == "Token") {
					w.report(pos(sel), "assigns %s.%s after construction: a forge client's client and token are set once, through the chokepoint", typeKey(named), field.Name())
				}
			}
		}
		return true
	})
}

func (w *egressSweep) sweepLiteral(lit *ast.CompositeLit, rel, encl string, exempt, inEgressFile bool, pos func(ast.Node) string) {
	t := w.p.Info.Types[lit].Type
	if typeKey(namedOf(t)) == boundForgeCredential && !inEgressFile {
		w.report(pos(lit), "builds a boundForgeCredential literal outside %s: use the constructor of the credential's source", egressFile)
		return
	}
	named, st := sinkStruct(t)
	if named == nil {
		return
	}
	w.sites++
	if exempt {
		return
	}
	fields := map[string]ast.Expr{}
	for _, el := range lit.Elts {
		kv, ok := el.(*ast.KeyValueExpr)
		if !ok {
			w.report(pos(lit), "builds %s with positional fields: the sweep reads its client and token by name", typeKey(named))
			return
		}
		if id, ok := kv.Key.(*ast.Ident); ok {
			fields[id.Name] = kv.Value
		}
	}
	if why, ok := publicClientLiterals[typeKey(named)+"|"+encl]; ok {
		for i := 0; i < st.NumFields(); i++ {
			if f := st.Field(i); isHTTPClient(f.Type()) && !w.isForgeHTTPClientCall(fields[f.Name()]) {
				w.report(pos(lit), "builds %s (%s) with %s %s, not s.forgeHTTPClient()", typeKey(named), why, f.Name(), exprText(fields[f.Name()]))
			}
		}
		return
	}
	cred, tokenless, bound := "", false, true
	for i := 0; i < st.NumFields(); i++ {
		f := st.Field(i)
		if !isHTTPClient(f.Type()) {
			continue
		}
		v, set := fields[f.Name()]
		if f.Name() == publicClientField {
			if set && !w.isForgeHTTPClientCall(v) {
				w.report(pos(lit), "builds %s with %s %s, not s.forgeHTTPClient(): that client sends credential-less public requests only", typeKey(named), f.Name(), types.ExprString(v))
			}
			continue
		}
		if !set {
			w.report(pos(lit), "builds %s without %s: a nil client falls back to an unbound one", typeKey(named), f.Name())
			bound = false
			continue
		}
		c, tl, ok := w.egressOf(v, 0)
		if !ok {
			w.report(pos(lit), "builds %s with %s %s, not a client of the egress chokepoint", typeKey(named), f.Name(), types.ExprString(v))
			bound = false
			continue
		}
		cred, tokenless = c, tl
	}
	if tok, set := fields["Token"]; set && bound {
		if tokenless || types.ExprString(tok) != cred+".token" {
			w.report(pos(lit), "builds %s carrying token %s through the binding of %q (want %s.token)", typeKey(named), types.ExprString(tok), cred, cred)
		}
	}
}

func (w *egressSweep) sweepCall(call *ast.CallExpr, encl string, exempt, inEgressFile bool, pos func(ast.Node) string) {
	info := w.p.Info
	if id, ok := unparen(call.Fun).(*ast.Ident); ok {
		if b, ok := info.Uses[id].(*types.Builtin); ok && b.Name() == "new" && len(call.Args) == 1 {
			t := info.Types[call.Args[0]].Type
			if typeKey(namedOf(t)) == boundForgeCredential && !inEgressFile {
				w.report(pos(call), "allocates a boundForgeCredential outside %s", egressFile)
			}
			if named, _ := sinkStruct(t); named != nil {
				w.report(pos(call), "allocates new(%s): a forge client is built by a keyed literal or its constructor, through the chokepoint", typeKey(named))
			}
			return
		}
	}
	fn := w.calleeOf(call.Fun)
	if fn == nil || !inSinkPackage(fn.Pkg()) {
		return
	}
	sig := fn.Type().(*types.Signature)
	httpIdx, tokenIdx := clientParams(sig)
	if len(httpIdx) == 0 && tokenIdx < 0 {
		return
	}
	key := modtypes.Key(fn)
	if key == installationClient {
		// A wrapper: its argument answers for the client it returns, where
		// that client is used.
		return
	}
	w.sites++
	if exempt {
		return
	}
	if why, ok := publicClientCalls[key]; ok {
		for _, i := range httpIdx {
			if i < len(call.Args) && !w.isForgeHTTPClientCall(call.Args[i]) {
				w.report(pos(call), "calls %s (%s) with %s, not s.forgeHTTPClient()", key, why, types.ExprString(call.Args[i]))
			}
		}
		return
	}
	if len(httpIdx) == 0 {
		if _, ok := tokenOnlyCalls[key]; !ok {
			w.report(pos(call), "calls %s with a forge token but no *http.Client: the token cannot be bound to an origin (or the call is inventoried in tokenOnlyCalls with why no request carries it)", key)
		}
		return
	}
	cred, tokenless := "", false
	for _, i := range httpIdx {
		if i >= len(call.Args) {
			continue
		}
		c, tl, ok := w.egressOf(call.Args[i], 0)
		if !ok {
			w.report(pos(call), "calls %s with client %s, not a client of the egress chokepoint", key, types.ExprString(call.Args[i]))
			return
		}
		cred, tokenless = c, tl
	}
	if tokenIdx >= 0 && tokenIdx < len(call.Args) {
		if tokenless || types.ExprString(call.Args[tokenIdx]) != cred+".token" {
			w.report(pos(call), "calls %s carrying token %s through the binding of %q (want %s.token)", key, types.ExprString(call.Args[tokenIdx]), cred, cred)
		}
	}
}

func exprText(e ast.Expr) string {
	if e == nil {
		return "(unset)"
	}
	return types.ExprString(e)
}

// readerSites are the "file:function" sites of p's production code that
// reference each reader primitive, called or as a value.
func readerSites(p *modtypes.Package) map[string][]string {
	out := map[string][]string{}
	if p.Info == nil {
		return out
	}
	for i, f := range p.Files {
		rel := p.FileRels[i]
		if strings.HasSuffix(rel, "_test.go") {
			continue
		}
		for _, decl := range f.Decls {
			name := "package-level declarations"
			if fd, ok := decl.(*ast.FuncDecl); ok {
				name = fd.Name.Name
			}
			ast.Inspect(decl, func(n ast.Node) bool {
				id, ok := n.(*ast.Ident)
				if !ok {
					return true
				}
				fn, ok := p.Info.Uses[id].(*types.Func)
				if !ok {
					return true
				}
				if _, tracked := plaintextReaders[modtypes.Key(fn)]; tracked {
					out[modtypes.Key(fn)] = append(out[modtypes.Key(fn)], rel+":"+name)
				}
				return true
			})
		}
	}
	for k := range out {
		sort.Strings(out[k])
	}
	return out
}

// TestEveryForgeClientOfTheServerSendsThroughTheEgressChokepoint: every forge
// client pkg/server builds with an *http.Client or a token — a constructor
// call, a client literal, an App-JWT call, by any import spelling — takes a
// client of the egress chokepoint, carries that client's own credential, is
// never taken as a function value, allocated by new or edited after
// construction, and no boundForgeCredential is built or edited outside the
// chokepoint's file.
func TestEveryForgeClientOfTheServerSendsThroughTheEgressChokepoint(t *testing.T) {
	m, err := modtypes.Load(sweepwalk.ModuleRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	p := m.Package(serverPkg)
	if p == nil {
		t.Fatalf("modtypes read no package %s", serverPkg)
	}
	w := sweepEgress(m.Fset, p)
	if w.sites < 20 {
		t.Fatalf("only %d forge client constructions read in pkg/server: the sweep is reading nothing", w.sites)
	}
	if len(w.violations) > 0 {
		t.Fatalf("forge clients built outside the egress chokepoint (pkg/server/%s):\n  %s", egressFile, strings.Join(w.violations, "\n  "))
	}
}

// TestOnlyTheInventoriedSitesReadAForgeCredentialPlaintext: each primitive
// that opens a forge credential's plaintext is referenced — called or taken
// as a value, by any import spelling — exactly at its inventoried sites.
func TestOnlyTheInventoriedSitesReadAForgeCredentialPlaintext(t *testing.T) {
	m, err := modtypes.Load(sweepwalk.ModuleRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	p := m.Package(serverPkg)
	if p == nil {
		t.Fatalf("modtypes read no package %s", serverPkg)
	}
	got := readerSites(p)
	var bad []string
	for primitive, want := range plaintextReaders {
		w := append([]string(nil), want...)
		sort.Strings(w)
		if strings.Join(got[primitive], ",") != strings.Join(w, ",") {
			bad = append(bad, fmt.Sprintf("%s read at %v, inventory %v", primitive, got[primitive], w))
		}
	}
	sort.Strings(bad)
	if len(bad) > 0 {
		t.Fatalf("forge credential plaintext readers drifted from the inventory — a new reader binds what it reads through pkg/server/%s, or is inventoried here with why:\n  %s", egressFile, strings.Join(bad, "\n  "))
	}
}

// egressProbePrelude declares, at pkg/server's import path, the chokepoint
// members a probe snippet calls: their keys are the production ones.
const egressProbePrelude = `package server

import (
	"context"
	"net/http"
	"time"

	"github.com/SocialGouv/iterion/pkg/connection"
	"github.com/SocialGouv/iterion/pkg/forge"
	"github.com/SocialGouv/iterion/pkg/forge/forgejo"
	"github.com/SocialGouv/iterion/pkg/forge/github"
	"github.com/SocialGouv/iterion/pkg/forge/gitlab"
	fgh "github.com/SocialGouv/iterion/pkg/forge/github"
	sx "github.com/SocialGouv/iterion/pkg/secrets"
)

type Server struct{}

type boundForgeCredential struct{ token string }

func (s *Server) forgeEgressClient(cred boundForgeCredential) *http.Client { return nil }
func (s *Server) forgeConnectionEgressClient(conn forge.Connection) *http.Client { return nil }
func (s *Server) forgeHTTPClient() *http.Client { return nil }

var (
	_ context.Context
	_ time.Time
	_ connection.ForgeConnection
	_ *forgejo.AdminClient
	_ *github.AdminClient
	_ *gitlab.AdminClient
	_ *fgh.AdminClient
	_ sx.Sealer
)
`

// TestTheEgressSweepRefusesEveryBypassShape: each shape that once walked
// past a name-based sweep is refused by the typed one; the shapes the
// chokepoint writes are accepted.
func TestTheEgressSweepRefusesEveryBypassShape(t *testing.T) {
	m, err := modtypes.Load(sweepwalk.ModuleRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	check := func(t *testing.T, file, body string) (*egressSweep, *modtypes.Package) {
		t.Helper()
		src := egressProbePrelude + "\n" + body + "\n"
		p, err := m.CheckSource(serverPkg, file, src)
		if err != nil {
			t.Fatalf("probe does not type-check: %v\n%s", err, src)
		}
		return sweepEgress(m.Fset, p), p
	}
	refused := []struct{ name, body string }{
		{"unaliased gitlab.New", `func f(s *Server, c boundForgeCredential) { _ = gitlab.New(http.DefaultClient, "https://x", c.token) }`},
		{"unaliased forgejo.New", `func f(s *Server, c boundForgeCredential) { _ = forgejo.New(s.forgeHTTPClient(), "https://x", c.token) }`},
		{"unaliased github.New", `func f(s *Server, c boundForgeCredential) { _ = github.New(nil, "https://x", c.token) }`},
		{"package-level function value", `var mk = fgh.New`},
		{"local function value", `func f(s *Server, c boundForgeCredential) { mk := fgh.New; _ = mk(s.forgeEgressClient(c), "https://x", c.token) }`},
		{"method value", `func f(s *Server, c boundForgeCredential) { cl := gitlab.New(s.forgeEgressClient(c), "https://x", c.token); _ = cl.WithPublicHTTP }`},
		{"client assigned after construction", `func f(s *Server, c boundForgeCredential) { cl := fgh.New(s.forgeEgressClient(c), "https://x", c.token); cl.HTTP = http.DefaultClient }`},
		{"token assigned after construction", `func f(s *Server, c boundForgeCredential, other string) { cl := fgh.New(s.forgeEgressClient(c), "https://x", c.token); cl.Token = other }`},
		{"new of a client type", `func f() { cl := new(fgh.AdminClient); _ = cl }`},
		{"literal without client", `func f(c boundForgeCredential) { _ = &gitlab.AdminClient{BaseURL: "https://x", Token: c.token} }`},
		{"public client field given another client", `func f(s *Server, c boundForgeCredential) { _ = &gitlab.AdminClient{HTTP: s.forgeEgressClient(c), BaseURL: "https://x", Token: c.token, PublicHTTP: s.forgeEgressClient(c)} }`},
		{"positional literal", `func f(s *Server, c boundForgeCredential) { _ = gitlab.AdminClient{s.forgeEgressClient(c), "https://x", c.token, nil} }`},
		{"boundForgeCredential literal outside its file", `func f(tok string) boundForgeCredential { return boundForgeCredential{token: tok} }`},
		{"boundForgeCredential edited outside its file", `func f(c boundForgeCredential, tok string) boundForgeCredential { c.token = tok; return c }`},
		{"client chosen by a helper", `func pick(a, b *http.Client) *http.Client { return b }
func f(s *Server, c boundForgeCredential) { _ = fgh.New(pick(s.forgeEgressClient(c), s.forgeHTTPClient()), "https://x", c.token) }`},
		{"variable given an unbound client once", `func f(s *Server, c boundForgeCredential, cond bool) { hc := s.forgeEgressClient(c); if cond { hc = s.forgeHTTPClient() }; _ = fgh.New(hc, "https://x", c.token) }`},
		{"another credential's token", `func f(s *Server, a, b boundForgeCredential) { _ = fgh.New(s.forgeEgressClient(a), "https://x", b.token) }`},
		{"a token through a tokenless binding", `func f(s *Server, conn forge.Connection, tok string) { _ = fgh.New(s.forgeConnectionEgressClient(conn), "https://x", tok) }`},
		{"App-JWT mint with the plain client", `func f(s *Server, cfg fgh.AppConfig) { _, _, _ = fgh.MintInstallationToken(context.Background(), s.forgeHTTPClient(), "https://api.github.com", cfg, 1, time.Now(), nil) }`},
		{"App-JWT installation read with the plain client", `func f(s *Server, cfg fgh.AppConfig) { _, _ = fgh.InstallationInfo(context.Background(), s.forgeHTTPClient(), "https://api.github.com", cfg, 1, time.Now()) }`},
		{"App-JWT slug with the plain client", `func f(s *Server, cfg fgh.AppConfig) { _, _ = fgh.AppSlug(context.Background(), s.forgeHTTPClient(), "https://api.github.com", cfg, time.Now()) }`},
		{"App ownership check with the plain client", `func f(s *Server, cfg fgh.AppConfig) { _ = fgh.VerifyInstallationOwnership(context.Background(), s.forgeHTTPClient(), "https://github.com", cfg, "code", 1) }`},
		{"OAuth app literal with the plain client", `func f(s *Server) { _ = &fgh.OAuthApp{HTTP: s.forgeHTTPClient(), BaseURL: "https://x"} }`},
		{"App refresher literal with the plain client", `func f(s *Server, cfg fgh.AppConfig) { _ = fgh.AppRefresher{HTTP: s.forgeHTTPClient(), Cfg: cfg} }`},
		{"a method named ImportForgeIssues", `func (s *Server) ImportForgeIssues(tok string) { _ = fgh.New(http.DefaultClient, "https://x", tok) }`},
		{"a function named ImportForgeIssues in another file", `func ImportForgeIssues(tok string) { _ = fgh.New(http.DefaultClient, "https://x", tok) }`},
		{"the public client sink given another client", `func f(s *Server, c boundForgeCredential) { _ = gitlab.New(s.forgeEgressClient(c), "https://x", c.token).WithPublicHTTP(http.DefaultClient) }`},
	}
	for _, tc := range refused {
		t.Run("refuses "+tc.name, func(t *testing.T) {
			w, _ := check(t, "pkg/server/probe.go", tc.body)
			if len(w.violations) == 0 {
				t.Fatalf("the sweep accepted %s:\n%s", tc.name, tc.body)
			}
		})
	}
	accepted := []struct{ name, body string }{
		{"the bound constructor", `func f(s *Server, c boundForgeCredential) { _ = fgh.New(s.forgeEgressClient(c), "https://x", c.token) }`},
		{"an installation-labelled bound client", `func f(s *Server, c boundForgeCredential) { _ = fgh.New(forge.InstallationClient(s.forgeEgressClient(c), 7), "https://x", c.token) }`},
		{"a variable given the bound client once", `func f(s *Server, conn forge.Connection, cfg fgh.AppConfig) { hc := s.forgeConnectionEgressClient(conn); _, _ = fgh.AppSlug(context.Background(), hc, "https://api.github.com", cfg, time.Now()) }`},
		{"the public client sink", `func f(s *Server, c boundForgeCredential) { _ = gitlab.New(s.forgeEgressClient(c), "https://x", c.token).WithPublicHTTP(s.forgeHTTPClient()) }`},
		{"a bound literal", `func f(s *Server, c boundForgeCredential) { _ = &gitlab.AdminClient{HTTP: s.forgeEgressClient(c), BaseURL: "https://x", Token: c.token} }`},
	}
	for _, tc := range accepted {
		t.Run("accepts "+tc.name, func(t *testing.T) {
			w, _ := check(t, "pkg/server/probe.go", tc.body)
			if len(w.violations) > 0 || w.sites == 0 {
				t.Fatalf("the sweep refused (or did not read, sites=%d) %s: %v", w.sites, tc.name, w.violations)
			}
		})
	}
	t.Run("refuses a token-only call it does not inventory", func(t *testing.T) {
		const body = `func f(tok string) { _ = forge.RewriteManagedSecret(context.Background(), nil, nil, "sec", tok, nil, nil) }`
		if w, _ := check(t, "pkg/server/probe.go", body); len(w.violations) > 0 {
			t.Fatalf("an inventoried token-only call was refused: %v", w.violations)
		}
		const key = modulePath + "/pkg/forge.RewriteManagedSecret"
		why := tokenOnlyCalls[key]
		delete(tokenOnlyCalls, key)
		defer func() { tokenOnlyCalls[key] = why }()
		if w, _ := check(t, "pkg/server/probe.go", body); len(w.violations) == 0 {
			t.Fatal("a token-only call missing from the inventory was accepted")
		}
	})
	t.Run("exempts ImportForgeIssues in board_forge.go only", func(t *testing.T) {
		w, _ := check(t, "pkg/server/board_forge.go", `func ImportForgeIssues(tok string) { _ = fgh.New(http.DefaultClient, "https://x", tok) }`)
		if len(w.violations) > 0 {
			t.Fatalf("the CLI import entry was refused: %v", w.violations)
		}
	})
	t.Run("the chokepoint file builds credentials", func(t *testing.T) {
		w, _ := check(t, "pkg/server/"+egressFile, `func f(tok string) boundForgeCredential { c := boundForgeCredential{token: tok}; c.token = tok; return c }`)
		if len(w.violations) > 0 {
			t.Fatalf("the chokepoint's own file was refused: %v", w.violations)
		}
	})
	readers := []struct{ name, body, primitive string }{
		{"an aliased OpenGenericSecret", `func f() { _, _ = sx.OpenGenericSecret(nil, "id", nil) }`, modulePath + "/pkg/secrets.OpenGenericSecret"},
		{"OpenGenericSecret as a value", `func f() { open := sx.OpenGenericSecret; _ = open }`, modulePath + "/pkg/secrets.OpenGenericSecret"},
		{"an aliased UseGenericSecret", `func f(gs sx.GenericSecret) { _, _ = sx.UseGenericSecret(context.Background(), nil, nil, gs) }`, modulePath + "/pkg/secrets.UseGenericSecret"},
		{"ForgeAdminToken", `func f(conn forge.Connection) { _, _ = connection.ForgeAdminToken(context.Background(), nil, nil, conn) }`, modulePath + "/pkg/connection.ForgeAdminToken"},
		{"ResolveGeneric as a value", `var resolve = sx.ResolveGeneric`, modulePath + "/pkg/secrets.ResolveGeneric"},
	}
	for _, tc := range readers {
		t.Run("counts "+tc.name, func(t *testing.T) {
			_, p := check(t, "pkg/server/probe.go", tc.body)
			found := false
			for _, site := range readerSites(p)[tc.primitive] {
				if strings.HasPrefix(site, "pkg/server/probe.go:") {
					found = true
				}
			}
			if !found {
				t.Fatalf("the reader sweep did not count %s (%v)", tc.name, readerSites(p))
			}
		})
	}
}
