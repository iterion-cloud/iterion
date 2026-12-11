package cli

import (
	"context"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/retrypolicy"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// capacityParkExecutor fails its first call with a capacity code, then
// succeeds.
type capacityParkExecutor struct {
	code  runtime.ErrorCode
	calls int
}

func (x *capacityParkExecutor) Execute(context.Context, ir.Node, map[string]any) (map[string]any, error) {
	x.calls++
	if x.calls == 1 {
		return nil, &runtime.RuntimeError{Code: x.code, Message: "the provider's capacity is spent"}
	}
	return map[string]any{}, nil
}

// `--auto-resume` re-drives a capacity park as the platform does: the
// attempt it opens is a capacity retry, the cause a cloud redelivery or the
// sweeper names for the same park (ADR-184; review round 3, F2a). Mutation:
// resume without naming the park's cause.
func TestAutoResumeOfACapacityParkIsACapacityRetry(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TMPDIR", t.TempDir())
	wf := &ir.Workflow{
		Name:  "auto_resume_cause",
		Entry: "step1",
		Nodes: map[string]ir.Node{
			"step1": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "step1"}},
			"done":  &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}},
		},
		Edges: []*ir.Edge{{From: "step1", To: "done"}},
	}
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	x := &capacityParkExecutor{code: runtime.ErrCodeRateLimited}
	eng := runtime.New(wf, st, x, runtime.WithWorkDir(t.TempDir()), runtime.WithSandboxOverride("none"), runtime.WithLogger(iterlog.Nop()))
	const runID = "run-auto-resume-cause"
	runErr := eng.Run(t.Context(), runID, nil)
	if runErr == nil {
		t.Fatal("scenario broken: the first call fails and the run did not")
	}
	r, err := st.LoadRun(t.Context(), runID)
	if err != nil || r.Status != store.RunStatusFailedResumable || r.FailureCode != store.FailureRateLimited {
		t.Fatalf("scenario broken: run %v %+v, want failed_resumable RATE_LIMITED", err, r)
	}
	if err := autoResumeLoop(t.Context(), eng, st, runID, autoResumeConfig{MaxAttempts: 1, Retry: retrypolicy.Policy{MaxWait: "1ms"}}, runErr, iterlog.Nop()); err != nil {
		t.Fatalf("the auto-resume did not recover the run: %v", err)
	}
	after, err := st.LoadRun(t.Context(), runID)
	if err != nil || len(after.Attempts) != 2 {
		t.Fatalf("run %v with %d attempt(s), want 2", err, len(after.Attempts))
	}
	if got := after.Attempts[1].Cause; got == nil || got.Kind != store.AttemptCapacityRetry {
		t.Fatalf("the auto-resume's attempt opened with %+v, want %s", got, store.AttemptCapacityRetry)
	}
}
