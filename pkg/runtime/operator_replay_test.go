package runtime

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/enginefixture"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// TestReplayRefusalHintNamesForceOnlyWhereItHelps: a client reads the hint as
// "force accepts this replay" and offers it. A model call left without a
// durable continuation is refused with force too, so its refusal carries none.
func TestReplayRefusalHintNamesForceOnlyWhereItHelps(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"cancelled active execution", CheckOperatorReplay(&store.Run{CancelledActiveExecution: true}), true},
		{"unresolved approval", CheckOperatorReplay(&store.Run{UnresolvedToolApproval: "i"}), true},
		{"pending model effect", CheckModelEffectReplay(&store.Run{PendingModelEffects: map[string]bool{"m": true}}), false},
	} {
		if got := strings.Contains(RemedyOf(tc.err).Hint, "--force"); !IsAmbiguousEffect(tc.err) || got != tc.want {
			t.Errorf("%s: hint names --force=%v, want %v: %v", tc.name, got, tc.want, tc.err)
		}
	}
}

// TestTheReplayRefusalNamesTheCutNode: an execution that handed its checkpoint
// over left one node to run again, and every wording of the replay names it.
// One that handed nothing over may have finished any number of them.
func TestTheReplayRefusalNamesTheCutNode(t *testing.T) {
	const all = "nodes that already ran may run again"
	branches := &store.ParallelCheckpoint{Branches: map[string]*store.BranchCheckpoint{
		"b1": {CurrentNodeID: "y"}, "b2": {CurrentNodeID: "z"}, "b3": {CurrentNodeID: "done", Completed: true}, "b4": {CurrentNodeID: "x", EdgesPending: true},
	}}
	for _, tc := range []struct {
		name, message, scope string
		r                    *store.Run
	}{
		{"nothing handed over", "look again before you force", all, &store.Run{ExecutionGrantEpoch: "g", Checkpoint: &store.Checkpoint{NodeID: "b"}}},
		{"no checkpoint", "before its checkpoint was confirmed", all, &store.Run{}},
		{"no node left to run", "before its checkpoint was confirmed;", all, &store.Run{Checkpoint: &store.Checkpoint{NodeID: "b", EdgesPending: true}}},
		{"a node", `in node "b"`, `node "b", which the cancel cut, may run again`, &store.Run{Checkpoint: &store.Checkpoint{NodeID: "b"}}},
		{"a fan-out", `in one or more of nodes "y", "z"`, `one or more of nodes "y", "z", which the cancel cut, may run again`, &store.Run{Checkpoint: &store.Checkpoint{NodeID: "fan", Parallel: branches}}},
	} {
		tc.r.CancelledActiveExecution = true
		refusal := CheckOperatorReplay(tc.r)
		if !strings.Contains(OperatorMessage(refusal), tc.message) || !strings.HasPrefix(RemedyOf(refusal).Hint, tc.scope) {
			t.Errorf("%s: %v — %s", tc.name, refusal, RemedyOf(refusal).Hint)
		}
		if other := WithAcceptedReplay(tc.r, &RuntimeError{Code: ErrCodeScratchNotPortable, Message: "scratch"}); !strings.Contains(OperatorMessage(other), tc.scope+" too") {
			t.Errorf("%s, behind another refusal: %v", tc.name, other)
		}
	}
	if CheckOperatorReplay(&store.Run{Checkpoint: &store.Checkpoint{NodeID: "b"}}) != nil {
		t.Error("a settled run is refused")
	}
	approved := &store.Run{UnresolvedToolApproval: "i", Checkpoint: &store.Checkpoint{NodeID: "b", ReplayOwed: map[string]string{store.ReplayOwedTrunk: "b"}}}
	for _, owes := range []bool{true, false} {
		if other := WithAcceptedReplay(approved, &RuntimeError{Code: ErrCodeScratchNotPortable, Message: "scratch"}); !strings.Contains(OperatorMessage(other), all+" too") {
			t.Errorf("an approved call no cancel cut, owing=%t: %v", owes, other)
		}
		approved.Checkpoint.ReplayOwed = nil
	}
	const again = "re-run the node"
	for _, tc := range []struct {
		way string
		r   *store.Run
	}{
		{again, &store.Run{Status: store.RunStatusCancelled}},
		{again, &store.Run{Status: store.RunStatusCancelled, ExecutionGrantEpoch: "g", Checkpoint: &store.Checkpoint{NodeID: "b"}}},
		{again, &store.Run{Status: store.RunStatusFailedResumable, Checkpoint: &store.Checkpoint{NodeID: "b"}}},
		{`go on from node "b", where the run stopped`, &store.Run{Status: store.RunStatusCancelled, Checkpoint: &store.Checkpoint{NodeID: "b"}}},
		{"go on from the output the node recorded, without", &store.Run{Status: store.RunStatusCancelled, Checkpoint: &store.Checkpoint{NodeID: "b", EdgesPending: true}}},
	} {
		tc.r.UnresolvedToolApproval = "i"
		if refusal := CheckOperatorReplay(tc.r); !strings.Contains(OperatorMessage(refusal), tc.way) || !strings.Contains(RemedyOf(refusal).Hint, tc.way) {
			t.Errorf("an approved call: %v, want %q", refusal, tc.way)
		}
	}
}

