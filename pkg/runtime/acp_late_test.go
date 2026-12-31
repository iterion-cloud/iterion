package runtime

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// The second branch's successor lands just before the first owner loses
// its lease. The next owner can already resume the join and finish the run.
// Neither a late acknowledgement nor a lost reply may let the first owner
// put the router back on disk and make the collector runnable again.
func TestACPLateBranchAfterOwnerChange(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reply error
	}{
		{"acknowledged", nil},
		{"lost_reply", errors.New("late checkpoint transport interruption")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const id = "late-branch"
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			s, err := store.New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			var prompts, commits atomic.Int32
			answer := func(api.CreateMessageRequest) string {
				prompts.Add(1)
				return `{"text":"ok"}`
			}
			checkFinished := func(stage string) {
				t.Helper()
				r, err := s.LoadRun(ctx, id)
				if err != nil {
					t.Errorf("%s: %v", stage, err)
					return
				}
				if r.Checkpoint == nil {
					t.Errorf("%s: lost the successor checkpoint", stage)
					return
				}
				if r.Status != store.RunStatusFinished || r.Checkpoint.NodeID != "done" ||
					r.Checkpoint.Parallel != nil || len(r.PendingModelEffects) != 0 || prompts.Load() != 3 {
					t.Errorf("%s: status=%s cursor=%q pending=%d prompts=%d", stage, r.Status, r.Checkpoint.NodeID, len(r.PendingModelEffects), prompts.Load())
				}
			}

			second := acpEffectEngine(t, s, acpParallelWorkflow, answer)
			probe := &modelCheckpointProbe{FilesystemRunStore: s}
			probe.commit = func(c context.Context, id string, cp *store.Checkpoint) error {
				if err := s.SaveCheckpoint(c, id, cp); err != nil {
					return err
				}
				if commits.Add(1) != 2 {
					return nil
				}
				// Hold only the reply. The successor reads the actual store
				// using its own execution grant, outside the probe.
				if cp.NodeID != "fan" || cp.Parallel == nil || prompts.Load() != 2 {
					t.Errorf("expected both branches at the join, cursor=%q prompts=%d", cp.NodeID, prompts.Load())
				}
				if err := s.UpdateRunStatus(ctx, id, store.RunStatusFailedResumable, "owner lost"); err != nil {
					t.Errorf("park orphan: %v", err)
					return err
				}
				if err := second.Resume(ctx, id, nil); err != nil {
					t.Errorf("second owner: %v", err)
					return err
				}
				checkFinished("before late reply")
				return tc.reply
			}

			first := acpEffectEngine(t, probe, acpParallelWorkflow, answer)
			if err := first.Run(ctx, id, nil); err == nil {
				t.Error("superseded owner reported success")
			}
			if commits.Load() != 2 {
				t.Fatalf("first owner committed %d continuations, want two branches", commits.Load())
			}
			checkFinished("after late reply")
			if err := acpEffectEngine(t, s, acpParallelWorkflow, answer).Resume(ctx, id, nil); err == nil || prompts.Load() != 3 {
				t.Fatalf("replayed the completed collector: err=%v prompts=%d", err, prompts.Load())
			}
		})
	}
}

type acpEarlyWriteStore struct {
	*store.FilesystemRunStore
	before func()
}

func (s *acpEarlyWriteStore) SaveCheckpoint(ctx context.Context, id string, cp *store.Checkpoint) error {
	if f := s.before; f != nil {
		s.before = nil
		f()
	}
	return s.FilesystemRunStore.SaveCheckpoint(ctx, id, cp)
}

