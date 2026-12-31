package fortestcallers

import (
	"go/ast"
	"go/parser"
	"go/token"
	"sort"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/sweepwalk"
)

// isTestSeam reports whether a function name marks a test seam.
func isTestSeam(name string) bool {
	return strings.HasSuffix(name, "ForTest") || strings.HasSuffix(name, "ForTests")
}

// calledName answers the name a call expression calls: the bare identifier
// or the selector's last element (pkg.F, recv.M).
func calledName(call *ast.CallExpr) string {
	switch fn := call.Fun.(type) {
	case *ast.Ident:
		return fn.Name
	case *ast.SelectorExpr:
		return fn.Sel.Name
	}
	return ""
}

// seamCallsOutsideSeams lists the calls to a test seam in src that sit
// outside the body of a test seam, as "file:line name". A file of a
// test-support package (its name ends in "test") lists none.
func seamCallsOutsideSeams(t *testing.T, fset *token.FileSet, rel string, src any) []string {
	t.Helper()
	f, err := parser.ParseFile(fset, rel, src, parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("parse %s: %v", rel, err)
	}
	if strings.HasSuffix(f.Name.Name, "test") {
		// A test-support package (internal/hometest, internal/gittest, ...)
		// is imported by tests only: its files are test code under another
		// suffix.
		return nil
	}
	var found []string
	visit := func(n ast.Node) {
		ast.Inspect(n, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			if name := calledName(call); isTestSeam(name) {
				found = append(found, fset.Position(call.Pos()).String()+" "+name)
			}
			return true
		})
	}
	for _, decl := range f.Decls {
		if fd, ok := decl.(*ast.FuncDecl); ok && isTestSeam(fd.Name.Name) {
			// A seam may compose other seams: it is reached from tests only.
			continue
		}
		visit(decl)
	}
	return found
}

// TestNoProductionCodeCallsATestSeam refuses a call to a ...ForTest(s)
// function from a non-test .go file of the module, outside another seam's
// own body.
func TestNoProductionCodeCallsATestSeam(t *testing.T) {
	root := sweepwalk.ModuleRoot(t)
	fset := token.NewFileSet()
	var offenders []string
	files := 0
	sweepwalk.GoFiles(t, root, func(rel, path string) {
		if strings.HasSuffix(rel, "_test.go") {
			return
		}
		files++
		offenders = append(offenders, seamCallsOutsideSeams(t, fset, path, nil)...)
	})
	// The module held thousands of non-test files when this guard landed; a
	// walk that reads a handful judged nothing.
	if files < 1000 {
		t.Fatalf("the sweep read %d non-test Go files, want at least 1000: the walk did not reach the module", files)
	}
	sort.Strings(offenders)
	for _, o := range offenders {
		t.Errorf("production code calls a test seam: %s — call it from a _test.go file or another ...ForTest seam", o)
	}
}

// The predicate itself, on sources that hold each shape once.
func TestTheSeamCallPredicate(t *testing.T) {
	for _, tc := range []struct {
		name, src string
		want      int
	}{
		{"a production call to a method seam", "package p\nfunc f(s S) { s.OpenSessionForTest(nil, \"u\") }\n", 1},
		{"a production call to a package seam", "package p\nfunc f() { q.ResetForTests() }\n", 1},
		{"a production call to a bare seam", "package p\nfunc f() { ResetForTest() }\n", 1},
		{"a seam composing another seam", "package p\nfunc UseForTest() { ResetForTest() }\n", 0},
		{"a call to an ordinary function", "package p\nfunc f() { Open() }\n", 0},
		{"a test-support package", "package hometest\nfunc f() { q.ReleaseForTests() }\n", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := seamCallsOutsideSeams(t, token.NewFileSet(), "p.go", tc.src)
			if len(got) != tc.want {
				t.Errorf("found %v, want %d", got, tc.want)
			}
		})
	}
}
