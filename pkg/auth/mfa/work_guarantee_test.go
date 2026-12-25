package mfa

import (
	"bytes"
	"encoding/json"
	"flag"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// mechanicalWork counts, in a build whose production sources
// TestGateWorkIsLinearInEveryLoop rewrites, every iteration of every loop
// and every call of every function literal of this package: the rewrite
// puts mechanicalTick at the head of each such body. A plain build never
// calls mechanicalTick.
var mechanicalWork atomic.Int64

func mechanicalTick() { mechanicalWork.Add(1) }

var mechanicalBuild = flag.Bool("mfa.mechanical-work", false, "run TestMechanicalWorkIsLinear inside the build TestGateWorkIsLinearInEveryLoop rewrites")

// The gate's work is linear in the account's credentials whatever the code
// that does it looks like. TestOfferSearchWorkIsLinearInCredentials counts
// the visits the code reports and TestEveryCredentialWalkReportsItsVisits
// judges where reports are owed, both by reading the code; a walk spelled
// in a shape neither reads (a generic helper, a write through an alias, a
// closure called later, a consumer of a channel or a sequence) does work
// they cannot see. This test does not read the code to decide: it rewrites
// every production file of the package so that each loop iteration and
// each function-literal call ticks a counter, builds the package's tests
// on those sources (go test -overlay), and runs TestMechanicalWorkIsLinear
// there. Work done inside another package without calling back into this
// one (slices.Index over a list of IDs inside a loop) is not counted: the
// census judges calls that take a credential list.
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
		ast.Inspect(f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.ForStmt:
				tickAtHead(x.Body)
			case *ast.RangeStmt:
				tickAtHead(x.Body)
			case *ast.FuncLit:
				tickAtHead(x.Body)
			}
			return true
		})
		var b bytes.Buffer
		if err := printer.Fprint(&b, fset, f); err != nil {
			return err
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
	if len(replace) < 20 {
		t.Fatalf("the rewrite read %d production files: the sources were not read", len(replace))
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
		t.Fatalf("the gate's work, counted in every loop of the rewritten build, is not linear (go test -overlay: %v):\n%s", err, got)
	}
	if !bytes.Contains(got, []byte("--- PASS: TestMechanicalWorkIsLinear")) {
		t.Fatalf("the rewritten build did not run TestMechanicalWorkIsLinear:\n%s", got)
	}
	t.Logf("%s", got)
}

// tickAtHead puts a mechanicalTick call at the head of body.
func tickAtHead(body *ast.BlockStmt) {
	if body == nil {
		return
	}
	tick := &ast.ExprStmt{X: &ast.CallExpr{Fun: ast.NewIdent("mechanicalTick")}}
	body.List = append([]ast.Stmt{tick}, body.List...)
}

// TestMechanicalWorkIsLinear runs in the build TestGateWorkIsLinearInEveryLoop
// rewrites. Over the worlds of TestOfferSearchWorkIsLinearInCredentials, at
// 1, 8, 32 and 128 copies of each TOTP (and of each link in the mixed
// worlds), an Answerable call ticks at most perEvaluation times per
// evaluation and per credential of the account, and its ticks grow at most
// as the account does (slack 1.5). The counts are deterministic, and each
// bound sits 5% above its size's ratio (mechanicalBounds): a loop over the
// account repeated per credential adds about n ticks per evaluation and
// credential, which every bound refuses; one repeated once per search adds
// about n/evaluations, which crosses the bound of the largest size (about
// 11 ticks at 1,538 credentials and 140 evaluations).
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
	_ = Account{Credentials: []Credential{{ID: "probe", Method: KindTOTP}}}.Enrolled()
	if mechanicalWork.Load() == before {
		t.Fatal("no tick: the sources of this build are not the rewritten ones")
	}
	svc := answerService(t)
	type shape struct {
		p, totps, links int
		perEvaluation   float64
	}
	sizes := func(bounds ...float64) []shape {
		return []shape{{12, 1, 1, bounds[0]}, {12, 8, 1, bounds[1]}, {12, 32, 1, bounds[2]}, {12, 128, 1, bounds[3]}}
	}
	mixed := func(bounds ...float64) []shape {
		return []shape{{7, 1, 7, bounds[0]}, {12, 1, 1, bounds[1]}, {12, 8, 8, bounds[2]}, {12, 32, 32, bounds[3]}, {12, 128, 128, bounds[4]}}
	}
	for _, tc := range []struct {
		name   string
		make   func(t *testing.T, p int) (Request, Binding)
		budget func(int) int
		shapes []shape
	}{
		{"SignIn/team", signInCostWorld, quadraticBudget, sizes(mechanicalBounds["SignIn/team"]...)},
		{"SignIn/account", accountSignInCostWorld, quadraticBudget, sizes(mechanicalBounds["SignIn/account"]...)},
		{"SignIn/team/mixed", signInCostWorld, quadraticBudget, mixed(mechanicalBounds["SignIn/team/mixed"]...)},
		{"SignIn/account/mixed", accountSignInCostWorld, quadraticBudget, mixed(mechanicalBounds["SignIn/account/mixed"]...)},
		{"MeetBinding/team", teamCostWorld, cubicBudget, sizes(mechanicalBounds["MeetBinding/team"]...)},
		{"Category/account", func(t *testing.T, p int) (Request, Binding) { return accountCostWorld(t, p, false) }, cubicBudget, sizes(mechanicalBounds["Category/account"]...)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var work, size []int64
			for _, sh := range tc.shapes {
				r, b := tc.make(t, sh.p)
				r = mixedCopies(r, sh.totps, sh.links)
				n := int64(len(r.Account.Credentials))
				var ids []string
				start := mechanicalWork.Load()
				evals := int64(evaluations(t, tc.budget(sh.p), func() { ids, _ = svc.Answerable(b, r) }))
				w := mechanicalWork.Load() - start
				if len(ids) == 0 {
					t.Fatalf("fixture n=%d: Answerable accepts nothing", n)
				}
				ratio := float64(w) / float64(evals*n)
				t.Logf("n=%d: Answerable %d evaluations, %d ticks, %.2f per evaluation and credential", n, evals, w, ratio)
				if ratio > sh.perEvaluation {
					t.Errorf("n=%d: Answerable ticks %d times in %d evaluations, %.2f per evaluation and credential, beyond %.2f", n, w, evals, ratio, sh.perEvaluation)
				}
				if sh.p == 12 {
					work, size = append(work, w), append(size, n)
				}
			}
			const slack = 1.5
			for i := 1; i < len(work); i++ {
				if float64(work[i]) > slack*float64(size[i])/float64(size[i-1])*float64(work[i-1]) {
					t.Errorf("work grows faster than the account: %d credentials -> %d, %d ticks -> %d", size[i-1], size[i], work[i-1], work[i])
				}
			}
		})
	}
}

// mechanicalBounds are the per-size bounds of TestMechanicalWorkIsLinear:
// 5% above the ratios the rewritten build measures, which are
// deterministic. A change that moves the gate's work moves them; its run
// prints the ratios to set them from.
var mechanicalBounds = map[string][]float64{
	"SignIn/team":          {555.4, 134.3, 82.1, 68.8},
	"SignIn/account":       {371.6, 140.9, 115.3, 108.8},
	"SignIn/team/mixed":    {336.2, 555.4, 127.4, 78.2, 65.8},
	"SignIn/account/mixed": {267.1, 371.6, 134.3, 109.9, 103.7},
	"MeetBinding/team":     {41.7, 11.1, 7.3, 6.4},
	"Category/account":     {42.4, 11.1, 7.2, 6.2},
}
