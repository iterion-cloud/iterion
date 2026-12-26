//go:build iterion_exact

package cloudpublisher

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// The tests of this file hold the process-wide exact-births grant: none calls
// t.Parallel (storetest.GrantExactBirths).

// stalledPromotion is an attachment promotion that returns only when its
// context ends, or once its cap passes: a hung blob store. It records the
// deadline its context carried and whether that context ended it.
type stalledPromotion struct {
	cap time.Duration

	mu          sync.Mutex
	calls       int
	deadline    time.Time
	hasDeadline bool
	endedByCtx  bool
}

func (p *stalledPromotion) promote(ctx context.Context, _ string) error {
	d, ok := ctx.Deadline()
	p.mu.Lock()
	p.calls++
	p.deadline, p.hasDeadline = d, ok
	p.mu.Unlock()
	timer := time.NewTimer(p.cap)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		p.mu.Lock()
		p.endedByCtx = true
		p.mu.Unlock()
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// seen returns what the promotion recorded.
func (p *stalledPromotion) seen() (calls int, deadline time.Time, hasDeadline, endedByCtx bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls, p.deadline, p.hasDeadline, p.endedByCtx
}

// stalledParkCap bounds the stalled promotion: a phase 3 without a deadline
// returns only then, with the promotion's nil.
const stalledParkCap = 10 * time.Second

// launchParkedWithStalledPromotion launches parked under request on the key
// the holder fills (launchHolder), with an attachment promotion that stalls
// until its context ends: the launch is born Exact and parked, and its phase 3
// waits on the promotion. It returns the promotion, when the launch was asked
// and answered, and the launch's answer.
func launchParkedWithStalledPromotion(t *testing.T, w parkedLaunchWake, p *Publisher, request context.Context) (*stalledPromotion, time.Time, time.Time, error) {
	t.Helper()
	w.launchHolder(t, p)
	probe := &stalledPromotion{cap: stalledParkCap}
	spec := w.spec()
	spec.AttachmentPromote = probe.promote
	asked := time.Now()
	_, err := p.SubmitLaunch(request, "parked", spec, cappedWorkflow(), &runview.CompiledSource{Hash: "hash"})
	answered := time.Now()
	if calls, _, _, _ := probe.seen(); calls != 1 {
		t.Fatalf("the park promoted its attachments %d times, want once: its birth did not commit (%v)", calls, err)
	}
	return probe, asked, answered, err
}

// requireParkTimedOut fails unless the park's phase 3 ended on its deadline
// and the rollback ended the row: the launch answers the deadline, the
// promotion was ended by its context (never by its cap), and the parked run
// reads failed/LAUNCH_FAILED, unpublished, born Exact.
func requireParkTimedOut(t *testing.T, w parkedLaunchWake, err error, probe *stalledPromotion) {
	t.Helper()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("the park whose promotion stalls answered %v, want its phase 3's deadline exceeded", err)
	}
	if _, _, _, endedByCtx := probe.seen(); !endedByCtx {
		t.Fatalf("the stalled promotion returned on its own %s cap, not on the phase 3 deadline", stalledParkCap)
	}
	_, r := w.observe(t, "parked")
	requireBornExact(t, r)
	if r.Status != store.RunStatusFailed || r.FailureCode != store.FailureLaunchFailed {
		t.Fatalf("run parked reads %s/%s (%s) after its phase 3 ran out of time, want failed/%s: the rollback did not reach the row", r.Status, r.FailureCode, r.Error, store.FailureLaunchFailed)
	}
	if slices.Contains(w.published.ids(), "parked") {
		t.Fatal("run parked was published")
	}
}

// TestAnExactParkReturnsOnTheRequestDeadline: an Exact park whose attachment
// promotion stalls, under a request with a deadline, returns on that deadline
// (its phase 3 carries it, re-applied past the dropped cancellation), and its
// rollback ends the row LAUNCH_FAILED with no retry armed. The request's
// deadline leaves phases 0 to 2 ample time, so the birth always commits
// before it. Red under a phase 3 that keeps neither the deadline nor the
// cancellation: the promotion runs to its cap and the park stands.
func TestAnExactParkReturnsOnTheRequestDeadline(t *testing.T) {
	t.Setenv(launchParkTimeoutEnv, "")
	f, s := exactCappedFixture(t, 1)
	w := parkedLaunchWake{ctx: f.ctx, runs: s, published: f.published, keyID: f.keyID}
	deadline := time.Now().Add(2 * time.Second)
	request, cancel := context.WithDeadline(f.ctx, deadline)
	defer cancel()
	probe, _, _, err := launchParkedWithStalledPromotion(t, w, exactPublisher(f, s), request)
	if _, d, ok, _ := probe.seen(); !ok || !d.Equal(deadline) {
		t.Fatalf("the park's phase 3 carried the deadline %s (%v), want the request's %s", d, ok, deadline)
	}
	requireParkTimedOut(t, w, err, probe)
	if armed, ok := f.spy.armedFor("parked"); ok {
		t.Fatalf("a retry was armed on a park whose phase 3 ran out of time: %+v", armed)
	}
}

// TestAnExactParkReturnsOnItsBound: an Exact park whose attachment promotion
// stalls, under a request without a deadline, returns once
// ITERION_LAUNCH_PARK_TIMEOUT has passed since its commit, and its rollback
// ends the row LAUNCH_FAILED with no retry armed. Red under a phase 3 without
// a deadline of its own.
func TestAnExactParkReturnsOnItsBound(t *testing.T) {
	const limit = 300 * time.Millisecond
	t.Setenv(launchParkTimeoutEnv, limit.String())
	f, s := exactCappedFixture(t, 1)
	w := parkedLaunchWake{ctx: f.ctx, runs: s, published: f.published, keyID: f.keyID}
	probe, asked, answered, err := launchParkedWithStalledPromotion(t, w, exactPublisher(f, s), f.ctx)
	if _, d, ok, _ := probe.seen(); !ok || d.Before(asked.Add(limit)) || d.After(answered.Add(limit)) {
		t.Fatalf("the park's phase 3 carried the deadline %s (%v), want %s after its commit", d, ok, limit)
	}
	requireParkTimedOut(t, w, err, probe)
	if armed, ok := f.spy.armedFor("parked"); ok {
		t.Fatalf("a retry was armed on a park whose phase 3 ran out of time: %+v", armed)
	}
}

// TestAnExactParkReturnsOnItsBoundMongo is TestAnExactParkReturnsOnItsBound on
// Mongo, whose park and armed retry are the birth's own insert: the rollback
// ends the parked row LAUNCH_FAILED.
func TestAnExactParkReturnsOnItsBoundMongo(t *testing.T) {
	const limit = 300 * time.Millisecond
	t.Setenv(launchParkTimeoutEnv, limit.String())
	w, p := exactMongoWake(t)
	probe, asked, answered, err := launchParkedWithStalledPromotion(t, w, p, w.ctx)
	if _, d, ok, _ := probe.seen(); !ok || d.Before(asked.Add(limit)) || d.After(answered.Add(limit)) {
		t.Fatalf("the park's phase 3 carried the deadline %s (%v), want %s after its commit", d, ok, limit)
	}
	requireParkTimedOut(t, w, err, probe)
}
