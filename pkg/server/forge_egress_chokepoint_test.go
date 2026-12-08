package server

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/SocialGouv/iterion/internal/astexpr"
)

// forgeClientConstructors are the calls that build a forge client carrying a
// token, by the spelling this package imports them under: the http client
// is argument 0, the token argument 2.
var forgeClientConstructors = map[string]bool{
	"forgegithub.New":  true,
	"forgegitlab.New":  true,
	"forgeforgejo.New": true,
	"fgithub.New":      true,
	"fforgejo.New":     true,
}

// forgeClientLiterals are the struct literals that build such a client:
// the http client is the HTTP field, the token (when the type has one) the
// Token field.
var forgeClientLiterals = map[string]bool{
	"gitlab.API":               true,
	"forgegithub.AdminClient":  true,
	"forgegitlab.AdminClient":  true,
	"forgeforgejo.AdminClient": true,
	"fgithub.AdminClient":      true,
	"fforgejo.AdminClient":     true,
	"forgegithub.AppClient":    true,
}

// forgeEgressExempt names the functions allowed to build a forge client
// outside the chokepoint, each with why no stored credential is involved.
var forgeEgressExempt = map[string]string{
	// The `iterion issue import` CLI entry: the caller's own token for the
	// base the caller names, in the caller's own process.
	"ImportForgeIssues": "CLI import with the caller's own token",
}

// egressCredOf returns the expression X of the first s.forgeEgressClient(X)
// call inside e, or "" when e holds none.
func egressCredOf(e ast.Expr) string {
	found := ""
	ast.Inspect(e, func(n ast.Node) bool {
		if found != "" {
			return false
		}
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "forgeEgressClient" && len(call.Args) == 1 {
			found = types.ExprString(call.Args[0])
			return false
		}
		return true
	})
	return found
}

// TestEveryForgeClientCarryingATokenSendsThroughTheEgressChokepoint reads
// every non-test source of pkg/server: each forge client built with a token
// must take s.forgeEgressClient(cred) as its HTTP client and cred.token as
// its token — the same bound credential on both sides, so a client cannot
// carry one credential's token through another's binding.
func TestEveryForgeClientCarryingATokenSendsThroughTheEgressChokepoint(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read the package dir: %v", err)
	}
	fset := token.NewFileSet()
	seen := 0
	var bad []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		file, perr := parser.ParseFile(fset, e.Name(), nil, 0)
		if perr != nil {
			t.Fatalf("parse %s: %v", e.Name(), perr)
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			_, exempt := forgeEgressExempt[fn.Name.Name]
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				var httpArg, tokenArg ast.Expr
				var what string
				switch x := n.(type) {
				case *ast.CallExpr:
					name := astexpr.Text(x.Fun)
					if !forgeClientConstructors[name] || len(x.Args) != 3 {
						return true
					}
					what, httpArg, tokenArg = name, x.Args[0], x.Args[2]
				case *ast.CompositeLit:
					name := astexpr.Text(x.Type)
					if !forgeClientLiterals[name] {
						return true
					}
					what = name + "{…}"
					for _, el := range x.Elts {
						kv, ok := el.(*ast.KeyValueExpr)
						if !ok {
							continue
						}
						switch astexpr.Text(kv.Key) {
						case "HTTP":
							httpArg = kv.Value
						case "Token":
							tokenArg = kv.Value
						}
					}
				default:
					return true
				}
				seen++
				if exempt {
					return true
				}
				pos := fset.Position(n.Pos())
				where := pos.Filename + ":" + strconv.Itoa(pos.Line) + " (" + fn.Name.Name + ")"
				if httpArg == nil {
					bad = append(bad, where+": "+what+" names no HTTP client")
					return true
				}
				cred := egressCredOf(httpArg)
				if cred == "" {
					bad = append(bad, where+": "+what+" sends through "+types.ExprString(httpArg)+", not s.forgeEgressClient(cred)")
					return true
				}
				if tokenArg != nil && types.ExprString(tokenArg) != cred+".token" {
					bad = append(bad, where+": "+what+" carries token "+types.ExprString(tokenArg)+" through the binding of "+cred+" (want "+cred+".token)")
				}
				return true
			})
		}
	}
	if seen < 15 {
		t.Fatalf("only %d forge client constructions read: the guard is reading nothing", seen)
	}
	if len(bad) > 0 {
		t.Fatalf("forge clients built outside the egress chokepoint (forge_egress.go):\n  %s", strings.Join(bad, "\n  "))
	}
}

// TestOnlyTheChokepointReadsAForgeTokenPlaintext: the bot's forge_token is
// resolved in exactly one place of pkg/server, which binds it.
func TestOnlyTheChokepointReadsAForgeTokenPlaintext(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read the package dir: %v", err)
	}
	fset := token.NewFileSet()
	var sites []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		file, perr := parser.ParseFile(fset, e.Name(), nil, 0)
		if perr != nil {
			t.Fatalf("parse %s: %v", e.Name(), perr)
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				switch astexpr.Text(call.Fun) {
				case "secrets.ResolveGenericWithBindings", "secrets.ResolveGenericWithBindingsReport", "secrets.ResolveGeneric":
					sites = append(sites, e.Name()+":"+fn.Name.Name)
				}
				return true
			})
		}
	}
	if len(sites) != 1 || sites[0] != "forge_egress.go:resolveBotForgeCredential" {
		t.Fatalf("generic-secret resolution sites in pkg/server = %v, want only forge_egress.go:resolveBotForgeCredential (which binds what it reads)", sites)
	}
}
