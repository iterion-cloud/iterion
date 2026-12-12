package runtime

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/sandbox"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// lastAttemptCause is the cause the run's last attempt carries.
func lastAttemptCause(t *testing.T, s store.RunStore, runID string) *store.AttemptCause {
	t.Helper()
	r := mustLoadRun(t, s, runID)
	if len(r.Attempts) == 0 {
		t.Fatalf("run %s has no attempt", runID)
	}
	return r.Attempts[len(r.Attempts)-1].Cause
}

// lastResumedCause is the cause the run's last run_resumed carries.
func lastResumedCause(t *testing.T, s store.RunStore, runID string) map[string]any {
	t.Helper()
	resumed := eventsOf(t, s, runID, store.EventRunResumed)
	if len(resumed) == 0 {
		t.Fatalf("run %s has no run_resumed", runID)
	}
	c, _ := resumed[len(resumed)-1].Data[resumeCauseKey].(map[string]any)
	return c
}

// Each attempt says why it was opened, in the attempt the producer recorded
// (ADR-184): a launch is started; a cold resume after an answer names the
// gate, its interaction and when the run paused there; a trigger's explicit
// cause wins over the path's, keeping its gate.
func TestAttemptCause_eachProducerWritesItsCause(t *testing.T) {
	f := newWarmFixture(t)
	ctx := context.Background()
	const runID = "run-cause-answer"
	if err := f.engine(scratchWorkflow()).Run(ctx, runID, nil); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("Run: %v", err)
	}
	if c := lastAttemptCause(t, f.s, runID); c == nil || c.Kind != store.AttemptStarted {
		t.Fatalf("launch attempt cause %+v, want started", c)
	}
	paused := mustLoadRun(t, f.s, runID)
	if paused.Checkpoint == nil || paused.Checkpoint.PausedAt == nil {
		t.Fatalf("the pause recorded no time: %+v", paused.Checkpoint)
	}
	if err := f.engine(scratchWorkflow()).Resume(ctx, runID, map[string]any{"ok": true}); err != nil {
		t.Fatalf("cold resume: %v", err)
	}
	c := lastAttemptCause(t, f.s, runID)
	if c == nil || c.Kind != store.AttemptResumedAfterAnswer || c.NodeID != "gate" || c.InteractionID != paused.Checkpoint.InteractionID || c.Warm {
		t.Fatalf("resume attempt cause %+v, want resumed_after_answer at gate %q, cold", c, paused.Checkpoint.InteractionID)
	}
	if c.PausedAt == nil || !c.PausedAt.Equal(*paused.Checkpoint.PausedAt) {
		t.Fatalf("resume attempt paused_at %v, want the pause's %v", c.PausedAt, paused.Checkpoint.PausedAt)
	}
	if ev := lastResumedCause(t, f.s, runID); ev["kind"] != string(store.AttemptResumedAfterAnswer) || ev["node_id"] != "gate" {
		t.Fatalf("run_resumed cause %v, want the attempt's", ev)
	}

	const recovered = "run-cause-recovered"
	if err := f.engine(scratchWorkflow()).Run(ctx, recovered, nil); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("Run: %v", err)
	}
	if err := f.engine(scratchWorkflow(), WithResumeCause(store.AttemptRecovered)).Resume(ctx, recovered, map[string]any{"ok": true}); err != nil {
		t.Fatalf("recovered resume: %v", err)
	}
	// A recovery closes no pause: the gate's time is the answer's, not its.
	if c := lastAttemptCause(t, f.s, recovered); c == nil || c.Kind != store.AttemptRecovered || c.NodeID != "gate" || c.PausedAt != nil {
		t.Fatalf("recovered attempt cause %+v, want recovered at gate, no pause", c)
	}
}

// A warm continuation opens no attempt; its run_resumed carries the same
// cause, warm.
func TestAttemptCause_aWarmContinuationSaysItOnItsResume(t *testing.T) {
	f := newWarmFixture(t)
	ctx := context.Background()
	const runID = "run-cause-warm"
	holder := &recordingHolder{take: true}
	if err := f.engine(scratchWorkflow(), WithWarmHolder(holder)).Run(ctx, runID, nil); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("Run: %v", err)
	}
	r := mustLoadRun(t, f.s, runID)
	if err := f.engine(scratchWorkflow(), WithAdoptedSandbox(holder.last(t)), WithInPlaceResume(InPlaceResume{ExpectedCASVersion: r.CASVersion})).Resume(ctx, runID, map[string]any{"ok": true}); err != nil {
		t.Fatalf("warm continuation: %v", err)
	}
	if got := len(mustLoadRun(t, f.s, runID).Attempts); got != len(r.Attempts) {
		t.Fatalf("%d attempt(s) after the continuation, want %d", got, len(r.Attempts))
	}
	if ev := lastResumedCause(t, f.s, runID); ev["kind"] != string(store.AttemptResumedAfterAnswer) || ev["warm"] != true || ev["node_id"] != "gate" {
		t.Fatalf("run_resumed cause %v, want resumed_after_answer at gate, warm", ev)
	}
}

