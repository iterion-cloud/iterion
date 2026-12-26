package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/auth/passwordseal"
	"github.com/iterion-cloud/iterion/pkg/cli"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/migrate/migratetest"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// appliedUnderTheToken records, in l, the password hash sealing step — a step
// this binary knows — applied under its capability and store.ExactBirthsToken.
func appliedUnderTheToken(t *testing.T, l migrate.Ledger) {
	t.Helper()
	e := migrate.Entry{StepID: passwordseal.StepID, State: migrate.StateApplied,
		Census: &migrate.CensusRecord{Fingerprint: "fp"},
		Apply:  &migrate.ApplyRecord{Fingerprint: "fp", Capabilities: []string{passwordseal.Capability, store.ExactBirthsToken}}}
	if _, err := l.Swap(context.Background(), migrate.Entry{}, e); err != nil {
		t.Fatalf("record %s: %v", e.StepID, err)
	}
}

// The boot floor holds the ledger's applies against the epoch's capabilities
// and the capability tokens: a store migrated under exact-births/1 boots a
// binary whose seam mints it, and refuses one that does not, naming the
// token — the escape hatch alone boots it then, logging the refusal.
func TestTheFloorHoldsTheLedgerAgainstTheEpochCapabilitiesAndTheTokens(t *testing.T) {
	ctx := context.Background()
	l := migrate.NewFSLedger(t.TempDir())
	appliedUnderTheToken(t, l)
	floors := []struct {
		floor *migrationFloor
		hatch string
	}{{runnerMigrationFloor, "runner"}, {serverMigrationFloor, "server"}}

	t.Run("a binary that mints the token boots", func(t *testing.T) {
		withCapabilityTokens(t, store.ExactBirthsToken)
		for _, f := range floors {
			if err := f.floor.enforce(ctx, l, iterlog.Nop()); err != nil {
				t.Fatalf("the %s floor refused a store migrated under a token its binary mints: %v", f.hatch, err)
			}
		}
	})

	t.Run("a binary without it is refused, the token named", func(t *testing.T) {
		if tokens := capabilityTokens(); slices.Contains(tokens, store.ExactBirthsToken) {
			t.Fatalf("the real seam mints %v: this case would prove nothing", tokens)
		}
		for _, f := range floors {
			err := f.floor.enforce(ctx, l, iterlog.Nop())
			var fe *migrate.FloorError
			if !errors.As(err, &fe) || len(fe.Violations) != 1 || fe.Violations[0].StepID != passwordseal.StepID ||
				!strings.Contains(fe.Violations[0].Reason, store.ExactBirthsToken) || strings.Contains(fe.Violations[0].Reason, passwordseal.Capability) {
				t.Fatalf("the %s floor on a store migrated under %s: %v, want one refusal of %s naming the token alone", f.hatch, store.ExactBirthsToken, err, passwordseal.StepID)
			}
		}
		setHatch(t, runnerCmd, "true")
		var logged bytes.Buffer
		if err := runnerMigrationFloor.enforce(ctx, l, iterlog.New(iterlog.LevelError, &logged)); err != nil {
			t.Fatalf("--%s did not boot the runner: %v", migrate.FloorHatchFlag, err)
		}
		if !strings.Contains(logged.String(), store.ExactBirthsToken) {
			t.Fatalf("the hatch logged %q, want the overridden refusal naming %s", logged.String(), store.ExactBirthsToken)
		}
	})
}

// `migrate epoch` holds a step's requirements against the same set: a step
// that needs the token applies on a binary whose seam mints it, and is
// refused (ErrCapabilityMissing) on one that does not.
func TestMigrateEpochRunnerHoldsAStepAgainstTheEpochCapabilitiesAndTheTokens(t *testing.T) {
	ctx := context.Background()
	step := func() migrate.Step {
		return &migratetest.RecordsStep{StepID: "needs-the-token", Records: migratetest.FSRecords{}, Caps: []string{store.ExactBirthsToken}}
	}
	run := func(t *testing.T) error {
		t.Helper()
		root := t.TempDir()
		h, err := migrate.OpenFS(root)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = h.Close() })
		reg, err := migrate.NewRegistry(step())
		if err != nil {
			t.Fatal(err)
		}
		r := migrateEpochRunner(reg, migrate.NewFSLedger(root), h)
		if missing := r.Capabilities.Missing(compiledCapabilities()); len(missing) != 0 {
			t.Fatalf("the runner lacks %v of compiledCapabilities()", missing)
		}
		if _, err := r.Census(ctx, nil); err != nil {
			t.Fatal(err)
		}
		_, err = r.Apply(ctx, nil, migrate.ApplyOptions{})
		return err
	}
	t.Run("minted", func(t *testing.T) {
		withCapabilityTokens(t, store.ExactBirthsToken)
		if err := run(t); err != nil {
			t.Fatalf("apply of a step needing a token this binary mints: %v", err)
		}
	})
	t.Run("not minted", func(t *testing.T) {
		if err := run(t); !errors.Is(err, migrate.ErrCapabilityMissing) || !strings.Contains(err.Error(), store.ExactBirthsToken) {
			t.Fatalf("apply of a step needing a token this binary does not mint: %v, want ErrCapabilityMissing naming it", err)
		}
	})
}

