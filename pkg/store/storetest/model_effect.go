package storetest

import (
	"errors"
	"maps"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// Exercise the same continuation fences on disk and against a real Mongo
// replica set. Always reload after a conditional write, including a refusal.
func testModelEffects(t *testing.T, s store.RunStore) {
	ctx := testCtx()
	effects := store.AsModelEffectStore(handoffDecorator{s})
	if effects == nil {
		t.Fatal("decorated store hides model effects")
	}
	t.Run("LatePreEngineRefusal", func(t *testing.T) {
		const id = "effects-pre-engine"
		check := modelEffectChecks{t, s}
		a := correctionStart(t, s, id)
		check.won(effects.ArmModelEffectIf(ctx, id, a, "model"))
		before := check.load(id)
		q := store.PreEngineRefusalRequest{Phase: "workflow", Code: store.FailureExecutionFailed, Message: "missing workflow", Disposition: store.PreEngineRetryPending, PublishedAt: time.Now().UTC()}
		recorder, ok := s.(store.PreEngineRefusalRecorder)
		if !ok {
			t.Skip("backend lacks PreEngineRefusalRecorder")
		}
		result, err := recorder.RecordPreEngineRefusal(ctx, id, q)
		check.must(err)
		after := check.load(id)
		if result.Changed || before.CASVersion != after.CASVersion || !a.Matches(after) || !after.PendingModelEffects["model"] {
			t.Fatal("pre-engine refusal displaced an active model decision")
		}
		check.must(s.SaveCheckpoint(store.WithModelEffectContinuation(ctx, a, "model"), id, &store.Checkpoint{NodeID: "next"}))
		result, err = recorder.RecordPreEngineRefusal(ctx, id, q)
		check.won(result.Changed, err)
	})

	t.Run("Release", func(t *testing.T) {
		check := modelEffectChecks{t, s}
		const id = "effects-release"
		a := correctionStart(t, s, id)
		stale := store.RunExecutionAuthority{RunID: id, Epoch: "earlier"}
		check.won(effects.ArmModelEffectIf(ctx, id, a, "left"))
		check.won(effects.ArmModelEffectIf(ctx, id, a, "right"))
		armed := check.load(id)
		check.lost(effects.ReleaseModelEffectIf(ctx, id, stale, "left"))
		check.lost(effects.ReleaseModelEffectIf(ctx, id, store.RunExecutionAuthority{RunID: "other", Epoch: a.Epoch}, "left"))
		if ok, err := effects.ReleaseModelEffectIf(ctx, id, a, "a.b"); ok || err == nil {
			t.Fatal("invalid effect key accepted")
		}
		if r := check.load(id); r.CASVersion != armed.CASVersion || len(r.PendingModelEffects) != 2 {
			t.Fatal("a refused release changed the run")
		}
		check.won(effects.ReleaseModelEffectIf(ctx, id, a, "left"))
		released := check.load(id)
		if !a.Matches(released) || released.CASVersion == armed.CASVersion || !maps.Equal(released.PendingModelEffects, map[string]bool{"right": true}) {
			t.Fatal("the release lost the grant or another reservation")
		}
		check.won(effects.ReleaseModelEffectIf(ctx, id, a, "left"))
		if r := check.load(id); r.CASVersion != released.CASVersion {
			t.Fatal("a repeated release changed the run")
		}
		if _, ok, err := store.AsRunExecutionStore(s).AcquireRunExecutionIf(ctx, id, executionExpected(released), store.ExecutionStart); ok || err != nil {
			t.Fatalf("reacquired an unresolved invocation: ok=%v err=%v", ok, err)
		}
		check.won(effects.ReleaseModelEffectIf(ctx, id, a, "right"))
		next, ok, err := store.AsRunExecutionStore(s).AcquireRunExecutionIf(ctx, id, executionExpected(check.load(id)), store.ExecutionStart)
		check.won(ok, err)
		check.lost(effects.ReleaseModelEffectIf(ctx, id, a, "right"))
		if r := check.load(id); !next.Matches(r) || len(r.PendingModelEffects) != 0 {
			t.Fatal("a run with no reservation left is not free to go on")
		}
	})

	t.Run("ConcurrentAcquisition", func(t *testing.T) {
		const id = "effects-race"
		a := correctionStart(t, s, id)
		check := modelEffectChecks{t, s}
		before := executionExpected(check.load(id))
		start := make(chan struct{})
		done := make(chan struct{})
		var armed bool
		var armErr error
		go func() {
			defer close(done)
			<-start
			armed, armErr = effects.ArmModelEffectIf(ctx, id, a, "racing")
		}()
		close(start)
		next, acquired, err := store.AsRunExecutionStore(s).AcquireRunExecutionIf(ctx, id, before, store.ExecutionStart)
		<-done
		if err != nil || armErr != nil || armed == acquired {
			t.Fatalf("expected one winner: arm=%v (%v), acquire=%v (%v)", armed, armErr, acquired, err)
		}
		r := check.load(id)
		if a.Matches(r) != armed || next.Matches(r) != acquired || r.PendingModelEffects["racing"] != armed {
			t.Fatal("the durable state does not match the winner")
		}
	})

	t.Run("SiblingPause", func(t *testing.T) {
		check := modelEffectChecks{t, s}
		const id = "effects-sibling"
		a := correctionStart(t, s, id)
		check.won(effects.ArmModelEffectIf(ctx, id, a, "left"))
		check.won(effects.ArmModelEffectIf(ctx, id, a, "right"))
		cp := &store.Checkpoint{NodeID: "gate", InteractionID: "choice"}
		check.must(s.PauseRun(store.WithModelEffectContinuation(ctx, a, "left"), id, cp))
		check.conflict(s.SaveCheckpoint(store.WithModelEffectContinuation(ctx, a, "right"), id, &store.Checkpoint{NodeID: "late"}))
		r := check.load(id)
		if r.Status != store.RunStatusPausedWaitingHuman || r.Checkpoint.InteractionID != cp.InteractionID || !maps.Equal(r.PendingModelEffects, map[string]bool{"right": true}) {
			t.Fatal("the sibling pause lost the pending reservation or interaction")
		}
		claim := store.ToolApprovalClaim{InteractionID: cp.InteractionID, Token: "owner"}
		check.lost(store.AsToolApprovalSpender(s).ClaimToolApprovalResume(ctx, id, claim, r.Status, r.CASVersion))
		quota, err := store.AsCodemodeQuotaResumeClaimer(s).ClaimResumeWithCodemodeQuota(ctx, id, store.CodemodeQuotaResumeClaim{
			ExpectedStatus: r.Status, ExpectedVersion: r.CASVersion,
			PauseHandoff: &store.ResumePauseHandoff{ID: "handoff", NodeID: "gate", InteractionID: "choice"},
		}, store.CodemodeScratchLimits{Entries: 23})
		if err != nil || quota != nil || check.load(id).CASVersion != r.CASVersion {
			t.Fatalf("specialized resume crossed the pending sibling: %v", err)
		}
	})

	t.Run("IndependentBranches", func(t *testing.T) {
		check := modelEffectChecks{t, s}
		const id = "effects-branches"
		a := correctionStart(t, s, id)
		stale := store.RunExecutionAuthority{RunID: id, Epoch: "earlier"}
		left, right := store.NewExecutionEpoch(), store.NewExecutionEpoch()
		for _, bad := range []string{"", "a.b", "$field", "a\x00b", "\xff"} {
			if ok, err := effects.ArmModelEffectIf(ctx, id, a, bad); ok || err == nil {
				t.Fatal("invalid effect key accepted")
			}
		}
		check.won(effects.ArmModelEffectIf(ctx, id, a, left))
		armed := check.load(id)
		check.won(effects.ArmModelEffectIf(ctx, id, a, left))
		check.lost(effects.ArmModelEffectIf(ctx, id, stale, left))
		check.lost(effects.ArmModelEffectIf(ctx, id, store.RunExecutionAuthority{RunID: "other", Epoch: a.Epoch}, left))
		if r := check.load(id); !a.Matches(r) || r.CASVersion != armed.CASVersion || !maps.Equal(r.PendingModelEffects, map[string]bool{left: true}) {
			t.Fatal("repeated arm mutated the reservation or changed the grant")
		}
		check.won(effects.ArmModelEffectIf(ctx, id, a, right))
		// A full metadata save cannot fabricate reservations or remove one.
		r := check.load(id)
		if len(store.RedactRunForOutput(r).PendingModelEffects) != 0 || len(r.PendingModelEffects) != 2 {
			t.Fatal("output redaction exposed or erased reservation identities")
		}
		r.PendingModelEffects = map[string]bool{"fake": true}
		check.must(s.SaveRun(ctx, r))
		check.must(s.SaveCheckpoint(ctx, id, &store.Checkpoint{NodeID: "bookkeeping"}))
		r = check.load(id)
		if !a.Matches(r) || !maps.Equal(r.PendingModelEffects, map[string]bool{left: true, right: true}) {
			t.Fatal("ordinary save altered execution or reservations")
		}
		if _, ok, err := store.AsRunExecutionStore(s).AcquireRunExecutionIf(ctx, id, executionExpected(r), store.ExecutionStart); ok || err != nil {
			t.Fatalf("reacquired an unresolved invocation: ok=%v err=%v", ok, err)
		}
		cp := &store.Checkpoint{NodeID: "successor"}
		ack := store.WithModelEffectContinuation(ctx, a, left)
		check.conflict(s.SaveCheckpoint(store.WithModelEffectContinuation(ctx, stale, left), id, cp))
		check.conflict(s.SaveCheckpoint(store.WithModelEffectContinuation(ctx, a, "fake"), id, cp))
		check.conflict(s.SaveCheckpoint(ack, id, nil))
		check.conflict(s.PauseRun(store.WithModelEffectContinuation(ctx, stale, right), id, &store.Checkpoint{NodeID: "bad", InteractionID: "bad"}))
		if fresh := check.load(id); fresh.CASVersion != r.CASVersion || !a.Matches(fresh) || fresh.Checkpoint.NodeID != "bookkeeping" || len(fresh.PendingModelEffects) != 2 {
			t.Fatal("a refused continuation modified the run")
		}
		check.must(s.SaveCheckpoint(ack, id, cp))
		check.conflict(s.SaveCheckpoint(ack, id, &store.Checkpoint{NodeID: "replayed"}))
		r = check.load(id)
		if !a.Matches(r) || r.Checkpoint.NodeID != cp.NodeID || !maps.Equal(r.PendingModelEffects, map[string]bool{right: true}) {
			t.Fatal("checkpoint did not consume exactly its own reservation")
		}
		check.must(s.PauseRun(store.WithModelEffectContinuation(ctx, a, right), id, &store.Checkpoint{NodeID: "gate", InteractionID: "answer"}))
		r = check.load(id)
		if r.Status != store.RunStatusPausedWaitingHuman || r.ExecutionEpoch == a.Epoch || r.Checkpoint.InteractionID != "answer" || len(r.PendingModelEffects) != 0 {
			t.Fatal("pause did not publish its continuation and retire its own marker")
		}
		if _, ok, err := store.AsRunExecutionStore(s).AcquireRunExecutionIf(ctx, id, executionExpected(r), store.ExecutionResume); err != nil || !ok {
			t.Fatalf("resolved invocation remained fenced: ok=%v err=%v", ok, err)
		}
	})

	t.Run("LaunchCompletion", func(t *testing.T) {
		check := modelEffectChecks{t, s}
		const id = "effects-completion"
		a := correctionStart(t, s, id)
		check.won(effects.ArmModelEffectIf(ctx, id, a, "inflight"))
		// The caller observes the current revision but can have a projection
		// that omits store-owned reservations. The write must judge the row.
		prior := store.RedactRunForOutput(check.load(id))
		p, err := store.FreezeRunLaunch(ctx, &store.Run{ID: id, WorkflowName: prior.WorkflowName, Status: store.RunStatusQueued})
		check.must(err)
		check.must(p.RecordSubmissionAttempt())
		completion, err := store.AsRunLaunchCompleter(s).SealRunLaunchCompletion(ctx, p, prior)
		check.must(err)
		check.conflict(completion.Write(ctx))
		if r := check.load(id); !a.Matches(r) || r.CASVersion != prior.CASVersion || !r.PendingModelEffects["inflight"] {
			t.Fatal("launch completion replaced a pending invocation")
		}
	})

	t.Run("LostExecution", func(t *testing.T) {
		check := modelEffectChecks{t, s}
		const id = "effects-lost"
		a := correctionStart(t, s, id)
		check.won(effects.ArmModelEffectIf(ctx, id, a, "inflight"))
		check.must(s.UpdateRunStatus(ctx, id, store.RunStatusFailedResumable, "interrupted"))
		r := check.load(id)
		if _, ok, err := store.AsRunExecutionStore(s).AcquireRunExecutionIf(ctx, id, executionExpected(r), store.ExecutionResume); ok || err != nil {
			t.Fatalf("resumed with a pending effect: ok=%v err=%v", ok, err)
		}
		now := time.Now().UTC()
		flip := store.AsRevisionQueuedFlipper(s)
		if _, ok, err := flip.FlipAcknowledgedRevisionToQueued(ctx, id, r.Status, now, r.CASVersion); ok || err != nil {
			t.Fatalf("approval override bypassed model effect: ok=%v err=%v", ok, err)
		}
		check.must(s.UpdateRunStatus(ctx, id, store.RunStatusQueued, ""))
		check.lost(store.AsQueuedAttemptClaimer(s).ClaimQueuedRunIfAttempt(ctx, id, now.Add(time.Second)))
		// Return to running under a different owner. A stale arm cannot
		// succeed merely because the same reservation already exists.
		check.must(s.UpdateRunStatus(ctx, id, store.RunStatusRunning, ""))
		check.lost(effects.ArmModelEffectIf(ctx, id, a, "inflight"))
		check.conflict(s.SaveCheckpoint(store.WithModelEffectContinuation(ctx, a, "inflight"), id, &store.Checkpoint{NodeID: "late"}))
		late := store.WithModelCheckpointOwner(ctx, a)
		check.conflict(s.SaveCheckpoint(late, id, &store.Checkpoint{NodeID: "stale-branch"}))
		check.conflict(s.PauseRun(late, id, &store.Checkpoint{NodeID: "stale-gate", InteractionID: "stale"}))
		if r = check.load(id); r.ExecutionEpoch == a.Epoch || !r.PendingModelEffects["inflight"] || r.Checkpoint != nil {
			t.Fatal("late owner replaced the new execution's state")
		}
	})

	t.Run("SiblingFlushAfterPause", func(t *testing.T) {
		check := modelEffectChecks{t, s}
		const id = "effects-flush"
		a := correctionStart(t, s, id)
		check.won(effects.ArmModelEffectIf(ctx, id, a, "sibling"))
		pause, next := store.WithModelBranchPause(ctx, a)
		cp := &store.Checkpoint{NodeID: "router", InteractionID: "choice"}
		check.must(s.PauseRun(pause, id, cp))
		flush := store.WithModelCheckpointOwner(ctx, next)
		check.conflict(s.SaveCheckpoint(store.WithModelCheckpointOwner(ctx, a), id, cp))
		check.conflict(s.SaveCheckpoint(flush, id, &store.Checkpoint{NodeID: "other", InteractionID: "other"}))
		cp.BudgetTokensUsed = 13
		check.must(s.SaveCheckpoint(flush, id, cp))
		r := check.load(id)
		if r.Status != store.RunStatusPausedWaitingHuman || r.ExecutionEpoch != next.Epoch || r.Checkpoint.BudgetTokensUsed != 13 {
			t.Fatal("paused sibling progress lost")
		}
		if !r.PendingModelEffects["sibling"] {
			t.Fatal("bookkeeping settled the sibling")
		}
		commit := store.WithModelEffectContinuation(flush, next, "sibling")
		check.conflict(s.SaveCheckpoint(commit, id, cp))
		cp.Parallel = &store.ParallelCheckpoint{RouterNodeID: "router", PendingInteractionID: "choice"}
		check.conflict(s.SaveCheckpoint(store.WithModelEffectContinuation(flush, a, "sibling"), id, cp))
		check.lost(effects.ArmModelEffectIf(ctx, id, next, "new"))
		check.must(s.SaveCheckpoint(commit, id, cp))
		r = check.load(id)
		if len(r.PendingModelEffects) != 0 || r.Status != store.RunStatusPausedWaitingHuman || r.Checkpoint.InteractionID != "choice" {
			t.Fatal("sibling did not settle on the existing pause")
		}
		if _, won, err := store.AsRunExecutionStore(s).AcquireRunExecutionIf(ctx, id, executionExpected(r), store.ExecutionResume); err != nil || !won {
			t.Fatalf("resume: %v", err)
		}
		check.conflict(s.SaveCheckpoint(flush, id, cp))
	})
	t.Run("ExactApproval", func(t *testing.T) {
		check := modelEffectChecks{t, s}
		const id = "effects-approval"
		correctionStart(t, s, id)
		check.must(s.PauseRun(ctx, id, &store.Checkpoint{NodeID: "gate", InteractionID: "choice"}))
		paused := check.load(id)
		claim := store.ToolApprovalClaim{InteractionID: "choice", Token: "owner"}
		spender := store.AsToolApprovalSpender(s)
		a := store.RunExecutionAuthority{RunID: id, Epoch: store.NewExecutionEpoch()}
		bad := store.WithResumeExecutionClaim(ctx, store.ResumeExecutionClaim{ExpectedEpoch: "old", NextEpoch: a.Epoch})
		check.lost(spender.ClaimToolApprovalResume(bad, id, claim, paused.Status, paused.CASVersion))
		start := store.WithResumeExecutionClaim(ctx, store.ResumeExecutionClaim{ExpectedEpoch: paused.ExecutionEpoch, NextEpoch: a.Epoch})
		start = store.WithModelEffectResume(start)
		effectID := store.ModelResumeEffectID(start)
		check.won(spender.ClaimToolApprovalResume(start, id, claim, paused.Status, paused.CASVersion))
		if r := check.load(id); !a.Matches(r) || !r.PendingModelEffects[effectID] {
			t.Fatal("approval claim left an unguarded dispatch window")
		}
		check.won(spender.SpendToolApproval(ctx, id, claim))
		check.won(effects.ArmModelEffectIf(ctx, id, a, effectID))
		cp := &store.Checkpoint{NodeID: "next"}
		ack := store.WithModelEffectContinuation(ctx, a, effectID)
		check.lost(spender.CommitToolApprovalContinuation(store.WithModelEffectContinuation(ctx, a, "other"), id, claim, cp))
		check.lost(spender.CommitToolApprovalContinuation(ack, id, store.ToolApprovalClaim{InteractionID: "choice", Token: "old"}, cp))
		if r := check.load(id); !a.Matches(r) || !r.PendingModelEffects[effectID] || r.UnresolvedToolApproval != "choice" || r.Checkpoint.NodeID != "gate" {
			t.Fatal("failed commit consumed one of the two fences")
		}
		check.won(spender.CommitToolApprovalContinuation(ack, id, claim, cp))
		if r := check.load(id); !a.Matches(r) || len(r.PendingModelEffects) != 0 || r.UnresolvedToolApproval != "" || r.ToolApprovalClaim != nil || r.Checkpoint.NodeID != "next" {
			t.Fatal("approval and effect did not commit together")
		}
	})

	for _, op := range []string{"finish", "replace"} {
		t.Run("Handoff-"+op, func(t *testing.T) {
			check := modelEffectChecks{t, s}
			id := "effects-" + op
			correctionStart(t, s, id)
			check.must(s.PauseRun(ctx, id, &store.Checkpoint{NodeID: "gate", InteractionID: "first"}))
			r := check.load(id)
			a := store.RunExecutionAuthority{RunID: id, Epoch: store.NewExecutionEpoch()}
			start := store.WithResumeExecutionClaim(ctx, store.ResumeExecutionClaim{ExpectedEpoch: r.ExecutionEpoch, NextEpoch: a.Epoch})
			quota, err := store.AsCodemodeQuotaResumeClaimer(s).ClaimResumeWithCodemodeQuota(start, id, store.CodemodeQuotaResumeClaim{
				ExpectedStatus: r.Status, ExpectedVersion: r.CASVersion,
				PauseHandoff: &store.ResumePauseHandoff{ID: "handoff", NodeID: "gate", InteractionID: "first"},
			}, store.CodemodeScratchLimits{Entries: 23})
			if err != nil || quota == nil {
				t.Fatalf("could not claim the pause: %v", err)
			}
			check.won(effects.ArmModelEffectIf(ctx, id, a, "running"))
			h := store.AsResumePauseHandoffStore(s)
			ack := store.WithModelEffectContinuation(ctx, a, "running")
			cp := &store.Checkpoint{NodeID: "next"}
			commit := h.FinishResumePauseHandoff
			status := store.RunStatusRunning
			if op == "replace" {
				commit = h.ReplaceResumePauseHandoff
				cp.InteractionID = "second"
				status = store.RunStatusPausedWaitingHuman
			} else {
				check.lost(commit(ack, id, "handoff", nil))
			}
			check.lost(commit(ack, id, "wrong", cp))
			check.lost(commit(store.WithModelEffectContinuation(ctx, a, "wrong"), id, "handoff", cp))
			if r = check.load(id); !a.Matches(r) || !r.PendingModelEffects["running"] || r.ResumePauseHandoff == nil {
				t.Fatal("failed handoff commit modified the run")
			}
			check.won(commit(ack, id, "handoff", cp))
			if r = check.load(id); r.Status != status || r.Checkpoint.NodeID != "next" || r.Checkpoint.InteractionID != cp.InteractionID || r.ResumePauseHandoff != nil || len(r.PendingModelEffects) != 0 {
				t.Fatal("handoff and effect did not commit together")
			}
		})
	}
}

type modelEffectChecks struct {
	t     *testing.T
	store store.RunStore
}

func (c modelEffectChecks) must(err error) {
	c.t.Helper()
	if err != nil {
		c.t.Fatal(err)
	}
}

func (c modelEffectChecks) won(ok bool, err error) {
	c.t.Helper()
	if err != nil || !ok {
		c.t.Fatalf("lost mutation: ok=%v err=%v", ok, err)
	}
}

func (c modelEffectChecks) lost(ok bool, err error) {
	c.t.Helper()
	if err != nil || ok {
		c.t.Fatalf("expected refusal: ok=%v err=%v", ok, err)
	}
}

func (c modelEffectChecks) load(id string) *store.Run {
	c.t.Helper()
	_, r, err := store.ObserveRun(testCtx(), c.store, id)
	c.must(err)
	return r
}

func (c modelEffectChecks) conflict(err error) {
	c.t.Helper()
	if !errors.Is(err, store.ErrRunConflict) {
		c.t.Fatalf("expected checkpoint conflict, got %v", err)
	}
}
