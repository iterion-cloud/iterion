package runner

import (
	"testing"

	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/dsl/parser/parsertest"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// newRefusedSpend runs a one-node workflow whose tool node prints stdout as
// its output, under a 1000-token cap, wired as the runner wires its engine,
// and returns the failure the engine ends on.
func newRefusedSpend(t *testing.T, stdout string) *identicalToolFailure {
	t.Helper()
	// The code under test gets a home and a temp dir the test owns.
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TMPDIR", t.TempDir())
	pr := parsertest.Parse("refused_spend.bot", "tool spend:\n  command: `printf '%s' '"+stdout+"'`\n\n"+
		"workflow w:\n  worktree: none\n  sandbox: none\n  entry: spend\n  budget:\n    max_tokens: 1000\n  spend -> done\n")
	cr := ir.Compile(pr.File)
	for _, d := range cr.Diagnostics {
		if d.Severity == ir.SeverityError {
			t.Fatalf("fixture does not compile: %s", d.Error())
		}
	}
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	f := &identicalToolFailure{st: st, wf: cr.Workflow, workDir: t.TempDir(), runID: "run-refused-spend"}
	f.err = f.engine(t).Run(t.Context(), f.runID, nil)
	if f.err == nil {
		t.Fatal("scenario broken: the node declares a spend no counter can hold and the run did not fail")
	}
	return f
}

// A node whose output declares a spend no budget counter can hold ends its run
// SPEND_REFUSED, and the same output is refused the same way on every attempt.
// The engine's own error — a compiled .bot, the production executor and
// recipes, a real shell — is acked, never naked into redeliveries that would
// each be refused again until the DLQ park replaced the diagnosis; and a
// redelivery that reaches the parked run anyway synthesises no resume.
func TestARefusedSpendIsAckedNotRedelivered(t *testing.T) {
	for _, stdout := range []string{`{"_tokens": -5000}`, `{"_tokens": 1e300}`} {
		t.Run(stdout, func(t *testing.T) {
			f := newRefusedSpend(t, stdout)
			out := classifyExecResult(f.err, f.runID)
			if out.action != actionAck || out.finalStatus != "deterministic_failure" {
				t.Fatalf("delivery = %v (op %s, status %s), want the deterministic ack — a nak redelivers a refusal that can only repeat: %v", out.action, out.op, out.finalStatus, f.err)
			}
			if code := refusalCode(f.err); code != store.FailureSpendRefused {
				t.Errorf("the code the timeline would carry = %q, want %s", code, store.FailureSpendRefused)
			}
			if !bankableStatus(out.finalStatus) || !recordsRetrySkipped(out.finalStatus, "") {
				t.Errorf("finalStatus %q is not banked or records no run_retry_skipped", out.finalStatus)
			}
			run, err := f.st.LoadRun(t.Context(), f.runID)
			if err != nil {
				t.Fatal(err)
			}
			if run.Status != store.RunStatusFailedResumable || run.FailureCode != store.FailureSpendRefused {
				t.Fatalf("the engine left the run %s/%s, want %s/%s", run.Status, run.FailureCode, store.RunStatusFailedResumable, store.FailureSpendRefused)
			}
			redelivery := &queue.RunMessage{RunID: f.runID}
			if d := dispositionForStatus(redelivery, run); d.proceed || redelivery.Resume != nil || d.action != actionAck {
				t.Errorf("a redelivery proceeds (proceed=%v, resume synthesised=%v, action %v, op %s) on a run parked %s", d.proceed, redelivery.Resume != nil, d.action, d.op, run.FailureCode)
			}
		})
	}
}
