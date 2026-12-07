//go:build linux

package model

import (
	"context"
	"errors"
	"os"
	osexec "os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/SocialGouv/iterion/pkg/sandbox"
)

// The exec-client fixture scans the whole host /proc, including unrelated test
// workers. Its sweep needs room for those scans under the full-suite load;
// production still uses toolSweepBudgetOnCancel. Leave room for both client
// drainage and sweep drainage before the test's own deadline.
const hostCancellationSweepBudget = time.Minute
const hostCancellationWait = hostCancellationSweepBudget + 15*time.Second

// A cancellation witness must outlive the entire observation window. The
// ordinary grandchildRecipe ends naturally after 20s, which could make a slow
// sweep that kills nothing pass. This one lasts at least twice our wait budget
// and records its PID before its first tick so the test can pin it for cleanup.
func sandboxCancellationRecipe(heart string) string {
	ticks := int(2 * hostCancellationWait / (100 * time.Millisecond))
	script := `printf '%s\n' "$$" > ` + shellQuoteForTest(heart+".pid") + ` || exit
 i=0; while [ "$i" -lt ` + strconv.Itoa(ticks) + ` ]; do
 printf 'tick\n' >> ` + shellQuoteForTest(heart) + ` || exit
 i=$((i+1)); sleep 0.1
 done`
	return "sh -c " + shellQuoteForTest(script) + " & wait"
}

func waitForSandboxCancellationHeartbeat(t *testing.T, heart string) {
	t.Helper()
	waitForHeartbeat(t, heart)
	data, err := os.ReadFile(heart + ".pid")
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 1 {
		t.Fatalf("invalid heartbeat PID %q: %v", data, err)
	}
	// FindProcess pins a Linux pidfd before cancellation. Even when the stop
	// assertion fails, cleanup kills only our witness, never a recycled PID.
	p, err := os.FindProcess(pid)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Kill(); _ = p.Release() })
	if !processAlive(pid) {
		t.Fatal("heartbeat exited before cancellation")
	}
}

// This fixture holds a sweep open without reporting its completion. It avoids
// the host process inventory entirely: reaching the configured deadline must
// preserve uncertainty, even when cancellation explains the missing tool line.
type unfinishedCancellationSweep struct {
	*execClientRun
	calls int
}

func (r *unfinishedCancellationSweep) Command(ctx context.Context, _ []string, _ sandbox.ExecOpts) *osexec.Cmd {
	r.calls++
	return osexec.CommandContext(ctx, "sleep", "30")
}

func TestCancelledUnfinishedSweepRemainsAmbiguous(t *testing.T) {
	t.Parallel()
	e, _ := sandboxedToolExecutor(t, "waits")
	run := &unfinishedCancellationSweep{execClientRun: e.sandbox.(*execClientRun)}
	e.SetSandbox(run)
	e.sweepBudgetOnCancel = 40 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	started := time.Now()
	_, err := e.settleSandboxedRun(ctx, "cancelled", sandbox.NewCompletion("cancelled"), nil, context.Canceled)
	// A sweep which ignores the short budget eventually returns the same error.
	// Leave scheduling headroom while refusing that false positive.
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("cancelled sweep ignored its 40ms budget: %s", elapsed)
	}
	var unknown *sandbox.ExecStatusUnknownError
	if !errors.Is(err, context.Canceled) || !errors.As(err, &unknown) || !unknown.AmbiguousEffect() {
		t.Fatalf("unfinished cancellation lost its cancel or ambiguity: %v", err)
	}
	if run.calls != 1 {
		t.Fatalf("sweep attempts = %d, want 1", run.calls)
	}
}