// A run an operator paused resumes as an operator resume; a run that failed
// resumes as a resume after failure.
func TestAttemptCause_aClaimFromStatusNamesTheOperatorOrTheFailure(t *testing.T) {
	wf := &ir.Workflow{
		Name:  "cause_status",
		Entry: "step1",
		Nodes: map[string]ir.Node{
			"step1": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "step1"}},
			"step2": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "step2"}},
			"done":  &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}},
		},
		Edges:   []*ir.Edge{{From: "step1", To: "step2"}, {From: "step2", To: "done"}},
		Schemas: map[string]*ir.Schema{}, Prompts: map[string]*ir.Prompt{}, Vars: map[string]*ir.Var{}, Loops: map[string]*ir.Loop{},
	}
	ctx := context.Background()

	pauseCh := make(chan struct{})
	x := newStubExecutor()
	x.on("step1", func(map[string]any) (map[string]any, error) { close(pauseCh); return map[string]any{"ok": true}, nil })
	x.on("step2", func(map[string]any) (map[string]any, error) { return map[string]any{"ok": true}, nil })
	s := tmpStore(t)
	if err := New(wf, s, x, WithPauseSignal(pauseCh)).Run(ctx, "run-cause-operator", nil); !errors.Is(err, ErrRunPausedOperator) {
		t.Fatalf("Run: %v, want an operator pause", err)
	}
	if err := New(wf, s, x).Resume(ctx, "run-cause-operator", nil); err != nil {
		t.Fatalf("operator resume: %v", err)
	}
	if c := lastAttemptCause(t, s, "run-cause-operator"); c == nil || c.Kind != store.AttemptOperatorResume {
		t.Fatalf("operator resume attempt cause %+v, want operator_resume", c)
	}

	fail := true
	y := newStubExecutor()
	y.on("step1", func(map[string]any) (map[string]any, error) { return map[string]any{"ok": true}, nil })
	y.on("step2", func(map[string]any) (map[string]any, error) {
		if fail {
			return nil, errors.New("step2 broke")
		}
		return map[string]any{"ok": true}, nil
	})
	if err := New(wf, s, y).Run(ctx, "run-cause-failure", nil); err == nil {
		t.Fatal("Run: want step2's failure")
	}
	if r := mustLoadRun(t, s, "run-cause-failure"); r.Status != store.RunStatusFailedResumable {
		t.Fatalf("status %s, want failed_resumable", r.Status)
	}
	fail = false
	if err := New(wf, s, y).Resume(ctx, "run-cause-failure", nil); err != nil {
		t.Fatalf("failure resume: %v", err)
	}
	// A failure closes no pause: its cause carries none.
	if c := lastAttemptCause(t, s, "run-cause-failure"); c == nil || c.Kind != store.AttemptResumedAfterFailure || c.PausedAt != nil {
		t.Fatalf("failure resume attempt cause %+v, want resumed_after_failure with no pause", c)
	}
}

// A human gate inside a parallel branch pauses the whole run. Its checkpoint
// is anchored on the router for the resume; the cause names the gate the
// human answers, and when the run paused there.
func TestAttemptCause_aBranchGateNamesItsGateAndItsPause(t *testing.T) {
	t.Setenv("ITERION_MODE", "local")
	wf := branchFirstHumanLoopWorkflow()
	x := newStubExecutor()
	x.on("entry", func(map[string]any) (map[string]any, error) {
		return map[string]any{"items": []any{map[string]any{"id": "only"}}}, nil
	})
	x.on("work", func(input map[string]any) (map[string]any, error) { return map[string]any{"id": input["id"]}, nil })
	x.on("judge", func(input map[string]any) (map[string]any, error) {
		return map[string]any{"id": input["id"], "again": false}, nil
	})
	x.on("collect", func(map[string]any) (map[string]any, error) { return map[string]any{"ok": true}, nil })
	s := tmpStore(t)
	const runID = "run-cause-branch"
	if err := New(wf, s, x).Run(context.Background(), runID, nil); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("Run: %v, want a pause", err)
	}
	paused := mustLoadRun(t, s, runID)
	if paused.Checkpoint == nil || paused.Checkpoint.Parallel == nil || paused.Checkpoint.PausedAt == nil {
		t.Fatalf("the branch gate's pause recorded no time: %+v", paused.Checkpoint)
	}
	if err := New(wf, s, x).Resume(context.Background(), runID, map[string]any{"approved": true}); err != nil {
		t.Fatalf("resume: %v", err)
	}
	c := lastAttemptCause(t, s, runID)
	if c == nil || c.Kind != store.AttemptResumedAfterAnswer || c.NodeID != paused.Checkpoint.Parallel.PendingNodeID || c.NodeID == paused.Checkpoint.NodeID {
		t.Fatalf("branch gate cause %+v, want the pending gate %q, not the router %q", c, paused.Checkpoint.Parallel.PendingNodeID, paused.Checkpoint.NodeID)
	}
	if c.PausedAt == nil || !c.PausedAt.Equal(*paused.Checkpoint.PausedAt) {
		t.Fatalf("branch gate cause paused_at %v, want the pause's %v", c.PausedAt, paused.Checkpoint.PausedAt)
	}
}

