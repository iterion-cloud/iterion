package mfa

import (
	"bytes"
	"embed"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/printer"
	"go/token"
	"go/types"
	"io/fs"
	"strings"
	"testing"
)

// packageSources are this package's files, read through the build (an
// overlay replaces them, or adds one, as it does the compiled ones).
//
//go:embed *.go
var packageSources embed.FS

// countsItsOwnVisits names the functions whose walk over an account's
// credentials reports its visits otherwise than by a visited call before
// it: Account.find visits the credentials up to the one it finds, or the
// whole account when none matches, at most the account's size per call.
var countsItsOwnVisits = map[string]string{
	"Account.find": "visits i+1 on a hit, the account on a miss",
}

// Every walk of this package over a list of credentials reports its visits
// to the hook the linearity tests read (visited). The census type-checks
// the package's sources and judges each expression by its type, whatever
// its spelling (a field, an alias, a parameter, a slice expression): a
// walk is a range over a []Credential, a for loop bounded by its len, or a
// call that takes one of a function declared outside the package (slices,
// sort, a vendored helper) or of a function value (a variable, a parameter
// or a field holding a function), whose body the census cannot read. A
// walk is reported by visited(len(<the list it walks>)) earlier in its
// block, since the block's previous walk and with no assignment to that
// list (or to the value it is read from) in between, or, for a call given
// a predicate, by a predicate whose first statement is a visited call,
// resolved through the type information (a method value names its own
// type's method). A helper of the package that takes the list is judged at
// its own walks. A walk the hook does not see is work
// TestOfferSearchWorkIsLinearInCredentials and
// TestPolicyResolutionWorkIsLinearInLinks cannot measure; a walk reported
// with too few visits is work they undercount. The census fails when it
// cannot type-check the standard library: an untyped expression is no
// walk, so a partial type check would judge fewer walks.
func TestEveryCredentialWalkReportsItsVisits(t *testing.T) {
	c := typeCheckPackage(t)
	walks, unreported := 0, 0
	for _, f := range c.files {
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
				licence := map[string]bool{}
				for _, s := range list {
					if arg, ok := c.visitedCall(s); ok {
						licence[arg] = true
						continue
					}
					ws := c.directWalks(s)
					for _, w := range ws {
						walks++
						switch {
						case licence[w.list]:
						case w.predicate != nil && c.reportsFirst(w.predicate):
						case countsItsOwnVisits[name] != "":
						default:
							unreported++
							t.Errorf("%s: %s walks %s without visited(len(%s)) before it", c.fset.Position(w.at), name, w.what, w.list)
						}
					}
					if len(ws) > 0 {
						licence = map[string]bool{}
					}
					for _, target := range c.assigned(s) {
						for l := range licence {
							if l == target || strings.HasPrefix(l, target+".") || strings.HasPrefix(l, target+"[") {
								delete(licence, l)
							}
						}
					}
				}
				return true
			})
		}
	}
	if walks < 30 {
		t.Fatalf("the census found %d walks: the sources were not read", walks)
	}
	t.Logf("%d credential walks, %d unreported", walks, unreported)
}

// census is the package's sources, type-checked.
type census struct {
	fset  *token.FileSet
	files []*ast.File
	info  *types.Info
	pkg   *types.Package
	decls map[types.Object]*ast.FuncDecl
	cred  types.Type
}

// typeCheckPackage parses the embedded sources, test files aside, and
// type-checks them: the standard library from its source, every other
// import as an empty package. An expression of this package's types keeps
// its type; one that reads another module's API is left untyped, and its
// errors are not the census's concern.
func typeCheckPackage(t *testing.T) *census {
	t.Helper()
	c := &census{fset: token.NewFileSet(), decls: map[types.Object]*ast.FuncDecl{}}
	err := fs.WalkDir(packageSources, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.HasSuffix(path, "_test.go") {
			return err
		}
		src, err := packageSources.ReadFile(path)
		if err != nil {
			return err
		}
		f, err := parser.ParseFile(c.fset, path, src, 0)
		if err != nil {
			return err
		}
		c.files = append(c.files, f)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	c.info = &types.Info{Types: map[ast.Expr]types.TypeAndValue{}, Defs: map[*ast.Ident]types.Object{}, Uses: map[*ast.Ident]types.Object{}, Selections: map[*ast.SelectorExpr]*types.Selection{}}
	imports := &stdOrEmpty{std: importer.ForCompiler(c.fset, "source", nil), empty: map[string]*types.Package{}}
	conf := types.Config{Importer: imports, Error: func(error) {}}
	c.pkg, _ = conf.Check("github.com/iterion-cloud/iterion/pkg/auth/mfa", c.fset, c.files, c.info)
	if len(imports.failed) > 0 {
		t.Fatalf("the census cannot type-check the standard library, so it would judge fewer walks: %s", strings.Join(imports.failed, "; "))
	}
	credential := c.pkg.Scope().Lookup("Credential")
	if credential == nil {
		t.Fatal("the type check did not declare Credential")
	}
	c.cred = credential.Type()
	for _, f := range c.files {
		for _, d := range f.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok && fd.Body != nil {
				c.decls[c.info.Defs[fd.Name]] = fd
			}
		}
	}
	return c
}

