package mongo

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/acptest"
	"github.com/iterion-cloud/iterion/pkg/backend/acp"
	"github.com/iterion-cloud/iterion/pkg/backend/cost"
	"github.com/iterion-cloud/iterion/pkg/backend/credroute"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/backend/tool"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/dsl/parser/parsertest"
	"github.com/iterion-cloud/iterion/pkg/internal/mongotest"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	natsqueue "github.com/iterion-cloud/iterion/pkg/queue/nats"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/sandbox"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// A fresh runner has no live ACP session, executor, or workspace from the
// pause. Its first prompt must pair the persisted tool calls with the original
// read and the human's answer. Neither effect may be repeated.
func TestACPResumeAcrossRunners(t *testing.T) {
	ctx := store.WithIdentity(t.Context(), "acp-tenant", "operator")
	t.Run("filesystem", func(t *testing.T) {
		root := t.TempDir()
		open := func() store.RunStore {
			s, err := store.New(root)
			if err != nil {
				t.Fatal(err)
			}
			return s
		}
		testACPResume(t, ctx, open(), open(), nil, nil)
	})
	t.Run("mongo", func(t *testing.T) {
		first, next := preparedMongo(t)
		locks, err := store.New(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		first.lockProv = serviceFixtureLocks{runs: locks}
		next.lockProv = serviceFixtureLocks{runs: locks}
		testACPResume(t, ctx, first, next, nil, nil)
	})
	t.Run("mongo-jetstream", func(t *testing.T) {
		t.Run("explicit_release", func(t *testing.T) { testACPLeaseHandoff(t, false, nil) })
		t.Run("owner_loss", func(t *testing.T) { testACPLeaseHandoff(t, true, nil) })
	})
}

// A lost owner disconnects without releasing its JetStream lease. The
// successor must wait for actual broker expiry before resuming the run.
type acpOwnerLoss struct {
	disconnect func()
	ttl        time.Duration
}

// acpHandoffPhase normally spans both lease owners. The kind witness
// runs each half in its own launcher pod, sharing only Mongo and JetStream.
type acpHandoffPhase int

const (
	acpBoth acpHandoffPhase = iota
	acpPause
	acpResume
	// acpKill holds the first decision in flight, reservation armed,
	// until the harness force-stops the launcher pod. acpSuccessor then
	// runs in a fresh pod against the orphan the kill left behind.
	acpKill
	acpSuccessor
)

type acpPlacement struct {
	owned  *ir.SandboxSpec
	phase  acpHandoffPhase
	funded func(context.Context, string, func(api.CreateMessageRequest) string) (context.Context, credroute.Spend)
	runner func(*testing.T, string, string, string) sandbox.Run
	// A real CLI pair can replace the in-memory peer without changing
	// the assertions on the transcript, lease, tools or checkpoints.
	cli     func(func(api.CreateMessageRequest) string) *acp.TurnProvider
	receipt acp.Receipt
}

func testACPLeaseHandoff(t *testing.T, loseOwner bool, place *acpPlacement) {
	base, cancel := mongotest.Ctx(t)
	defer cancel()
	blobs := newInMemoryBlob()
	first, owner, cfg, admitted := subbotLeaseMongoNATS(t, base, blobs)
	if _, ok := store.LeaseIdentityFromContext(admitted); !ok {
		t.Fatal("JetStream handoff requires an admitted lease identity")
	}
	conn, err := natsqueue.Connect(base, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(conn.Close)
	next, err := New(base, Config{
		URI: os.Getenv("ITERION_TEST_MONGO_URI"), Database: first.db.Name(), Blob: blobs,
		LockProvider: natsqueue.NewLockProvider(conn, "acp-successor"), Logger: iterlog.Nop(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, stop := mongotest.TeardownCtx()
		defer stop()
		if err := next.Close(cleanup); err != nil {
			t.Error(err)
		}
	})
	var loss *acpOwnerLoss
	if loseOwner {
		loss = &acpOwnerLoss{disconnect: owner.Close, ttl: cfg.LockTTL}
	}
	testACPResume(t, store.WithOwner(admitted, "operator"), first, next, loss, place)
}

func testACPResume(t *testing.T, ctx context.Context, first, next store.RunStore, loss *acpOwnerLoss, place *acpPlacement) {
	id := acpRunID(place)
	receipt := acp.Receipt{Model: "claude-sonnet-4-6", Input: 10, Output: 3}
	if place != nil && (place.cli != nil || place.funded != nil) {
		receipt = place.receipt
	}
	phase := acpBoth
	if place != nil {
		phase = place.phase
	}
	var reads, questions, turns atomic.Int32
	run := func(s, peer store.RunStore, pending string) error {
		t.Helper()
		wf := acpResumeWorkflow(t, receipt.Model)
		workspace := t.TempDir()
		path, content := "brief", "observed"
		if pending != "" {
			path, content = "decision", "confirmed"
		}
		placement := runtime.WithSandboxOverride("none")
		if place != nil && place.owned != nil {
			// A top-level Kubernetes run has to own its copy of the workspace.
			// An inherited copy cannot legally park for a human interaction.
			// The recorded absolute WorkDir survives a handoff. Mirror a
			// pool's fixed mount path in each launcher's private emptyDir.
			workspace = filepath.Join(os.TempDir(), "acp-work-"+receipt.Model)
			if err := os.Mkdir(workspace, 0o700); err != nil {
				t.Fatal(err)
			}
			if pending != "" {
				if err := os.WriteFile(filepath.Join(workspace, "resuming"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			wf.Sandbox = place.owned
			var active atomic.Bool
			placement = runtime.WithSandboxRunObserver(func(run sandbox.Run) {
				if run != nil && run.Driver() == "kubernetes" {
					active.Store(true)
				}
			})
			defer func() {
				if !active.Load() {
					t.Error("expected an engine-owned Kubernetes tool pod")
				}
			}()
		} else if place != nil {
			// This file must be readable only in the new runner. Neither
			// the launcher nor the other runner has a copy in its cwd.
			placement = runtime.WithSharedSandbox(&runtime.SharedSandbox{
				Run: place.runner(t, os.Getenv("ITERION_ACP_RUNNER"), path, content), WorkspaceFolder: "/workspace",
			})
		} else if err := os.WriteFile(filepath.Join(workspace, path), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		tr := tool.NewRegistry()
		if err := tool.RegisterClawBuiltins(tr, workspace); err != nil {
			t.Fatal(err)
		}
		if err := tool.RegisterClawTodo(tr); err != nil {
			t.Fatal(err)
		}
		if err := tool.RegisterAskUser(tr, nil); err != nil {
			t.Fatal(err)
		}
		decide := func(req api.CreateMessageRequest) string {
			// Check during inference, including when a real CLI is reached
			// through a fresh runner. An unguarded relay could otherwise pass
			// every successful handoff without ever reserving an effect.
			doc, err := s.LoadRun(ctx, id)
			armed := err == nil && len(doc.PendingModelEffects) == 1
			if !armed {
				t.Errorf("missing model reservation during inference: %v", err)
			}
			turns.Add(1)
			if phase == acpKill && armed {
				holdACPDecision(t, receipt.Model)
			}
			return acpResumeReply(t, req, pending)
		}
		reg := model.NewRegistry()
		if place == nil || place.funded == nil {
			var client *acp.TurnProvider
			if place != nil && place.cli != nil {
				client = place.cli(decide)
			} else {
				client = acptest.Provider(t, decide)
				client.Model = receipt.Model
			}
			if place != nil {
				client.RelayMaxCalls = 2
			}
			reg.Register("acp", func(string) (api.APIClient, error) { return client, nil })
		}
		rp := model.RetryPolicy{MaxAttempts: 1, MaxAttemptsTransient: 1, BackoffBase: time.Millisecond}
		br := delegate.NewRegistry()
		hooks := model.EventHooks{OnToolStarted: func(_ string, info model.LLMToolStartedInfo) {
			switch info.ToolName {
			case "read_file":
				reads.Add(1)
			case "ask_user":
				questions.Add(1)
			}
		}}
		var spend credroute.Spend
		if place != nil && place.funded != nil {
			var steps atomic.Int32
			hooks.OnLLMStepFinish = func(_ string, step model.LLMStepInfo) {
				if step.Credential != spend || step.Provider != spend.Slot || step.InputTokens != receipt.Input || step.CacheReadTokens != receipt.CacheRead ||
					step.CacheWriteTokens != receipt.CacheWrite || step.OutputTokens != receipt.Output {
					t.Error("wrong account or counters on metered step")
				}
				steps.Add(1)
			}
			defer func() {
				if steps.Load() != 2 {
					t.Errorf("want two metered steps, got %d", steps.Load())
				}
			}()
		}
		br.Register(delegate.BackendClaw, model.NewClawBackend(reg, hooks, rp))
		exec := model.NewClawExecutor(reg, wf, model.WithBackendRegistry(br), model.WithToolRegistry(tr),
			model.WithWorkDir(workspace), model.WithLogger(iterlog.Nop()), model.WithRetryPolicy(rp))
		defer func() { _ = exec.Close() }()
		runCtx := ctx
		identity, leased := store.LeaseIdentityFromContext(ctx)
		if leased {
			var release func()
			runCtx, release = acpRunnerLease(t, ctx, id, s, peer, loss, pending != "")
			defer release()
		}
		if place != nil && place.funded != nil {
			runCtx, spend = place.funded(runCtx, id, decide)
		}
		engine := runtime.New(wf, s, exec, runtime.WithWorkDir(workspace), runtime.WithLogger(iterlog.Nop()),
			placement, runtime.WithRunnerPool(identity.Pool))
		if pending == "" {
			return engine.Run(runCtx, id, nil)
		}
		return engine.Resume(runCtx, id, map[string]any{delegate.AskUserQuestionKey: "continue-now"})
	}

	if phase != acpResume {
		if err := run(first, next, ""); !errors.Is(err, runtime.ErrRunPaused) {
			t.Fatalf("expected a human pause, got %v", err)
		}
		if reads.Load() != 1 || questions.Load() != 1 || turns.Load() != 2 {
			t.Fatalf("before pause got %d reads, %d questions and %d prompts, want 1, 1, 2", reads.Load(), questions.Load(), turns.Load())
		}
	}
	paused, err := next.LoadRun(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	cp := paused.Checkpoint
	if paused.Status != store.RunStatusPausedWaitingHuman || len(paused.PendingModelEffects) != 0 || cp == nil || cp.InteractionID == "" || cp.BackendPendingToolUseID == "" || len(cp.BackendConversation) == 0 {
		t.Fatalf("missing durable ask_user checkpoint, status %s", paused.Status)
	}
	checkBill := func(cp *store.Checkpoint, calls int) {
		t.Helper()
		if cp == nil {
			t.Fatalf("no checkpoint for %d decisions", calls)
		}
		perCall, _ := cost.EstimateUsageKnownInEnv(ctx, "acp/"+receipt.Model, receipt.Input, receipt.Output, receipt.CacheRead, receipt.CacheWrite)
		wantUSD := float64(calls) * perCall
		wantTokens := (receipt.Input + receipt.Output) * calls
		if wantUSD <= 0 || cp.BudgetTokensUsed != wantTokens || cp.BudgetUnreportedCalls != 0 || math.Abs(cp.BudgetCostUSD-wantUSD) > 1e-12 {
			t.Errorf("%d decisions cost %d tokens, %g USD, %d unknown, want %d/%g/0", calls, cp.BudgetTokensUsed, cp.BudgetCostUSD, cp.BudgetUnreportedCalls, wantTokens, wantUSD)
		}
	}
	checkBill(cp, 2)
	if phase == acpPause {
		return
	}
	reads.Store(0)
	questions.Store(0)
	turns.Store(0)
	if err := run(next, first, cp.BackendPendingToolUseID); err != nil {
		t.Fatalf("resume on fresh runner: %v", err)
	}
	if reads.Load() != 1 || questions.Load() != 0 || turns.Load() != 2 {
		t.Fatalf("resume alone got %d reads, %d questions and %d prompts, want 1, 0, 2", reads.Load(), questions.Load(), turns.Load())
	}
	observer := first
	if loss != nil {
		// The disappeared runner no longer participates in the workflow.
		observer = next
	}
	done, err := observer.LoadRun(ctx, id)
	if err != nil || done.Status != store.RunStatusFinished || len(done.PendingModelEffects) != 0 {
		t.Fatalf("run did not finish: %v", err)
	}
	checkBill(done.Checkpoint, 4)
	ids, err := observer.ListInteractions(ctx, id)
	if err != nil || len(ids) != 1 || ids[0] != cp.InteractionID {
		t.Fatalf("want just the original question, got %d interactions: %v", len(ids), err)
	}
	question, err := observer.LoadInteraction(ctx, id, cp.InteractionID)
	if err != nil || question.AnsweredAt == nil || question.Questions[delegate.AskUserQuestionKey] != "go on?" || question.Answers[delegate.AskUserQuestionKey] != "continue-now" {
		t.Fatalf("missing persisted question and answer: %v", err)
	}
	out, err := observer.LoadLatestArtifact(ctx, id, "judge")
	if err != nil || out.Data["text"] != "done" {
		t.Fatalf("missing resumed output: %v", err)
	}
}

// acpRunID names the witness run. The forced-stop phases run both models
// at once, and the engine-owned tool pod is named after the run: each
// model needs its own run ID there.
func acpRunID(place *acpPlacement) string {
	if place != nil && (place.phase == acpKill || place.phase == acpSuccessor) {
		return "acp-kill-" + strings.ReplaceAll(place.receipt.Model, ".", "-")
	}
	return "acp-resume"
}

// acpResumeWorkflow is the one-node workflow of the resume witnesses: read
// a file, ask the human, then read the answer's file.
func acpResumeWorkflow(t *testing.T, model string) *ir.Workflow {
	t.Helper()
	pr := parsertest.Parse("acp.bot", fmt.Sprintf(`prompt p:
  Read the file, then ask for confirmation.
agent judge:
  backend: claw
  model: "acp/%s"
  system: p
  user: p
  tools: [read_file]
  tool_max_steps: 4
  interaction: human
  publish: verdict
workflow w:
  entry: judge
  worktree: none
  budget:
    max_tokens: 1000
  judge -> done
`, model))
	if len(pr.Diagnostics) != 0 {
		t.Fatal(pr.Diagnostics)
	}
	cr := ir.Compile(pr.File)
	if cr.HasErrors() {
		t.Fatal(cr.Diagnostics)
	}
	return cr.Workflow
}

// holdACPDecision keeps a vendor request in flight for good. It is called
// only once the model reservation is armed, so the marker tells the harness
// that the guest waits on an answer under a live reservation; only the
// forced stop of this pod ends the wait.
func holdACPDecision(t *testing.T, model string) {
	if err := os.WriteFile(filepath.Join(os.TempDir(), "acp-inflight-"+model), nil, 0o600); err != nil {
		t.Error(err)
		return
	}
	select {}
}

// Decide only from the wire transcript. The agent has no cross-turn memory.
func acpResumeReply(t *testing.T, req api.CreateMessageRequest, pending string) string {
	var blocks []api.ContentBlock
	for _, msg := range req.Messages {
		for _, b := range msg.Content {
			if b.Type == "tool_use" || b.Type == "tool_result" {
				blocks = append(blocks, b)
			}
		}
	}
	pair := func(i int, name, text string) bool {
		call, result := blocks[i], blocks[i+1]
		return call.Type == "tool_use" && call.Name == name && call.ID != "" &&
			result.Type == "tool_result" && result.ToolUseID == call.ID && !result.IsError &&
			len(result.Content) == 1 && result.Content[0].Text == text
	}
	switch {
	case pending == "" && len(blocks) == 0:
		return `{"calls":[{"name":"read_file","arguments":{"path":"brief"}}]}`
	case pending == "" && len(blocks) == 2 && pair(0, "read_file", "observed") && blocks[0].Input["path"] == "brief":
		return `{"calls":[{"name":"ask_user","arguments":{"question":"go on?"}}]}`
	case pending != "" && len(blocks) >= 4 && pair(0, "read_file", "observed") && pair(2, "ask_user", "continue-now") &&
		blocks[0].ID != pending && blocks[2].ID == pending && blocks[2].Input["question"] == "go on?":
		// Claw forces an initial tool on each invocation, even after a
		// pause. Only the new workspace holds the decision file.
		if len(blocks) == 4 {
			return `{"calls":[{"name":"read_file","arguments":{"path":"decision"}}]}`
		}
		if len(blocks) == 6 && pair(4, "read_file", "confirmed") && blocks[4].Input["path"] == "decision" && blocks[4].ID != pending && blocks[4].ID != blocks[0].ID {
			return `{"text":"done"}`
		}
	}
	t.Errorf("unexpected ACP transcript with %d tool blocks, resumed=%t", len(blocks), pending != "")
	return `{"text":"invalid transcript"}`
}

// Engine.Run and Resume are called inside the runner's lease in production.
// Keep that lease refreshed through the entire invocation.
func acpRunnerLease(t *testing.T, ctx context.Context, id string, owner, peer store.RunStore, loss *acpOwnerLoss, resuming bool) (context.Context, func()) {
	t.Helper()
	lock, err := owner.LockRun(ctx, id)
	if loss != nil && resuming {
		// JetStream expires the key asynchronously. Only a successful CAS
		// (never a sleep or the local clock) admits the new owner.
		wait, stop := context.WithTimeout(ctx, 3*loss.ttl)
		defer stop()
		for errors.Is(err, natsqueue.ErrLockHeld) {
			select {
			case <-wait.Done():
				t.Fatalf("JetStream lease did not expire: %v", wait.Err())
			case <-time.After(50 * time.Millisecond):
				lock, err = owner.LockRun(wait, id)
			}
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	lease, ok := lock.(*natsqueue.Lock)
	if !ok {
		_ = lock.Unlock()
		t.Fatalf("want JetStream lease, got %T", lock)
	}
	active, cancel := context.WithCancel(ctx)
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(lease.LeaseTTL() / 4)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-active.Done():
				return
			case <-ticker.C:
				if err := lease.Refresh(active); err != nil {
					t.Errorf("refresh ACP lease: %v", err)
					cancel()
					return
				}
			}
		}
	}()
	return active, func() {
		defer cancel()
		close(stop)
		<-done
		if loss != nil && !resuming {
			// Simulate the last heartbeat followed by owner loss at the
			// durable pause. Disconnection must not delete the live key.
			if err := lease.Refresh(ctx); err != nil {
				t.Fatalf("last heartbeat: %v", err)
			}
			loss.disconnect()
		}
		if loss == nil || !resuming {
			if other, err := peer.LockRun(ctx, id); !errors.Is(err, natsqueue.ErrLockHeld) {
				if other != nil {
					_ = other.Unlock()
				}
				t.Errorf("second runner took an unexpired lease: %v", err)
			}
		}
		if loss != nil && !resuming {
			return // No Unlock. The last heartbeat must expire naturally.
		}
		if err := lease.Unlock(); err != nil {
			t.Errorf("release ACP lease: %v", err)
		}
	}
}
