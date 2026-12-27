package bots

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/gittest"
)

// The oracle program answers from several places, and its node's stdout owes
// the schema it declares on each of them (#4658): the refusal it takes before
// the gate runs, the extension ledger's listing, its verdict and its own
// refusals are built on the one seed (`empty_report`), and nothing it hands to
// a print is an object literal any more. These tests stand each path up and
// judge the bytes it printed with the engine's own check — the catalogue's
// reading (internal/sweep/catalogcorpus) names a literal that lacks a field,
// and a report built before it is printed is the one thing it cannot read.

// oracleNodeScript binds oracle_run's vars the way the engine does and writes
// the program under tmp: the node as python receives it, its GM_MODE forced to
// `gate` by its own preamble.
func oracleNodeScript(t *testing.T, ws, tmp string) string {
	t.Helper()
	body := toolScript(t, "golden-master/main.bot", "oracle_run")
	for ref, val := range map[string]string{
		"{{vars.workspace_dir}}":  strconv.Quote(ws),
		"{{vars.oracle_dir}}":     strconv.Quote(".golden-master"),
		"{{vars.mutation_floor}}": "90",
	} {
		body = strings.ReplaceAll(body, ref, val)
	}
	if i := strings.Index(body, "{{"); i >= 0 {
		t.Fatalf("unresolved template ref in oracle_run near %q", body[i:min(i+40, len(body))])
	}
	script := filepath.Join(tmp, "oracle_run.py")
	if err := os.WriteFile(script, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return script
}

// oracleAnswer runs one program from ws and returns its exit code with what
// it printed: exactly one JSON object, or the test ends. The readers of the
// harness's stdout parse its last line (extend.bot, modernize) or all of it
// (extension_provenance_test.go) — a second line breaks the second reader,
// so the bytes are held to the shape both read.
func oracleAnswer(t *testing.T, script, ws string, env ...string) (int, []byte) {
	t.Helper()
	cmd := exec.Command("python3", script)
	cmd.Dir = ws
	// No GM_* of the operator's reaches the program: the harness drops them
	// for its own doubles, for the reason it states there.
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GM_") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(cmd.Env, env...)
	out, err := cmd.Output()
	exit := 0
	if err != nil {
		ee, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatalf("%s did not execute: %v (out %q)", filepath.Base(script), err, out)
		}
		exit = ee.ExitCode()
	}
	// One line: the newline print ends it with is the only one.
	answer := strings.TrimSuffix(string(out), "\n")
	var object map[string]any
	if answer == "" || strings.Contains(answer, "\n") || json.Unmarshal([]byte(answer), &object) != nil {
		t.Fatalf("%s printed %q, not one JSON object", filepath.Base(script), out)
	}
	return exit, out
}

// oracleField reads one field of an answer oracleAnswer returned.
func oracleField(t *testing.T, out []byte, field string) any {
	t.Helper()
	var answer map[string]any
	if err := json.Unmarshal(out, &answer); err != nil {
		t.Fatalf("the answer is not a JSON object: %v (out %q)", err, out)
	}
	return answer[field]
}

// assertNotAVerdict holds an answer that is no gate's verdict to the two
// fields the gate's conjunction reads first (`converged` in main.bot reads
// `stable` and `noop_silent`) and to a score of nothing: a refusal, a listing
// and the ledger's verdict never converge.
func assertNotAVerdict(t *testing.T, out []byte) {
	t.Helper()
	for field, want := range map[string]any{"stable": false, "noop_silent": false, "score_pct": float64(0)} {
		if got := oracleField(t, out, field); got != want {
			t.Errorf("%s = %v, want %v — an answer that is no verdict must not read as one (out %s)", field, got, want, out)
		}
	}
}

