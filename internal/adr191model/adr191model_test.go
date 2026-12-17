package adr191model

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"
)

const (
	// adrPath is the record the model proves, read from the repository.
	adrPath = "../../docs/adr/191-a-session-carries-its-assurance-and-every-session-mint-passes-the-second-factor-gate.md"
	// modelPath and runLogPath are the frozen model and its committed output.
	modelPath  = "model.py"
	runLogPath = "model.run.log"

	// reversalHeader opens the record's reversal table, which runs to the end
	// of the file: the model's generator writes it as the record's tail.
	reversalHeader   = "| Reversal | Red rows |"
	witnessesHeading = "## Witnesses"

	wantScenarioFooter = "scenarios: 420, failed: 0"
	wantMutantFooter   = "mutants: 550, survived: 0"

	// runEnv opts in to running the model, which takes minutes and python3.
	runEnv = "ITERION_ADR191_MODEL_RUN"
	// runTimeout bounds one run of the model, about three minutes on a
	// developer machine.
	runTimeout = 15 * time.Minute
)

var (
	// killedLine is a killed mutant's line of the run, read as the record's
	// generator reads it: the name, the description, the red rows.
	killedLine   = regexp.MustCompile(`(?m)^KILLED mutant (\S+)\s+(.*?) -> red: (.*)$`)
	scenarioLine = regexp.MustCompile(`(?m)^(?:PASS|FAIL) (W\d+) `)
	witnessRow   = regexp.MustCompile(`(?m)^\| (W\d+) \| `)
)

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(b)
}

// reversalTable generates the record's reversal table from a run's killed
// mutants, in the format the record's generator writes.
func reversalTable(runLog string) string {
	var b strings.Builder
	b.WriteString(reversalHeader + "\n|---|---|\n")
	for _, m := range killedLine.FindAllStringSubmatch(runLog, -1) {
		fmt.Fprintf(&b, "| %s | %s |\n", strings.TrimSpace(m[2]), strings.TrimSpace(m[3]))
	}
	return b.String()
}

// recordReversalTable is the record's reversal table: from its header to the
// end of the file.
func recordReversalTable(t *testing.T, adr string) string {
	t.Helper()
	if n := strings.Count(adr, reversalHeader); n != 1 {
		t.Fatalf("%s: %d reversal table headers %q, want 1", adrPath, n, reversalHeader)
	}
	return adr[strings.Index(adr, reversalHeader):]
}

// maxDiffLines caps a diff's report: a shifted line differs every line after.
const maxDiffLines = 40

// lineDiff names the lines where got and want differ, by 1-based line number,
// and the lines one of them has beyond the other, the first maxDiffLines.
func lineDiff(gotName, got, wantName, want string) string {
	g, w := strings.Split(got, "\n"), strings.Split(want, "\n")
	var b strings.Builder
	shown := 0
	for i := 0; i < len(g) || i < len(w); i++ {
		if i < len(g) && i < len(w) && g[i] == w[i] {
			continue
		}
		if shown++; shown > maxDiffLines {
			fmt.Fprintf(&b, "... more differing lines after line %d\n", i)
			break
		}
		switch {
		case i >= len(g):
			fmt.Fprintf(&b, "line %d: only in %s: %q\n", i+1, wantName, w[i])
		case i >= len(w):
			fmt.Fprintf(&b, "line %d: only in %s: %q\n", i+1, gotName, g[i])
		case g[i] != w[i]:
			fmt.Fprintf(&b, "line %d:\n  %s: %q\n  %s: %q\n", i+1, gotName, g[i], wantName, w[i])
		}
	}
	return b.String()
}

// TestRecordReversalTableIsTheModelRuns holds the record's reversal table to
// the one the committed run's killed mutants generate, byte for byte: each
// mutant's description and the rows it turns red.
func TestRecordReversalTableIsTheModelRuns(t *testing.T) {
	t.Parallel()
	runLog := readFile(t, runLogPath)
	if n := len(killedLine.FindAllString(runLog, -1)); n == 0 {
		t.Fatalf("%s: no KILLED line", runLogPath)
	}
	got := recordReversalTable(t, readFile(t, adrPath))
	want := reversalTable(runLog)
	if got != want {
		t.Errorf("ADR-191's reversal table differs from the table %s generates "+
			"(regenerate the log with `task adr:191:model`, or fix the record):\n%s",
			runLogPath, lineDiff("ADR", got, "model run", want))
	}
}

