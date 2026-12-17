package mongo

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// TestMongoGatedPackagesAreInTheCIJob keeps the mongo-conformance CI job
// honest: a suite gated on ITERION_TEST_MONGO_URI that no job runs is a
// test that cannot fail — it skips locally AND in CI, and the required
// check reads green over semantics nobody verified (the boardmongo suite
// sat outside the job exactly this way). The job's own comment asks for
// this grep by hand; this test performs it on every run.
func TestMongoGatedPackagesAreInTheCIJob(t *testing.T) {
	root := "../../.." // pkg/store/mongo → repo root

	// 1. Every package under pkg/ and cmd/ whose tests read the gate
	// variable — a command's procedure tests are suites too.
	gated := map[string]bool{}
	walk := func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == "testdata" || d.Name() == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, "_test.go") {
			return nil
		}
		data, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		// An actual env READ, not prose. A naive substring match counted
		// pkg/runner, which only NAMES the variable in a comment ("mirror
		// of ITERION_TEST_MONGO_URI in pkg/store/mongo") — a false
		// positive that happened to be masked by the job-slicing bug
		// below, and would have turned this guard red the moment that bug
		// was fixed alone.
		if !gateRead.Match(data) {
			return nil
		}
		rel, rerr := filepath.Rel(root, filepath.Dir(path))
		if rerr != nil {
			return rerr
		}
		gated["./"+filepath.ToSlash(rel)] = true
		return nil
	}
	for _, top := range []string{"pkg", "cmd"} {
		if err := filepath.WalkDir(filepath.Join(root, top), walk); err != nil {
			t.Fatalf("walk %s/: %v", top, err)
		}
	}
	if len(gated) == 0 {
		t.Fatal("no gated packages found — the walk itself is broken (this file is one)")
	}

	// 2. The ./pkg/... and ./cmd/... patterns of the MONGO-CONFORMANCE job's go test run
	// — that job's block only. Scanning the whole workflow counted the
	// nats-conformance job's `./pkg/runner/... ./pkg/queue/...` (it
	// provisions no Mongo), so a Mongo-gated suite added under either
	// package would satisfy this guard while its assertions still ran
	// nowhere: precisely the silent green the test exists to end.
	wf, err := os.ReadFile(filepath.Join(root, ".github", "workflows", "tests.yml"))
	if err != nil {
		t.Fatalf("read tests.yml: %v", err)
	}
	job, err := workflowJobBlock(string(wf), "mongo-conformance")
	if err != nil {
		t.Fatalf("%v — the workflow's shape changed; update this parser rather than widening the scan", err)
	}
	patterns := regexp.MustCompile(`\./(?:pkg|cmd)/[\w/-]+/\.\.\.`).FindAllString(job, -1)
	if len(patterns) == 0 {
		t.Fatal("no ./pkg/.../... or ./cmd/.../... patterns found in the mongo-conformance job — its command moved; update this parser")
	}
	covered := func(pkg string) bool {
		for _, p := range patterns {
			prefix := strings.TrimSuffix(p, "...")
			if strings.HasPrefix(pkg+"/", prefix) {
				return true
			}
		}
		return false
	}

	var missing []string
	for pkg := range gated {
		if !covered(pkg) {
			missing = append(missing, pkg)
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Fatalf("packages gated on ITERION_TEST_MONGO_URI but absent from the mongo-conformance job's go test list (their Mongo suites never run anywhere): %v — add them to .github/workflows/tests.yml", missing)
	}
}

// gateRead matches a real read of the gate variable, so a test file that
// merely MENTIONS it in a comment is not counted as gated.
var gateRead = regexp.MustCompile(`(?:Getenv|LookupEnv|Setenv)\(\s*"ITERION_TEST_MONGO_URI"`)

// workflowJobBlock returns the YAML lines belonging to one job under
// `jobs:` — from its own 2-space key to the next one (or EOF). Errors
// when the job cannot be located, so a renamed job fails loudly instead
// of silently degrading the guard to "scan everything", which is the
// weakening this helper exists to prevent.
func workflowJobBlock(yaml, job string) (string, error) {
	lines := strings.Split(yaml, "\n")
	nextJob := regexp.MustCompile(`^  [A-Za-z0-9_-]+:\s*$`)
	start := -1
	for i, ln := range lines {
		if strings.TrimRight(ln, " \t") == "  "+job+":" {
			start = i
			break
		}
	}
	if start < 0 {
		return "", fmt.Errorf("job %q not found in the workflow", job)
	}
	for i := start + 1; i < len(lines); i++ {
		if nextJob.MatchString(lines[i]) {
			return strings.Join(lines[start:i], "\n"), nil
		}
	}
	return strings.Join(lines[start:], "\n"), nil
}