// TestOracleRunRefusalCarriesEveryDeclaredField stands oracle_run up on the
// refusals its own preamble lets it take: a config named in the environment
// and refused before the gate runs (`GM_CONFIG` set and empty, or naming a
// path), and the first refusal after it (a workspace with no oracle yet).
// Measured before #4658: the first two printed `{"mode", "log_tail"}` and
// exited 1 — twenty-one of the schema's twenty-two fields absent on the
// node's stdout, seen by no replayed run because a campaign only meets them
// through an inherited variable.
func TestOracleRunRefusalCarriesEveryDeclaredField(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not on PATH")
	}
	ws := t.TempDir()
	script := oracleNodeScript(t, ws, t.TempDir())
	for _, tc := range []struct {
		name, env, refuses string
		exit               int
	}{
		{"a config named and empty", "GM_CONFIG=", "GM_CONFIG is set but empty", 1},
		{"a config named as a path", "GM_CONFIG=/elsewhere/config.json", "is a path", 1},
		{"no oracle yet in the workspace", "", "config.json is missing", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := []string{}
			if tc.env != "" {
				env = append(env, tc.env)
			}
			exit, out := oracleAnswer(t, script, ws, env...)
			if exit != tc.exit {
				t.Fatalf("exit %d, want %d (out %s)", exit, tc.exit, out)
			}
			assertEveryDeclaredField(t, "golden-master/main.bot", "oracle_run", out)
			assertNotAVerdict(t, out)
			if tail, _ := oracleField(t, out, "log_tail").(string); !strings.Contains(tail, tc.refuses) {
				t.Fatalf("the refusal does not say what it refused: log_tail %q (out %s)", tail, out)
			}
			if mode, _ := oracleField(t, out, "mode").(string); mode != "gate" {
				t.Fatalf("the node ran %q: its preamble forces `gate`", mode)
			}
		})
	}
}

