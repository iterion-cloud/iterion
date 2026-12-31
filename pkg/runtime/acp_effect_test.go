package runtime

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/acptest"
	"github.com/iterion-cloud/iterion/internal/enginefixture"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/store"
)

type modelCheckpointProbe struct {
	*store.FilesystemRunStore
	commit func(context.Context, string, *store.Checkpoint) error
}

func (s *modelCheckpointProbe) SaveCheckpoint(ctx context.Context, id string, cp *store.Checkpoint) error {
	if _, _, ok := store.ModelEffectContinuationFromContext(ctx); ok {
		return s.commit(ctx, id, cp)
	}
	return s.FilesystemRunStore.SaveCheckpoint(ctx, id, cp)
}

func acpEffectEngine(t *testing.T, s store.RunStore, src string, answer func(api.CreateMessageRequest) string) *Engine {
	t.Helper()
	wf := enginefixture.CompileBotText(t, src)
	ws := t.TempDir()
	client := acptest.Provider(t, answer)
	reg := model.NewRegistry()
	reg.Register("acp", func(string) (api.APIClient, error) { return client, nil })
	backends := delegate.NewRegistry()
	backends.Register(delegate.BackendClaw, model.NewClawBackend(reg, model.EventHooks{}, model.RetryPolicy{MaxAttempts: 1}))
	exec := model.NewClawExecutor(reg, wf, model.WithBackendRegistry(backends), model.WithWorkDir(ws), model.WithLogger(iterlog.Nop()))
	t.Cleanup(func() { _ = exec.Close() })
	return New(wf, s, exec, WithWorkDir(ws), WithSandboxOverride("none"), WithLogger(iterlog.Nop()))
}

// A lost checkpoint reply must not send a completed node back through claw.
// If the write never landed there is no safe cursor, even for a forced resume.
func TestACPModelContinuationWriteUncertain(t *testing.T) {
	const src = `agent first:
  backend: claw
  model: "acp/test-model"
  user: "Report your decision."
workflow w:
  entry: first
  worktree: none
  sandbox: none
  first -> done
`
	for _, tc := range []struct {
		name   string
		landed bool
	}{{"before_write", false}, {"lost_reply", true}} {
		t.Run(tc.name, func(t *testing.T) {
			const id = "cursor"
			ctx := t.Context()
			s, err := store.New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			var calls atomic.Int32
			answer := func(api.CreateMessageRequest) string {
				calls.Add(1)
				r, err := s.LoadRun(ctx, id)
				if err != nil || len(r.PendingModelEffects) != 1 {
					t.Errorf("missing reservation before prompt: %v", err)
				}
				return `{"text":"ready"}`
			}
			probe := &modelCheckpointProbe{FilesystemRunStore: s}
			probe.commit = func(c context.Context, id string, cp *store.Checkpoint) error {
				if cp.NodeID != "done" {
					t.Fatalf("saved cursor %q", cp.NodeID)
				}
				if tc.landed {
					if err := s.SaveCheckpoint(c, id, cp); err != nil {
						t.Fatal(err)
					}
				}
				return errors.New("checkpoint transport interrupted")
			}
			if err := acpEffectEngine(t, probe, src, answer).Run(ctx, id, nil); !IsAmbiguousEffect(err) {
				t.Fatalf("unexpected failure: %v", err)
			}
			r, err := s.LoadRun(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if tc.landed {
				if len(r.PendingModelEffects) != 0 || r.Checkpoint == nil || r.Checkpoint.NodeID != "done" {
					t.Fatal("lost reply regressed a committed successor")
				}
				// Run starts at the entry. Only Resume can consume the
				// committed successor after orphan reconciliation.
				if err := acpEffectEngine(t, s, src, answer).Run(ctx, id, nil); !errors.Is(err, ErrAdmissionStopped) || calls.Load() != 1 {
					t.Fatalf("restarted a saved cursor: %v, prompts = %d", err, calls.Load())
				}
			} else {
				if len(r.PendingModelEffects) != 1 {
					t.Fatal("uncommitted write lost the reservation")
				}
				if err := acpEffectEngine(t, s, src, answer).Run(ctx, id, nil); !IsAmbiguousEffect(err) {
					t.Fatalf("pickup: %v", err)
				}
			}
			if err := s.UpdateRunStatus(ctx, id, store.RunStatusFailedResumable, "owner lost"); err != nil {
				t.Fatal(err)
			}
			resumeErr := acpEffectEngine(t, s, src, answer).Resume(ctx, id, nil)
			if (tc.landed && resumeErr != nil) || (!tc.landed && !IsAmbiguousEffect(resumeErr)) || calls.Load() != 1 {
				t.Fatalf("resume: %v, prompts = %d", resumeErr, calls.Load())
			}
		})
	}
}

func TestACPReviewCompanionContinuation(t *testing.T) {
	const id = "gate"
	const src = `schema verdict:
  decision: string
  confidence: string
human gate:
  interaction: review
  model: "acp/test-model"
  posture: agent_verdict_ok
  merge_into: none
  max_turns: 3
  output: verdict
workflow wf:
  entry: gate
  worktree: auto
  sandbox: none
  gate -> done
`
	repo, _ := initBareishRepo(t)
	ctx := t.Context()
	s := tmpStore(t)
	var calls atomic.Int32
	engine := func() *Engine {
		e := acpEffectEngine(t, s, src, func(api.CreateMessageRequest) string {
			run, err := s.LoadRun(ctx, id)
			if err != nil || len(run.PendingModelEffects) != 1 {
				t.Errorf("unprotected companion call: %v", err)
			}
			if calls.Add(1) == 1 {
				return `{"calls":[{"name":"structured_output","arguments":{"decision":"review","confidence":"low","message":"Confirm","needs_human_input":true}}]}`
			}
			return `{"calls":[{"name":"structured_output","arguments":{"decision":"approved","confidence":"high","message":"OK","needs_human_input":false}}]}`
		})
		e.workDir = repo
		return e
	}
	if err := engine().Run(ctx, id, nil); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("first verdict: %v", err)
	}
	paused, err := s.LoadRun(ctx, id)
	if err != nil || len(paused.PendingModelEffects) != 0 || calls.Load() != 1 {
		t.Fatalf("first pause: %v, prompts = %d", err, calls.Load())
	}
	if err := engine().Resume(ctx, id, map[string]any{reviewActionKey: reviewActionReply, reviewReplyKey: "confirmed"}); err != nil {
		t.Fatalf("second verdict: %v", err)
	}
	done, err := s.LoadRun(ctx, id)
	if err != nil || len(done.PendingModelEffects) != 0 || calls.Load() != 2 || done.Status != store.RunStatusFinished || done.Checkpoint == nil || done.Checkpoint.NodeID != "done" {
		t.Fatalf("missing successor, prompts = %d, err = %v", calls.Load(), err)
	}
}

