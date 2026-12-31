package storetest

import (
	"errors"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// UnacquiredGrantBirth checks that only an execution acquisition can mint a grant.
func UnacquiredGrantBirth(t *testing.T, s store.RunStore) {
	t.Helper()
	ctx := testCtx()
	t.Run("launch", func(t *testing.T) {
		launch := &store.Run{ID: "forged-launch-grant", WorkflowName: "wf", Status: store.RunStatusQueued, ExecutionGrantEpoch: "unacquired"}
		p, err := store.FreezeRunLaunch(ctx, launch)
		if !errors.Is(err, store.ErrRunLaunchPreimage) {
			t.Fatalf("UNACQUIRED_LAUNCH_GRANT_ACCEPTED: preimage returned=%t err=%v", p != nil, err)
		}
	})
	t.Run("creation-spec", func(t *testing.T) {
		launch := store.Run{ID: "forged-spec-grant", WorkflowName: "wf", Status: store.RunStatusQueued, ExecutionGrantEpoch: "unacquired"}
		p, err := store.FreezeRunCreateSpec(ctx, store.RunCreateSpec{ID: launch.ID, WorkflowName: launch.WorkflowName, Status: launch.Status, Format: store.LegacyValueFormat}, launch)
		if !errors.Is(err, store.ErrRunLaunchPreimage) {
			t.Fatalf("UNACQUIRED_SPEC_GRANT_ACCEPTED: preimage returned=%t err=%v", p != nil, err)
		}
	})
	t.Run("legacy-save", func(t *testing.T) {
		r := &store.Run{ID: "forged-save-grant", WorkflowName: "wf", Status: store.RunStatusRunning, ExecutionGrantEpoch: "unacquired"}
		if err := s.SaveRun(ctx, r); err == nil {
			t.Fatal("UNACQUIRED_SAVE_GRANT_ACCEPTED: version-zero SaveRun succeeded")
		}
		if got, err := s.LoadRun(ctx, r.ID); err == nil {
			t.Fatalf("UNACQUIRED_SAVE_GRANT_PERSISTED: status=%s grant=%q", got.Status, got.ExecutionGrantEpoch)
		} else if !errors.Is(err, store.ErrRunNotFound) {
			t.Fatalf("load refused birth: %v", err)
		}
	})
}
