package cli_test

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/clitest"
	"github.com/iterion-cloud/iterion/internal/detecttest"
	"github.com/iterion-cloud/iterion/internal/stdiotest"
	"github.com/iterion-cloud/iterion/pkg/cli"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// The parent and its child both miss the same selector. Only the root
// warns, and a resume names only the new flag even though it also applies
// the launch rows read from the run.
func TestLaunchRowWarnings_RunAndResumeWithSubbot(t *testing.T) {
	detecttest.StageClaudeCodeHost(t)
	tr := newLaunchRowsTree(t)
	const id = "launch-row-warnings"
	p, out := clitest.NewTestPrinter(cli.OutputHuman)
	stderr := stdiotest.Run(t, &os.Stderr, func() {
		err := cli.RunRun(t.Context(), cli.RunOptions{
			File: tr.parentPath, StoreDir: tr.storeDir, RunID: id,
			ModelFor: []string{"actt=openai/gpt-6-sol"}, BackendFor: []string{"actt=claw"},
		}, p)
		if err == nil || tr.load(t, id).Status != store.RunStatusFailedResumable {
			t.Fatal("expected the child's gate to fail and leave the parent resumable")
		}
	})
	if rows := tr.child(t, id).ModelOverrides; len(rows) == 0 || rows[0].Selector != "actt" {
		t.Fatal("the child must inherit the unmatched row")
	}
	check := func(selector, stderr string) {
		t.Helper()
		const prefix = "the launch's own override row"
		if strings.Count(out.String(), prefix) != 1 || !strings.Contains(out.String(), prefix+` "`+selector+`" matches no node`) ||
			!strings.Contains(out.String(), "still folds into every subbot child") || strings.Contains(stderr, prefix) {
			t.Errorf("want one root warning for %q and no child warning, got %d on printer and %d on stderr", selector, strings.Count(out.String(), prefix), strings.Count(stderr, prefix))
		}
	}
	check("actt", stderr)

	out.Reset()
	stderr = stdiotest.Run(t, &os.Stderr, func() {
		err := cli.RunResumeWithFile(t.Context(), tr.parentPath, cli.ResumeOptions{
			RunID: id, StoreDir: tr.storeDir, EffortFor: []string{"resume_typo=high"},
		}, p)
		if err == nil || tr.load(t, id).Status != store.RunStatusFailedResumable {
			t.Fatal("the child's gate should still fail on resume")
		}
	})
	check("resume_typo", stderr)
}

func TestLaunchRowWarnings_ExactAndGlobAreQuietAndJSONStaysValid(t *testing.T) {
	detecttest.StageClaudeCodeHost(t)
	path := writeFixture(t, t.TempDir(), "review.bot", minimalWorkflow)
	p, out := clitest.NewTestPrinter(cli.OutputJSON)
	stderr := stdiotest.Run(t, &os.Stderr, func() {
		err := cli.RunRun(t.Context(), cli.RunOptions{
			File: path, StoreDir: t.TempDir(), Executor: &approveExecutor{}, Sandbox: noSandbox,
			ModelFor:   []string{"reviewer=test-model", "reviwer_*=test-model"},
			BackendFor: []string{"review*=claw", "other_typo=claw"},
		}, p)
		if err != nil {
			t.Fatal(err)
		}
	})
	if !json.Valid(out.Bytes()) {
		t.Fatal("warnings must leave the JSON result intact")
	}
	const prefix = "the launch's own override row"
	if strings.Count(stderr, prefix) != 2 || !strings.Contains(stderr, prefix+` "reviwer_*"`) || !strings.Contains(stderr, prefix+` "other_typo"`) {
		t.Errorf("want warnings only for the two typos, got %d warnings", strings.Count(stderr, prefix))
	}
}
