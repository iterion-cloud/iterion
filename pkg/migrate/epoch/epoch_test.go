package epoch_test

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/migrate/epoch"
	"github.com/iterion-cloud/iterion/pkg/store"
)

const module = "github.com/iterion-cloud/iterion/"

// productionFiles parses every non-test Go file of the module's cmd/,
// pkg/ and internal/ trees, by slash path from the repository root.
func productionFiles(t *testing.T) map[string]*ast.File {
	t.Helper()
	root := filepath.Join("..", "..", "..")
	fset := token.NewFileSet()
	out := map[string]*ast.File{}
	for _, top := range []string{"cmd", "pkg", "internal"} {
		err := filepath.WalkDir(filepath.Join(root, top), func(p string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if n := d.Name(); n == "testdata" || n == "node_modules" || strings.HasPrefix(n, ".") {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
				return nil
			}
			f, err := parser.ParseFile(fset, p, nil, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(root, p)
			if err != nil {
				return err
			}
			out[filepath.ToSlash(rel)] = f
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", top, err)
		}
	}
	if len(out) < 100 {
		t.Fatalf("parsed %d production files: the walk is blind", len(out))
	}
	return out
}

func importers(files map[string]*ast.File, match func(path string) bool) []string {
	var out []string
	for name, f := range files {
		for _, imp := range f.Imports {
			if p, err := strconv.Unquote(imp.Path.Value); err == nil && match(p) {
				out = append(out, name)
				break
			}
		}
	}
	slices.Sort(out)
	return out
}

// Appending a step leaves a v7.x deployment dormant: nothing runs an epoch
// step but `iterion migrate epoch`. A step package is imported by the
// epoch list alone, the epoch list by the command, the boot floor and
// `iterion contracts` (which lists them) alone, and the one runner built
// over it is the command's — the floor reads the ledger and runs no step.
func TestOnlyTheOperatorsCommandRunsTheEpochSteps(t *testing.T) {
	files := productionFiles(t)
	if got := importers(files, func(p string) bool { return strings.HasPrefix(p, module+"pkg/migrate/steps/") }); !slices.Equal(got, []string{"pkg/migrate/epoch/epoch.go"}) {
		t.Fatalf("a step package is imported by %v, want the epoch list alone", got)
	}
	if got := importers(files, func(p string) bool { return p == module+"pkg/migrate/epoch" }); !slices.Equal(got, []string{"cmd/iterion/contracts.go", "cmd/iterion/migrate_epoch.go", "cmd/iterion/migrate_floor.go"}) {
		t.Fatalf("the epoch is imported by %v, want the command, the boot floor and `iterion contracts` (which lists the steps and runs none) alone", got)
	}
	var runners []string
	for name, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			lit, ok := n.(*ast.CompositeLit)
			if !ok {
				return true
			}
			if sel, ok := lit.Type.(*ast.SelectorExpr); ok && sel.Sel.Name == "Runner" {
				if id, ok := sel.X.(*ast.Ident); ok && id.Name == "migrate" {
					runners = append(runners, name)
				}
			}
			return true
		})
	}
	slices.Sort(runners)
	if want := []string{"cmd/iterion/migrate_epoch.go", "pkg/migrate/migratetest/backend.go"}; !slices.Equal(runners, want) {
		t.Fatalf("a migrate.Runner is built in %v, want the command and the test support alone", runners)
	}
}

