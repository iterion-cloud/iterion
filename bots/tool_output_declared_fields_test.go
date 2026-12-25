package bots

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/gittest"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
)

// A tool node's stdout is judged against the schema it declares (#3047): the
// engine checks every declared field, warns by default
// (`node_output_schema_mismatch`) and fails the node in strict mode
// (TOOL_FAILED_PERMANENT for a tool). The static reading in
// internal/sweep/catalogcorpus names a recipe whose print SITES lack a field.
// These tests stand the real command up, the way a tool node runs, and judge
// the bytes it printed with the engine's own check — on the refusals a run
// only takes on a bad day, and on one node that could not run at all.

// assertEveryDeclaredField judges a node's printed stdout against its schema
// with the engine's check (model.OutputSchemaMismatchFields): a field that is
// absent or mistyped is named, its value never quoted.
func assertEveryDeclaredField(t *testing.T, rel, node string, out []byte) {
	t.Helper()
	wf := readOnlyCatalogWorkflow(t, rel)
	raw, ok := wf.Nodes[node]
	if !ok {
		t.Fatalf("%s: no %s node", rel, node)
	}
	tn, ok := raw.(*ir.ToolNode)
	if !ok {
		t.Fatalf("%s: %s is %T, want *ir.ToolNode", rel, node, raw)
	}
	schema := wf.Schemas[tn.OutputSchema]
	if schema == nil {
		t.Fatalf("%s: %s declares no output schema", rel, node)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("%s: %s did not print a JSON object: %v (out %q)", rel, node, err, out)
	}
	if missing := model.OutputSchemaMismatchFields(got, schema); len(missing) > 0 {
		t.Errorf("%s: %s prints a %s lacking %s. Strict output validation (ITERION_STRICT_OUTPUT_VALIDATION) fails the node on it, and the advisory node_output_schema_mismatch fires on every run that takes this path.",
			rel, node, tn.OutputSchema, strings.Join(missing, ", "))
	}
}

// expandVerifyRunVars threads the vars a verify_run reads into its command,
// the way a campaign run does. The values are the benign ones: no matrix, no
// target, a timeout the test never reaches.
func expandVerifyRunVars(cmd, ws, scratch string) string {
	r := strings.NewReplacer(
		"{{vars.workspace_dir}}", ws,
		"{{vars.scratch_dir}}", scratch,
		"{{vars.verify_timeout_s}}", "600",
		"{{vars.matrix_path}}", "",
		"{{vars.target}}", "",
	)
	return r.Replace(cmd)
}

// TestScanADRsPrintsItsDeclaredFields stands adr-cartograph's scan_adrs up
// under bash, the way a tool node runs, on a repository with no ADR yet — its
// first case.
//
// Measured 2026-12-24: since 2026-10-06 (3127c32f91) the node answered
// `SyntaxError: '[' was never closed` on EVERY run. Its program is a shell
// double-quoted python -c, and an f-string's `"` inside it ended the program
// there: bash handed python two lines and a half, and the rest of the
// program became arguments. No guard read the program the shell hands over,
// and no test stood the command up — a compile-clean recipe that cannot run.
func TestScanADRsPrintsItsDeclaredFieldsUnderBash(t *testing.T) {
	for _, bin := range []string{"bash", "python3", "git"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not on PATH", bin)
		}
	}
	ws := t.TempDir()
	gittest.Run(t, ws, "init", "-q")
	adrDir := filepath.Join(ws, "docs", "adr")
	if err := os.MkdirAll(adrDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := strings.NewReplacer(
		"{{vars.workspace_dir}}", ws,
		"{{vars.adr_dir}}", adrDir,
		"{{vars.audit_cache_path}}", "",
		"{{vars.diff_since}}", "",
		"{{vars.bundle_self_path}}", "",
		"{{vars.excluded_dirs}}", "",
		"{{vars.scope_notes}}", "",
	).Replace(toolCommand(t, "adr-cartograph/main.bot", "scan_adrs"))
	c := exec.Command("bash", "-c", cmd)
	c.Dir = ws
	out, err := c.Output()
	if err != nil {
		t.Fatalf("scan_adrs did not run (a repository with no ADR is its first case): %v\nstdout: %s", err, out)
	}
	assertEveryDeclaredField(t, "adr-cartograph/main.bot", "scan_adrs", out)
}

// TestVerifyRunRefusalsCarryEveryDeclaredField runs the two deterministic
// refusals of test-coverage and e2e-coverage's verify_run — a verify script
// that pipes its gate into a filter, and a dirty tree — and judges what they
// print. The campaign only meets them on a bad day, which is why a schema that
// grew a field left them behind: both refused with an object that lacked it
// (#3047). A refusal is a verdict too, and owes every declared field.
func TestVerifyRunRefusalsCarryEveryDeclaredField(t *testing.T) {
	for _, bin := range []string{"python3", "git", "sh"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not on PATH", bin)
		}
	}
	benign := "#!/bin/sh\nset -e\necho ok\n"
	masked := "#!/bin/sh\nset -e\nfalse 2>&1 | tail -10\necho EXIT=0\n"
	for _, rel := range []string{"test-coverage/main.bot", "e2e-coverage/main.bot"} {
		cmd := toolCommand(t, rel, "verify_run")
		t.Run(rel+"/masked_pipeline", func(t *testing.T) {
			ws, scratch := t.TempDir(), t.TempDir()
			gittest.Run(t, ws, "init", "-q")
			if err := os.WriteFile(filepath.Join(scratch, "verify.sh"), []byte(masked), 0o755); err != nil {
				t.Fatal(err)
			}
			out, err := exec.Command("sh", "-c", expandVerifyRunVars(cmd, ws, scratch)).Output()
			if err != nil {
				t.Fatalf("verify_run did not execute: %v (out %q)", err, out)
			}
			assertRefusalCarriesItsFields(t, rel, out, 5)
		})
		t.Run(rel+"/dirty_tree", func(t *testing.T) {
			ws, scratch := t.TempDir(), t.TempDir()
			gittest.Run(t, ws, "init", "-q")
			if err := os.WriteFile(filepath.Join(ws, "README.md"), []byte("uncommitted mid-pass edit\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(scratch, "verify.sh"), []byte(benign), 0o755); err != nil {
				t.Fatal(err)
			}
			out, err := exec.Command("sh", "-c", expandVerifyRunVars(cmd, ws, scratch)).Output()
			if err != nil {
				t.Fatalf("verify_run did not execute: %v (out %q)", err, out)
			}
			assertRefusalCarriesItsFields(t, rel, out, 2)
		})
	}
}

// assertRefused reads a refusal: not passed, the exit code the refusal owns,
// and every declared field of the node's schema.
func assertRefusalCarriesItsFields(t *testing.T, rel string, out []byte, exitCode int) {
	t.Helper()
	var verdict struct {
		Passed   bool `json:"passed"`
		ExitCode int  `json:"exit_code"`
	}
	if err := json.Unmarshal(out, &verdict); err != nil {
		t.Fatalf("%s: verify_run did not print a verdict: %v (out %q)", rel, err, out)
	}
	if verdict.Passed || verdict.ExitCode != exitCode {
		t.Fatalf("%s: want the refusal that exits %d, got %+v", rel, exitCode, verdict)
	}
	assertEveryDeclaredField(t, rel, "verify_run", out)
}