const acpParallelWorkflow = `router fan:
  mode: fan_out_all
agent a:
  backend: claw
  model: "acp/test-model"
  user: "Inspect A."
agent b:
  backend: claw
  model: "acp/test-model"
  user: "Inspect B."
agent collect:
  backend: claw
  model: "acp/test-model"
  user: "Report a verdict."
  await: wait_all
workflow w:
  entry: fan
  worktree: none
  sandbox: none
  fan -> a
  fan -> b
  a -> collect
  b -> collect
  collect -> done
`

func TestACPBestEffortStopsOnUncommittedBranch(t *testing.T) {
	t.Run("invalid_decision", func(t *testing.T) { checkACPBestEffort(t, false) })
	t.Run("panic_before_checkpoint", func(t *testing.T) { checkACPBestEffort(t, true) })
}

func checkACPBestEffort(t *testing.T, panicAtFinish bool) {
	const id = "failed-branch"
	ctx := t.Context()
	s, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	src := strings.Replace(acpParallelWorkflow, "await: wait_all", "await: best_effort", 1)
	engine := acpEffectEngine(t, s, src, func(api.CreateMessageRequest) string {
		if calls.Add(1) == 1 && !panicAtFinish {
			return `{"calls":[]}`
		}
		return `{"text":"ok"}`
	})
	if panicAtFinish {
		engine.onNodeFinished = func(_ context.Context, _, nodeID string, _ map[string]any) {
			if nodeID == "a" {
				panic("node completion interrupted")
			}
		}
	}
	if err := engine.Run(ctx, id, nil); !IsAmbiguousEffect(err) {
		t.Fatalf("join did not stop on the uncertain branch: %v", err)
	}
	r, err := s.LoadRun(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if r.FailureCode != store.FailureAmbiguousEffect || len(r.PendingModelEffects) != 1 || calls.Load() != 2 {
		t.Fatalf("code %s, pending %d, prompts %d", r.FailureCode, len(r.PendingModelEffects), calls.Load())
	}
}

// Both siblings must be armed before the first can finish. At the first
// successor exactly one reservation must remain in the durable run.
func TestACPParallelModelContinuations(t *testing.T) {
	const src = acpParallelWorkflow
	const id = "siblings"
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	s, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	probe := &modelCheckpointProbe{FilesystemRunStore: s}
	var prompts, commits atomic.Int32
	ready := make(chan struct{})
	answer := func(api.CreateMessageRequest) string {
		switch prompts.Add(1) {
		case 1:
			select {
			case <-ready:
			case <-ctx.Done():
				t.Error("other branch did not start")
			}
		case 2:
			close(ready)
		}
		return `{"text":"ok"}`
	}
	probe.commit = func(c context.Context, id string, cp *store.Checkpoint) error {
		if err := s.SaveCheckpoint(c, id, cp); err != nil {
			return err
		}
		r, err := s.LoadRun(ctx, id)
		if err != nil {
			return err
		}
		n := commits.Add(1)
		want := 0
		if n == 1 {
			want = 1
		}
		if len(r.PendingModelEffects) != want {
			t.Errorf("commit %d: pending = %d, want %d", n, len(r.PendingModelEffects), want)
		}
		if n <= 2 {
			if cp.NodeID != "fan" || cp.Parallel == nil {
				t.Error("branch saved without a router cursor")
			} else {
				var advanced int32
				for _, branch := range cp.Parallel.Branches {
					if branch.CurrentNodeID == "collect" {
						advanced++
					}
				}
				if advanced != n {
					t.Errorf("commit %d: advanced %d branches", n, advanced)
				}
			}
		}
		return nil
	}
	if err := acpEffectEngine(t, probe, src, answer).Run(ctx, id, nil); err != nil {
		t.Fatal(err)
	}
	if prompts.Load() != 3 || commits.Load() != 3 {
		t.Fatalf("prompts = %d, continuations = %d", prompts.Load(), commits.Load())
	}
}
