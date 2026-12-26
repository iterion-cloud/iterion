package cloudpublisher

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// An Exact park's phase 3 runs without the request's cancellation and under a
// deadline: the request's own when it has one, capped by
// ITERION_LAUNCH_PARK_TIMEOUT (bornContexts, parkPhase3). Its rollback carries
// no deadline, so a phase 3 that ran out of time still reaches the row
// (launch_birth_park_deadline_exact_test.go drives a launch through it).

// parkDeadlineBorn is a run a birth committed, for bornContexts to bind to.
func parkDeadlineBorn(t *testing.T) *store.Run {
	t.Helper()
	s, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	born, err := s.CreateRun(context.Background(), "born", "wf", nil)
	if err != nil {
		t.Fatal(err)
	}
	return born
}

// requireNoDeadline fails unless ctx carries no deadline and is not done.
func requireNoDeadline(t *testing.T, what string, ctx context.Context) {
	t.Helper()
	if d, ok := ctx.Deadline(); ok {
		t.Fatalf("%s carries the deadline %s, want none", what, d)
	}
	if err := ctx.Err(); err != nil {
		t.Fatalf("%s is done (%v), want it live", what, err)
	}
}

// TestAParkPhase3KeepsTheRequestDeadline: a park's phase 3 keeps the deadline
// of a request that has one, sooner than the bound, and not its
// cancellation; its rollback carries neither. Red under a phase 3 that drops
// the deadline with the cancellation, under a phase 3 that keeps the
// cancellation with the deadline, and under a rollback that inherits the
// deadline. The request's deadline is 2 s away, so the cancellation comes
// first unless the runner stalls that long; the cancellation is judged by its
// cause, so a phase 3 that reached the request's deadline before the request
// was cancelled still passes.
func TestAParkPhase3KeepsTheRequestDeadline(t *testing.T) {
	t.Setenv(launchParkTimeoutEnv, "")
	born := parkDeadlineBorn(t)
	deadline := time.Now().Add(2 * time.Second)
	request, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	bound, rollback, err := bornContexts(request, born, true)
	if err != nil {
		t.Fatalf("bornContexts: %v", err)
	}
	if d, ok := bound.Deadline(); !ok || !d.Equal(deadline) {
		t.Fatalf("the park's phase 3 carries the deadline %s (%v), want the request's %s", d, ok, deadline)
	}
	requireNoDeadline(t, "the park's rollback", rollback)
	cancel()
	if err := bound.Err(); errors.Is(err, context.Canceled) {
		t.Fatalf("a request cancelled past the commit ended the park's phase 3 (%v): its cancellation is not the park's", err)
	}
	<-bound.Done()
	if err := bound.Err(); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("the park's phase 3 ended with %v, want its deadline exceeded", err)
	}
	requireNoDeadline(t, "the park's rollback once its phase 3 ran out of time", rollback)
	if _, ok := store.RunDataBindingFrom(rollback); !ok {
		t.Fatal("the park's rollback carries no binding to the birth")
	}
}

// TestAParkPhase3IsCappedByItsBound: a park's phase 3 whose request carries no
// deadline, or one later than ITERION_LAUNCH_PARK_TIMEOUT, ends that long
// after the commit; its rollback carries no deadline. Red under a phase 3
// without a deadline of its own.
func TestAParkPhase3IsCappedByItsBound(t *testing.T) {
	const limit = 300 * time.Millisecond
	t.Setenv(launchParkTimeoutEnv, limit.String())
	born := parkDeadlineBorn(t)
	later, cancel := context.WithTimeout(context.Background(), time.Hour)
	defer cancel()
	for _, c := range []struct {
		name    string
		request context.Context
	}{
		{"a request without a deadline", context.Background()},
		{"a request whose deadline is later than the bound", later},
	} {
		t.Run(c.name, func(t *testing.T) {
			before := time.Now()
			bound, rollback, err := bornContexts(c.request, born, true)
			after := time.Now()
			if err != nil {
				t.Fatalf("bornContexts: %v", err)
			}
			d, ok := bound.Deadline()
			if !ok || d.Before(before.Add(limit)) || d.After(after.Add(limit)) {
				t.Fatalf("the park's phase 3 carries the deadline %s (%v), want %s after the commit, between %s and %s", d, ok, limit, before.Add(limit), after.Add(limit))
			}
			requireNoDeadline(t, "the park's rollback", rollback)
			<-bound.Done()
			if err := bound.Err(); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("the park's phase 3 ended with %v, want its deadline exceeded", err)
			}
			requireNoDeadline(t, "the park's rollback once its phase 3 ran out of time", rollback)
		})
	}
}

// TestAParkPhase3DefaultsToTheCopyBound: with no ITERION_LAUNCH_PARK_TIMEOUT,
// a park's phase 3 is bounded by defaultLaunchParkTimeout.
func TestAParkPhase3DefaultsToTheCopyBound(t *testing.T) {
	t.Setenv(launchParkTimeoutEnv, "")
	born := parkDeadlineBorn(t)
	before := time.Now()
	bound, _, err := bornContexts(context.Background(), born, true)
	after := time.Now()
	if err != nil {
		t.Fatalf("bornContexts: %v", err)
	}
	if d, ok := bound.Deadline(); !ok || d.Before(before.Add(defaultLaunchParkTimeout)) || d.After(after.Add(defaultLaunchParkTimeout)) {
		t.Fatalf("the park's phase 3 carries the deadline %s (%v), want %s after the commit", d, ok, defaultLaunchParkTimeout)
	}
}

// TestResolveLaunchParkTimeout: the operator's bound is a positive Go
// duration; anything else is reported, naming the variable, and the default
// applies.
func TestResolveLaunchParkTimeout(t *testing.T) {
	for _, c := range []struct {
		raw    string
		want   time.Duration
		warned bool
	}{
		{"", defaultLaunchParkTimeout, false},
		{"  ", defaultLaunchParkTimeout, false},
		{"90s", 90 * time.Second, false},
		{" 2h ", 2 * time.Hour, false},
		{"0", defaultLaunchParkTimeout, true},
		{"-1m", defaultLaunchParkTimeout, true},
		{"soon", defaultLaunchParkTimeout, true},
	} {
		var w strings.Builder
		if got := resolveLaunchParkTimeout(c.raw, &w); got != c.want {
			t.Errorf("resolveLaunchParkTimeout(%q) = %s, want %s", c.raw, got, c.want)
		}
		warned := w.Len() > 0
		if warned != c.warned || (warned && !strings.Contains(w.String(), launchParkTimeoutEnv)) {
			t.Errorf("resolveLaunchParkTimeout(%q) reported %q, want a report naming %s: %v", c.raw, w.String(), launchParkTimeoutEnv, c.warned)
		}
	}
}
