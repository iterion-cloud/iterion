package store

import (
	"context"
	"errors"
	"os"
	"testing"
)

// moveBeforePublication makes b's own hook, which Publish calls on the
// staged run after newRunFromSpec read the policy and the parent and before
// it takes the store lock, run move once there.
func moveBeforePublication(t *testing.T, b *filesystemRunBirth, move func() error) {
	t.Helper()
	moved := false
	b.syncDir = func(path string) error {
		if !moved {
			moved = true
			if err := move(); err != nil {
				return err
			}
		}
		return syncRunBirthDir(path)
	}
}

// requireRefusedPublication asserts a reserved Publish refused as a moved
// birth, with no run published under id and the reservation still released
// cleanly, its staged run removed.
func requireRefusedPublication(t *testing.T, s *FilesystemRunStore, b *filesystemRunBirth, id string, r *Run, err error) {
	t.Helper()
	if !errors.Is(err, ErrBirthRefused) || r != nil {
		t.Fatalf("a reserved Publish after its read moved: published a run=%v, err %v, want ErrBirthRefused and no run", r != nil, err)
	}
	if _, err := os.Stat(s.runJSONPath(id)); !os.IsNotExist(err) {
		t.Fatalf("the refused publication left a run.json (%v)", err)
	}
	if err := b.Unlock(); err != nil {
		t.Fatalf("releasing the refused reservation: %v", err)
	}
	if _, err := os.Stat(b.stage); !os.IsNotExist(err) {
		t.Fatalf("the refused reservation left its staged run (%v)", err)
	}
}

// TestReservedPublishRefusesAParentMovedSinceItsRead: a reserved Publish
// mints the child under its per-ID reservation, then re-reads the parent
// under the store lock it publishes in (LaunchResolution.Verify), as a sealed
// birth's Insert does (TestLaunchBirthInsertRefusesAParentMovedSinceTheSeal).
// A parent that changed its provenance between the two refuses the
// publication, and no run is published. A parent's trust and metering
// subject are write-once (SaveRun), so the move is their first write. The
// tagged twin moves the policy (TestReservedPublishRefusesAPolicyMovedSinceItsRead).
func TestReservedPublishRefusesAParentMovedSinceItsRead(t *testing.T) {
	if !runBirthAtomicPublicationSupported() {
		t.Skip("atomic no-replace publication is unavailable on this platform")
	}
	t.Parallel()
	ctx := context.Background()
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SaveRun(ctx, &Run{ID: "parent", WorkflowName: "wf", Status: RunStatusRunning}); err != nil {
		t.Fatal(err)
	}
	parentCtx, _, err := LoadRunWithValueFormat(ctx, s, "parent")
	if err != nil {
		t.Fatal(err)
	}
	spec := RunCreateSpec{ID: "child", WorkflowName: "wf", ParentRunID: "parent", Format: LegacyValueFormat}
	bound, err := WithRunValueFormat(parentCtx, RunValueFormat{RunID: spec.ID, Format: spec.Format})
	if err != nil {
		t.Fatal(err)
	}
	reservation, err := s.BeginRunBirth(bound, spec.ID)
	if err != nil {
		t.Fatal(err)
	}
	b := reservation.(*filesystemRunBirth)
	t.Cleanup(func() { _ = b.Unlock() })
	moveBeforePublication(t, b, func() error {
		parent, err := s.LoadRun(ctx, "parent")
		if err != nil {
			return err
		}
		parent.Trust, parent.ForkAuthorSubject = RunTrustFork, "author"
		return s.SaveRun(ctx, parent)
	})
	r, err := b.Publish(bound, spec)
	requireRefusedPublication(t, s, b, spec.ID, r, err)
}
