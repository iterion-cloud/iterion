//go:build linux

package runview

import (
	"context"
	"os/exec"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/sandbox"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// heldSweepRun is a sandbox.Run whose exec client holds a tool command's
// stream until it is cancelled, with no completion line ever arriving, and
// whose sweep runs the real sweep program: its running line reaches the
// engine at once, and the exec then holds hold before it ends without the
// rest of the report — a sweep that proved it runs, still proving the
// command's end, and settling nothing.
type heldSweepRun struct {
	dir  string
	hold time.Duration
}

func (r *heldSweepRun) Driver() string { return "held-sweep" }

func (r *heldSweepRun) Command(ctx context.Context, argv []string, _ sandbox.ExecOpts) *exec.Cmd {
	if len(argv) >= 4 && argv[0] == "sh" && argv[3] == "iterion-tool" {
		c := exec.CommandContext(ctx, "sleep", "30")
		c.Dir = r.dir
		c.WaitDelay = 100 * time.Millisecond
		return c
	}
	held := `"$@" | { IFS= read -r first; printf '%s\n' "$first"; sleep ` +
		strconv.FormatFloat(r.hold.Seconds(), 'f', -1, 64) + `; }`
	c := exec.CommandContext(ctx, "sh", append([]string{"-c", held, "sweep"}, argv...)...)
	c.Dir = r.dir
	return c
}

func (r *heldSweepRun) Exec(ctx context.Context, argv []string, opts sandbox.ExecOpts) (sandbox.ExecResult, error) {
	out, err := r.Command(ctx, argv, opts).Output()
	return sandbox.ExecResult{Stdout: out}, err
}

func (r *heldSweepRun) Cleanup(context.Context) error { return nil }

// A cancelled sandboxed node whose sweep outlasts the drain leaves its run
// AMBIGUOUS_EFFECT, not INTERRUPTED: the drain's verdict is what a process
// that exits right after it leaves behind, and an interruption would let a
// resume run the command a second time beside one that may still run. The
// ticket's probe, scaled 1/10: a drain of 2s, the engine's own verdict at
// 2.7s past the cancel (#4321).
func TestDrainRecordsAnUnprovenSweepAsAnUndecidedEffect(t *testing.T) {
	t.Setenv("ITERION_ORPHAN_RECONCILE_INTERVAL", "0")
	t.Setenv(sandbox.SweepAttemptTimeoutEnv, "")
	dir := t.TempDir()
	svc, err := NewService(dir, WithLogger(iterlog.Nop()))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	const id = "sweep-outlasts-the-drain"
	if _, err := svc.store.CreateRun(ctx, id, "wf", nil); err != nil {
		t.Fatal(err)
	}
	runCtx, err := svc.manager.Register(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	ex := model.NewClawExecutor(model.NewRegistry(), &ir.Workflow{}, model.WithWorkDir(t.TempDir()))
	// The executor closes once the node has returned, as a run host closes it
	// after the engine's verdict: its held marks end with the test, on a
	// failure too. Cleanups run last-registered first, so this one runs after
	// the wait for the node below.
	closeEx := sync.OnceValue(ex.Close)
	t.Cleanup(func() {
		if err := closeEx(); err != nil {
			t.Errorf("closing the executor: %v", err)
		}
	})
	const drain, hold = 2 * time.Second, 2700 * time.Millisecond
	ex.SetSandbox(&heldSweepRun{dir: t.TempDir(), hold: hold})
	execErr := make(chan error, 1)
	finished := make(chan struct{})
	// The node and its sweep's processes end before the test does, on a
	// failure too.
	t.Cleanup(func() {
		for _, h := range svc.manager.Snapshot() {
			h.Cancel()
		}
		select {
		case <-finished:
		case <-time.After(30 * time.Second):
			t.Error("the node did not return within 30s of the test's end")
		}
	})
	go func() {
		defer close(finished)
		defer svc.manager.Deregister(id)
		_, err := ex.Execute(model.WithRunID(runCtx, id), &ir.ToolNode{BaseNode: ir.BaseNode{ID: "swept"}, Command: "sleep 30"}, map[string]any{})
		// The engine's own verdict, as it records an undecided effect.
		if runtime.IsAmbiguousEffect(err) {
			if ferr := svc.store.FailRunResumable(ctx, id, &store.Checkpoint{NodeID: "swept"}, err.Error(), store.FailureAmbiguousEffect); ferr != nil {
				t.Errorf("the engine's verdict was not written: %v", ferr)
			}
		}
		execErr <- err
	}()
	started := time.Now().Add(10 * time.Second)
	for !slices.Equal(model.UnprovenSandboxedCommands(id), []string{"swept"}) {
		if time.Now().After(started) {
			t.Fatal("the node's sandboxed command did not start within 10s")
		}
		time.Sleep(10 * time.Millisecond)
	}

	drainCtx, cancel := context.WithTimeout(ctx, drain)
	defer cancel()
	svc.Drain(drainCtx)

	r, err := svc.store.LoadRun(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if r.Status != store.RunStatusFailedResumable || r.FailureCode != store.FailureAmbiguousEffect {
		t.Fatalf("the drain recorded a run whose sweep was still proving its command's end as status=%s code=%s error=%q, want failed_resumable AMBIGUOUS_EFFECT", r.Status, r.FailureCode, r.Error)
	}
	events, err := svc.store.LoadEvents(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	failed := false
	for _, ev := range events {
		if ev.Type == store.EventRunInterrupted {
			t.Fatal("the drain announced an interruption over an unproven command")
		}
		if ev.Type == store.EventRunFailed && ev.Data["code"] == string(store.FailureAmbiguousEffect) && ev.Data["resumable"] == false {
			failed = true
		}
	}
	if !failed {
		t.Fatalf("the drain announced no run_failed carrying AMBIGUOUS_EFFECT: %+v", events)
	}

	select {
	case err = <-execErr:
	case <-time.After(30 * time.Second):
		t.Fatal("the node did not return within 30s of the drain")
	}
	if !runtime.IsAmbiguousEffect(err) {
		t.Fatalf("the node whose sweep settled nothing ended with %v, want an undecided effect", err)
	}
	if r, err = svc.store.LoadRun(ctx, id); err != nil {
		t.Fatal(err)
	}
	if r.FailureCode != store.FailureAmbiguousEffect {
		t.Fatalf("after the engine's verdict: status=%s code=%s, want AMBIGUOUS_EFFECT", r.Status, r.FailureCode)
	}
	// The unproven mark outlives the node and ends with its executor.
	if got := model.UnprovenSandboxedCommands(id); !slices.Equal(got, []string{"swept"}) {
		t.Fatalf("after the node returned, before its executor closed: unproven nodes %v, want [swept]", got)
	}
	if err := closeEx(); err != nil {
		t.Fatalf("closing the executor: %v", err)
	}
	if got := model.UnprovenSandboxedCommands(id); got != nil {
		t.Fatalf("after the executor closed: unproven nodes %v, want none", got)
	}
}
