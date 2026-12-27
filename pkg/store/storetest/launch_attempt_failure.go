package storetest

import (
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// testLaunchAttemptFailure: a launch's rollback ends the run only while it is
// still the launch's attempt (store.FailRunAtLaunchIfAttempt over
// store.LaunchAttemptFailer): the status the launch persisted AND the
// queued_at marker it persisted, in one write. A run another attempt queued
// since (a keyed submission's completion, under a later marker), or one a
// runner claimed, is left as it is, with nothing on its timeline.
func testLaunchAttemptFailure(t *testing.T, s store.RunStore) {
	t.Helper()
	failer := store.AsLaunchAttemptFailer(s)
	if failer == nil {
		t.Skip("backend does not implement LaunchAttemptFailer")
	}
	ctx := testCtx()
	// observed reads runID through the read door (store.ObserveRun).
	observed := func(t *testing.T, runID string) *store.Run {
		t.Helper()
		_, r, err := store.ObserveRun(ctx, s, runID)
		if err != nil {
			t.Fatalf("ObserveRun %s: %v", runID, err)
		}
		return r
	}
	// launched persists runID as a launch does, in status at marker.
	launched := func(t *testing.T, runID string, status store.RunStatus, marker time.Time) {
		t.Helper()
		now := time.Now().UTC()
		r := &store.Run{ID: runID, WorkflowName: "wf", Status: status, CreatedAt: now, UpdatedAt: now, QueuedAt: &marker}
		if err := s.SaveRun(ctx, r); err != nil {
			t.Fatalf("persist the launch of %s: %v", runID, err)
		}
	}
	launchFailures := func(t *testing.T, runID string) int {
		t.Helper()
		events, err := s.LoadEvents(ctx, runID)
		if err != nil {
			t.Fatalf("LoadEvents %s: %v", runID, err)
		}
		n := 0
		for _, e := range events {
			if e.Type == store.EventRunFailed && e.Data["code"] == string(store.FailureLaunchFailed) {
				n++
			}
		}
		return n
	}
	// unchanged fails unless runID still reads as before, with no launch
	// failure on its timeline.
	unchanged := func(t *testing.T, runID string, before *store.Run, what string) {
		t.Helper()
		r := observed(t, runID)
		if r.Status != before.Status || r.CASVersion != before.CASVersion || r.FailureCode != "" || r.QueuedAt == nil || !r.QueuedAt.Equal(*before.QueuedAt) {
			t.Fatalf("%s: run %s is %s/%s at version %d, queued %v: want it untouched, %s at version %d, queued %v",
				what, runID, r.Status, r.FailureCode, r.CASVersion, r.QueuedAt, before.Status, before.CASVersion, before.QueuedAt)
		}
		if n := launchFailures(t, runID); n != 0 {
			t.Fatalf("%s: run %s carries %d launch failures on its timeline, want none", what, runID, n)
		}
	}
	marker := store.QueuedFlipAt(time.Now().Add(-time.Second))

	t.Run("refusals", func(t *testing.T) {
		const runID = "run-launch-attempt-refusals"
		launched(t, runID, store.RunStatusQueued, marker)
		before := observed(t, runID)
		if _, err := failer.FailLaunchAttempt(ctx, runID, time.Time{}, "x", []store.RunStatus{store.RunStatusQueued}); err == nil {
			t.Fatal("a launch attempt failed without its marker: want an error")
		}
		if _, err := failer.FailLaunchAttempt(ctx, runID, marker, "x", nil); err == nil {
			t.Fatal("a launch attempt failed with no expected status: want an error")
		}
		if _, err := store.FailRunAtLaunchIfAttempt(ctx, s, runID, "x", time.Time{}, store.RunStatusQueued); err == nil {
			t.Fatal("the writer without the attempt's marker: want an error")
		}
		if _, err := store.FailRunAtLaunchIfAttempt(ctx, s, runID, "x", marker); err == nil {
			t.Fatal("the writer with no expected status: want an error")
		}
		unchanged(t, runID, before, "after the refused calls")
	})

	// endsItsOwnAttempt persists a launch in status and rolls it back.
	endsItsOwnAttempt := func(t *testing.T, status store.RunStatus) {
		t.Helper()
		runID := "run-launch-attempt-own-" + string(status)
		launched(t, runID, status, marker)
		ended, err := store.FailRunAtLaunchIfAttempt(ctx, s, runID, "publish: no acknowledgement", marker, status)
		if err != nil || !ended {
			t.Fatalf("the rollback of %s's own %s attempt = (%t, %v), want (true, nil)", runID, status, ended, err)
		}
		r := observed(t, runID)
		if r.Status != store.RunStatusFailed || r.FailureCode != store.FailureLaunchFailed || r.Error != "publish: no acknowledgement" || r.FinishedAt == nil {
			t.Fatalf("run %s after its rollback: %s/%s %q finished %v, want failed/%s with the cause, finished", runID, r.Status, r.FailureCode, r.Error, r.FinishedAt, store.FailureLaunchFailed)
		}
		if n := launchFailures(t, runID); n != 1 {
			t.Fatalf("run %s carries %d launch failures on its timeline, want one", runID, n)
		}
	}

	t.Run("the status and the attempt match", func(t *testing.T) {
		endsItsOwnAttempt(t, store.RunStatusQueued)
		// A launch its credential's cap parks persists failed_resumable.
		endsItsOwnAttempt(t, store.RunStatusFailedResumable)
	})

	t.Run("the status matches and a later attempt holds the run", func(t *testing.T) {
		const runID = "run-launch-attempt-superseded"
		launched(t, runID, store.RunStatusQueued, marker)
		// The next submission of the key completes the run: the same row at
		// the next version, queued under the next marker.
		r := observed(t, runID)
		next := store.NextQueuedAt(time.Now(), r.QueuedAt)
		r.QueuedAt = &next
		if err := s.SaveRun(ctx, r); err != nil {
			t.Fatalf("complete %s: %v", runID, err)
		}
		completed := observed(t, runID)
		ended, err := store.FailRunAtLaunchIfAttempt(ctx, s, runID, "publish: no acknowledgement", marker, store.RunStatusQueued)
		if err != nil || ended {
			t.Fatalf("the first attempt's rollback over its successor = (%t, %v), want (false, nil)", ended, err)
		}
		unchanged(t, runID, completed, "after the superseded attempt's rollback")
		if ended, err := store.FailRunAtLaunchIfAttempt(ctx, s, runID, "publish: refused", next, store.RunStatusQueued); err != nil || !ended {
			t.Fatalf("the successor's own rollback = (%t, %v), want (true, nil)", ended, err)
		}
	})

	t.Run("the attempt matches and the status does not", func(t *testing.T) {
		const runID = "run-launch-attempt-claimed"
		launched(t, runID, store.RunStatusQueued, marker)
		if ok, err := s.UpdateRunStatusIf(ctx, runID, store.RunStatusRunning, "", []store.RunStatus{store.RunStatusQueued}); err != nil || !ok {
			t.Fatalf("claim %s: %v %v", runID, ok, err)
		}
		claimed := observed(t, runID)
		ended, err := store.FailRunAtLaunchIfAttempt(ctx, s, runID, "publish: no acknowledgement", marker, store.RunStatusQueued)
		if err != nil || ended {
			t.Fatalf("the rollback of a claimed attempt = (%t, %v), want (false, nil)", ended, err)
		}
		if r := observed(t, runID); r.Status != store.RunStatusRunning || r.CASVersion != claimed.CASVersion || r.FailureCode != "" {
			t.Fatalf("run %s after the rollback of its claimed attempt: %s/%s at version %d, want running at version %d", runID, r.Status, r.FailureCode, r.CASVersion, claimed.CASVersion)
		}
		if n := launchFailures(t, runID); n != 0 {
			t.Fatalf("run %s carries %d launch failures on its timeline, want none", runID, n)
		}
	})

	t.Run("a marker minted below the millisecond", func(t *testing.T) {
		// A store's own launch mint (store.LaunchResolution.Mint,
		// store.LaunchCompletionOf) takes its clock as it reads it: the
		// marker the launch holds is that instant, and each store keeps it at
		// its own precision. The rollback naming it matches the run that
		// launch persisted.
		const runID = "run-launch-attempt-sub-ms"
		raw := time.Now().UTC()
		if raw.Equal(store.QueuedFlipAt(raw)) {
			raw = raw.Add(time.Microsecond)
		}
		launched(t, runID, store.RunStatusQueued, raw)
		if ended, err := store.FailRunAtLaunchIfAttempt(ctx, s, runID, "publish: no acknowledgement", raw, store.RunStatusQueued); err != nil || !ended {
			t.Fatalf("the rollback naming the sub-millisecond marker its launch persisted = (%t, %v), want (true, nil)", ended, err)
		}
	})
}