// An operator resume carries the gap it closed: the operator's pause
// recorded its time.
func TestAttemptCause_anOperatorResumeCarriesItsGap(t *testing.T) {
	t.Setenv("ITERION_MODE", "local")
	wf := &ir.Workflow{
		Name:  "cause_operator_gap",
		Entry: "step1",
		Nodes: map[string]ir.Node{
			"step1": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "step1"}},
			"step2": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "step2"}},
			"done":  &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}},
		},
		Edges:   []*ir.Edge{{From: "step1", To: "step2"}, {From: "step2", To: "done"}},
		Schemas: map[string]*ir.Schema{}, Prompts: map[string]*ir.Prompt{}, Vars: map[string]*ir.Var{}, Loops: map[string]*ir.Loop{},
	}
	pauseCh := make(chan struct{})
	x := newStubExecutor()
	x.on("step1", func(map[string]any) (map[string]any, error) { close(pauseCh); return map[string]any{"ok": true}, nil })
	x.on("step2", func(map[string]any) (map[string]any, error) { return map[string]any{"ok": true}, nil })
	s := tmpStore(t)
	const runID = "run-cause-operator-gap"
	if err := New(wf, s, x, WithPauseSignal(pauseCh)).Run(context.Background(), runID, nil); !errors.Is(err, ErrRunPausedOperator) {
		t.Fatalf("Run: %v, want an operator pause", err)
	}
	paused := mustLoadRun(t, s, runID)
	if paused.Checkpoint == nil || paused.Checkpoint.PausedAt == nil {
		t.Fatalf("the operator pause recorded no time: %+v", paused.Checkpoint)
	}
	if err := New(wf, s, x).Resume(context.Background(), runID, nil); err != nil {
		t.Fatalf("operator resume: %v", err)
	}
	c := lastAttemptCause(t, s, runID)
	if c == nil || c.Kind != store.AttemptOperatorResume {
		t.Fatalf("operator resume cause %+v, want operator_resume", c)
	}
	if c.PausedAt == nil || !c.PausedAt.Equal(*paused.Checkpoint.PausedAt) {
		t.Fatalf("operator resume paused_at %v, want the pause's %v", c.PausedAt, paused.Checkpoint.PausedAt)
	}
}

// redactingExecutor redacts a registered value the way a secret guard does:
// a known-value substring replacement, over the event data it scrubs.
type redactingExecutor struct{ *stubExecutor }

func (x redactingExecutor) ScrubOutput(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		switch t := v.(type) {
		case string:
			out[k] = strings.ReplaceAll(t, "gate", "[REDACTED]")
		case map[string]any:
			out[k] = x.ScrubOutput(t)
		default:
			out[k] = v
		}
	}
	return out
}

// The event's data is scrubbed on its way out, and so is the cause it
// carries. The attempt is a durable record: it keeps the producer's cause,
// its gate's name included.
func TestAttemptCause_theAttemptKeepsTheCauseTheEventRedacts(t *testing.T) {
	t.Setenv("ITERION_MODE", "local")
	wf := &ir.Workflow{
		Name: "cause_scrub", Entry: "gate",
		Nodes: map[string]ir.Node{
			"gate": &ir.HumanNode{BaseNode: ir.BaseNode{ID: "gate"}, InteractionFields: ir.InteractionFields{Interaction: ir.InteractionHuman}},
			"done": &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}},
		},
		Edges: []*ir.Edge{{From: "gate", To: "done"}},
	}
	s := tmpStore(t)
	x := redactingExecutor{newStubExecutor()}
	if err := New(wf, s, x).Run(context.Background(), "run-cause-scrub", nil); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("Run: %v", err)
	}
	if err := New(wf, s, x).Resume(context.Background(), "run-cause-scrub", map[string]any{"ok": true}); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if c := lastAttemptCause(t, s, "run-cause-scrub"); c == nil || c.NodeID != "gate" || strings.Contains(c.InteractionID, "REDACTED") {
		t.Fatalf("the durable attempt's cause was redacted: %+v", c)
	}
	resumed := eventsOf(t, s, "run-cause-scrub", store.EventRunResumed)
	if ev, _ := resumed[len(resumed)-1].Data[resumeCauseKey].(map[string]any); ev == nil || ev["node_id"] != "[REDACTED]" {
		t.Fatalf("the event's cause was not scrubbed on its way out: %v", resumed[len(resumed)-1].Data[resumeCauseKey])
	}
}

// The same gesture has one cause and one gap in the studio and in the cloud
// (ADR-184). In the cloud the publisher moves an operator's pause to queued,
// and the runner names the operator resume from the status it moved from: the
// attempt still carries the gap the pause timed. Found by Revi (R7775ea).
func TestAttemptCause_aCloudOperatorResumeCarriesItsGap(t *testing.T) {
	t.Setenv("ITERION_MODE", "local")
	wf := &ir.Workflow{
		Name:  "cause_operator_cloud",
		Entry: "step1",
		Nodes: map[string]ir.Node{
			"step1": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "step1"}},
			"step2": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "step2"}},
			"done":  &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}},
		},
		Edges:   []*ir.Edge{{From: "step1", To: "step2"}, {From: "step2", To: "done"}},
		Schemas: map[string]*ir.Schema{}, Prompts: map[string]*ir.Prompt{}, Vars: map[string]*ir.Var{}, Loops: map[string]*ir.Loop{},
	}
	pauseCh := make(chan struct{})
	x := newStubExecutor()
	x.on("step1", func(map[string]any) (map[string]any, error) { close(pauseCh); return map[string]any{"ok": true}, nil })
	x.on("step2", func(map[string]any) (map[string]any, error) { return map[string]any{"ok": true}, nil })
	s := tmpStore(t)
	const runID = "run-cause-operator-cloud"
	if err := New(wf, s, x, WithPauseSignal(pauseCh)).Run(context.Background(), runID, nil); !errors.Is(err, ErrRunPausedOperator) {
		t.Fatalf("Run: %v, want an operator pause", err)
	}
	paused := mustLoadRun(t, s, runID).Checkpoint
	if paused == nil || paused.PausedAt == nil {
		t.Fatalf("the operator pause recorded no time: %+v", paused)
	}
	// The publisher's claim moved the run to queued; the runner reads the
	// operator resume from the status it moved from.
	if err := s.UpdateRunStatus(context.Background(), runID, store.RunStatusQueued, ""); err != nil {
		t.Fatal(err)
	}
	if err := New(wf, s, x, WithResumeCause(store.AttemptOperatorResume)).Resume(context.Background(), runID, nil); err != nil {
		t.Fatalf("cloud operator resume: %v", err)
	}
	c := lastAttemptCause(t, s, runID)
	if c == nil || c.Kind != store.AttemptOperatorResume {
		t.Fatalf("cloud operator resume cause %+v, want operator_resume", c)
	}
	if c.PausedAt == nil || !c.PausedAt.Equal(*paused.PausedAt) {
		t.Fatalf("cloud operator resume paused_at %v, want the pause's %v", c.PausedAt, paused.PausedAt)
	}
}