// `iterion contracts` lists the set the floor holds a store against.
func TestContractsListTheCapabilityTokens(t *testing.T) {
	withCapabilityTokens(t, store.ExactBirthsToken)
	caps, ok := compiledMigrateEpoch()["capabilities"].([]string)
	if !ok || !slices.Contains(caps, store.ExactBirthsToken) || !slices.IsSorted(caps) || len(caps) != len(compiledCapabilities()) {
		t.Fatalf("contracts capabilities = %v, want compiledCapabilities() sorted, the token included", caps)
	}
}

// Every site that holds a store against this binary's capabilities reads
// the one set, compiledCapabilities(): the boot floor's EnforceFloor, the
// runner `migrate epoch` builds, presence and `iterion contracts`. No file
// of the command reads the epoch's capabilities alone except compiledEpoch,
// the key-check records' and passwordseal.Compat's set. An AST scan of
// every non-test file.
func TestEverySiteHoldsTheStoreAgainstCompiledCapabilities(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	scan := &capabilityScan{t: t}
	funcs := map[string]*ast.FuncDecl{}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		for _, d := range file.Decls {
			where := name + ": package level"
			if fd, ok := d.(*ast.FuncDecl); ok {
				where = name + ":" + fd.Name.Name
				if fd.Recv == nil {
					funcs[fd.Name.Name] = fd
				}
			}
			ast.Inspect(d, func(n ast.Node) bool {
				scan.visit(fset, where, n)
				return true
			})
		}
	}
	if scan.floors != 1 || scan.runners != 1 {
		t.Fatalf("the scan found %d EnforceFloor call(s) and %d migrate.Runner literal(s), want 1 and 1: a new site joins this inventory", scan.floors, scan.runners)
	}
	if fd := funcs["advertisedCapabilities"]; fd == nil || len(fd.Body.List) != 1 || !returnsCall(fd.Body.List[0], "compiledCapabilities()") {
		t.Error("advertisedCapabilities does not return compiledCapabilities(): presence would advertise another set than the floor holds")
	}
	calls := false
	if fd := funcs["compiledMigrateEpoch"]; fd != nil {
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			if c, ok := n.(*ast.CallExpr); ok && types.ExprString(c.Fun) == "compiledCapabilities" {
				calls = true
			}
			return true
		})
	}
	if !calls {
		t.Error("compiledMigrateEpoch does not list compiledCapabilities(): `iterion contracts` would describe another set than the floor holds")
	}
}

// compiledCapabilitySet is the expression every site holds a store against.
const compiledCapabilitySet = "migrate.NewCapabilities(compiledCapabilities()...)"

// capabilityScan is TestEverySiteHoldsTheStoreAgainstCompiledCapabilities's
// visitor: it reports each site that reads another set, and counts the
// sites it holds.
type capabilityScan struct {
	t               *testing.T
	floors, runners int
}

func (s *capabilityScan) visit(fset *token.FileSet, where string, n ast.Node) {
	t := s.t
	switch n := n.(type) {
	case *ast.CallExpr:
		switch types.ExprString(n.Fun) {
		case "epoch.Capabilities":
			t.Errorf("%s (%s) reads epoch.Capabilities(): the epoch's set without the tokens; use %s", where, fset.Position(n.Pos()), compiledCapabilitySet)
		case "epoch.CapabilityNames":
			if where != "migrate_floor.go:compiledEpoch" {
				t.Errorf("%s (%s) reads epoch.CapabilityNames() outside compiledEpoch", where, fset.Position(n.Pos()))
			}
		case "migrate.EnforceFloor":
			s.floors++
			if len(n.Args) < 4 || types.ExprString(n.Args[3]) != compiledCapabilitySet {
				t.Errorf("%s (%s) holds the boot floor against something other than %s", where, fset.Position(n.Pos()), compiledCapabilitySet)
			}
		}
	case *ast.CompositeLit:
		if types.ExprString(n.Type) != "migrate.Runner" {
			return
		}
		s.runners++
		got := ""
		for _, el := range n.Elts {
			if kv, ok := el.(*ast.KeyValueExpr); ok && types.ExprString(kv.Key) == "Capabilities" {
				got = types.ExprString(kv.Value)
			}
		}
		if got != compiledCapabilitySet {
			t.Errorf("%s (%s) builds a migrate.Runner holding Capabilities %q, want %s", where, fset.Position(n.Pos()), got, compiledCapabilitySet)
		}
	}
}

// returnsCall reports whether stmt is `return <call>`, the call printed as
// call.
func returnsCall(stmt ast.Stmt, call string) bool {
	ret, ok := stmt.(*ast.ReturnStmt)
	return ok && len(ret.Results) == 1 && types.ExprString(ret.Results[0]) == call
}

