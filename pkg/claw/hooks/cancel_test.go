package hooks

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/claw/internal/testutil"
)

func TestRunPreToolUseCancelPropagatesToShellHook(t *testing.T) {
	testutil.IsolateShellHome(t)
	if runtime.GOOS == "windows" {
		t.Skip("relies on POSIX sleep")
	}
	// A fixed delay can cancel before cmd.Start on a loaded runner (#3902).
	// Signal from the shell after launching the sleeper. Its inherited pipes
	// also keep Wait blocked if cancellation only stops the shell.
	ready := filepath.Join(t.TempDir(), "ready")
	t.Setenv("HOOK_READY", ready)
	runner := NewHookRunner(HookConfig{PreToolUse: []string{
		`trap ': > "$HOOK_READY.end"' EXIT; sleep 30 & child=$!; : > "$HOOK_READY"; wait "$child"`,
	}})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	var result HookRunResult
	var returned time.Time
	go func() {
		defer close(done)
		result = runner.RunPreToolUse(ctx, "Read", `{"path":"x"}`)
		returned = time.Now()
	}()
	defer func() {
		cancel()
		<-done
	}()

	poll := time.NewTicker(5 * time.Millisecond)
	defer poll.Stop()
	startup := time.After(30 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		} else if !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		select {
		case <-poll.C:
		case <-done:
			t.Fatal("hook returned before signalling readiness")
		case <-startup:
			t.Fatal("hook never signalled readiness")
		}
	}
	// Measure cancellation through the runner's return. The test goroutine
	// can itself be descheduled after cancel, even past the runner's exit.
	started := time.Now()
	cancel()
	<-done
	if elapsed := returned.Sub(started); elapsed < 0 || elapsed > 5*time.Second {
		t.Fatalf("RunPreToolUse returned %v relative to cancellation, want within 5s after it", elapsed)
	}
	// cmd.Wait can finish before its result reaches the runner. A normal
	// shell exit (including a failed sleep) must never count as a kill.
	if _, err := os.Stat(ready + ".end"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("hook exited on its own or its exit marker could not be checked")
	}
	if !result.Cancelled {
		t.Fatal("expected Cancelled=true after ctx cancellation")
	}
}

func TestRunPreToolUseAlreadyCancelled(t *testing.T) {
	testutil.IsolateShellHome(t)
	runner := NewHookRunner(HookConfig{PreToolUse: []string{"echo hi"}})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	result := runner.RunPreToolUse(ctx, "Read", `{"path":"x"}`)
	if !result.Cancelled {
		t.Fatalf("expected Cancelled=true when ctx is pre-cancelled, got %+v", result)
	}
}

func TestRunPostToolUseCancelPropagatesToShellHook(t *testing.T) {
	testutil.IsolateShellHome(t)
	if runtime.GOOS == "windows" {
		t.Skip("relies on POSIX sleep")
	}
	runner := NewHookRunner(HookConfig{PostToolUse: []string{"sleep 30"}})

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	start := time.Now()
	result := runner.RunPostToolUse(ctx, "Read", `{}`, "output", false)
	elapsed := time.Since(start)

	if elapsed > 5*time.Second {
		t.Fatalf("RunPostToolUse should have unblocked once ctx was cancelled, took %v", elapsed)
	}
	if !result.Cancelled {
		t.Fatalf("expected Cancelled=true after ctx cancellation, got %+v", result)
	}
	if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Fatalf("ctx error should be DeadlineExceeded, got %v", ctx.Err())
	}
}
