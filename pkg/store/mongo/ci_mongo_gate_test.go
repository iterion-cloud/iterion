package mongo

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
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
		// The separate server invocation covers only the root package.
		if pkg == "./pkg/server" {
			_, err := mongoLegSelection(job, "./pkg/server/")
			return err == nil
		}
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
	selection, err := mongoLegSelection(job, "./cmd/iterion/...")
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

// The root server package has a dedicated -run. Its subpackages still
// need their own unrestricted package patterns in the first invocation.
func TestMongoServerSelection(t *testing.T) {
	root := "../../.."
	wf, err := os.ReadFile(filepath.Join(root, ".github", "workflows", "tests.yml"))
	if err != nil {
		t.Fatal(err)
	}
	job, err := workflowJobBlock(string(wf), "mongo-conformance")
	if err != nil {
		t.Fatal(err)
	}
	selection, err := mongoLegSelection(job, "./pkg/server/")
	if err != nil {
		t.Fatal(err)
	}
	tests := serverMongoTests(t, filepath.Join(root, "pkg", "server"))
	if len(tests) == 0 {
		t.Fatal("no server tests reach ITERION_TEST_MONGO_URI")
	}
	for _, name := range tests {
		if !selection.MatchString(name) {
			t.Errorf("mongo-conformance misses %s: update the ./pkg/server/ -run in tests.yml", name)
		}
	}
}

// Read a standalone, filtered go test invocation, matching the package
// argument exactly. A comment or a subpackage cannot supply its selection.
func mongoLegSelection(job, pkg string) (*regexp.Regexp, error) {
	joined := strings.ReplaceAll(job, "\\\n", " ")
	line := regexp.MustCompile(`(?m)^[ \t]*go test -mod=vendor -count=1 -v -timeout [^\s]+ ` + regexp.QuoteMeta(pkg) + `[ \t]+-run '([^'/\n]+)'[ \t]*$`)
	m := line.FindStringSubmatch(joined)
	if m == nil {
		return nil, fmt.Errorf("no standalone go test %s with a top-level -run in mongo-conformance", pkg)
	}
	return regexp.Compile(m[1])
}

// Follow references back from the gate through server test helpers. A name
// match deliberately overestimates reachability (e.g. methods of different
// types with the same name). Passing a helper as a value counts too.
func serverMongoTests(t *testing.T, dir string) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*_test.go"))
	if err != nil {
		t.Fatal(err)
	}
	users := make(map[string][]string)
	var pending, tests []string
	record := func(name string, body ast.Node) {
		for node := range ast.Preorder(body) {
			switch n := node.(type) {
			case *ast.Ident:
				users[n.Name] = append(users[n.Name], name)
			case *ast.BasicLit:
				if n.Kind == token.STRING {
					if s, _ := strconv.Unquote(n.Value); s == "ITERION_TEST_MONGO_URI" {
						pending = append(pending, name)
					}
				}
			}
		}
	}

	for _, path := range files {
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range file.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if d.Body != nil {
					record(d.Name.Name, d.Body)
				}
				if d.Recv == nil && strings.HasPrefix(d.Name.Name, "Test") {
					tests = append(tests, d.Name.Name)
				}
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					if v, ok := spec.(*ast.ValueSpec); ok {
						for _, id := range v.Names {
							record(id.Name, v)
						}
					}
				}
			}
		}
	}
	reachesGate := make(map[string]bool)
	for len(pending) > 0 {
		name := pending[0]
		pending = pending[1:]
		if !reachesGate[name] {
			reachesGate[name] = true
			pending = append(pending, users[name]...)
		}
	}
	var gated []string
	for _, name := range tests {
		if reachesGate[name] {
			gated = append(gated, name)
		}
	}
	sort.Strings(gated)
	return gated
}

// The gate can be several calls away, including a callback in another file.
// A direct-only scan would still find some tests and look healthy.
func TestServerMongoTestsFollowHelpers(t *testing.T) {
	dir := t.TempDir()
	for file, src := range map[string]string{
		"helper_test.go": `package server
			const key = "ITERION_TEST_MONGO_URI"
			func backend() string { return os.Getenv(key) }
			var selected = backend
			func pods() { use(selected) }`,
		"cases_test.go": `package server
			func TestDirect(t *testing.T) { os.LookupEnv("ITERION_TEST_MONGO_URI") }
			func TestIndirect(t *testing.T) { t.Run("cloud", func(t *testing.T) { pods() }) }
			func TestLocal(t *testing.T) { /* ITERION_TEST_MONGO_URI */ }`,
	} {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if got := serverMongoTests(t, dir); !slices.Equal(got, []string{"TestDirect", "TestIndirect"}) {
		t.Fatalf("server Mongo tests = %v, want TestDirect and TestIndirect", got)
	}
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