// A failure closes no pause. A run that failed with a gate's pause time still
// on its checkpoint resumes as a resume after failure, and its cause carries
// no pause: nothing was waited for.
func TestAttemptCause_aFailureResumeCarriesNoPauseLeftOnTheCheckpoint(t *testing.T) {
	t.Setenv("ITERION_MODE", "local")
	wf := &ir.Workflow{
		Name:  "cause_failure_gap",
		Entry: "step1",
		Nodes: map[string]ir.Node{
			"step1": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "step1"}},
			"step2": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "step2"}},
			"done":  &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}},
		},
		Edges:   []*ir.Edge{{From: "step1", To: "step2"}, {From: "step2", To: "done"}},
		Schemas: map[string]*ir.Schema{}, Prompts: map[string]*ir.Prompt{}, Vars: map[string]*ir.Var{}, Loops: map[string]*ir.Loop{},
	}
	fail := true
	x := newStubExecutor()
	x.on("step1", func(map[string]any) (map[string]any, error) { return map[string]any{"ok": true}, nil })
	x.on("step2", func(map[string]any) (map[string]any, error) {
		if fail {
			return nil, errors.New("step2 broke")
		}
		return map[string]any{"ok": true}, nil
	})
	s := tmpStore(t)
	const runID = "run-cause-failure-gap"
	if err := New(wf, s, x).Run(context.Background(), runID, nil); err == nil {
		t.Fatal("Run: want step2's failure")
	}
	cp := *mustLoadRun(t, s, runID).Checkpoint
	at := time.Now().UTC().Add(-time.Hour)
	cp.PausedAt = &at
	if err := s.FailRunResumable(context.Background(), runID, &cp, "boom", store.FailureExecutionFailed); err != nil {
		t.Fatal(err)
	}
	fail = false
	if err := New(wf, s, x).Resume(context.Background(), runID, nil); err != nil {
		t.Fatalf("failure resume: %v", err)
	}
	if c := lastAttemptCause(t, s, runID); c == nil || c.Kind != store.AttemptResumedAfterFailure || c.PausedAt != nil {
		t.Fatalf("a failure resume's cause carries a pause nothing waited for: %+v", c)
	}
}

// twoStepWorkflow is step1 → step2 → done, no sandbox.
func twoStepWorkflow(name string) *ir.Workflow {
	return &ir.Workflow{
		Name:  name,
		Entry: "step1",
		Nodes: map[string]ir.Node{
			"step1": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "step1"}},
			"step2": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "step2"}},
			"done":  &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}},
		},
		Edges:   []*ir.Edge{{From: "step1", To: "step2"}, {From: "step2", To: "done"}},
		Schemas: map[string]*ir.Schema{}, Prompts: map[string]*ir.Prompt{}, Vars: map[string]*ir.Var{}, Loops: map[string]*ir.Loop{},
	}
}