// Owner B can start from the entry if A has not yet written any checkpoint.
// A must not restore its earlier cursor after B has committed and finished.
func TestACPLateInitialCheckpoint(t *testing.T) {
	const trunk = `schema num:
  n: json
compute start:
  output: num
  expr:
    n: "1"
agent report:
  backend: claw
  model: "acp/test-model"
  user: "Report your decision."
workflow w:
  entry: start
  worktree: none
  sandbox: none
  start -> report
  report -> done
`
	for _, tc := range []struct {
		name, src string
		want      int32
	}{{"trunk", trunk, 1}, {"router", acpParallelWorkflow, 3}} {
		t.Run(tc.name, func(t *testing.T) {
			const id = "late-initial"
			ctx := t.Context()
			s, err := store.New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			var prompts atomic.Int32
			answer := func(api.CreateMessageRequest) string { prompts.Add(1); return `{"text":"ok"}` }
			second := acpEffectEngine(t, s, tc.src, answer)
			probe := &acpEarlyWriteStore{FilesystemRunStore: s}
			probe.before = func() {
				if err := second.Run(ctx, id, nil); err != nil {
					t.Fatalf("second owner: %v", err)
				}
			}
			if err := acpEffectEngine(t, probe, tc.src, answer).Run(ctx, id, nil); !errors.Is(err, errCorrectionOwnershipLost) {
				t.Fatalf("late save: %v", err)
			}
			r, err := s.LoadRun(ctx, id)
			if err != nil || r.Status != store.RunStatusFinished || r.Checkpoint == nil || r.Checkpoint.NodeID != "done" || len(r.PendingModelEffects) != 0 || prompts.Load() != tc.want {
				t.Fatalf("lost completed successor, prompts=%d: %v", prompts.Load(), err)
			}
		})
	}
}

type lostBranchClaimStore struct {
	*store.FilesystemRunStore
	beforeAdvance bool
	conflicts     atomic.Int32
}

func (s *lostBranchClaimStore) SaveCheckpoint(ctx context.Context, id string, cp *store.Checkpoint) error {
	if cp != nil && cp.Parallel != nil && (cp.Parallel.PendingBranchID != "") == s.beforeAdvance {
		if _, ok := store.ModelCheckpointOwner(ctx); ok {
			s.conflicts.Add(1)
			return store.ErrRunConflict
		}
	}
	return s.FilesystemRunStore.SaveCheckpoint(ctx, id, cp)
}

// Losing the grant while saving the answer or its successor must stop the
// branch before even an ordinary tool can run.
func TestLostBranchResumeClaimStopsBeforeTool(t *testing.T) {
	for _, name := range []string{"answer", "successor"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			wf := branchFirstHumanLoopWorkflow()
			exec := &usageCorrectingExecutor{stubExecutor: newStubExecutor()}
			exec.on("entry", func(map[string]any) (map[string]any, error) {
				return map[string]any{"items": []any{map[string]any{"id": "first"}, map[string]any{"id": "second"}}}, nil
			})
			var calls atomic.Int32
			exec.on("work", func(map[string]any) (map[string]any, error) {
				calls.Add(1)
				return nil, errors.New("stale dispatch")
			})
			s, err := store.New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			const id = "lost-branch"
			if err = New(wf, s, exec, WithOutputValidation(true)).Run(ctx, id, nil); !errors.Is(err, ErrRunPaused) {
				t.Fatalf("pause: %v", err)
			}
			probe := &lostBranchClaimStore{FilesystemRunStore: s, beforeAdvance: name == "answer"}
			err = New(wf, probe, exec, WithOutputValidation(true)).Resume(ctx, id, map[string]any{"approved": true})
			if !errors.Is(err, errCorrectionOwnershipLost) || probe.conflicts.Load() == 0 || calls.Load() != 0 {
				t.Fatalf("resume: %v, conflicts=%d calls=%d", err, probe.conflicts.Load(), calls.Load())
			}
		})
	}
}

type siblingPauseStore struct {
	*store.FilesystemRunStore
	ready, paused chan struct{}
}

