package runview

import (
	"context"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
)

func TestBuildRunnerCmdCarriesUnlimitedWorkflowOnRunAndResume(t *testing.T) {
	for _, command := range []runnerCommand{runnerCommandRun, runnerCommandResume} {
		cmd, err := buildRunnerCmd(context.Background(), "/bin/true", detachedSpec{
			Command: command, RunID: "run-1", FilePath: "wf.bot",
			Budget: &ir.BudgetOverrides{UnlimitedWorkflow: true, MaxParallelBranches: 1},
		})
		if err != nil {
			t.Fatalf("buildRunnerCmd(%s): %v", command, err)
		}
		joined := strings.Join(cmd.Args, " ")
		if !strings.Contains(joined, "--unlimited-workflow-budget") || !strings.Contains(joined, "--max-parallel-branches 1") {
			t.Fatalf("%s args = %q", command, joined)
		}
	}
}

// The studio server's detached runner passes an automatic resume on to the
// subprocess: its attempt records a capacity retry, as the in-process
// resume's does (ADR-184; review round 3, F2c). Only a resume carries it.
// Mutation: drop the flag from the argv.
func TestBuildRunnerCmdCarriesAnAutomaticResume(t *testing.T) {
	cmd, err := buildRunnerCmd(context.Background(), "/bin/true", detachedSpec{Command: runnerCommandResume, RunID: "run-1", FilePath: "wf.bot", Automatic: true})
	if err != nil {
		t.Fatalf("buildRunnerCmd: %v", err)
	}
	if joined := strings.Join(cmd.Args, " "); !strings.Contains(joined, " --automatic") {
		t.Fatalf("an automatic resume's args = %q, want --automatic", joined)
	}
	cmd, err = buildRunnerCmd(context.Background(), "/bin/true", detachedSpec{Command: runnerCommandResume, RunID: "run-1", FilePath: "wf.bot"})
	if err != nil {
		t.Fatalf("buildRunnerCmd: %v", err)
	}
	if joined := strings.Join(cmd.Args, " "); strings.Contains(joined, "--automatic") {
		t.Fatalf("an operator's resume's args = %q, want no --automatic", joined)
	}
}