// TestOracleHarnessExtensionAnswersCarryEveryDeclaredField stands the
// standalone harness up — the body oracle_run carries, held byte-identical to
// it by TestGoldenMasterHarnessCopiesStayInSync — on the two modes a verifier
// calls it by (`extensions`, `extend-verify`): the listing, the verdict and
// each refusal. Measured before #4658: `{"pending"}`, `{"error"}` and a bare
// verdict; the readers hold `pending`, `error`, `acted`, `ok_paths` and
// `provenance`, which are pinned here beside the fields.
func TestOracleHarnessExtensionAnswersCarryEveryDeclaredField(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not on PATH")
	}
	harness, err := filepath.Abs("golden-master/oracle-harness.py")
	if err != nil {
		t.Fatal(err)
	}
	// A repository whose net carries one pending extension request, and a net
	// that carries none.
	ws := t.TempDir()
	gittest.InitRepo(t, ws)
	gm := filepath.Join(ws, ".golden-master")
	if err := os.MkdirAll(gm, 0o755); err != nil {
		t.Fatal(err)
	}
	ledger := "<!-- iterion:extension-request\n" + `{"id": "E-1", "lot": "L1"}` + "\n-->\n"
	for name, body := range map[string]string{"corpus.json": `{"entries": []}`, "EXTENSIONS.md": ledger} {
		if err := os.WriteFile(filepath.Join(gm, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gittest.Run(t, ws, "add", "-A")
	gittest.Run(t, ws, "commit", "-q", "-m", "net")
	bare := t.TempDir()

	type answer struct {
		Error          *string `json:"error"`
		Acted          []any   `json:"acted"`
		OKPaths        []any   `json:"ok_paths"`
		Provenance     string  `json:"provenance"`
		Pending        []any   `json:"pending"`
		PendingInField []any   `json:"pending_extensions"`
		LogTail        string  `json:"log_tail"`
	}
	var request = []any{map[string]any{"id": "E-1", "lot": "L1"}}
	for _, tc := range []struct {
		name, mode, net string
		env             []string
		exit            int
	}{
		{"the listing, no ledger", "extensions", bare, nil, 0},
		{"the listing, one pending request", "extensions", ".golden-master", nil, 0},
		{"the verdict, no base named", "extend-verify", ".golden-master", nil, 1},
		{"a certificate the judge cannot read", "extend-verify", ".golden-master",
			[]string{"GM_BASE=HEAD", "GM_ACTED_BLOBS=not-a-pair"}, 1},
		{"the verdict", "extend-verify", ".golden-master", []string{"GM_BASE=HEAD"}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := append([]string{"GM_MODE=" + tc.mode, "GM_WORKSPACE=" + ws, "GM_DIR=" + tc.net}, tc.env...)
			exit, out := oracleAnswer(t, harness, ws, env...)
			if exit != tc.exit {
				t.Fatalf("exit %d, want %d (out %s)", exit, tc.exit, out)
			}
			assertEveryDeclaredField(t, "golden-master/main.bot", "oracle_run", out)
			assertNotAVerdict(t, out)
			var a answer
			if err := json.Unmarshal(out, &a); err != nil {
				t.Fatalf("not an answer: %v (out %s)", err, out)
			}
			switch tc.mode {
			case "extensions":
				if a.Error != nil {
					t.Fatalf("the listing refused: %v (out %s)", *a.Error, out)
				}
				want := []any{}
				if tc.net == ".golden-master" {
					want = request
				}
				for field, got := range map[string][]any{"pending": a.Pending, "pending_extensions": a.PendingInField} {
					if !reflect.DeepEqual(got, want) {
						t.Fatalf("%s = %v, want %v — extend.bot and modernize read `pending` (out %s)", field, got, want, out)
					}
				}
				if !strings.HasPrefix(a.LogTail, "MODE=extensions") {
					t.Fatalf("log_tail does not say what ran: %q", a.LogTail)
				}
			default:
				if tc.exit == 1 {
					if a.Error == nil || *a.Error == "" || a.LogTail != *a.Error {
						t.Fatalf("the refusal names no error, or its log_tail differs from it: %+v (out %s)", a, out)
					}
				} else {
					if a.Error != nil || a.Provenance != "legacy" || len(a.Acted) != 0 || len(a.OKPaths) != 0 || !strings.HasPrefix(a.LogTail, "MODE=extend-verify") {
						t.Fatalf("not the verdict modernize and extend.bot read: %+v (out %s)", a, out)
					}
				}
			}
		})
	}
}

// TestSyncHarnessRefusalCarriesEveryDeclaredField stands sync_harness up on
// its first refusal — no net to sync into. The node's flagged sites
// (#4658) sat in the harness inlined below its driver, which exits before the
// body runs; what reaches the node's stdout is the driver's own answer, and
// this is it, judged.
func TestSyncHarnessRefusalCarriesEveryDeclaredField(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not on PATH")
	}
	out, exit := runSyncNode(t, "sync_harness", t.TempDir(), nil)
	if exit != 1 || !strings.Contains(strings.ToLower(string(out)), "no net at") {
		t.Fatalf("exit %d, want the refusal of a workspace with no net (out %s)", exit, out)
	}
	assertEveryDeclaredField(t, "golden-master/sync-harness.bot", "sync_harness", out)
	if changed, _ := oracleField(t, out, "changed").(bool); changed {
		t.Fatalf("a refusal wrote nothing: changed=true (out %s)", out)
	}
}