func (s *siblingPauseStore) PauseRun(ctx context.Context, id string, cp *store.Checkpoint) error {
	select {
	case <-s.ready:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer close(s.paused)
	return s.FilesystemRunStore.PauseRun(ctx, id, cp)
}

// The model response is known when a sibling wins the pause. The flush
// must preserve both results, without running the collector before resume.
func TestACPFinishedSiblingDuringPause(t *testing.T) {
	const src = `router fan:
  mode: fan_out_all
agent a:
  backend: claw
  model: "acp/test-model"
  user: "Report your decision."
human gate:
  interaction: human
agent collect:
  backend: claw
  model: "acp/test-model"
  user: "Summarize."
  await: wait_all
workflow w:
  entry: fan
  worktree: none
  sandbox: none
  budget:
    max_parallel_branches: 2
  fan -> a
  fan -> gate
  a -> collect
  gate -> collect
  collect -> done
`
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	s, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	probe := &siblingPauseStore{s, make(chan struct{}), make(chan struct{})}
	const id = "sibling-paused"
	var prompts atomic.Int32
	answer := func(api.CreateMessageRequest) string { prompts.Add(1); return `{"text":"ok"}` }
	first := acpEffectEngine(t, probe, src, answer)
	first.onNodeFinished = func(_ context.Context, _, node string, _ map[string]any) {
		if node == "a" {
			close(probe.ready)
			select {
			case <-probe.paused:
			case <-ctx.Done():
			}
		}
	}
	if err := first.Run(ctx, id, nil); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("pause: %v", err)
	}
	r, err := s.LoadRun(ctx, id)
	if err != nil || r.Status != store.RunStatusPausedWaitingHuman || len(r.PendingModelEffects) != 0 || r.Checkpoint == nil || r.Checkpoint.InteractionID == "" || prompts.Load() != 1 {
		t.Fatalf("lost sibling continuation, prompts=%d: %v", prompts.Load(), err)
	}
	if err := acpEffectEngine(t, s, src, answer).Resume(ctx, id, map[string]any{}); err != nil || prompts.Load() != 2 {
		t.Fatalf("resume: %v, prompts=%d", err, prompts.Load())
	}
}

type conflictAtLoopStore struct {
	*store.FilesystemRunStore
	conflicts atomic.Int32
}

func (s *conflictAtLoopStore) SaveCheckpoint(ctx context.Context, id string, cp *store.Checkpoint) error {
	if _, ok := store.ModelCheckpointOwner(ctx); ok && cp != nil && cp.Parallel != nil {
		for _, b := range cp.Parallel.Branches {
			if b.LoopCounters["retry"] > 0 {
				s.conflicts.Add(1)
				return store.ErrRunConflict
			}
		}
	}
	return s.FilesystemRunStore.SaveCheckpoint(ctx, id, cp)
}

type loopBoundaryExecutor struct {
	*usageCorrectingExecutor
	calls atomic.Int32
}

func (e *loopBoundaryExecutor) Execute(ctx context.Context, n ir.Node, in map[string]any) (map[string]any, error) {
	if n.NodeID() == "work" && e.calls.Add(1) > 1 {
		// With coalescing a second invocation can start before the write
		// is attempted. It must observe cancellation once the result lands.
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return e.usageCorrectingExecutor.Execute(ctx, n, in)
}

func TestBranchLoopSaverCancelsAfterOwnershipLoss(t *testing.T) {
	for _, window := range []time.Duration{0, time.Millisecond} {
		t.Run(window.String(), func(t *testing.T) {
			wf := branchLocalLoopWorkflow()
			wf.Nodes["work"] = &ir.ToolNode{BaseNode: ir.BaseNode{ID: "work"}}
			exec := &loopBoundaryExecutor{usageCorrectingExecutor: &usageCorrectingExecutor{stubExecutor: newStubExecutor()}}
			exec.on("entry", func(map[string]any) (map[string]any, error) {
				return map[string]any{"items": []any{map[string]any{"id": "only"}}}, nil
			})
			exec.on("work", func(in map[string]any) (map[string]any, error) { return map[string]any{"id": in["id"]}, nil })
			exec.on("judge", func(in map[string]any) (map[string]any, error) {
				return map[string]any{"id": in["id"], "again": true}, nil
			})
			fs, err := store.New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			bank := &conflictAtLoopStore{FilesystemRunStore: fs}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			err = New(wf, bank, exec, WithOutputValidation(true), WithParallelSaveWindow(window)).Run(ctx, "lost-loop", nil)
			calls := exec.calls.Load()
			if ctx.Err() != nil || !errors.Is(err, errCorrectionOwnershipLost) || bank.conflicts.Load() != 1 || calls < 1 || calls > 2 || (window == 0 && calls != 1) {
				t.Fatalf("loop after loss: calls=%d conflicts=%d ctx=%v err=%v", calls, bank.conflicts.Load(), ctx.Err(), err)
			}
		})
	}
}