// The attempt a claim opens closes the pause it resumes: the claim consumes
// the pause's time on the persisted checkpoint, as it does its pointer. A
// stop that writes no checkpoint of its own before the next node does — an
// orphan sweep, a status-only cancel — then hands no closed pause to the
// next attempt's cause. Read while the resumed node runs, before any
// boundary rewrites the checkpoint. Mutation: keep the time on the
// persisted checkpoint at the claim.
func TestAttemptCause_theClaimConsumesThePausesTime(t *testing.T) {
	t.Setenv("ITERION_MODE", "local")
	ctx := context.Background()
	s := tmpStore(t)

	// An operator's pause, claimed by the operator's resume.
	const operatorRun = "run-cause-consumed-operator"
	pauseCh := make(chan struct{})
	var during *time.Time
	x := newStubExecutor()
	x.on("step1", func(map[string]any) (map[string]any, error) { close(pauseCh); return map[string]any{"ok": true}, nil })
	x.on("step2", func(map[string]any) (map[string]any, error) {
		during = mustLoadRun(t, s, operatorRun).Checkpoint.PausedAt
		return map[string]any{"ok": true}, nil
	})
	wf := twoStepWorkflow("cause_consumed_operator")
	if err := New(wf, s, x, WithPauseSignal(pauseCh)).Run(ctx, operatorRun, nil); !errors.Is(err, ErrRunPausedOperator) {
		t.Fatalf("Run: %v, want an operator pause", err)
	}
	paused := mustLoadRun(t, s, operatorRun).Checkpoint.PausedAt
	if paused == nil {
		t.Fatal("the operator pause recorded no time")
	}
	if err := New(wf, s, x).Resume(ctx, operatorRun, nil); err != nil {
		t.Fatalf("operator resume: %v", err)
	}
	if during != nil {
		t.Fatalf("the operator resume's attempt runs with the pause it closed (%v) still on the persisted checkpoint: a stop before step2's boundary hands it to the next attempt", during)
	}
	if c := lastAttemptCause(t, s, operatorRun); c == nil || c.PausedAt == nil || !c.PausedAt.Equal(*paused) {
		t.Fatalf("operator resume cause %+v, want the pause's time %v — read before the claim consumed it", c, paused)
	}

	// A human gate's pause, claimed by the answer's resume.
	const gateRun = "run-cause-consumed-gate"
	gate := &ir.Workflow{
		Name:  "cause_consumed_gate",
		Entry: "step1",
		Nodes: map[string]ir.Node{
			"step1": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "step1"}},
			"gate":  &ir.HumanNode{BaseNode: ir.BaseNode{ID: "gate"}, InteractionFields: ir.InteractionFields{Interaction: ir.InteractionHuman}},
			"step2": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "step2"}},
			"done":  &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}},
		},
		Edges:   []*ir.Edge{{From: "step1", To: "gate"}, {From: "gate", To: "step2"}, {From: "step2", To: "done"}},
		Schemas: map[string]*ir.Schema{}, Prompts: map[string]*ir.Prompt{}, Vars: map[string]*ir.Var{}, Loops: map[string]*ir.Loop{},
	}
	during = nil
	y := newStubExecutor()
	y.on("step1", func(map[string]any) (map[string]any, error) { return map[string]any{"ok": true}, nil })
	y.on("step2", func(map[string]any) (map[string]any, error) {
		during = mustLoadRun(t, s, gateRun).Checkpoint.PausedAt
		return map[string]any{"ok": true}, nil
	})
	if err := New(gate, s, y).Run(ctx, gateRun, nil); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("Run: %v, want the gate's pause", err)
	}
	if mustLoadRun(t, s, gateRun).Checkpoint.PausedAt == nil {
		t.Fatal("the gate's pause recorded no time")
	}
	if err := New(gate, s, y).Resume(ctx, gateRun, map[string]any{"approved": true}); err != nil {
		t.Fatalf("answer resume: %v", err)
	}
	if during != nil {
		t.Fatalf("the answer's attempt runs with the gate's pause (%v) still on the persisted checkpoint", during)
	}
}

// startFailingDriver fails its next fail Starts with err (calling onFail
// first), then starts its inner driver: a sandbox start that parks the
// resume it serves, the next one placed.
type startFailingDriver struct {
	sandbox.Driver
	fail   int
	err    error
	onFail func()
}

func (d *startFailingDriver) Start(ctx context.Context, spec sandbox.PreparedSpec, info sandbox.RunInfo) (sandbox.Run, error) {
	if d.fail > 0 {
		d.fail--
		if d.onFail != nil {
			d.onFail()
			return nil, ctx.Err()
		}
		return nil, d.err
	}
	return d.Driver.Start(ctx, spec, info)
}

// The resume an answer drives can park at its sandbox's start, after its
// claim and before any node: the park writes back the checkpoint the resume
// loaded. That copy must not carry the pause the claim closed, or the next
// attempt — a capacity retry, the answered gate's replay — records it as
// its own. Mutation: keep the time on the resume's in-memory checkpoint.
func TestAttemptCause_aParkAtTheSandboxStartHandsNoClosedPauseToTheNextAttempt(t *testing.T) {
	f := newWarmFixture(t)
	ctx := context.Background()
	const runID = "run-cause-sandbox-park"
	if err := f.engine(scratchWorkflow()).Run(ctx, runID, nil); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("Run: %v", err)
	}
	paused := mustLoadRun(t, f.s, runID).Checkpoint.PausedAt
	if paused == nil {
		t.Fatal("the gate's pause recorded no time")
	}
	parking := &startFailingDriver{Driver: f.d, fail: 1, err: errors.New("docker: no node fits the sandbox")}
	park := New(scratchWorkflow(), f.s, f.x,
		WithLogger(iterlog.Nop()),
		WithWorkDir(f.work),
		WithSandboxDrivers(map[string]sandbox.DriverConstructor{"docker": func() (sandbox.Driver, error) { return parking, nil }}),
	)
	if err := park.Resume(ctx, runID, map[string]any{"ok": true}); err == nil {
		t.Fatal("the answer's resume started a sandbox the driver refused")
	}
	parked := mustLoadRun(t, f.s, runID)
	if parked.Status != store.RunStatusFailedResumable {
		t.Fatalf("status %s, want failed_resumable after the sandbox start failed", parked.Status)
	}
	if c := lastAttemptCause(t, f.s, runID); c == nil || c.Kind != store.AttemptResumedAfterAnswer || c.PausedAt == nil || !c.PausedAt.Equal(*paused) {
		t.Fatalf("the answer's attempt cause %+v, want resumed_after_answer closing the pause %v", c, paused)
	}
	if parked.Checkpoint != nil && parked.Checkpoint.PausedAt != nil {
		t.Fatalf("the park wrote back the closed pause's time %v", parked.Checkpoint.PausedAt)
	}
	// The next attempt names no trigger: the claim path decides, through
	// the answered gate's replay. It closes no pause of its own.
	attempts := len(parked.Attempts)
	if err := f.engine(scratchWorkflow()).Resume(ctx, runID, nil); err != nil {
		t.Fatalf("next resume: %v", err)
	}
	if got := mustLoadRun(t, f.s, runID); len(got.Attempts) != attempts+1 {
		t.Fatalf("%d attempt(s), want %d", len(got.Attempts), attempts+1)
	}
	if c := lastAttemptCause(t, f.s, runID); c == nil || c.PausedAt != nil {
		t.Fatalf("the attempt after the park records the closed pause as its own: %+v", c)
	}
}

