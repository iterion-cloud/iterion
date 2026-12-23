package sandbox

import (
	"context"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/iterion-cloud/iterion/internal/envtrust"
)

// Inspect the deadlines at the driver boundary without running a sweep on
// the host. A client that cannot start permits one retry under a 2s budget.
type sweepDeadlineRun struct {
	Run
	t      *testing.T
	bounds []time.Duration
}

func (r *sweepDeadlineRun) Command(ctx context.Context, _ []string, opts ExecOpts) *exec.Cmd {
	if len(opts.Env) != 0 {
		r.t.Fatal("the operator timeout reached the workload environment")
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		r.t.Fatal("sweep attempt has no deadline")
	}
	r.bounds = append(r.bounds, time.Until(deadline))
	return &exec.Cmd{Err: exec.ErrNotFound}
}

// A test process launched by iterion may inherit a project .env marker.
func isolateSweepEnvironment(t *testing.T) {
	t.Helper()
	t.Cleanup(envtrust.ResetForTest)
	t.Setenv(envtrust.EnvPlantedNames, "")
	envtrust.ResetForTest()
}

func TestCompletionSweepAttemptTimeout(t *testing.T) {
	isolateSweepEnvironment(t)
	const key = "ITERION_SANDBOX_SWEEP_ATTEMPT_TIMEOUT"
	for _, tc := range []struct {
		name    string
		value   string
		planted bool
		want    time.Duration
	}{
		{"default", "", false, time.Minute},
		{"longer than default and retry budget", " 1m30s ", false, 90 * time.Second},
		{"shorter than retry budget", "250ms", false, 250 * time.Millisecond},
		{"invalid", "invalid-duration", false, time.Minute},
		{"unit missing", "5", false, time.Minute},
		{"zero", "0s", false, time.Minute},
		{"negative", "-1m", false, time.Minute},
		{"project setting", "30m", true, time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.planted {
				envtrust.MarkPlantedForTest(t, key)
			}
			t.Setenv(key, tc.value)
			synctest.Test(t, func(t *testing.T) {
				run := &sweepDeadlineRun{t: t}
				outcome := NewCompletion("deadline").Sweep(run, 2*time.Second)
				if want := []time.Duration{tc.want, tc.want}; !slices.Equal(run.bounds, want) {
					t.Fatalf("driver deadlines %v, want %v", run.bounds, want)
				}
				if outcome.Err == nil || outcome.Stopped() {
					t.Fatal("a failed attempt cannot prove the command stopped")
				}
			})
		})
	}
}

func TestSweepAttemptTimeoutWarnsOnce(t *testing.T) {
	isolateSweepEnvironment(t)
	var once sync.Once
	var stderr strings.Builder
	const invalid = "invalid-duration"
	t.Setenv(SweepAttemptTimeoutEnv, invalid)
	for range 2 {
		if got := resolveSweepAttemptTimeout(&once, &stderr); got != time.Minute {
			t.Fatalf("invalid timeout resolved to %s", got)
		}
	}
	msg := stderr.String()
	if strings.Count(msg, "\n") != 1 || !strings.Contains(msg, SweepAttemptTimeoutEnv) ||
		!strings.Contains(msg, SweepAttemptBound.String()) || strings.Contains(msg, invalid) {
		t.Fatal("expected one warning naming the key and default without echoing the value")
	}
	t.Setenv(SweepAttemptTimeoutEnv, "90s")
	if got := resolveSweepAttemptTimeout(&once, &stderr); got != 90*time.Second {
		t.Fatalf("valid override after warning resolved to %s", got)
	}
}