// The epoch's steps apply to the store that holds their records: on a
// filesystem store a census, an apply and a verify of the epoch read and
// record nothing, the ledger file included, and the verify is done.
func TestTheEpochOnAFilesystemStoreRecordsNothing(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	h, err := migrate.OpenFS(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	reg, err := epoch.Registry()
	if err != nil {
		t.Fatal(err)
	}
	l := migrate.NewFSLedger(root)
	r := &migrate.Runner{Registry: reg, Ledger: l, Handles: h, Capabilities: epoch.Capabilities(), Actor: "test"}
	for op, run := range map[string]func() ([]migrate.Report, error){
		"census": func() ([]migrate.Report, error) { return r.Census(ctx, nil) },
		"apply":  func() ([]migrate.Report, error) { return r.Apply(ctx, nil, migrate.ApplyOptions{}) },
		"verify": func() ([]migrate.Report, error) { return r.Verify(ctx, nil) },
	} {
		reps, err := run()
		if err != nil {
			t.Fatalf("%s on a filesystem store: %v", op, err)
		}
		defaults, err := reg.Select(nil)
		if err != nil || len(reps) != len(defaults) {
			t.Fatalf("%s reported %d steps, want %d (%v)", op, len(reps), len(defaults), err)
		}
		for _, rep := range reps {
			if rep.Outcome != migrate.OutcomeNotApplicable || len(rep.Notes) != 1 {
				t.Fatalf("%s: %s reported %+v, want not applicable with its reason", op, rep.StepID, rep)
			}
		}
		if _, err := os.Stat(l.Path()); !os.IsNotExist(err) {
			t.Fatalf("%s on a filesystem store wrote the ledger (stat: %v)", op, err)
		}
	}
}

// StepIDs, which the sealing step is told to know the epoch by, is the
// ids of the registered steps, in order: a step appended without it would
// read, to the sealing step's refusal, as a step this binary does not know.
func TestStepIDsAreTheRegisteredSteps(t *testing.T) {
	reg, err := epoch.Registry()
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, s := range reg.Steps() {
		ids = append(ids, s.ID())
	}
	if !slices.Equal(ids, epoch.StepIDs()) {
		t.Fatalf("epoch.StepIDs() = %v, the registry holds %v", epoch.StepIDs(), ids)
	}
}

func TestRecordsRequiresExplicitSelectionAndAFleet(t *testing.T) {
	reg, err := epoch.Registry()
	if err != nil {
		t.Fatal(err)
	}
	got, err := reg.Select([]string{"mfa-records-armed"})
	if err != nil || len(got) != 1 {
		t.Fatalf("explicit selection %v: %v", got, err)
	}
	req := got[0].Requirements()
	if !req.ExplicitOnly || !req.FleetGuard || !req.StableCohort || !slices.Equal(req.Capabilities, []string{"mfa-records-v1"}) || !slices.Contains(epoch.CapabilityNames(), "mfa-records-v1") {
		t.Errorf("wrong records contract: %+v", req)
	}
	all, err := reg.Select(nil)
	if err != nil || len(all) == 0 {
		t.Fatal("empty default epoch")
	}
	for _, step := range all {
		if step.ID() == epoch.RecordsStepID {
			t.Error("implicit selection included the records step")
		}
	}
}

// exact-births, the flip, is registered in the iterion_exact qualification
// build alone (store.ExactQualificationBuild), last and explicit-only: no
// unnamed run takes it, and the sealing step knows it by StepIDs. A release
// build neither registers nor lists it.
func TestExactBirthsIsRegisteredLastAndExplicitOnlyInTheQualificationBuildAlone(t *testing.T) {
	reg, err := epoch.Registry()
	if err != nil {
		t.Fatal(err)
	}
	s, registered := reg.Lookup("exact-births")
	if !store.ExactQualificationBuild() {
		if registered || slices.Contains(epoch.StepIDs(), "exact-births") {
			t.Fatal("a release build registers exact-births: its census would freeze the births of a v7 store")
		}
		return
	}
	steps := reg.Steps()
	if !registered || steps[len(steps)-1].ID() != "exact-births" || epoch.StepIDs()[len(epoch.StepIDs())-1] != "exact-births" {
		t.Fatalf("the qualification build registers %v, want exact-births last", epoch.StepIDs())
	}
	req := s.Requirements()
	if !req.ExplicitOnly || !req.FleetEmpty || !slices.Equal(req.Capabilities, []string{store.ExactBirthsToken}) {
		t.Fatalf("exact-births requires %+v, want explicit-only, an empty fleet and the token", req)
	}
	defaults, err := reg.Select(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range defaults {
		if d.ID() == "exact-births" {
			t.Fatal("an unnamed run selects exact-births")
		}
	}
}

// The floor of this binary refuses a store where exact-births is applied
// under the token: a release build does not know the step, the
// qualification build knows it and mints no token. Either way the
// refusal names the step, and a ledger without it boots.
func TestTheFloorRefusesAnAppliedExactBirthsEntryOnABinaryWithoutTheStepOrTheToken(t *testing.T) {
	ctx := context.Background()
	reg, err := epoch.Registry()
	if err != nil {
		t.Fatal(err)
	}
	caps := migrate.NewCapabilities(append(epoch.CapabilityNames(), store.CapabilityTokens()...)...)
	if caps.Missing([]string{store.ExactBirthsToken}) == nil {
		t.Fatalf("this build mints %s: the refusal would prove nothing", store.ExactBirthsToken)
	}
	l := migrate.NewFSLedger(t.TempDir())
	if vs, err := migrate.CheckFloor(ctx, l, reg, caps); err != nil || len(vs) != 0 {
		t.Fatalf("the floor over an empty ledger: %v, %v; want it to boot", vs, err)
	}
	applied := migrate.Entry{StepID: "exact-births", State: migrate.StateApplied,
		Census: &migrate.CensusRecord{Fingerprint: "fp"},
		Apply:  &migrate.ApplyRecord{Fingerprint: "fp", Capabilities: []string{store.ExactBirthsToken}}}
	if _, err := l.Swap(ctx, migrate.Entry{}, applied); err != nil {
		t.Fatal(err)
	}
	vs, err := migrate.CheckFloor(ctx, l, reg, caps)
	want := "this binary does not know the step"
	if store.ExactQualificationBuild() {
		want = "capabilities this binary does not compile in: " + store.ExactBirthsToken
	}
	if err != nil || len(vs) != 1 || vs[0].StepID != "exact-births" || !strings.Contains(vs[0].Reason, want) {
		t.Fatalf("the floor over an applied exact-births: %v, %v; want one refusal of exact-births, %q", vs, err, want)
	}
}