// One gesture, one cause (ADR-184): an operator who cancels a resume while
// its sandbox starts, then resumes the run locally, makes an operator
// resume — the cloud's trigger names it so from the status the publisher
// moved the run from. Locally the claim path replays the answered gate,
// which flips the run to paused first: the operator's stop is read before.
// Mutation: drop the operator's cause at the replay.
func TestAttemptCause_aLocalOperatorResumeOfACancelledReplayIsTheOperators(t *testing.T) {
	f := newWarmFixture(t)
	const runID = "run-cause-cancel-replay"
	if err := f.engine(scratchWorkflow()).Run(context.Background(), runID, nil); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("Run: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cancelling := &startFailingDriver{Driver: f.d, fail: 1, onFail: cancel}
	stop := New(scratchWorkflow(), f.s, f.x,
		WithLogger(iterlog.Nop()),
		WithWorkDir(f.work),
		WithSandboxDrivers(map[string]sandbox.DriverConstructor{"docker": func() (sandbox.Driver, error) { return cancelling, nil }}),
	)
	if err := stop.Resume(ctx, runID, map[string]any{"ok": true}); err == nil {
		t.Fatal("the cancelled resume reported no error")
	}
	if r := mustLoadRun(t, f.s, runID); r.Status != store.RunStatusCancelled {
		t.Fatalf("status %s, want cancelled after the operator's cancel at the sandbox start", r.Status)
	}
	if err := f.engine(scratchWorkflow()).Resume(context.Background(), runID, nil); err != nil {
		t.Fatalf("the operator's local resume: %v", err)
	}
	if c := lastAttemptCause(t, f.s, runID); c == nil || c.Kind != store.AttemptOperatorResume || c.PausedAt != nil {
		t.Fatalf("the operator's local resume of a cancelled run records %+v, want operator_resume with no closed pause", c)
	}
}

// A recovery pause waited for a human's decision: the resume after it is a
// resume after a failure that closes that pause, and its cause keeps the
// pause's time. Mutation: drop a failure's pause time whatever its source.
func TestAttemptCause_aRecoveryPauseResumeKeepsItsPause(t *testing.T) {
	exec := &flakyExecutor{
		target:   "agent_a",
		failErr:  &RuntimeError{Code: ErrCodeAuthFailed, Message: "authentication failed: Not logged in"},
		failures: 1,
	}
	s := tmpStore(t)
	ctx := context.Background()
	const runID = "run-cause-recovery-pause"
	if err := New(newRecoveryGateWorkflow(), s, exec, WithRecoveryDispatch(pauseForHumanOn(ErrCodeAuthFailed))).Run(ctx, runID, nil); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("Run: %v, want the recovery pause", err)
	}
	cp := mustLoadRun(t, s, runID).Checkpoint
	if cp == nil || !cp.RecoveryPause || cp.PausedAt == nil {
		t.Fatalf("the recovery pause recorded no time: %+v", cp)
	}
	if err := New(newRecoveryGateWorkflow(), s, exec, WithRecoveryDispatch(pauseForHumanOn(ErrCodeAuthFailed))).Resume(ctx, runID, map[string]any{"acknowledged": true}); err != nil {
		t.Fatalf("resume after the recovery pause: %v", err)
	}
	c := lastAttemptCause(t, s, runID)
	if c == nil || c.Kind != store.AttemptResumedAfterFailure || c.PausedAt == nil || !c.PausedAt.Equal(*cp.PausedAt) {
		t.Fatalf("recovery pause resume cause %+v, want resumed_after_failure closing the pause %v", c, cp.PausedAt)
	}
}

