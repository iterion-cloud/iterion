package runview

import (
	"context"
	"os/exec"
	"testing"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// TestReconcileOrphans_StalePIDFlipsStatus verifies the cleanup path:
// a run with status=running + a .pid that points at a dead PID should
// be flipped to failed_resumable, AND the stale .pid file removed.
func TestReconcileOrphans_StalePIDFlipsStatus(t *testing.T) {
	dir := t.TempDir()
	logger := iterlog.Nop()

	seed, err := store.New(dir, store.WithLogger(logger))
	if err != nil {
		t.Fatalf("seed store: %v", err)
	}
	const id = "run-stale-pid"
	if _, err := seed.CreateRun(context.Background(), id, "wf", nil); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	// Save a checkpoint so the resulting status is failed_resumable
	// (otherwise the orphan path lands on plain failed).
	if err := seed.SaveCheckpoint(context.Background(), id, &store.Checkpoint{NodeID: "n1"}); err != nil {
		t.Fatalf("SaveCheckpoint: %v", err)
	}
	backdateRun(t, seed, id)

	// Spawn + immediately kill a child to obtain a PID we know is
	// dead. PID collisions during the test window are vanishingly
	// rare; using a freshly-reaped PID rather than picking a number
	// avoids accidentally signalling someone else's process.
	cmd := exec.CommandContext(context.Background(), "true")
	if err := cmd.Run(); err != nil {
		t.Fatalf("spawn true: %v", err)
	}
	deadPID := cmd.ProcessState.Pid()
	if deadPID <= 0 {
		t.Skipf("could not extract a known-dead PID (got %d)", deadPID)
	}
	if err := seed.WritePIDFile(id, deadPID); err != nil {
		t.Fatalf("WritePIDFile: %v", err)
	}

	if _, err := NewService(dir, WithLogger(logger)); err != nil {
		t.Fatalf("NewService: %v", err)
	}

	verify, err := store.New(dir, store.WithLogger(logger))
	if err != nil {
		t.Fatalf("verify store: %v", err)
	}
	r, err := verify.LoadRun(context.Background(), id)
	if err != nil {
		t.Fatalf("LoadRun: %v", err)
	}
	if r.Status != store.RunStatusFailedResumable {
		t.Errorf("status = %q, want failed_resumable", r.Status)
	}

	if pid, err := verify.ReadPIDFile(id); err != nil || pid != 0 {
		t.Errorf("ReadPIDFile after stale reconcile = (%d, %v), want (0, nil) — stale .pid not cleaned up", pid, err)
	}
}
