//go:build unix

package runview

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/gittest"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// These tests need a real Unix process group and a live PID probe.
// The Windows detached runner still treats every PID as gone.

// TR6 (F3/M1c): the detached launch registers at its tailer seam, and the
// runner's exit releases through the termination pairing. A fake runner
// binary keeps the subprocess shape without a real iterion CLI.
func TestAlertRegistrationCoversTheDetachedSeam(t *testing.T) {
	dir := t.TempDir()
	botPath := filepath.Join(dir, "demo.bot")
	if err := os.WriteFile(botPath, []byte("workflow demo:\n  entry: done\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fake := filepath.Join(dir, "fake-iterion")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\nexec sleep 30\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ITERION_BIN", fake)
	t.Setenv("ITERION_RUNS_DETACHED", "1")
	svc, err := NewService(dir, WithLogger(iterlog.Nop()), WithWorkDir(gittest.SourceRepo(t)), WithAlerts(AlertSettings{}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		svc.Stop(ctx)
	})
	const runID = "detached-alert"
	res, err := svc.Launch(context.Background(), LaunchSpec{FilePath: botPath, RunID: runID})
	if err != nil {
		t.Fatal(err)
	}
	awaitObservation(t, svc, runID, true)
	// The runner's exit releases through the termination pairing — asserted
	// BEFORE any service stop, whose ReleaseAll would mask the pairing.
	pidRaw, err := os.ReadFile(filepath.Join(dir, "runs", runID, ".pid"))
	if err != nil {
		t.Fatal(err)
	}
	var pid int
	if _, err := fmt.Sscanf(string(pidRaw), "%d", &pid); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(-pid, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	awaitObservation(t, svc, runID, false)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	svc.Stop(ctx)
	_ = res
}

// TR6 (F3/M1d): the reattach seam registers at boot, and the runner's exit
// releases through the termination pairing.
func TestAlertRegistrationCoversTheReattachSeam(t *testing.T) {
	dir := t.TempDir()
	seed, err := store.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	const runID = "reattach-alert"
	if _, err := seed.CreateRun(context.Background(), runID, "wf", nil); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sleep", "30")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	reaped := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(reaped)
	}()
	t.Cleanup(func() {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		<-reaped
	})
	if err := seed.WritePIDFile(runID, pid); err != nil {
		t.Fatal(err)
	}
	// Constructing the service reconciles the orphan and reattaches: the
	// seam registers the run's alert origin.
	svc, err := NewService(dir, WithLogger(iterlog.Nop()), WithAlerts(AlertSettings{}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		svc.Stop(ctx)
	})
	awaitObservation(t, svc, runID, true)
	// The runner exits: the watcher releases through the pairing.
	if err := syscall.Kill(-pid, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	awaitObservation(t, svc, runID, false)
}

// TestReconcileOrphans_ReattachesLiveDetachedRunner verifies the new
// PID-aware reconcile path: a run with status=running and a .pid
// pointing at a live process should be re-attached (manager handle
// installed, file tailers wired) rather than flipped to
// failed_resumable.
//
// We use `sleep 30` as the stand-in runner — it has a stable PID we
// can write to the .pid file, and we kill it explicitly at the end of
// the test so the watcher's exit-detection path also gets exercised.
func TestReconcileOrphans_ReattachesLiveDetachedRunner(t *testing.T) {
	dir := t.TempDir()
	logger := iterlog.Nop()

	// Seed: a "running" run with a .pid pointing at a live sleep.
	seed, err := store.New(dir, store.WithLogger(logger))
	if err != nil {
		t.Fatalf("seed store: %v", err)
	}
	const id = "run-detached-live"
	if _, err := seed.CreateRun(context.Background(), id, "wf", nil); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	// Status is already "running" by default after CreateRun.

	cmd := exec.Command("sleep", "30")
	// Detach the test's sleep into its own session so our SIGTERM-to-pgrp
	// in cancel() finds something to signal.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start sleep: %v", err)
	}
	pid := cmd.Process.Pid
	// Reap the child as soon as it exits so kill(pid, 0) eventually
	// returns ESRCH instead of leaving a zombie indefinitely. In
	// production the runner is fully detached (Setsid + double-fork
	// equivalent) and reparented to init, which reaps automatically;
	// in this test we are still the parent, so we have to do it.
	reaped := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(reaped)
	}()
	t.Cleanup(func() {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		<-reaped
	})

	if err := seed.WritePIDFile(id, pid); err != nil {
		t.Fatalf("WritePIDFile: %v", err)
	}

	// Constructing the service runs reconcileOrphans synchronously.
	svc, err := NewService(dir, WithLogger(logger))
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	if !svc.manager.Active(id) {
		t.Fatalf("expected run %q to be re-attached, but Active=false", id)
	}

	// Status must remain "running" — the legacy reconcile path would
	// have flipped it.
	r, err := svc.store.LoadRun(context.Background(), id)
	if err != nil {
		t.Fatalf("LoadRun: %v", err)
	}
	if r.Status != store.RunStatusRunning {
		t.Errorf("status = %q, want running (re-attach must NOT flip status)", r.Status)
	}

	// Now kill the sleep and verify the watcher detects the exit and
	// Deregisters the handle within a reasonable budget. The watcher
	// polls at 1s cadence so 4s gives 3 ticks of slack.
	if err := syscall.Kill(-pid, syscall.SIGTERM); err != nil {
		t.Fatalf("kill sleep: %v", err)
	}

	// Watcher polls at 5s cadence, plus reaping latency on Linux —
	// 10s gives one tick of slack.
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if !svc.manager.Active(id) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if svc.manager.Active(id) {
		t.Errorf("manager still tracks %q after runner exit; watcher did not Deregister", id)
	}
}
