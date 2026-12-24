package mfa

import (
	"embed"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"strings"
	"testing"
)

// packageSources are this package's files, read through the build (an
// overlay replaces them as it replaces the compiled ones).
//
//go:embed *.go
var packageSources embed.FS

// countsItsOwnVisits names the functions whose walk over an account's
// credentials reports its visits otherwise than by a visited call before
// it: Account.find visits the credentials up to the one it finds, or the
// whole account when none matches.
var countsItsOwnVisits = map[string]string{
	"Account.find": "visits i+1 on a hit, the account on a miss",
}

// Every walk of this package over an account's credentials (a range over
// a Credentials list, or a slices function given one) reports its visits
// to the hook the linearity tests read (visited): a visited call earlier
// in the walk's block, since the last walk there, or, for a slices
// function, a predicate that calls visited first. A walk the hook does not
// see is work TestOfferSearchWorkIsLinearInCredentials and
// TestPolicyResolutionWorkIsLinearInLinks cannot measure.
func TestEveryCredentialWalkReportsItsVisits(t *testing.T) {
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
		if err != nil {
			return err
		}
		files = append(files, f)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	methods := map[string]*ast.FuncDecl{}
	for _, f := range files {
		for _, d := range f.Decls {
			if fn, ok := d.(*ast.FuncDecl); ok && fn.Recv != nil && fn.Body != nil {
				methods[fn.Name.Name] = fn
			}
		}
	}
	walks, unreported := 0, 0
	for _, f := range files {
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			name := funcName(fn)
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				var list []ast.Stmt
				switch b := n.(type) {
				case *ast.BlockStmt:
					list = b.List
				case *ast.CaseClause:
					list = b.Body
				case *ast.CommClause:
					list = b.Body
				default:
					return true
				}
				licensed := false
				for _, s := range list {
					if isVisitedCall(s) {
						licensed = true
						continue
					}
					for _, w := range directWalks(s) {
						walks++
						switch {
						case licensed:
						case w.predicate != nil && reportsFirst(w.predicate, methods):
						case countsItsOwnVisits[name] != "":
						default:
							unreported++
							t.Errorf("%s: %s walks %s without reporting its visits", fset.Position(w.at), name, w.what)
						}
					}
					if len(directWalks(s)) > 0 {
						licensed = false
					}
				}
				return true
			})
		}
	}
	if walks < 10 {
		t.Fatalf("the census found %d walks: the sources were not read", walks)
	}
	t.Logf("%d credential walks, %d unreported", walks, unreported)
}

func funcName(fn *ast.FuncDecl) string {
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return fn.Name.Name
	}
	typ := fn.Recv.List[0].Type
	if star, ok := typ.(*ast.StarExpr); ok {
		typ = star.X
	}
	if id, ok := typ.(*ast.Ident); ok {
		return id.Name + "." + fn.Name.Name
	}
	return fn.Name.Name
}

func isVisitedCall(s ast.Stmt) bool {
	e, ok := s.(*ast.ExprStmt)
	if !ok {
		return false
	}
	c, ok := e.X.(*ast.CallExpr)
	if !ok {
		return false
	}
	id, ok := c.Fun.(*ast.Ident)
	return ok && id.Name == "visited"
}

// credentialList reports a Credentials field, or a slices.Clone of one.
func credentialList(e ast.Expr) bool {
	e = ast.Unparen(e)
	if c, ok := e.(*ast.CallExpr); ok && isSlicesCall(c, "Clone") && len(c.Args) == 1 {
		return credentialList(c.Args[0])
	}
	s, ok := e.(*ast.SelectorExpr)
	return ok && s.Sel.Name == "Credentials"
}

func isSlicesCall(c *ast.CallExpr, name string) bool {
	sel, ok := c.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	return ok && pkg.Name == "slices" && (name == "" || sel.Sel.Name == name)
}

type walk struct {
	at        token.Pos
	what      string
	predicate ast.Expr
}

// directWalks lists the walks statement s makes itself, outside the
// blocks and function literals it holds (their statements are judged in
// their own block).
func directWalks(s ast.Stmt) []walk {
	var out []walk
	ast.Inspect(s, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.BlockStmt, *ast.FuncLit:
			return false
		case *ast.RangeStmt:
			if credentialList(x.X) {
				out = append(out, walk{at: x.For, what: "a range over the credentials"})
			}
			ast.Inspect(x.X, func(m ast.Node) bool { return collectCalls(m, &out) })
			return false
		case *ast.CallExpr:
			return collectCalls(x, &out)
		}
		return true
	})
	return out
}

func collectCalls(n ast.Node, out *[]walk) bool {
	switch x := n.(type) {
	case *ast.FuncLit:
		return false
	case *ast.CallExpr:
		if isSlicesCall(x, "") && len(x.Args) > 0 && credentialList(x.Args[0]) {
			w := walk{at: x.Pos(), what: "slices." + x.Fun.(*ast.SelectorExpr).Sel.Name + " over the credentials"}
			if len(x.Args) > 1 {
				w.predicate = x.Args[len(x.Args)-1]
			}
			*out = append(*out, w)
			// The list it walks is one walk with it.
			for _, a := range x.Args[1:] {
				ast.Inspect(a, func(m ast.Node) bool { return collectCalls(m, out) })
			}
			return false
		}
	}
	return true
}

// reportsFirst reports a predicate whose first statement is a visited
// call: a function literal, or a method value of this package.
func reportsFirst(e ast.Expr, methods map[string]*ast.FuncDecl) bool {
	var body *ast.BlockStmt
	switch p := ast.Unparen(e).(type) {
	case *ast.FuncLit:
		body = p.Body
	case *ast.SelectorExpr:
		if m, ok := methods[p.Sel.Name]; ok {
			body = m.Body
		}
	}
	return body != nil && len(body.List) > 0 && isVisitedCall(body.List[0])
}
