package tools

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/iterion-cloud/iterion/pkg/claw/internal/permissions"
)

// A background process inherits the output pipe. Prove the child started,
// then wait for the deployment timeout to stop the command. On Unix,
// disable the drain fallback so it cannot hide a surviving descendant.
func TestExecuteBashKillsOrphanGrandchild(t *testing.T) {
	t.Setenv("CLAW_BASH_TIMEOUT", "2s")
	if runtime.GOOS == "windows" {
		t.Setenv("CLAW_PROC_WAIT_DELAY", "") // No process groups. Keep the pipe deadline.
	} else {
		t.Setenv("CLAW_PROC_WAIT_DELAY", "0")
	}
	start := time.Now()
	out, err := ExecuteBash(
		context.Background(),
		map[string]any{"command": "(printf child-started; exec sleep 30) & wait"},
		permissions.ModeAllow, "",
	)
	elapsed := time.Since(start)
	if !strings.Contains(out, "child-started") {
		t.Fatalf("the child never reported holding the output pipe (error %v)", err)
	}
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("expected a timeout error, got %v", err)
	}
	if !strings.Contains(err.Error(), "CLAW_BASH_TIMEOUT") {
		t.Errorf("timeout did not name the deployment setting: %v", err)
	}
	// Include scheduling slack and the Windows drain bound. A surviving
	// Unix child would keep the pipe open for 30s.
	if elapsed < 2*time.Second || elapsed > 10*time.Second {
		t.Errorf("ExecuteBash took %s with a 2s timeout", elapsed)
	}
}

// TestExecuteBashHonorsCallerCancel verifies that cancelling the
// caller's context propagates to the spawned bash. Pre-fix, ctx was
// silently dropped and only the internal 30s timeout could stop a
// runaway command.
func TestExecuteBashHonorsCallerCancel(t *testing.T) {
	// Pinned: this test asserts against the DEFAULT budget, so an ambient
	// CLAW_BASH_TIMEOUT must not reach it.
	t.Setenv("CLAW_BASH_TIMEOUT", "")
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(200 * time.Millisecond)
		cancel()
	}()

	start := time.Now()
	_, err := ExecuteBash(
		ctx,
		map[string]any{"command": "sleep 60"},
		permissions.ModeAllow, "",
	)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("expected cancellation error, got nil")
	}
	// Should return within ~2s of cancel (200ms + WaitDelay margin).
	if elapsed > 5*time.Second {
		t.Errorf("ExecuteBash didn't honor caller cancel: took %s", elapsed)
	}
}

// TestBashTimeoutResolvesTheKnob covers the parse forms and the fallbacks
// without spawning anything: an unset or unparsable value must land on the
// default rather than on zero, since zero means "no bound here" and a typo
// must never silently remove the bound.
func TestBashTimeoutResolvesTheKnob(t *testing.T) {
	t.Setenv("CLAW_BASH_TIMEOUT", "")
	// Exercise the actual command deadline on a virtual clock. The real
	// process test above uses a shorter deployment timeout.
	synctest.Test(t, func(t *testing.T) {
		limit, err := bashCommandTimeout(nil)
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		ctx, cancel, own := bashCommandContext(context.Background(), limit)
		defer cancel()
		if !own || ctx.Done() == nil {
			t.Fatal("unconfigured bash command has no timeout")
		}
		<-ctx.Done()
		if elapsed := time.Since(start); elapsed != 30*time.Second || ctx.Err() != context.DeadlineExceeded {
			t.Errorf("unconfigured bash command stopped after %s with %v, want deadline at 30s", elapsed, ctx.Err())
		}
	})
	for _, tc := range []struct {
		name string
		env  string
		want time.Duration
	}{
		{"unset falls back to the default", "", DefaultBashTimeout},
		{"a Go duration", "15m", 15 * time.Minute},
		{"a bare number is seconds", "90", 90 * time.Second},
		{"zero leaves the caller's context as the only bound", "0", 0},
		{"a typo must not remove the bound", "15minutes", DefaultBashTimeout},
		{"empty after trimming", "   ", DefaultBashTimeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CLAW_BASH_TIMEOUT", tc.env)
			if got := bashTimeout(); got != tc.want {
				t.Errorf("bashTimeout() = %s, want %s", got, tc.want)
			}
		})
	}
}

// TestAZeroBudgetLeavesTheCallersContextAsTheOnlyBound pins the one thing a
// zero budget must do: step aside. It must NOT be installed as a deadline of
// zero. Removing this guard in a mutation test once left the entire suite
// green while every bash call died instantly with empty output.
//
// It deliberately claims NOTHING about reaping the process group. An earlier
// version of this test did, and was inert: it passed a caller context WITH a
// deadline, whose Done is non-nil, which is the case the code already handled —
// a witness reachable another way. What a zero budget really costs, when the
// caller's context never cancels, is documented at the call site and is not
// testable here without hanging the suite.
func TestAZeroBudgetLeavesTheCallersContextAsTheOnlyBound(t *testing.T) {
	t.Setenv("CLAW_BASH_TIMEOUT", "0")

	ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := ExecuteBash(ctx, map[string]any{"command": "sleep 60"}, permissions.ModeAllow, "")
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("expected the caller's deadline to end the call")
	}
	// Under 200ms means a zero budget was installed as a deadline — the call
	// would be refused before running rather than bounded by its caller.
	if elapsed < 200*time.Millisecond {
		t.Errorf("returned in %s — a 0 budget was installed as a deadline instead of leaving the caller's context as the bound", elapsed)
	}
	// Past ~5s means the caller's deadline did not end the call at all.
	if elapsed > 5*time.Second {
		t.Errorf("returned in %s — the caller's deadline did not bound the call", elapsed)
	}
}