// stdOrEmpty imports the standard library from source and any other
// package as an empty one, and records each standard-library import that
// fails.
type stdOrEmpty struct {
	std    types.Importer
	empty  map[string]*types.Package
	failed []string
}

func (i *stdOrEmpty) Import(path string) (*types.Package, error) {
	if first, _, _ := strings.Cut(path, "/"); !strings.Contains(first, ".") {
		p, err := i.std.Import(path)
		if err != nil {
			i.failed = append(i.failed, path+": "+err.Error())
		}
		return p, err
	}
	if p, ok := i.empty[path]; ok {
		return p, nil
	}
	p := types.NewPackage(path, path[strings.LastIndex(path, "/")+1:])
	p.MarkComplete()
	i.empty[path] = p
	return p, nil
}

// credentials reports a list of credentials: a slice, an array or a map
// of Credential.
func (c *census) credentials(e ast.Expr) bool {
	tv, ok := c.info.Types[e]
	if !ok || tv.Type == nil {
		return false
	}
	switch u := tv.Type.Underlying().(type) {
	case *types.Slice:
		return types.Identical(u.Elem(), c.cred)
	case *types.Array:
		return types.Identical(u.Elem(), c.cred)
	case *types.Map:
		return types.Identical(u.Elem(), c.cred)
	}
	return false
}

func (c *census) print(n ast.Node) string {
	var b bytes.Buffer
	printer.Fprint(&b, c.fset, n)
	return b.String()
}

// list names the list e walks: e itself, through parentheses, slice
// expressions and slices.Clone.
func (c *census) list(e ast.Expr) string {
	e = ast.Unparen(e)
	if call, ok := e.(*ast.CallExpr); ok && len(call.Args) == 1 {
		if f, ok := c.callee(call).(*types.Func); ok && f.Pkg() != nil && f.Pkg().Path() == "slices" && f.Name() == "Clone" {
			return c.list(call.Args[0])
		}
	}
	if s, ok := e.(*ast.SliceExpr); ok {
		return c.list(s.X)
	}
	return c.print(e)
}

func (c *census) callee(call *ast.CallExpr) types.Object {
	fun := ast.Unparen(call.Fun)
	switch x := fun.(type) {
	case *ast.IndexExpr:
		fun = x.X
	case *ast.IndexListExpr:
		fun = x.X
	}
	switch x := fun.(type) {
	case *ast.Ident:
		return c.info.Uses[x]
	case *ast.SelectorExpr:
		if sel, ok := c.info.Selections[x]; ok {
			return sel.Obj()
		}
		return c.info.Uses[x.Sel]
	}
	return nil
}

// visitedCall reports a visited(...) statement and the list its len names
// ("<n>" for any other argument).
func (c *census) visitedCall(s ast.Stmt) (string, bool) {
	es, ok := s.(*ast.ExprStmt)
	if !ok {
		return "", false
	}
	call, ok := es.X.(*ast.CallExpr)
	if !ok || len(call.Args) != 1 {
		return "", false
	}
	if f, ok := c.callee(call).(*types.Func); !ok || f.Pkg() != c.pkg || f.Name() != "visited" {
		return "", false
	}
	if l, ok := call.Args[0].(*ast.CallExpr); ok && len(l.Args) == 1 {
		if b, ok := c.callee(l).(*types.Builtin); ok && b.Name() == "len" {
			return c.list(l.Args[0]), true
		}
	}
	return "<" + c.print(call.Args[0]) + ">", true
}