// withMigrateEpochRegistry makes `migrate epoch` run steps for the rest of t.
// The seam is process-wide: a test that calls it never runs in parallel.
func withMigrateEpochRegistry(t *testing.T, steps ...migrate.Step) {
	t.Helper()
	reg, err := migrate.NewRegistry(steps...)
	if err != nil {
		t.Fatal(err)
	}
	prev := migrateEpochRegistry
	migrateEpochRegistry = func() (*migrate.Registry, error) { return reg, nil }
	t.Cleanup(func() { migrateEpochRegistry = prev })
}

// `migrate epoch --abort --step <id>` removes the censused entry of the one
// step it names, a step whose apply writes only the ledger, and records the
// abort beside the ledger; it refuses any other count of steps, another mode
// beside it, and a step whose apply writes records, writing nothing.
func TestMigrateEpochAbortRemovesTheOneNamedStepAndRecordsTheAbort(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	abortable := &migratetest.LedgerOnlyStep{StepID: "fixture-ledger-only", Records: migratetest.FSRecords{}}
	writer := &migratetest.RecordsStep{StepID: "fixture-records", Records: migratetest.FSRecords{}}
	withMigrateEpochRegistry(t, abortable, writer)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ITERION_MODE", "")
	saved, savedJSON := migrateEpochOpts, jsonOutput
	t.Cleanup(func() { migrateEpochOpts, jsonOutput = saved, savedJSON })
	migrateEpochCmd.SetContext(ctx)
	set := func(mode string, steps ...string) {
		migrateEpochOpts = saved
		migrateEpochOpts.storeDir, migrateEpochOpts.steps = root, steps
		switch mode {
		case "census":
			migrateEpochOpts.census = true
		case "abort":
			migrateEpochOpts.abort = true
		case "abort+apply":
			migrateEpochOpts.abort, migrateEpochOpts.apply = true, true
		}
	}
	jsonOutput = false
	set("census", abortable.StepID, writer.StepID)
	captureStdout(t, func() error { return runMigrateEpoch(migrateEpochCmd, nil) })
	l := migrate.NewFSLedger(root)
	before, err := l.Entries(ctx)
	if err != nil || len(before) != 2 {
		t.Fatalf("ledger after the census = %v (%v), want both steps censused", before, err)
	}

	for _, tc := range []struct {
		name, mode string
		steps      []string
		user       bool
	}{
		{"no step named", "abort", nil, true},
		{"two steps named", "abort", []string{abortable.StepID, writer.StepID}, true},
		{"another mode beside it", "abort+apply", []string{abortable.StepID}, true},
		{"a step whose apply writes records", "abort", []string{writer.StepID}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			set(tc.mode, tc.steps...)
			var runErr error
			captureStdoutAllowingError(t, func() error { runErr = runMigrateEpoch(migrateEpochCmd, nil); return runErr })
			if tc.user && !errors.Is(runErr, cli.ErrUserInput) {
				t.Fatalf("migrate epoch with %s: %v, want a user-input refusal", tc.name, runErr)
			}
			if !tc.user && !errors.Is(runErr, migrate.ErrAbortRefused) {
				t.Fatalf("migrate epoch --abort of %s: %v, want ErrAbortRefused", tc.name, runErr)
			}
			if after, err := l.Entries(ctx); err != nil || len(after) != 2 {
				t.Fatalf("a refused --abort changed the ledger: %v (%v)", after, err)
			}
			if recs, err := l.AbortRecords(ctx); err != nil || len(recs) != 0 {
				t.Fatalf("a refused --abort recorded %v (%v)", recs, err)
			}
		})
	}

	set("abort", abortable.StepID)
	jsonOutput = true
	out := captureStdout(t, func() error { return runMigrateEpoch(migrateEpochCmd, nil) })
	var res migrateEpochResult
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("migrate epoch --abort --json printed %q: %v", out, err)
	}
	if res.Mode != "abort" || len(res.Steps) != 1 || res.Steps[0].StepID != abortable.StepID || res.Steps[0].Outcome != migrate.OutcomeAborted || res.Error != "" {
		t.Fatalf("migrate epoch --abort --json = %+v, want the one step aborted", res)
	}
	after, err := l.Entries(ctx)
	if err != nil || len(after) != 1 || after[0].StepID != writer.StepID {
		t.Fatalf("ledger after --abort = %v (%v), want %s alone", after, err, writer.StepID)
	}
	recs, err := l.AbortRecords(ctx)
	if err != nil || len(recs) != 1 || recs[0].StepID != abortable.StepID || recs[0].Removed.State != migrate.StateCensused ||
		!strings.HasPrefix(recs[0].Actor, "iterion ") {
		t.Fatalf("abort records = %+v (%v), want one of %s by this binary, holding its censused entry", recs, err, abortable.StepID)
	}
}