// TestASecondsValueThatOverflowsKeepsTheBound covers the way this knob loses its
// meaning by accident: int64(time.Duration) IS a count of nanoseconds, so an
// operator writing the budget in nanoseconds produces a NEGATIVE duration, which
// reads as "no bound" — the exact opposite of what they asked for.
func TestASecondsValueThatOverflowsKeepsTheBound(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  string
		want time.Duration
	}{
		{"the largest sane seconds value still resolves", "9223372036", 9223372036 * time.Second},
		{"one past it must not go negative", "9223372037", DefaultBashTimeout},
		{"the default spelled in nanoseconds", "30000000000", DefaultBashTimeout},
		{"fifteen minutes spelled in nanoseconds", "900000000000", DefaultBashTimeout},
		// A large NEGATIVE value wrapped back to a POSITIVE duration — measured
		// at 512ns, which refuses `echo hello` instantly while blaming the knob.
		{"a large negative must not wrap back to positive", "-9223372037", DefaultBashTimeout},
		{"the pathological negative that resolved to 512ns", "-15817289833210771", DefaultBashTimeout},
		{"an ordinary negative still means no bound", "-1", -1 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CLAW_BASH_TIMEOUT", tc.env)
			got := bashTimeout()
			if got != tc.want {
				t.Errorf("bashTimeout() = %s, want %s", got, tc.want)
			}
		})
	}
}

// TestATimeoutMessageNamesWhoDecidedIt: DeadlineExceeded is true whether the
// budget or the CALLER's deadline fired. Naming the knob either way sends its
// reader — an LLM agent — at the wrong remedy, with a duration the call never
// ran for.
func TestATimeoutMessageNamesWhoDecidedIt(t *testing.T) {
	t.Setenv("CLAW_BASH_TIMEOUT", "")

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	_, err := ExecuteBash(ctx, map[string]any{"command": "sleep 60"}, permissions.ModeAllow, "")
	if err == nil {
		t.Fatal("expected a timeout")
	}
	if strings.Contains(err.Error(), "CLAW_BASH_TIMEOUT") {
		t.Errorf("error = %v — the caller's deadline fired, so pointing at the knob sends the reader to the wrong place", err)
	}
	if strings.Contains(err.Error(), DefaultBashTimeout.String()) {
		t.Errorf("error = %v — it names a duration the call never ran for", err)
	}
}

// TestTheTwoTimeoutDialsCompose pins the seam between the deployment dial
// (CLAW_BASH_TIMEOUT) and the per-call one the tool schema exposes
// (`timeout_seconds`).
//
// They are different powers and must not shadow each other: the env one is an
// operator setting the floor every call runs at, the input one is the model
// asking for room on a build or a test suite. An explicit ask therefore wins —
// a caller that names a bound has said something more specific than a default.
//
// Without this, merging the two features could leave either dial inert and
// every existing test would still pass: each one only ever exercises its own.
func TestTheTwoTimeoutDialsCompose(t *testing.T) {
	t.Run("an explicit ask overrides a longer deployment default", func(t *testing.T) {
		t.Setenv("CLAW_BASH_TIMEOUT", "300s")

		start := time.Now()
		_, err := ExecuteBash(
			context.Background(),
			map[string]any{"command": "sleep 60", "timeout_seconds": 1},
			permissions.ModeAllow, "",
		)
		if err == nil || !strings.Contains(err.Error(), "timed out") {
			t.Fatalf("error = %v, want a timeout at the caller's 1s, not the 300s default", err)
		}
		if !strings.Contains(err.Error(), "timeout_seconds") {
			t.Errorf("error = %v, want it to name the dial that decided — pointing at CLAW_BASH_TIMEOUT here sends the reader to a knob that would not have changed the outcome", err)
		}
		if elapsed := time.Since(start); elapsed > 20*time.Second {
			t.Errorf("took %s — the deployment default shadowed the caller's ask", elapsed)
		}
	})

	t.Run("the deployment default still applies with no explicit ask", func(t *testing.T) {
		t.Setenv("CLAW_BASH_TIMEOUT", "1s")

		start := time.Now()
		_, err := ExecuteBash(
			context.Background(),
			map[string]any{"command": "sleep 60"},
			permissions.ModeAllow, "",
		)
		if err == nil || !strings.Contains(err.Error(), "timed out") {
			t.Fatalf("error = %v, want the 1s deployment default to bound the call", err)
		}
		if elapsed := time.Since(start); elapsed > 20*time.Second {
			t.Errorf("took %s — the per-call dial shadowed the deployment default", elapsed)
		}
	})
}