// A fan-out whose branches reach a human gate pauses the run on one of them,
// the others wait their turn: every checkpoint a sibling writes carries the
// pending gate's pause time with its pointer, and each answer's attempt
// closes the pause it answers. With one branch only, no sibling writes.
// Mutation: a sibling's checkpoint write without the pending pause's time.
func TestAttemptCause_eachBranchGatesAnswerClosesItsOwnPause(t *testing.T) {
	t.Setenv("ITERION_MODE", "local")
	for rep := 0; rep < 3; rep++ {
		wf := branchFirstHumanLoopWorkflow()
		x := newStubExecutor()
		x.on("entry", func(map[string]any) (map[string]any, error) {
			return map[string]any{"items": []any{map[string]any{"id": "a"}, map[string]any{"id": "b"}, map[string]any{"id": "c"}}}, nil
		})
		x.on("work", func(input map[string]any) (map[string]any, error) { return map[string]any{"id": input["id"]}, nil })
		x.on("judge", func(input map[string]any) (map[string]any, error) {
			return map[string]any{"id": input["id"], "again": false}, nil
		})
		x.on("collect", func(map[string]any) (map[string]any, error) { return map[string]any{"ok": true}, nil })
		s := tmpStore(t)
		runID := "run-cause-branch-gates-" + strconv.Itoa(rep)
		err := New(wf, s, x).Run(context.Background(), runID, nil)
		for answers := 0; errors.Is(err, ErrRunPaused); answers++ {
			if answers > 5 {
				t.Fatalf("rep %d: still paused after %d answers", rep, answers)
			}
			paused := mustLoadRun(t, s, runID).Checkpoint
			if paused == nil || paused.PausedAt == nil {
				t.Fatalf("rep %d, pause %d: the pending gate's checkpoint carries no pause time: %+v", rep, answers+1, paused)
			}
			err = New(wf, s, x).Resume(context.Background(), runID, map[string]any{"approved": true})
			c := lastAttemptCause(t, s, runID)
			if c == nil || c.Kind != store.AttemptResumedAfterAnswer || c.PausedAt == nil || !c.PausedAt.Equal(*paused.PausedAt) {
				t.Fatalf("rep %d, answer %d: cause %+v, want resumed_after_answer closing the pause %v", rep, answers+1, c, paused.PausedAt)
			}
		}
		if err != nil {
			t.Fatalf("rep %d: %v", rep, err)
		}
	}
}

