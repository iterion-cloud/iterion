package server

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/store"
	mongostore "github.com/iterion-cloud/iterion/pkg/store/mongo"
)

// incarnationFence is a run store over the filesystem store that answers for
// one run as a store answers for a run born Exact × Incarnation: every read of
// it and every write of its retry is refused without a binding of that run
// (store.ErrRunDataBindingRequired, the refusal TestWriterFence*RefusesProtocolOne
// pins on both stores), refused under a binding of another run
// (store.ErrRunDataIdentityChanged), and served under its own. A refused write
// writes nothing. The header the door observes is the filesystem store's
// (Unwrap): what the fence adds is the refusal, the run's record is the one
// the store holds.
type incarnationFence struct {
	store.RunStore
	runID string

	mu      sync.Mutex
	claims  int
	cleared bool
	writes  []string
}

func (f *incarnationFence) Unwrap() store.RunStore { return f.RunStore }

// fence answers a read or a write of id under ctx: nil for another run, or
// under a binding of the fenced run.
func (f *incarnationFence) fence(ctx context.Context, id string) error {
	if id != f.runID {
		return nil
	}
	b, bound := store.RunDataBindingFrom(ctx)
	switch {
	case !bound:
		return fmt.Errorf("fenced run %s: %w", id, store.ErrRunDataBindingRequired)
	case b.Header().RunID != id:
		return fmt.Errorf("fenced run %s under the binding of %s: %w", id, b.Header().RunID, store.ErrRunDataIdentityChanged)
	}
	return nil
}

func (f *incarnationFence) write(ctx context.Context, op, id string) error {
	if err := f.fence(ctx, id); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writes = append(f.writes, op)
	return nil
}

func (f *incarnationFence) LoadRun(ctx context.Context, id string) (*store.Run, error) {
	if err := f.fence(ctx, id); err != nil {
		return nil, err
	}
	return f.RunStore.LoadRun(ctx, id)
}

func (f *incarnationFence) ClaimRunRetry(ctx context.Context, id string, _ time.Time) (bool, error) {
	if err := f.fence(ctx, id); err != nil {
		return false, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.claims++
	return true, nil
}

func (f *incarnationFence) ClearRunRetry(ctx context.Context, id string) error {
	if err := f.write(ctx, "ClearRunRetry", id); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cleared = true
	return nil
}

func (f *incarnationFence) ScheduleRunRetry(ctx context.Context, id string, _, _ time.Time, _, _ string, _ int) (bool, int, error) {
	return true, 1, f.write(ctx, "ScheduleRunRetry", id)
}

func (f *incarnationFence) DelayRunRetry(ctx context.Context, id string, _, _ time.Time, _, _ string) (bool, error) {
	return true, f.write(ctx, "DelayRunRetry", id)
}

func (f *incarnationFence) PullRunRetry(ctx context.Context, id string, _, _ time.Time) (bool, error) {
	return true, f.write(ctx, "PullRunRetry", id)
}

func (f *incarnationFence) ReleaseRunRetry(ctx context.Context, id string, _, _ time.Time, _ string) (bool, error) {
	return true, f.write(ctx, "ReleaseRunRetry", id)
}

func (f *incarnationFence) RearmProbedRunRetry(ctx context.Context, id string, _, _ time.Time) (bool, error) {
	return true, f.write(ctx, "RearmProbedRunRetry", id)
}

func (f *incarnationFence) AbandonRunRetry(ctx context.Context, id, _ string, _ time.Time) (bool, error) {
	return true, f.write(ctx, "AbandonRunRetry", id)
}

// readingResumer is the run service's resume as far as the sweeper sees it:
// it reads the run it is handed under the context it is handed, as
// runview.Service.Resume does first (store.LoadRunWithValueFormat).
type readingResumer struct {
	runs  store.RunStore
	calls []runview.ResumeSpec
	read  *store.Run
	err   error
}

func (r *readingResumer) Resume(ctx context.Context, spec runview.ResumeSpec) (*runview.LaunchResult, error) {
	r.calls = append(r.calls, spec)
	_, r.read, r.err = store.LoadRunWithValueFormat(ctx, r.runs, spec.RunID)
	if r.err != nil {
		return nil, r.err
	}
	return &runview.LaunchResult{RunID: spec.RunID}, nil
}

// TestSweepDueRetries_AnIncarnationRunIsClaimedAndResumedUnderItsBinding: a
// due retry on a run the store serves only under its binding (a run born
// Exact × Incarnation, as a parked Exact cloud launch is) is claimed, read,
// handed to the resume and cleared, each under a binding of that run read
// through the door. Red when the sweeper claims it bare: the claim is refused
// on every pass, and the park never wakes.
func TestSweepDueRetries_AnIncarnationRunIsClaimedAndResumedUnderItsBinding(t *testing.T) {
	base, err := store.New(t.TempDir())
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	ctx := store.WithTenant(context.Background(), "team-1")
	if _, err := base.CreateRun(ctx, "run-inc", "w", nil); err != nil {
		t.Fatalf("create run-inc: %v", err)
	}
	if ok, err := base.UpdateRunStatusIf(ctx, "run-inc", store.RunStatusFailedResumable, "parked", []store.RunStatus{store.RunStatusRunning, store.RunStatusQueued}); err != nil || !ok {
		t.Fatalf("park run-inc: ok=%v err=%v", ok, err)
	}
	fence := &incarnationFence{RunStore: base, runID: "run-inc"}
	if _, err := fence.LoadRun(ctx, "run-inc"); !errors.Is(err, store.ErrRunDataBindingRequired) {
		t.Fatalf("fixture: a bare read of the fenced run = %v, want ErrRunDataBindingRequired", err)
	}
	resumer := &readingResumer{runs: fence}
	s := newRetrySweeperServer(t, fence, resumer)

	now := time.Now().UTC()
	ref := dueRef("run-inc", now.Add(-time.Minute))
	ref.RetryState.Reason = store.RetryReasonCredSlot
	ref.RetryState.Code = string(store.FailureCredSlotWait)
	s.sweepDueRetries(context.Background(), &fakeRetryLister{refs: []mongostore.RetryDueRef{ref}}, resumer, now)

	if fence.claims != 1 {
		t.Fatalf("the due retry was claimed %d times, want once: the claim of a run served only under its binding is made under that binding", fence.claims)
	}
	if len(resumer.calls) != 1 || !resumer.calls[0].Automatic {
		t.Fatalf("Resume called %+v, want one automatic resume of run-inc", resumer.calls)
	}
	if resumer.err != nil || resumer.read == nil || resumer.read.ID != "run-inc" {
		t.Fatalf("the resume read run-inc under the context the sweeper handed it: %+v, %v — want the run, read under its binding", resumer.read, resumer.err)
	}
	if !fence.cleared {
		t.Fatalf("the resumed run's retry was not cleared (writes %v): its past retry_after would re-fire", fence.writes)
	}
}
