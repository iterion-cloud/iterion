package storetest

import (
	"maps"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// testCancelledCheckpointHandOver holds the one write a revoked execution
// makes: its last checkpoint, once, while nothing but its own undecided effect
// was recorded since the cancel. Settled, a plain resume follows; otherwise
// the mark stays, and only an acknowledged one does.
func testCancelledCheckpointHandOver(t *testing.T, s store.RunStore) {
	ctx := testCtx()
	hand, fl := store.AsCancelledCheckpointStore(handoffDecorator{s}), store.AsRevisionQueuedFlipper(s)
	if hand == nil || fl == nil {
		t.Fatal("the store cannot take a cancelled execution's checkpoint")
	}
	load := func(t *testing.T, id string) *store.Run {
		t.Helper()
		return modelEffectChecks{t, s}.load(id)
	}
	acquire := func(t *testing.T, id string, intent store.RunExecutionIntent) store.RunExecutionAuthority {
		t.Helper()
		r := load(t, id)
		a, ok, err := store.AsRunExecutionStore(s).AcquireRunExecutionIf(ctx, id, store.RunExecutionExpectation{Status: r.Status, Version: r.CASVersion, Epoch: r.ExecutionEpoch, QueuedAt: r.QueuedAt}, intent)
		if err != nil || !ok {
			t.Fatalf("acquire: %v %v", ok, err)
		}
		return a
	}
	start := func(t *testing.T, id string) store.RunExecutionAuthority {
		t.Helper()
		if _, err := s.CreateRun(ctx, id, "wf", nil); err != nil {
			t.Fatal(err)
		}
		a := acquire(t, id, store.ExecutionStart)
		if err := s.SaveCheckpoint(ctx, id, &store.Checkpoint{NodeID: "recorded"}); err != nil {
			t.Fatal(err)
		}
		return a
	}
	cancel := func(t *testing.T, id string, publisher bool) {
		t.Helper()
		if ok, err := s.UpdateRunOutcome(ctx, id, store.RunStatusCancelled, "stop", store.RunOutcomeMeta{Code: store.FailureCancelled, PublisherCancel: publisher}, []store.RunStatus{store.RunStatusRunning}); err != nil || !ok {
			t.Fatalf("cancel: %v %v", ok, err)
		}
	}
	requeue := func(t *testing.T, id string) {
		t.Helper()
		r := load(t, id)
		if _, ok, err := fl.FlipAcknowledgedRevisionToQueued(ctx, id, r.Status, time.Now(), r.CASVersion); err != nil || !ok {
			t.Fatalf("acknowledged flip: %v %v", ok, err)
		}
	}
	cut := map[string]string{store.ReplayOwedTrunk: "stopped"}
	stopped := func() *store.Checkpoint {
		return &store.Checkpoint{NodeID: "stopped", BudgetTokensUsed: 7, InteractionID: "asked", InteractionQuestions: map[string]any{"q": "?"}}
	}

	for _, tc := range []struct {
		name          string
		cp            *store.Checkpoint
		owed          map[string]string // none settles
		pending       bool              // a model effect of the execution is
		status        store.RunStatus   // failed_resumable: the cut node's end is on record
		plain, forced bool
	}{
		{name: "settled", cp: stopped(), plain: true, forced: true},
		{name: "settled on the checkpoint on record", plain: true, forced: true},
		{name: "a node was cut", cp: stopped(), owed: cut, forced: true},
		{name: "a node on record was cut", owed: cut, forced: true},
		{name: "a node was cut and its end is on record", cp: stopped(), owed: cut, forced: true, status: store.RunStatusFailedResumable},
		{name: "a model effect is pending", cp: stopped(), pending: true},
	} {
		t.Run("lands once/"+tc.name, func(t *testing.T) {
			id := "hand-over-" + strings.ReplaceAll(tc.name, " ", "-")
			a := start(t, id)
			if tc.pending {
				if ok, err := store.AsModelEffectStore(s).ArmModelEffectIf(ctx, id, a, "model"); err != nil || !ok {
					t.Fatalf("arm: %v %v", ok, err)
				}
			}
			cancel(t, id, true)
			if tc.status == "" {
				tc.status = store.RunStatusCancelled
			} else if err := s.FailRunResumable(ctx, id, &store.Checkpoint{NodeID: "recorded"}, "undecided", store.FailureAmbiguousEffect); err != nil {
				t.Fatal(err)
			}
			before := load(t, id)
			if ok, err := hand.HandOverCancelledCheckpoint(ctx, a, tc.cp, tc.owed); err != nil || !ok {
				t.Fatalf("NOT_HANDED_OVER: %v %v", ok, err)
			}
			r, node, tokens := load(t, id), "recorded", 0
			if tc.cp != nil {
				node, tokens = "stopped", 7
			}
			if r.Status != tc.status || r.FailureCode != before.FailureCode || r.Error != before.Error || r.ExecutionEpoch != before.ExecutionEpoch || r.OutcomeSeq != before.OutcomeSeq || !r.UpdatedAt.Equal(before.UpdatedAt) || len(r.PendingModelEffects) != len(before.PendingModelEffects) {
				t.Fatalf("the hand-over moved more than the checkpoint: %+v", r)
			}
			if r.CancelledActiveExecution != (len(tc.owed) != 0) || r.Checkpoint == nil || !maps.Equal(r.Checkpoint.ReplayOwed, tc.owed) || r.Checkpoint.NodeID != node || r.Checkpoint.BudgetTokensUsed != tokens || r.CASVersion <= before.CASVersion {
				t.Fatalf("WRONG_HAND_OVER: mark=%v version %d after %d checkpoint=%+v; want %q at %d tokens, owed=%v, under a new version", r.CancelledActiveExecution, r.CASVersion, before.CASVersion, r.Checkpoint, node, tokens, tc.owed)
			}
			if r.Checkpoint.InteractionID != "" || len(r.Checkpoint.InteractionQuestions) != 0 {
				t.Errorf("PAUSE_POINTER_KEPT: %q on a stopped run", r.Checkpoint.InteractionID)
			}
			if ok, err := hand.HandOverCancelledCheckpoint(ctx, a, &store.Checkpoint{NodeID: "again"}, nil); err != nil || ok {
				t.Fatalf("HANDED_OVER_TWICE: %v %v", ok, err)
			}
			if _, ok, err := fl.FlipToQueued(ctx, id, r.Status, time.Now()); err != nil || ok != tc.plain {
				t.Fatalf("PLAIN_RESUME: %v %v, want %v", ok, err, tc.plain)
			}
			if tc.plain {
				return
			}
			if _, ok, err := fl.FlipAcknowledgedRevisionToQueued(ctx, id, r.Status, time.Now(), r.CASVersion); err != nil || ok != tc.forced {
				t.Fatalf("FORCED_RESUME: %v %v, want %v", ok, err, tc.forced)
			}
		})
	}

	for _, tc := range []struct {
		name string
		// stop ends the execution and returns the authority that hands over.
		stop func(t *testing.T, id string) store.RunExecutionAuthority
	}{
		{"another grant", func(t *testing.T, id string) store.RunExecutionAuthority {
			start(t, id)
			cancel(t, id, true)
			return store.RunExecutionAuthority{RunID: id, Epoch: store.NewExecutionEpoch()}
		}},
		{"a cancel that revoked nothing", func(t *testing.T, id string) store.RunExecutionAuthority {
			a := start(t, id)
			cancel(t, id, false)
			return a
		}},
		{"a resume is queued", func(t *testing.T, id string) store.RunExecutionAuthority {
			a := start(t, id)
			cancel(t, id, true)
			requeue(t, id)
			return a
		}},
		{"an execution was admitted since", func(t *testing.T, id string) store.RunExecutionAuthority {
			a := start(t, id)
			cancel(t, id, true)
			requeue(t, id)
			acquire(t, id, store.ExecutionResume)
			cancel(t, id, true)
			return a
		}},
		{"a rewind has claimed the run", func(t *testing.T, id string) store.RunExecutionAuthority {
			a := start(t, id)
			cancel(t, id, true)
			r := load(t, id)
			r.ResumeRequiresExplicit = true
			if err := s.SaveRun(ctx, r); err != nil {
				t.Fatal(err)
			}
			return a
		}},
	} {
		t.Run("refused/"+tc.name, func(t *testing.T) {
			id := "hand-over-refused-" + strings.ReplaceAll(tc.name, " ", "-")
			a := tc.stop(t, id)
			before := load(t, id)
			if ok, err := hand.HandOverCancelledCheckpoint(ctx, a, stopped(), cut); err != nil || ok {
				t.Errorf("HANDED_OVER: %v %v, want a refusal", ok, err)
			}
			if after := load(t, id); !reflect.DeepEqual(before, after) {
				t.Errorf("a refused hand-over changed the run: before=%+v after=%+v", before, after)
			}
		})
	}

	t.Run("lands once/an approved call is unresolved", func(t *testing.T) {
		const id = "hand-over-unresolved"
		start(t, id)
		if err := s.PauseRun(ctx, id, &store.Checkpoint{NodeID: "recorded", InteractionID: "choice"}); err != nil {
			t.Fatal(err)
		}
		r, a := load(t, id), store.RunExecutionAuthority{RunID: id, Epoch: store.NewExecutionEpoch()}
		claim, spender := store.ToolApprovalClaim{InteractionID: "choice", Token: "t"}, store.AsToolApprovalSpender(s)
		claimCtx := store.WithResumeExecutionClaim(ctx, store.ResumeExecutionClaim{ExpectedEpoch: r.ExecutionEpoch, NextEpoch: a.Epoch})
		if ok, err := spender.ClaimToolApprovalResume(claimCtx, id, claim, r.Status, r.CASVersion); err != nil || !ok {
			t.Fatalf("claim: %v %v", ok, err)
		}
		if ok, err := spender.SpendToolApproval(ctx, id, claim); err != nil || !ok {
			t.Fatalf("spend: %v %v", ok, err)
		}
		cancel(t, id, true)
		if ok, err := hand.HandOverCancelledCheckpoint(ctx, a, stopped(), nil); err != nil || !ok {
			t.Fatalf("NOT_HANDED_OVER: %v %v", ok, err)
		}
		if _, ok, err := fl.FlipToQueued(ctx, id, store.RunStatusCancelled, time.Now()); err != nil || ok {
			t.Fatalf("PLAIN_RESUME: %v %v; the approved call still asks", ok, err)
		}
	})
	// What a cancel leaves owed outlives the claim that clears its mark, and the
	// next cancel marks the run again, running or not.
	t.Run("owed until a checkpoint says otherwise", func(t *testing.T) {
		const id = "hand-over-owed"
		owes := func(step string, marked bool, owed map[string]string) {
			t.Helper()
			if r := load(t, id); r.CancelledActiveExecution != marked || r.Checkpoint == nil || r.Checkpoint.NodeID != "recorded" || !maps.Equal(r.Checkpoint.ReplayOwed, owed) {
				t.Fatalf("WRONG_DEBT: %s: mark=%v checkpoint=%+v; want mark=%v owed=%v", step, r.CancelledActiveExecution, r.Checkpoint, marked, owed)
			}
		}
		stop := func(status store.RunStatus, publisher bool) {
			t.Helper()
			if ok, err := s.UpdateRunOutcome(ctx, id, status, "stop", store.RunOutcomeMeta{PublisherCancel: publisher}, []store.RunStatus{load(t, id).Status}); err != nil || !ok {
				t.Fatalf("stop %s: %v %v", status, ok, err)
			}
		}
		unknown, named := map[string]string{store.ReplayOwedUnknown: ""}, map[string]string{"branch_fan_x": "x"}
		start(t, id)
		cancel(t, id, true)
		owes("cancelled", true, unknown)
		requeue(t, id)
		owes("forced", true, unknown)
		a := acquire(t, id, store.ExecutionResume)
		owes("claimed", false, unknown)
		cancel(t, id, true)
		owes("cancelled again", true, unknown)
		if ok, err := hand.HandOverCancelledCheckpoint(ctx, a, nil, named); err != nil || !ok {
			t.Fatalf("NOT_HANDED_OVER: %v %v", ok, err)
		}
		owes("handed over", true, named)
		requeue(t, id)
		stop(store.RunStatusFailedResumable, false)
		owes("parked before its claim", false, named)
		stop(store.RunStatusCancelled, false)
		owes("cancelled by its own engine", false, named)
		requeue(t, id)
		stop(store.RunStatusCancelled, true)
		owes("cancelled while parked", true, named)
		requeue(t, id)
		acquire(t, id, store.ExecutionResume)
		if err := s.SaveCheckpoint(ctx, id, &store.Checkpoint{NodeID: "recorded"}); err != nil {
			t.Fatal(err)
		}
		stop(store.RunStatusPausedOperator, false)
		stop(store.RunStatusCancelled, true)
		owes("begun again, then cancelled", false, nil)
	})
	t.Run("a run cancelled before its first checkpoint", func(t *testing.T) {
		const id = "hand-over-no-checkpoint"
		if _, err := s.CreateRun(ctx, id, "wf", nil); err != nil {
			t.Fatal(err)
		}
		a := acquire(t, id, store.ExecutionStart)
		cancel(t, id, true)
		if r := load(t, id); !r.CancelledActiveExecution || r.Checkpoint != nil {
			t.Fatalf("CHECKPOINT_INVENTED: mark=%v %+v", r.CancelledActiveExecution, r.Checkpoint)
		}
		if ok, err := hand.HandOverCancelledCheckpoint(ctx, a, nil, nil); err != nil || !ok {
			t.Fatalf("NOT_HANDED_OVER: %v %v", ok, err)
		}
		if r := load(t, id); r.CancelledActiveExecution || r.Checkpoint != nil {
			t.Fatalf("CHECKPOINT_INVENTED: mark=%v %+v", r.CancelledActiveExecution, r.Checkpoint)
		}
	})
	t.Run("owed by a run without a checkpoint", func(t *testing.T) {
		const id = "hand-over-owed-no-checkpoint"
		if _, err := s.CreateRun(ctx, id, "wf", nil); err != nil {
			t.Fatal(err)
		}
		a := acquire(t, id, store.ExecutionStart)
		cancel(t, id, true)
		if ok, err := hand.HandOverCancelledCheckpoint(ctx, a, nil, map[string]string{store.ReplayOwedUnknown: ""}); err != nil || !ok {
			t.Fatalf("NOT_HANDED_OVER: %v %v", ok, err)
		}
		if r := load(t, id); !r.CancelledActiveExecution || r.Checkpoint != nil {
			t.Fatalf("CHECKPOINT_INVENTED: mark=%v %+v", r.CancelledActiveExecution, r.Checkpoint)
		}
	})
	t.Run("refused/the run is deleted", func(t *testing.T) {
		const id = "hand-over-deleted"
		a := start(t, id)
		cancel(t, id, true)
		if err := s.DeleteRun(ctx, id); err != nil {
			t.Fatal(err)
		}
		if ok, err := hand.HandOverCancelledCheckpoint(ctx, a, stopped(), cut); ok {
			t.Errorf("HANDED_OVER_A_DELETED_RUN: %v", err)
		}
	})
}