// The resume of a run that stopped — an operator's pause, a failure — parks
// at its sandbox's start by writing back the checkpoint it claimed. A cancel
// there leaves the run cancelled, and the operator's next resume is an
// operator resume: it closes no pause the earlier attempt had already
// closed. Mutation: keep the time on the claimed in-memory checkpoint.
func TestAttemptCause_aFailureResumeParkedAtItsSandboxKeepsNoClosedPause(t *testing.T) {
	f := newWarmFixture(t)
	wf := twoStepWorkflow("cause_failure_sandbox_park")
	wf.Sandbox = &ir.SandboxSpec{Mode: "inline", Image: "example.invalid/iterion-sandbox:test", HostState: "none"}
	pauseCh := make(chan struct{})
	x := newStubExecutor()
	x.on("step1", func(map[string]any) (map[string]any, error) { close(pauseCh); return map[string]any{"ok": true}, nil })
	x.on("step2", func(map[string]any) (map[string]any, error) { return map[string]any{"ok": true}, nil })
	engine := func(d sandbox.Driver, opts ...EngineOption) *Engine {
		base := []EngineOption{
			WithLogger(iterlog.Nop()),
			WithWorkDir(f.work),
			WithSandboxDrivers(map[string]sandbox.DriverConstructor{"docker": func() (sandbox.Driver, error) { return d, nil }}),
		}
		return New(wf, f.s, x, append(base, opts...)...)
	}
	const runID = "run-cause-failure-sandbox-park"
	if err := engine(f.d, WithPauseSignal(pauseCh)).Run(context.Background(), runID, nil); !errors.Is(err, ErrRunPausedOperator) {
		t.Fatalf("Run: %v, want an operator pause", err)
	}
	paused := mustLoadRun(t, f.s, runID).Checkpoint.PausedAt
	if paused == nil {
		t.Fatal("the operator pause recorded no time")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := engine(&startFailingDriver{Driver: f.d, fail: 1, onFail: cancel}).Resume(ctx, runID, nil); err == nil {
		t.Fatal("the resume cancelled at its sandbox start reported no error")
	}
	stopped := mustLoadRun(t, f.s, runID)
	if stopped.Status != store.RunStatusCancelled {
		t.Fatalf("status %s, want cancelled", stopped.Status)
	}
	if c := lastAttemptCause(t, f.s, runID); c == nil || c.Kind != store.AttemptOperatorResume || c.PausedAt == nil || !c.PausedAt.Equal(*paused) {
		t.Fatalf("the operator's first resume records %+v, want operator_resume closing the pause %v", c, paused)
	}
	if err := engine(f.d).Resume(context.Background(), runID, nil); err != nil {
		t.Fatalf("the operator's next resume: %v", err)
	}
	if c := lastAttemptCause(t, f.s, runID); c == nil || c.Kind != store.AttemptOperatorResume || c.PausedAt != nil {
		t.Fatalf("the operator's next resume records %+v, want operator_resume with no closed pause", c)
	}
}

// A trigger's cause is one resume's (WithResumeCause), as the scratch's
// consent is: an engine resumed again — the auto-resume loop re-drives the
// one engine `iterion resume --automatic` built — opens its next attempt on
// its own path. Mutation: keep the cause across resumes.
func TestAttemptCause_aTriggersCauseLastsOneResume(t *testing.T) {
	t.Setenv("ITERION_MODE", "local")
	wf := twoStepWorkflow("cause_one_resume")
	fails := 2
	x := newStubExecutor()
	x.on("step1", func(map[string]any) (map[string]any, error) { return map[string]any{"ok": true}, nil })
	x.on("step2", func(map[string]any) (map[string]any, error) {
		if fails > 0 {
			fails--
			return nil, errors.New("step2 broke")
		}
		return map[string]any{"ok": true}, nil
	})
	s := tmpStore(t)
	const runID = "run-cause-one-resume"
	if err := New(wf, s, x).Run(context.Background(), runID, nil); err == nil {
		t.Fatal("Run: want step2's failure")
	}
	eng := New(wf, s, x, WithResumeCause(store.AttemptCapacityRetry))
	if err := eng.Resume(context.Background(), runID, nil); err == nil {
		t.Fatal("the triggered resume: want step2's second failure")
	}
	if c := lastAttemptCause(t, s, runID); c == nil || c.Kind != store.AttemptCapacityRetry {
		t.Fatalf("the triggered resume opened with %+v, want capacity_retry", c)
	}
	if err := eng.Resume(context.Background(), runID, nil); err != nil {
		t.Fatalf("the engine's next resume: %v", err)
	}
	if c := lastAttemptCause(t, s, runID); c == nil || c.Kind != store.AttemptResumedAfterFailure {
		t.Fatalf("the engine's next resume opened with %+v, want resumed_after_failure — the trigger's cause was the previous resume's", c)
	}
}

// A claim consumes a fan-out's pending gate's time with the pause's own: on
// the persisted checkpoint and on the caller's, from which the resumed
// fan-out is rebuilt — every sibling's checkpoint write copies the pending
// time back (applyPendingPause) until the gate pauses again. The snapshot
// is copied, never written in place. Mutations: keep the pending time on
// the persisted copy, on the caller's checkpoint, or clear it in place.
func TestAttemptCause_aClaimConsumesAFanOutsPendingPauseTime(t *testing.T) {
	s := tmpStore(t)
	e := &Engine{store: s, logger: iterlog.Nop()}
	ctx := context.Background()
	t0 := time.Now().UTC().Truncate(time.Millisecond)
	pending := func() *store.Checkpoint {
		at := t0
		return &store.Checkpoint{
			NodeID:        "dispatch",
			InteractionID: "interaction-a",
			PausedAt:      &at,
			Parallel: &store.ParallelCheckpoint{
				RouterNodeID: "dispatch", InvocationKey: "dispatch",
				PendingBranchID: "branch_a", PendingNodeID: "gate", PendingInteractionID: "interaction-a",
				PendingPausedAt: &at,
				Branches:        map[string]*store.BranchCheckpoint{"branch_a": {BranchID: "branch_a", CurrentNodeID: "gate"}},
			},
		}
	}
	for _, claim := range []struct {
		name    string
		consume func(r *store.Run, cp *store.Checkpoint)
	}{
		{"the failure claim", func(r *store.Run, cp *store.Checkpoint) { e.consumePauseTime(ctx, r, cp) }},
		{"the pause claim", func(r *store.Run, cp *store.Checkpoint) { e.consumePausePointer(ctx, r, cp) }},
	} {
		runID := "run-cause-fanout-" + strings.ReplaceAll(claim.name, " ", "-")
		seedRunningResume(t, s, runID)
		cp := pending()
		original := cp.Parallel
		r := mustLoadRun(t, s, runID)
		claim.consume(r, cp)
		persisted := mustLoadRun(t, s, runID).Checkpoint
		if persisted.PausedAt != nil || persisted.Parallel == nil || persisted.Parallel.PendingPausedAt != nil {
			t.Fatalf("%s: the persisted checkpoint keeps a closed pause's time: %v / %+v", claim.name, persisted.PausedAt, persisted.Parallel)
		}
		if cp.Parallel == nil || cp.Parallel.PendingPausedAt != nil {
			t.Fatalf("%s: the caller's checkpoint keeps the pending gate's time: %+v", claim.name, cp.Parallel)
		}
		if original.PendingPausedAt == nil || !original.PendingPausedAt.Equal(t0) {
			t.Fatalf("%s: the claim wrote on the parallel snapshot it was handed", claim.name)
		}
		// The resumed fan-out is rebuilt from the caller's checkpoint; a
		// sibling's write then puts no closed pause back.
		written := &store.Checkpoint{}
		applyPendingPause(written, newParallelExecutionState(cp.Parallel).snapshot())
		if written.PausedAt != nil {
			t.Fatalf("%s: a sibling's write after the claim carries the closed pause %v", claim.name, written.PausedAt)
		}
	}
}

// A fan-out's snapshot keeps each branch's sized_by samples (#2677): every
// clone — the claim's, the resumed state's — carries LoopBudgetSizes, or a
// resumed branch loop prices unscaled. Mutation: drop the field from the
// branch clone.
func TestCloneBranchCheckpointKeepsTheLoopBudgetSizes(t *testing.T) {
	src := &store.ParallelCheckpoint{Branches: map[string]*store.BranchCheckpoint{
		"b": {BranchID: "b", LoopBudgetSizes: map[string]float64{"retry": 7}},
	}}
	got := newParallelExecutionState(src).snapshot().Branches["b"].LoopBudgetSizes
	if got["retry"] != 7 {
		t.Fatalf("the branch's loop budget sizes after a clone = %v, want retry: 7", got)
	}
	got["retry"] = 9
	if src.Branches["b"].LoopBudgetSizes["retry"] != 7 {
		t.Fatal("the clone shares its sizes with the snapshot it copied")
	}
}
