package ir

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/docsguard"
)

// Diagnostic codes (Cnnn) are scattered string-literal consts across the ir
// package and pkg/bundlelint, with no central registry. That looseness is what
// let DiagInvalidPolicy and DiagEnumLiteralMismatch BOTH ship as "C103" (a code
// in compiler output that mapped to two unrelated checks) and let
// docs/references/diagnostics.md drift 25 codes behind the implementation.
//
// These tests are the durable guards for both failure classes, and for the
// reference's own shape:
//   - TestDiagCodesAreUnique — no code string is bound to two different consts.
//   - TestDiagCodesAreDocumented — every defined code appears in the reference.
//   - TestDiagRowsAreDefinedOnce — no code heads two rows in the reference.
//   - TestDiagRowsHoldTheTablesShape — every row of the reference is a row.
//
// They scan source rather than reflect because Go consts are not enumerable at
// runtime. The scan deliberately reads the package's own *.go files (relative
// to the test's working dir, which `go test` sets to the package source dir),
// mirroring the file-walking idiom in internal/sweep/catalogcorpus/catalog_universality_test.go.

// diagConstRe matches a diagnostic-code const declaration in either the ir
// package (`DiagFoo DiagCode = "C001"`) or pkg/bundlelint (`DiagFoo Code =
// "C200"`). Group 1 is the const name, group 2 the code string.
var diagConstRe = regexp.MustCompile(`(Diag[A-Za-z0-9_]+)\s+(?:DiagCode|Code)\s*=\s*"(C[0-9]{3})"`)

// diagCodeSourceFiles returns every non-test Go file that may declare a
// diagnostic-code const: the ir package itself plus pkg/bundlelint.
func diagCodeSourceFiles(t *testing.T) []string {
	t.Helper()
	irFiles, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatalf("glob ir sources: %v", err)
	}
	bundleFiles, err := filepath.Glob("../../bundlelint/*.go")
	if err != nil {
		t.Fatalf("glob bundlelint sources: %v", err)
	}
	var out []string
	for _, f := range append(irFiles, bundleFiles...) {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		out = append(out, f)
	}
	if len(out) == 0 {
		t.Fatal("no source files found to scan for diagnostic codes")
	}
	return out
}

// scanDiagCodes returns code -> sorted list of const names declaring it.
func scanDiagCodes(t *testing.T) map[string][]string {
	t.Helper()
	codes := make(map[string][]string)
	for _, f := range diagCodeSourceFiles(t) {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		for _, m := range diagConstRe.FindAllStringSubmatch(string(data), -1) {
			name, code := m[1], m[2]
			codes[code] = append(codes[code], name)
		}
	}
	if len(codes) == 0 {
		t.Fatal("scanned sources but found no diagnostic-code consts — scanner regex is stale")
	}
	return codes
}

// TestDiagCodesAreUnique fails if any Cnnn code is bound to more than one const
// name. This is the regression guard for the C103 collision class: a code in
// compiler output must map to exactly one diagnostic.
func TestDiagCodesAreUnique(t *testing.T) {
	for code, names := range scanDiagCodes(t) {
		// Dedup names (a const referenced in the same file twice is fine).
		seen := map[string]bool{}
		var distinct []string
		for _, n := range names {
			if !seen[n] {
				seen[n] = true
				distinct = append(distinct, n)
			}
		}
		if len(distinct) > 1 {
			sort.Strings(distinct)
			t.Errorf("diagnostic code %s is bound to %d consts: %s — codes must be unique so a Cnnn in compiler output is unambiguous",
				code, len(distinct), strings.Join(distinct, ", "))
		}
	}
}

// TestDiagCodesAreDocumented fails if any defined code is absent from the
// committed reference catalog. This is the regression guard for the drift class
// (docs/references/diagnostics.md silently lagging the implementation). It is
// intentionally one-directional: extra/reserved entries in the doc are allowed,
// but every code the compiler can emit must be documented.
func TestDiagCodesAreDocumented(t *testing.T) {
	const docPath = "../../../docs/references/diagnostics.md"
	data, err := os.ReadFile(docPath)
	if err != nil {
		t.Fatalf("read %s: %v", docPath, err)
	}
	doc := string(data)

	var missing []string
	for code := range scanDiagCodes(t) {
		if !strings.Contains(doc, code) {
			missing = append(missing, code)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		t.Errorf("%d diagnostic code(s) defined in source but undocumented in docs/references/diagnostics.md: %s\n"+
			"add a row for each (severity + one-line check) so the predictability surface stays accurate",
			len(missing), strings.Join(missing, ", "))
	}
}

// TestDiagRowsHoldTheTablesShape fails when a row of the reference catalogue
// is not a row of its table. This is the regression guard for a class the
// three tests above read straight through: from #3596 to #4690 the C307 row
// sat on C357's line behind a `||`, and until the same ticket the C158 row
// carried two pipes no backslash escaped, each splitting a cell — GitHub
// rendered the row without its Fix. TestDiagCodesAreDocumented found the
// text wherever it stood; TestDiagRowsAreDefinedOnce anchors a row's head at
// the start of its line, so a second row hidden there was invisible to it —
// a stale duplicate, the defect it exists for, can hide the same way. The
// reference is hand-maintained, and an edit that misses a newline, or an
// escape, is the cheapest defect to write into it.
//
// The reading is internal/docsguard's — a table read the way GitHub renders
// it, on the lines internal/mdcode says are neither code nor front matter —
// pinned there on built pages; here it is asked one question of the real
// page.
func TestDiagRowsHoldTheTablesShape(t *testing.T) {
	const docPath = "../../../docs/references/diagnostics.md"
	data, err := os.ReadFile(docPath)
	if err != nil {
		t.Fatalf("read %s: %v", docPath, err)
	}
	rows := docsguard.Rows{Head: regexp.MustCompile(`^\| \*\*C[0-9]{3}\*\* \|`)}
	for _, problem := range docsguard.TableShapeProblems(string(data), rows) {
		t.Error(problem + "\nthe reference is hand-maintained: one row per line, five cells each — code, severity, description, cause, fix")
	}
}

// diagRowRe matches a table row header in the reference catalogue
// (`| **C270** | warning | …`). Group 1 is the code.
var diagRowRe = regexp.MustCompile(`(?m)^\| \*\*(C[0-9]{3})\*\* \|`)

// TestDiagRowsAreDefinedOnce fails if a code heads more than one row in the
// reference catalogue. This is the regression guard for the class that
// defined C270/C271 twice (#2861): a renumbered pair left a stale copy in the
// Bundle Consistency section, so the page answered one code with two
// unrelated checks. TestDiagCodesAreDocumented only proves presence; a code
// in compiler output must read as exactly one row.
func TestDiagRowsAreDefinedOnce(t *testing.T) {
	const docPath = "../../../docs/references/diagnostics.md"
	data, err := os.ReadFile(docPath)
	if err != nil {
		t.Fatalf("read %s: %v", docPath, err)
	}
	seen := map[string]int{}
	var dupes []string
	for _, m := range diagRowRe.FindAllStringSubmatch(string(data), -1) {
		code := m[1]
		seen[code]++
		if seen[code] == 2 {
			dupes = append(dupes, code)
		}
	}
	if len(dupes) > 0 {
		sort.Strings(dupes)
		t.Errorf("%d diagnostic code(s) head more than one row in docs/references/diagnostics.md: %s\n"+
			"a Cnnn in compiler output must answer to exactly one row — delete the stale copy or merge the rows",
			len(dupes), strings.Join(dupes, ", "))
	}
}