// reportsFirst reports a predicate whose first statement is a visited
// call: a function literal, or a function or method of this package.
func (c *census) reportsFirst(e ast.Expr) bool {
	var body *ast.BlockStmt
	switch x := ast.Unparen(e).(type) {
	case *ast.FuncLit:
		body = x.Body
	case *ast.SelectorExpr:
		obj := c.info.Uses[x.Sel]
		if sel, ok := c.info.Selections[x]; ok {
			obj = sel.Obj()
		}
		if fd := c.decls[obj]; fd != nil {
			body = fd.Body
		}
	case *ast.Ident:
		if fd := c.decls[c.info.Uses[x]]; fd != nil {
			body = fd.Body
		}
	}
	if body == nil || len(body.List) == 0 {
		return false
	}
	_, ok := c.visitedCall(body.List[0])
	return ok
}

type walk struct {
	at        token.Pos
	what      string
	list      string
	predicate ast.Expr
}

// directWalks lists the walks statement s makes itself, outside the
// blocks, clause bodies and function literals it holds (their statements
// are judged in their own list): a case clause makes the walks of its
// expressions, a communication clause those of its communication.
func (c *census) directWalks(s ast.Stmt) []walk {
	var roots []ast.Node
	switch x := s.(type) {
	case *ast.CaseClause:
		for _, e := range x.List {
			roots = append(roots, e)
		}
	case *ast.CommClause:
		if x.Comm != nil {
			roots = append(roots, x.Comm)
		}
	default:
		roots = append(roots, s)
	}
	var out []walk
	for _, root := range roots {
		ast.Inspect(root, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.BlockStmt, *ast.FuncLit, *ast.CaseClause, *ast.CommClause:
				return n == root
			case *ast.RangeStmt:
				if c.credentials(x.X) {
					out = append(out, walk{at: x.For, what: "a range over " + c.print(x.X), list: c.list(x.X)})
				}
			case *ast.ForStmt:
				if x.Cond != nil {
					ast.Inspect(x.Cond, func(m ast.Node) bool {
						if call, ok := m.(*ast.CallExpr); ok && len(call.Args) == 1 && c.credentials(call.Args[0]) {
							if b, ok := c.callee(call).(*types.Builtin); ok && b.Name() == "len" {
								out = append(out, walk{at: x.For, what: "a loop to " + c.print(call), list: c.list(call.Args[0])})
							}
						}
						return true
					})
				}
			case *ast.CallExpr:
				if c.outside(x) {
					for i, a := range x.Args {
						if !c.credentials(a) {
							continue
						}
						w := walk{at: x.Pos(), what: c.print(x.Fun) + " over " + c.print(a), list: c.list(a)}
						if i == 0 && len(x.Args) > 1 {
							w.predicate = x.Args[len(x.Args)-1]
						}
						out = append(out, w)
						break
					}
				}
			}
			return true
		})
	}
	return out
}

// assigned lists the expressions statement s assigns, anywhere inside it
// (a nested block or function literal included): the left side of an
// assignment, an increment or decrement, a range's key and value.
func (c *census) assigned(s ast.Stmt) []string {
	var out []string
	ast.Inspect(s, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.AssignStmt:
			for _, l := range x.Lhs {
				out = append(out, c.print(ast.Unparen(l)))
			}
		case *ast.IncDecStmt:
			out = append(out, c.print(ast.Unparen(x.X)))
		case *ast.RangeStmt:
			for _, l := range []ast.Expr{x.Key, x.Value} {
				if l != nil {
					out = append(out, c.print(ast.Unparen(l)))
				}
			}
		}
		return true
	})
	return out
}

// outside reports a call of a function declared outside this package, of
// a function value (its body is not a declaration the census reads), or
// of one the type check cannot resolve (another module's API); builtins,
// conversions and this package's functions are not.
func (c *census) outside(call *ast.CallExpr) bool {
	if tv, ok := c.info.Types[call.Fun]; ok && tv.IsType() {
		return false
	}
	switch obj := c.callee(call).(type) {
	case *types.Builtin:
		return false
	case *types.Func:
		return obj.Pkg() != c.pkg
	case *types.Var:
		return true
	case nil:
		_, local := ast.Unparen(call.Fun).(*ast.FuncLit)
		return !local
	}
	return false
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