// TestOracleBenchCrashRecordIsOneLineAndNoReport drives the one object the
// program writes that is not a report — the selftest's record of a crash in
// one of its benches — through the function its three benches share. It is
// no report on purpose: a crash record carrying the report's default values
// would satisfy a check written on them, where the bare record fails it. The
// catalogue's reading saw it while a print handed it to the buffer; written
// there directly it is out of every reading's sight, so it is executed here.
func TestOracleBenchCrashRecordIsOneLineAndNoReport(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not on PATH")
	}
	harness, err := filepath.Abs("golden-master/oracle-harness.py")
	if err != nil {
		t.Fatal(err)
	}
	// The bench's own reading of its buffer: the last line that opens a brace.
	const program = `
import importlib.util, io, json, sys
spec = importlib.util.spec_from_file_location("oracle", sys.argv[1])
oracle = importlib.util.module_from_spec(spec)
spec.loader.exec_module(oracle)
out = io.StringIO()
oracle.bench_crash_record(out, ValueError("boom"))
lines = out.getvalue().splitlines()
print(json.dumps({"closed": out.getvalue().endswith("\n"), "lines": lines,
                  "record": json.loads([l for l in lines if l.startswith("{")][-1])}))
`
	cmd := exec.Command("python3", "-c", program, harness)
	cmd.Dir = t.TempDir()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("the crash record did not write: %v\n%s", err, out)
	}
	var got struct {
		Closed bool           `json:"closed"`
		Lines  []string       `json:"lines"`
		Record map[string]any `json:"record"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("not the bench's reading: %v (out %s)", err, out)
	}
	if !got.Closed || len(got.Lines) != 1 {
		t.Fatalf("the crash record is not one closed line — the bench reads the last line of its buffer that opens a brace: %+v", got)
	}
	if len(got.Record) != 1 || got.Record["log_tail"] != "CRASH ValueError: boom" {
		t.Fatalf("the crash record is %v, want exactly that one field: it is no report — a crash record carrying the report's default values would satisfy a check written on them", got.Record)
	}
}

// TestOracleSelftestGoesRedWhenABenchCrashes stands the selftest up with
// main() raising in every bench that calls it, and holds what the three
// benches owe on that day: the crash is caught and written as the bench's
// record — one record per call, never a traceback out of the bench — and
// every check that reads a bench's report goes red, by what the record
// lacks. Measured on this fixture: 9 calls of main(), 9 records, 9 checks
// failing across the three benches (7c-j, 7c-aa, 7c-q); the report prints
// what each check observed, so the crash's own text is not in it.
func TestOracleSelftestGoesRedWhenABenchCrashes(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not on PATH")
	}
	harness, err := filepath.Abs("golden-master/oracle-harness.py")
	if err != nil {
		t.Fatal(err)
	}
	const program = `
import importlib.util, sys
spec = importlib.util.spec_from_file_location("oracle", sys.argv[1])
oracle = importlib.util.module_from_spec(spec)
spec.loader.exec_module(oracle)
counts = {"calls": 0, "records": 0}
record = oracle.bench_crash_record
def counted_record(out, exc):
    counts["records"] += 1
    return record(out, exc)
oracle.bench_crash_record = counted_record
def crash():
    counts["calls"] += 1
    raise ValueError("boom in a bench")
oracle.main = crash
rc = oracle._selftest()
sys.stdout.write("COUNTS calls=%d records=%d\n" % (counts["calls"], counts["records"]))
raise SystemExit(rc)
`
	cmd := exec.Command("python3", "-c", program, harness)
	cmd.Dir = t.TempDir()
	for _, kv := range os.Environ() { // the selftest drops GM_* for its doubles: none reaches it here either
		if !strings.HasPrefix(kv, "GM_") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	out, err := cmd.CombinedOutput()
	ee, isExit := err.(*exec.ExitError)
	if !isExit || ee.ExitCode() != 1 {
		t.Fatalf("a selftest whose benches all crash must fail on its own count (exit 1): %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "ECHOUENT") || strings.Contains(string(out), "Traceback") {
		t.Fatalf("a crash left a bench as a traceback instead of its record, or the selftest did not reach its count:\n%s", out)
	}
	for _, bench := range []string{"7c-j", "7c-aa", "7c-q"} {
		if !strings.Contains(string(out), "\n  "+bench+" ") {
			t.Fatalf("no failing check of the %s bench in the report: it passed one on a crashed report, or its checks were renamed — %s", bench, out)
		}
	}
	var calls, records int
	at := strings.Index(string(out), "COUNTS calls=")
	if at < 0 {
		t.Fatalf("the benches did not report their count:\n%s", out)
	}
	if _, err := fmt.Sscanf(string(out[at:]), "COUNTS calls=%d records=%d", &calls, &records); err != nil {
		t.Fatalf("the benches' count does not read: %v\n%s", err, out)
	}
	if calls == 0 || records != calls {
		t.Fatalf("%d call(s) of main() in the benches left %d record(s): every crash a bench catches is written as its record — a handler that swallows it leaves the bench reading a report of nothing", calls, records)
	}
}