// TestRecordWitnessesAreTheModelScenarios holds the record's witness W-ids to
// the committed run's scenario ids, each once.
func TestRecordWitnessesAreTheModelScenarios(t *testing.T) {
	t.Parallel()
	adr := readFile(t, adrPath)
	start := strings.Index(adr, "\n"+witnessesHeading+"\n")
	if start < 0 {
		t.Fatalf("%s: no %q section", adrPath, witnessesHeading)
	}
	end := strings.Index(adr, reversalHeader)
	if end < start {
		t.Fatalf("%s: the reversal table %q does not follow the %q section", adrPath, reversalHeader, witnessesHeading)
	}
	record := idSet(t, "the record's witness rows", witnessRow.FindAllStringSubmatch(adr[start:end], -1))
	run := idSet(t, runLogPath+"'s scenarios", scenarioLine.FindAllStringSubmatch(readFile(t, runLogPath), -1))
	if len(run) == 0 {
		t.Fatalf("%s: no scenario line", runLogPath)
	}
	if missing := minus(run, record); len(missing) > 0 {
		t.Errorf("scenarios of %s with no witness row in ADR-191: %s", runLogPath, strings.Join(missing, ", "))
	}
	if extra := minus(record, run); len(extra) > 0 {
		t.Errorf("witness rows of ADR-191 with no scenario in %s: %s", runLogPath, strings.Join(extra, ", "))
	}
}

func idSet(t *testing.T, what string, matches [][]string) map[string]bool {
	t.Helper()
	set := make(map[string]bool, len(matches))
	for _, m := range matches {
		if set[m[1]] {
			t.Errorf("%s: %s appears twice", what, m[1])
		}
		set[m[1]] = true
	}
	return set
}

// minus lists, sorted, the ids of a that b lacks.
func minus(a, b map[string]bool) []string {
	var out []string
	for id := range a {
		if !b[id] {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

// TestModelRunHoldsEveryRowAndKillsEveryMutant reads the committed run's
// verdict: every scenario passes and every mutant is killed, and the footer's
// counts are the lines the run printed.
func TestModelRunHoldsEveryRowAndKillsEveryMutant(t *testing.T) {
	t.Parallel()
	runLog := readFile(t, runLogPath)
	lines := strings.Split(strings.TrimSuffix(runLog, "\n"), "\n")
	var scenarioFooter, mutantFooter []string
	var pass, killed int
	for _, l := range lines {
		switch {
		case strings.HasPrefix(l, "scenarios: "):
			scenarioFooter = append(scenarioFooter, l)
		case strings.HasPrefix(l, "mutants: "):
			mutantFooter = append(mutantFooter, l)
		case strings.HasPrefix(l, "PASS "):
			pass++
		case strings.HasPrefix(l, "KILLED mutant "):
			killed++
		case strings.HasPrefix(l, "FAIL "), strings.HasPrefix(l, "SURVIVED "):
			t.Errorf("%s: %s", runLogPath, l)
		}
	}
	if len(scenarioFooter) != 1 || scenarioFooter[0] != wantScenarioFooter {
		t.Errorf("%s: scenario footer %q, want [%q]", runLogPath, scenarioFooter, wantScenarioFooter)
	}
	if len(mutantFooter) != 1 || mutantFooter[0] != wantMutantFooter {
		t.Errorf("%s: mutant footer %q, want [%q]", runLogPath, mutantFooter, wantMutantFooter)
	}
	if len(lines) == 0 || lines[len(lines)-1] != wantMutantFooter {
		t.Errorf("%s: the last line is not the mutant footer %q", runLogPath, wantMutantFooter)
	}
	if want := fmt.Sprintf("scenarios: %d, failed: 0", pass); want != wantScenarioFooter {
		t.Errorf("%s: %d PASS lines, the footer says %q", runLogPath, pass, wantScenarioFooter)
	}
	if want := fmt.Sprintf("mutants: %d, survived: 0", killed); want != wantMutantFooter {
		t.Errorf("%s: %d KILLED lines, the footer says %q", runLogPath, killed, wantMutantFooter)
	}
}

// TestModelRunMatchesTheCommittedLog runs the model again and compares its
// output with model.run.log, so a model edit that leaves the log stale fails.
// It runs only when ITERION_ADR191_MODEL_RUN=1 and python3 is on PATH.
func TestModelRunMatchesTheCommittedLog(t *testing.T) {
	if os.Getenv(runEnv) != "1" {
		t.Skipf("set %s=1 to run the model (about three minutes, python3)", runEnv)
	}
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skipf("%s=1 but python3 is not on PATH: %v", runEnv, err)
	}
	t.Parallel()
	model, err := filepath.Abs(modelPath)
	if err != nil {
		t.Fatalf("resolve %s: %v", modelPath, err)
	}
	out := filepath.Join(t.TempDir(), "model.run.log")
	f, err := os.Create(out)
	if err != nil {
		t.Fatalf("create %s: %v", out, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), runTimeout)
	defer cancel()
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, python, "-I", "-B", model)
	cmd.Dir = t.TempDir()
	cmd.Stdout, cmd.Stderr = f, &stderr
	runErr := cmd.Run()
	if err := f.Close(); err != nil {
		t.Fatalf("close %s: %v", out, err)
	}
	if ctx.Err() != nil {
		t.Fatalf("python3 -I -B %s did not finish within %s", model, runTimeout)
	}
	got := readFile(t, out)
	want := readFile(t, runLogPath)
	if got != want {
		t.Errorf("the model's output differs from %s (rewrite it with `task adr:191:model`):\n%s",
			runLogPath, lineDiff("run", got, runLogPath, want))
	}
	if runErr != nil {
		t.Errorf("python3 -I -B %s: %v\nstderr:\n%s", model, runErr, stderr.String())
	}
}