// replayedRun is a run whose publisher cancel revoked a live grant, launched
// from the program hashed "launch".
func replayedRun(t *testing.T) (store.RunStore, *ir.Workflow, string) {
	t.Helper()
	ctx := t.Context()
	s, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const id = "replayed"
	if _, err := s.CreateRun(ctx, id, "w", nil); err != nil {
		t.Fatal(err)
	}
	r, err := s.LoadRun(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	r.WorkflowHash, r.Status = "launch", store.RunStatusQueued
	if err := s.SaveRun(ctx, r); err != nil {
		t.Fatal(err)
	}
	if r, err = s.LoadRun(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.AcquireRunExecutionIf(ctx, id, store.RunExecutionExpectation{Status: r.Status, Version: r.CASVersion, Epoch: r.ExecutionEpoch, QueuedAt: r.QueuedAt}, store.ExecutionStart); err != nil || !ok {
		t.Fatalf("acquire: %v %v", ok, err)
	}
	if err := s.SaveCheckpoint(ctx, id, &store.Checkpoint{NodeID: "a"}); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.UpdateRunOutcome(ctx, id, store.RunStatusCancelled, "cancelled", store.RunOutcomeMeta{Code: store.FailureCancelled, PublisherCancel: true}, []store.RunStatus{store.RunStatusRunning}); err != nil || !ok {
		t.Fatalf("cancel: %v %v", ok, err)
	}
	wf := &ir.Workflow{Name: "w", Entry: "a", Nodes: map[string]ir.Node{"a": &ir.DoneNode{BaseNode: ir.BaseNode{ID: "a"}}}}
	return s, wf, id
}

// The engine is the last refusal a local resume meets, so it names what the
// surfaces do: the changed source beside the replay, the scratch's loss before
// both, and to a resume given --force that the flag must be kept.
func TestEngineReplayRefusalNamesWhatForceAccepts(t *testing.T) {
	s, wf, id := replayedRun(t)
	resume := func(opts ...EngineOption) error {
		return New(wf, s, nil, append([]EngineOption{WithLogger(iterlog.Nop()), WithWorkflowHash("edited")}, opts...)...).Resume(t.Context(), id, nil)
	}
	const source, replay = "source has also changed", "may run again"
	if err := resume(); !IsAmbiguousEffect(err) || !strings.Contains(OperatorMessage(err), source) {
		t.Errorf("plain resume: %v, want the replay with the changed source", err)
	}
	if _, err := s.AppendEvent(t.Context(), id, store.Event{Type: store.EventSandboxScratchBanked, RunID: id, Data: map[string]any{"banked": false, "empty": false, "reason": "past the cap"}}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		hint string
		opts []EngineOption
	}{
		{"plain", "--force accepts that replay", nil},
		{"forced", "keep --force, which accepts that replay", []EngineOption{WithForceResume(true)}},
	} {
		err := resume(tc.opts...)
		var rt *RuntimeError
		if !errors.As(err, &rt) || rt.Code != ErrCodeScratchNotPortable {
			t.Fatalf("%s: %v, want the scratch's loss first", tc.name, err)
		}
		if !strings.Contains(rt.Message, replay) || !strings.Contains(rt.Message, source) || !strings.Contains(rt.Hint, tc.hint) || rt.AlsoNeedsForce != (tc.opts == nil) {
			t.Errorf("%s: %q / %q also_needs_force=%v", tc.name, rt.Message, rt.Hint, rt.AlsoNeedsForce)
		}
	}
}

// The claim of a forced resume erases the run's mark, so the consent leaves
// its trace: the override event says which acceptances the flag carried.
func TestForcedReplayLeavesATrace(t *testing.T) {
	for _, tc := range []struct {
		name, hash string
		changed    bool
	}{{"replay alone", "launch", false}, {"replay and edited source", "edited", true}} {
		t.Run(tc.name, func(t *testing.T) {
			s, wf, id := replayedRun(t)
			var log bytes.Buffer
			_ = New(wf, s, nil, WithLogger(iterlog.New(iterlog.LevelInfo, &log)), WithWorkflowHash(tc.hash), WithForceResume(true)).Resume(t.Context(), id, nil)
			events, err := s.LoadEvents(t.Context(), id)
			if err != nil {
				t.Fatal(err)
			}
			var overrides []map[string]any
			for _, ev := range events {
				if ev.Type == store.EventRunResumeOverride {
					overrides = append(overrides, ev.Data)
				}
			}
			if len(overrides) != 1 || overrides[0]["replay_accepted"] != true || overrides[0]["workflow_changed"] != tc.changed {
				t.Errorf("override events %v, want one that accepts the replay (workflow_changed=%v)", overrides, tc.changed)
			}
			if !strings.Contains(log.String(), "may run again") {
				t.Errorf("the log does not say the replay was accepted:\n%s", log.String())
			}
		})
	}
}

// notHandedOver refuses a cancelled execution's checkpoint, as if its runner
// were killed before the hand-over.
type notHandedOver struct{ *store.FilesystemRunStore }

func (notHandedOver) HandOverCancelledCheckpoint(context.Context, store.RunExecutionAuthority, *store.Checkpoint, map[string]string) (bool, error) {
	return false, errors.New("killed")
}

// --force accepts the replay the operator was shown, for the resume it came
// with: the same engine resumed again — an automatic retry — refuses the one
// that resume left behind, and another --force accepts it.
func TestAForcedReplayIsAcceptedOnce(t *testing.T) {
	bg := context.Background()
	wf := enginefixture.CompileBotText(t, whenStopLaunchBot)
	s := notHandedOver{tmpStore(t).(*store.FilesystemRunStore)}
	runs := &nodeRuns{}
	stub := countedStub(runs, nil, "b", "fallback")
	stub.on("a", func(map[string]any) (map[string]any, error) {
		runs.add("a")
		if runs.of("a") > 2 {
			return map[string]any{"go": true}, nil
		}
		if ok, err := s.UpdateRunOutcome(bg, "once", store.RunStatusCancelled, "cancelled", store.RunOutcomeMeta{Code: store.FailureCancelled, PublisherCancel: true}, []store.RunStatus{store.RunStatusRunning}); err != nil || !ok {
			t.Errorf("publisher cancel: %v %v", ok, err)
		}
		return nil, errors.New("revoked")
	})
	x := preparedAccountingExecutor{stub}
	if err := New(wf, s, x).Run(bg, "once", nil); err == nil || !loadObserved(t, s, "once").CancelledActiveExecution {
		t.Fatalf("Run: %v; want a cancel that revoked it", err)
	}
	forced := New(wf, s, x, WithForceResume(true))
	if err := forced.Resume(bg, "once", nil); err == nil || IsAmbiguousEffect(err) || runs.of("a") != 2 || !loadObserved(t, s, "once").CancelledActiveExecution {
		t.Fatalf("forced resume: err=%v a=%d; want the replay, cancelled again", err, runs.of("a"))
	}
	if err := forced.Resume(bg, "once", nil); !IsAmbiguousEffect(err) || runs.of("a") != 2 {
		t.Fatalf("CONSENT_KEPT: the same engine resumed again: err=%v a=%d; want AMBIGUOUS_EFFECT and no call", err, runs.of("a"))
	}
	if err := New(wf, s, x, WithForceResume(true)).Resume(bg, "once", nil); err != nil || runs.of("a") != 3 || runs.of("b") != 1 {
		t.Fatalf("another --force: err=%v a=%d b=%d; want the replay", err, runs.of("a"), runs.of("b"))
	}
}
