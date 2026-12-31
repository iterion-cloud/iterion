package mfa

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
)

// mechanicalWork counts, in a build whose production sources
// TestGateWorkIsLinearInEveryLoop rewrites, every entry into a function of
// this package (declared or literal), every iteration of every loop and
// every goto: the rewrite puts mechanicalTick at the head of each function
// and loop body and before each goto. A plain build calls it only from
// TestMechanicalWorkIsLinear's own check.
var mechanicalWork atomic.Int64

func mechanicalTick() { mechanicalWork.Add(1) }

// mechanicalCopied ticks once per element a copy moved.
func mechanicalCopied(n int) int {
	mechanicalWork.Add(int64(n))
	return n
}

// mechanicalAppend appends xs to s, ticking once per element: the
// rewrite routes every append of a spread slice through it.
func mechanicalAppend[S ~[]E, E any](s S, xs ...E) S {
	mechanicalWork.Add(int64(len(xs)))
	return append(s, xs...)
}

var mechanicalBuild = flag.Bool("mfa.mechanical-work", false, "run TestMechanicalWorkIsLinear inside the build TestGateWorkIsLinearInEveryLoop rewrites")

// The gate's work is linear in the account's credentials whatever the code
// that does it looks like. TestOfferSearchWorkIsLinearInCredentials counts
// the visits the code reports and TestEveryCredentialWalkReportsItsVisits
// judges where reports are owed, both by reading the code; a walk spelled
// in a shape neither reads does work they cannot see. This test does not
// read the code to decide. Code of this package can repeat work only
// through a loop, a goto or a function call (recursion, a callback, a
// deferred or concurrent call), so the test rewrites every production file
// to tick a counter at each of them, checks the rewrite, builds the
// package's tests on those sources (go test -overlay) and runs
// TestMechanicalWorkIsLinear there. Work done inside another package
// without calling back into this one is not ticked, and the census only
// judges calls that take a credential list: a loop of the standard library
// over a list derived from the credentials (slices.Index over their IDs
// inside a loop of this package, slices.Sort of their IDs) is outside both,
// whatever its cost. The same sort with a comparison function of this
// package is ticked through its callback. That residual is accepted
// (operator decision, 2026-12-25): it only weighs on accounts above the
// credential cap.
func TestGateWorkIsLinearInEveryLoop(t *testing.T) {
	if *mechanicalBuild {
		t.Skip("the rewritten build runs TestMechanicalWorkIsLinear")
	}
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	fset := token.NewFileSet()
	replace := map[string]string{}
	funcs := 0
	err = fs.WalkDir(packageSources, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.HasSuffix(path, "_test.go") {
			return err
		}
		src, err := packageSources.ReadFile(path)
		if err != nil {
			return err
		}
		f, err := parser.ParseFile(fset, path, src, parser.ParseComments)
		if err != nil {
			return err
		}
		rewritten := tickEveryRepetition(f)
		var b bytes.Buffer
		if err := printer.Fprint(&b, fset, rewritten); err != nil {
			return err
		}
		n, err := untickedFunctions(path, b.Bytes())
		if err != nil {
			return err
		}
		funcs += n.total
		if len(n.missing) > 0 {
			return fmt.Errorf("the rewrite of %s left functions without a tick: %s", path, strings.Join(n.missing, ", "))
		}
		target := filepath.Join(out, path)
		if err := os.WriteFile(target, b.Bytes(), 0o600); err != nil {
			return err
		}
		replace[filepath.Join(dir, path)] = target
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(replace) < 20 || funcs < 300 {
		t.Fatalf("the rewrite read %d production files and %d functions: the sources were not read", len(replace), funcs)
	}
	overlay, err := json.Marshal(map[string]map[string]string{"Replace": replace})
	if err != nil {
		t.Fatal(err)
	}
	ov := filepath.Join(out, "overlay.json")
	if err := os.WriteFile(ov, overlay, 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("go", "test", "-mod=vendor", "-count=1", "-overlay", ov, "-run", "^TestMechanicalWorkIsLinear$", "-v", ".", "-args", "-mfa.mechanical-work")
	cmd.Dir = dir
	cmd.Env = os.Environ()
	got, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("the gate's work, counted at every loop, goto and function entry of the rewritten build, is not linear (go test -overlay: %v):\n%s", err, got)
	}
	if !bytes.Contains(got, []byte("--- PASS: TestMechanicalWorkIsLinear")) {
		t.Fatalf("the rewritten build did not run TestMechanicalWorkIsLinear:\n%s", got)
	}
	t.Logf("%s", got)
}

// tickEveryRepetition puts a mechanicalTick call at the head of every
// function body (declared or literal) and loop body of f, wraps every goto
// in a block that ticks first (a jump out of a block is legal), in a
// statement list or as the statement of a label, and counts the bulk
// builtins: a copy ticks once per element it moved, an append of a spread
// slice once per element appended.
func tickEveryRepetition(f *ast.File) ast.Node {
	tick := func() ast.Stmt { return &ast.ExprStmt{X: &ast.CallExpr{Fun: ast.NewIdent("mechanicalTick")}} }
	atHead := func(body *ast.BlockStmt) {
		if body != nil {
			body.List = append([]ast.Stmt{tick()}, body.List...)
		}
	}
	wrapped := map[*ast.BranchStmt]bool{}
	wrapGoto := func(s ast.Stmt) ast.Stmt {
		if b, ok := s.(*ast.BranchStmt); ok && b.Tok == token.GOTO && !wrapped[b] {
			wrapped[b] = true
			return &ast.BlockStmt{List: []ast.Stmt{tick(), b}}
		}
		return s
	}
	wrapList := func(list []ast.Stmt) {
		for i, s := range list {
			list[i] = wrapGoto(s)
		}
	}
	ast.Inspect(f, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.BlockStmt:
			wrapList(x.List)
		case *ast.CaseClause:
			wrapList(x.Body)
		case *ast.CommClause:
			wrapList(x.Body)
		case *ast.LabeledStmt:
			x.Stmt = wrapGoto(x.Stmt)
		}
		return true
	})
	ast.Inspect(f, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.FuncDecl:
			atHead(x.Body)
		case *ast.FuncLit:
			atHead(x.Body)
		case *ast.ForStmt:
			atHead(x.Body)
		case *ast.RangeStmt:
			atHead(x.Body)
		}
		return true
	})
	counted := map[*ast.CallExpr]bool{}
	ast.Inspect(f, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || counted[call] {
			return true
		}
		id, ok := call.Fun.(*ast.Ident)
		if !ok {
			return true
		}
		switch {
		case id.Name == "copy" && len(call.Args) == 2:
			inner := &ast.CallExpr{Fun: ast.NewIdent("copy"), Args: call.Args}
			counted[inner] = true
			call.Fun, call.Args = ast.NewIdent("mechanicalCopied"), []ast.Expr{inner}
		case id.Name == "append" && call.Ellipsis.IsValid():
			call.Fun = ast.NewIdent("mechanicalAppend")
		}
		return true
	})
	return f
}