// TestMongoGateGuardIsNotVacuous pins the two halves that made the guard
// above weaker than its own doc claimed — each masking the other, so
// fixing either alone turns CI red on a false alarm.
func TestMongoGateGuardIsNotVacuous(t *testing.T) {
	root := "../../.."
	wf, err := os.ReadFile(filepath.Join(root, ".github", "workflows", "tests.yml"))
	if err != nil {
		t.Fatalf("read tests.yml: %v", err)
	}
	// Half 1: the job slice must EXCLUDE the nats job's package list.
	// That job provisions no Mongo, so counting its packages as covered
	// is the silent green this guard exists to end.
	job, err := workflowJobBlock(string(wf), "mongo-conformance")
	if err != nil {
		t.Fatalf("locate mongo-conformance: %v", err)
	}
	if strings.Contains(job, "./pkg/queue/...") {
		t.Fatal("the mongo-conformance slice reaches the nats-conformance job's package list — the guard would " +
			"count a Mongo-gated suite as covered by a job that provisions no Mongo")
	}
	if !strings.Contains(job, "./pkg/store/mongo/...") {
		t.Fatal("the mongo-conformance slice lost the job's own package list — the parser is cutting in the wrong place")
	}

	// Half 2: the gated detector must read an ENV CALL, not prose. A
	// substring match counted pkg/runner, whose only mention of the
	// variable is a comment.
	if gateRead.MatchString(`// mirror of ITERION_TEST_MONGO_URI in pkg/store/mongo`) {
		t.Fatal("the gated detector matches a comment — a package that merely names the variable reads as gated, " +
			"and this guard fails on a suite that was never Mongo-gated at all")
	}
	if !gateRead.MatchString(`uri := os.Getenv("ITERION_TEST_MONGO_URI")`) {
		t.Fatal("the gated detector misses a real Getenv — every genuinely gated package would go unchecked")
	}
}

// TestTheCmdIterionMongoLegRunsEveryStoreProcedureTest keeps the
// mongo-conformance job's cmd/iterion leg honest: that leg selects its
// tests with -run, so a procedure test added outside the selection — or a
// selection that matches nothing, which go test answers with "no tests to
// run" and exit 0 — runs its Mongo leg nowhere. Every Test func of
// cmd/iterion that calls podStoreSets( or reads the gate variable must
// match the leg's -run.
func TestTheCmdIterionMongoLegRunsEveryStoreProcedureTest(t *testing.T) {
	root := "../../.."
	wf, err := os.ReadFile(filepath.Join(root, ".github", "workflows", "tests.yml"))
	if err != nil {
		t.Fatalf("read tests.yml: %v", err)
	}
	job, err := workflowJobBlock(string(wf), "mongo-conformance")
	if err != nil {
		t.Fatalf("locate mongo-conformance: %v", err)
	}
	selection, err := cmdLegSelection(job)
	if err != nil {
		t.Fatal(err)
	}
	tests, err := storeProcedureTests(filepath.Join(root, "cmd", "iterion"))
	if err != nil {
		t.Fatal(err)
	}
	if len(tests) == 0 {
		t.Fatal("found no cmd/iterion test calling podStoreSets( or reading ITERION_TEST_MONGO_URI: the scan reads nothing")
	}
	var outside []string
	for _, name := range tests {
		if !selection.MatchString(name) {
			outside = append(outside, name)
		}
	}
	if len(outside) > 0 {
		t.Fatalf("cmd/iterion tests with a Mongo leg the mongo-conformance job's -run %q does not select (their Mongo legs run nowhere): %v — add them to the -run of the ./cmd/iterion/... line in .github/workflows/tests.yml", selection, outside)
	}
}

// cmdLegSelection is the -run regex of the job's go test line that names
// ./cmd/iterion/..., its continuation lines joined.
func cmdLegSelection(job string) (*regexp.Regexp, error) {
	lines := strings.Split(job, "\n")
	for i, ln := range lines {
		if !strings.Contains(ln, "go test") || !strings.Contains(ln, "./cmd/iterion/...") {
			continue
		}
		cmd := ln
		for j := i; strings.HasSuffix(strings.TrimSpace(lines[j]), `\`) && j+1 < len(lines); j++ {
			cmd += " " + lines[j+1]
		}
		m := regexp.MustCompile(`-run\s+'([^']*)'`).FindStringSubmatch(cmd)
		if m == nil {
			return nil, fmt.Errorf("the mongo-conformance job's ./cmd/iterion/... line selects no -run '…': %s — its shape changed; update this parser", cmd)
		}
		re, err := regexp.Compile(m[1])
		if err != nil {
			return nil, fmt.Errorf("the cmd/iterion leg's -run %q does not compile: %w", m[1], err)
		}
		return re, nil
	}
	return nil, fmt.Errorf("the mongo-conformance job has no go test line naming ./cmd/iterion/...")
}

// storeProcedureTests are the Test funcs of dir's test files whose body
// calls podStoreSets( or reads the gate variable.
func storeProcedureTests(dir string) ([]string, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*_test.go"))
	if err != nil {
		return nil, err
	}
	fset := token.NewFileSet()
	var names []string
	for _, f := range files {
		src, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		file, err := parser.ParseFile(fset, f, src, 0)
		if err != nil {
			return nil, err
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv != nil || fn.Body == nil || !strings.HasPrefix(fn.Name.Name, "Test") {
				continue
			}
			body := src[fset.Position(fn.Body.Pos()).Offset:fset.Position(fn.Body.End()).Offset]
			if strings.Contains(string(body), "podStoreSets(") || gateRead.Match(body) {
				names = append(names, fn.Name.Name)
			}
		}
	}
	sort.Strings(names)
	return names, nil
}