type tickCensus struct {
	total   int
	missing []string
}

// untickedFunctions parses a rewritten file and lists its declared
// functions whose body does not start with mechanicalTick: the rewrite is
// judged on its output, not on its own account of what it did.
func untickedFunctions(path string, src []byte) (tickCensus, error) {
	f, err := parser.ParseFile(token.NewFileSet(), path, src, 0)
	if err != nil {
		return tickCensus{}, fmt.Errorf("the rewrite of %s does not parse: %w", path, err)
	}
	var c tickCensus
	for _, d := range f.Decls {
		fd, ok := d.(*ast.FuncDecl)
		if !ok || fd.Body == nil {
			continue
		}
		c.total++
		ticked := false
		if len(fd.Body.List) > 0 {
			if es, ok := fd.Body.List[0].(*ast.ExprStmt); ok {
				if call, ok := es.X.(*ast.CallExpr); ok {
					if id, ok := call.Fun.(*ast.Ident); ok && id.Name == "mechanicalTick" {
						ticked = true
					}
				}
			}
		}
		if !ticked {
			c.missing = append(c.missing, funcName(fd))
		}
	}
	return c, nil
}

// TestMechanicalWorkIsLinear runs in the build TestGateWorkIsLinearInEveryLoop
// rewrites. Over the worlds of TestOfferSearchWorkIsLinearInCredentials, at
// 8, 32 and 128 copies of each TOTP (and of each link in the mixed worlds),
// it measures an Answerable call's ticks and judges their slope: what one
// more credential costs between 8 and 32 copies, and between 32 and 128.
// Linear work keeps the slope (a constant added per evaluation or per
// credential moves both slopes alike); work that grows faster than the
// account raises the second slope, which stays within tickSlopeGrowth of
// the first. The search's evaluations depend on the account's distinct
// profiles, not on copies, so the three sizes must run the same number of
// evaluations: a count that grows with the account multiplies the work
// each evaluation does, and a change that adds evaluations at the larger
// sizes only, even a linear one, updates this test. The ticks are
// deterministic. The slope bound is a bounded-cost check, not an
// asymptotic proof: a quadratic with a small enough coefficient (one
// comparison of every credential per few dozen credentials) stays within
// it at these sizes. Allocated bytes are logged and not judged: the
// counter is the process's, so another goroutine's allocations would move
// it.
func TestMechanicalWorkIsLinear(t *testing.T) {
	if !*mechanicalBuild {
		t.Skip("runs inside the build TestGateWorkIsLinearInEveryLoop rewrites")
	}
	before := mechanicalWork.Load()
	mechanicalTick()
	if got := mechanicalWork.Load() - before; got != 1 {
		t.Fatalf("mechanicalTick moved the counter by %d, want 1", got)
	}
	before = mechanicalWork.Load()
	if mechanicalCopied(copy(make([]int, 3), []int{1, 2, 3})) != 3 || len(mechanicalAppend([]int{0}, 1, 2)) != 3 || mechanicalWork.Load()-before != 5 {
		t.Fatalf("the bulk counters moved the counter by %d, want 5", mechanicalWork.Load()-before)
	}
	before = mechanicalWork.Load()
	_ = Account{Credentials: []Credential{{ID: "probe", Method: KindTOTP}}}.Enrolled()
	if mechanicalWork.Load() == before {
		t.Fatal("no tick: the sources of this build are not the rewritten ones")
	}
	svc := answerService(t)
	for _, tc := range []struct {
		name   string
		make   func(t *testing.T, p int) (Request, Binding)
		budget func(int) int
		links  bool
	}{
		{"SignIn/team", signInCostWorld, quadraticBudget, false},
		{"SignIn/account", accountSignInCostWorld, quadraticBudget, false},
		{"SignIn/team/mixed", signInCostWorld, quadraticBudget, true},
		{"SignIn/account/mixed", accountSignInCostWorld, quadraticBudget, true},
		{"MeetBinding/team", teamCostWorld, cubicBudget, false},
		{"Category/account", func(t *testing.T, p int) (Request, Binding) { return accountCostWorld(t, p, false) }, cubicBudget, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var size, ticks, alloc []float64
			var evalCounts []int
			for _, k := range []int{8, 32, 128} {
				r, b := tc.make(t, 12)
				kl := 1
				if tc.links {
					kl = k
				}
				r = mixedCopies(r, k, kl)
				n := len(r.Account.Credentials)
				var ids []string
				var m0, m1 runtime.MemStats
				runtime.ReadMemStats(&m0)
				start := mechanicalWork.Load()
				evals := evaluations(t, tc.budget(12), func() { ids, _ = svc.Answerable(b, r) })
				w := mechanicalWork.Load() - start
				runtime.ReadMemStats(&m1)
				if len(ids) == 0 {
					t.Fatalf("fixture n=%d: Answerable accepts nothing", n)
				}
				bytesAllocated := m1.TotalAlloc - m0.TotalAlloc
				t.Logf("n=%d: Answerable %d evaluations, %d ticks, %d bytes allocated", n, evals, w, bytesAllocated)
				if perCredential := float64(w) / float64(evals*n); perCredential < 2 {
					t.Fatalf("n=%d: %.2f ticks per evaluation and credential: the rewritten build barely ticks", n, perCredential)
				}
				size = append(size, float64(n))
				ticks = append(ticks, float64(w))
				alloc = append(alloc, float64(bytesAllocated))
				evalCounts = append(evalCounts, evals)
			}
			if evalCounts[0] != evalCounts[1] || evalCounts[1] != evalCounts[2] {
				t.Errorf("the search runs %v evaluations at %.0f, %.0f and %.0f credentials: copies of the same profiles must not change the evaluation count", evalCounts, size[0], size[1], size[2])
			}
			slope := func(v []float64) (first, second float64) {
				return (v[1] - v[0]) / (size[1] - size[0]), (v[2] - v[1]) / (size[2] - size[1])
			}
			first, second := slope(ticks)
			t.Logf("ticks: %.1f per credential from %.0f to %.0f credentials, %.1f from %.0f to %.0f (%.3f)", first, size[0], size[1], second, size[1], size[2], second/first)
			if first <= 0 || second > tickSlopeGrowth*first {
				t.Errorf("ticks grow faster than the account: %.1f per credential from %.0f to %.0f credentials, then %.1f from %.0f to %.0f (more than %.2f times)", first, size[0], size[1], second, size[1], size[2], tickSlopeGrowth)
			}
			af, as := slope(alloc)
			t.Logf("allocated bytes (not judged): %.0f per credential, then %.0f (%.3f)", af, as, as/af)
		})
	}
}

// tickSlopeGrowth bounds how much the second slope of ticks may exceed the
// first. The measured ratios are 1.000 to 1.013 (deterministic); a loop
// over the account repeated once per search raises the ratio by about 7%
// in the sign-in worlds (140 evaluations) and by about 36% in the others.
const tickSlopeGrowth = 1.04
