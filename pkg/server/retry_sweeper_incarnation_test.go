package server

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/store"
	mongostore "github.com/iterion-cloud/iterion/pkg/store/mongo"
	"github.com/iterion-cloud/iterion/pkg/webhooks"
	"github.com/iterion-cloud/iterion/pkg/webhooks/prforge"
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

// TestRetryProbe_PullsAnIncarnationRunUnderItsBinding: the probe pull of a run
// born Exact × Incarnation is made under its binding, like its claim.
func TestRetryProbe_PullsAnIncarnationRunUnderItsBinding(t *testing.T) {
	now := time.Now().UTC()
	fs := newLegacyFSStore(t)
	legacyRun(t, fs, "run-inc", nil, func(r *store.Run) { r.Status, r.TenantID = store.RunStatusFailedResumable, "team-1" })
	fence := &incarnationFence{RunStore: fs, runID: "run-inc"}
	s := newRetrySweeperServer(t, fence, nil)

	s.sweepRetryProbes(context.Background(), &fakeRetryLister{probeRefs: []mongostore.RetryDueRef{dueRef("run-inc", now.Add(48*time.Hour))}}, now)

	if fmt.Sprint(fence.writes) != "[PullRunRetry]" {
		t.Fatalf("the probe pass over an Exact wait wrote %v, want its pull", fence.writes)
	}
}

// TestReleaseCredentialWindow_ReleasesAnIncarnationRunUnderItsBinding: the
// release of a run born Exact × Incarnation, on the answer of the probe of its
// credential window, is made under its binding.
func TestReleaseCredentialWindow_ReleasesAnIncarnationRunUnderItsBinding(t *testing.T) {
	now := time.Now().UTC()
	at, pulledAt := now.Add(48*time.Hour), now.Add(-10*time.Minute)
	fs := newLegacyFSStore(t)
	legacyRun(t, fs, "run-inc", nil, func(r *store.Run) { r.Status, r.TenantID = store.RunStatusFailedResumable, "team-1" })
	probe := dueRef("run-canary", pulledAt)
	probe.Status = store.RunStatusRunning
	probe.RetryState.LastProbeAt, probe.RetryState.ProbeAnsweredAt, probe.RetryState.ProbeFrom = &pulledAt, &now, &at
	fence := &incarnationFence{RunStore: fs, runID: "run-inc"}
	s := newRetrySweeperServer(t, fence, nil)

	released, _ := s.releaseCredentialWindow(context.Background(), fence, &credentialWindow{
		key: "k", waits: []mongostore.RetryDueRef{dueRef("run-inc", at)}, probes: []mongostore.RetryDueRef{probe},
	}, now)

	if released != 1 || fmt.Sprint(fence.writes) != "[ReleaseRunRetry]" {
		t.Fatalf("the release of an Exact wait: released %d, wrote %v; want it released", released, fence.writes)
	}
}

// pullOutcomes answers the pull of run-1 and run-2 with err, or as a
// compare-and-swap another replica won when err is nil, and lands every other.
type pullOutcomes struct {
	*fakeRetryStore
	err   error
	tried []string
}

func (p *pullOutcomes) PullRunRetry(_ context.Context, id string, _, _ time.Time) (bool, error) {
	if !slices.Contains(p.tried, id) {
		p.tried = append(p.tried, id)
	}
	if id == "run-1" || id == "run-2" {
		return false, p.err
	}
	return true, nil
}

// TestSweepRetryProbes_OnlyARefusedPullLeavesTheBatch: a pull refused on the
// run's own record does not spend the pass's batch, or two such waits would
// starve every wait behind them on every pass. An error that proves no such
// thing spends it, the pull may have landed; so does a pull another replica
// won, or each replica would pull a batch of its own.
func TestSweepRetryProbes_OnlyARefusedPullLeavesTheBatch(t *testing.T) {
	now := time.Now().UTC()
	var refs []mongostore.RetryDueRef
	for i, id := range []string{"run-1", "run-2", "run-3", "run-4", "run-5"} {
		refs = append(refs, dueRef(id, now.Add(time.Duration(48+i)*time.Hour)))
	}
	const spent, unspent = "[run-1 run-2]", "[run-1 run-2 run-3 run-4]"
	for _, row := range []struct {
		name  string
		err   error
		tried string
	}{
		{"run not found", store.ErrRunNotFound, unspent},
		{"run deleted", store.ErrRunDeleted, unspent},
		{"binding required", store.ErrRunDataBindingRequired, unspent},
		{"identity changed", store.ErrRunDataIdentityChanged, unspent},
		{"capability", store.ErrRunDataCapability, unspent},
		{"undecodable", store.ErrRunMetadataUndecodable, unspent},
		{"write concern timeout", errors.New("waiting for replication timed out"), spent},
		{"pass cancelled", context.Canceled, spent},
		{"won by another replica", nil, spent},
	} {
		t.Run(row.name, func(t *testing.T) {
			st := &pullOutcomes{fakeRetryStore: newFakeRetryStore()}
			if row.err != nil {
				st.err = fmt.Errorf("pull retry: %w", row.err)
			}
			newRetrySweeperServer(t, st, nil).sweepRetryProbes(context.Background(), &fakeRetryLister{probeRefs: refs}, now)
			if got := fmt.Sprint(st.tried); got != row.tried {
				t.Fatalf("the pass tried to pull %s, want %s", got, row.tried)
			}
		})
	}
}

// replacedBeforeWrite refuses the bound pull too: the run was replaced between
// the door's read and the write made under its binding.
type replacedBeforeWrite struct{ *incarnationFence }

func (r replacedBeforeWrite) PullRunRetry(ctx context.Context, id string, _, _ time.Time) (bool, error) {
	if err := r.fence(ctx, id); err != nil {
		return false, err
	}
	return false, store.ErrRunDataIdentityChanged
}

// TestWriteRetryBound_AnswersItsOwnFailures: the refusal of the write made
// under the binding, and the failure of the read that binds it, are errors of
// the write, never a compare-and-swap lost to another replica.
func TestWriteRetryBound_AnswersItsOwnFailures(t *testing.T) {
	fs := newLegacyFSStore(t)
	legacyRun(t, fs, "run-inc", nil, func(r *store.Run) { r.Status, r.TenantID = store.RunStatusFailedResumable, "team-1" })
	for _, row := range []struct {
		name string
		st   interface {
			store.RunStore
			store.RunRetryStore
		}
		want error
	}{
		{"replaced before the bound write", replacedBeforeWrite{&incarnationFence{RunStore: fs, runID: "run-inc"}}, store.ErrRunDataIdentityChanged},
		{"unread through the door", &incarnationFence{RunStore: newLegacyFSStore(t), runID: "run-inc"}, store.ErrRunNotFound},
	} {
		t.Run(row.name, func(t *testing.T) {
			now := time.Now().UTC()
			_, won, err := newRetrySweeperServer(t, row.st, nil).writeRetryBound(context.Background(), "run-inc", func(ctx context.Context) (bool, error) {
				return row.st.PullRunRetry(ctx, "run-inc", now, now)
			})
			if won || !errors.Is(err, row.want) {
				t.Fatalf("the write = %v, %v; want %v", won, err, row.want)
			}
		})
	}
}

// twoIncarnations fences the releases of two runs, each as incarnationFence
// fences its own.
type twoIncarnations struct {
	*incarnationFence
	second *incarnationFence
}

func (f twoIncarnations) ReleaseRunRetry(ctx context.Context, id string, after, at time.Time, by string) (bool, error) {
	if id == f.second.runID {
		return f.second.ReleaseRunRetry(ctx, id, after, at, by)
	}
	return f.incarnationFence.ReleaseRunRetry(ctx, id, after, at, by)
}

// TestReleaseCredentialWindow_ReleasesEachIncarnationRunUnderItsOwnBinding: a
// window's second Exact wait is not released under the binding of the first.
func TestReleaseCredentialWindow_ReleasesEachIncarnationRunUnderItsOwnBinding(t *testing.T) {
	now := time.Now().UTC()
	at, pulledAt := now.Add(48*time.Hour), now.Add(-10*time.Minute)
	fs := newLegacyFSStore(t)
	for _, id := range []string{"run-inc-1", "run-inc-2"} {
		legacyRun(t, fs, id, nil, func(r *store.Run) { r.Status, r.TenantID = store.RunStatusFailedResumable, "team-1" })
	}
	probe := dueRef("run-canary", pulledAt)
	probe.Status = store.RunStatusRunning
	probe.RetryState.LastProbeAt, probe.RetryState.ProbeAnsweredAt, probe.RetryState.ProbeFrom = &pulledAt, &now, &at
	st := twoIncarnations{&incarnationFence{RunStore: fs, runID: "run-inc-1"}, &incarnationFence{RunStore: fs, runID: "run-inc-2"}}

	released, _ := newRetrySweeperServer(t, st, nil).releaseCredentialWindow(context.Background(), st, &credentialWindow{
		key: "k", waits: []mongostore.RetryDueRef{dueRef("run-inc-1", at), dueRef("run-inc-2", at)}, probes: []mongostore.RetryDueRef{probe},
	}, now)

	if released != 2 {
		t.Fatalf("a window of two Exact waits released %d (first wrote %v, second %v), want both", released, st.writes, st.second.writes)
	}
}

// TestPullRequestStopsDisarmAnIncarnationRun: the retry of a run born Exact ×
// Incarnation is disarmed when its pull request closes, and when it is back in
// the merge queue, before the run is cancelled.
func TestPullRequestStopsDisarmAnIncarnationRun(t *testing.T) {
	cfg := webhooks.Config{ID: "wh-1", TenantID: "team-1"}
	p := prforge.Parsed{ProjectPath: "acme/widgets", PRNumber: 7, HeadSHA: "abc123"}
	for name, stop := range map[string]func(*Server) int{
		"closed": func(s *Server) int {
			return s.stopRunsForDeadPR(context.Background(), cfg, webhookEventMeta{ProjectPath: p.ProjectPath, SubjectID: "pr:7"})
		},
		"re-queued": func(s *Server) int { return s.stopHealRunForRequeuedPR(context.Background(), cfg, p) },
	} {
		t.Run(name, func(t *testing.T) {
			fs := newLegacyFSStore(t)
			at := time.Now().UTC().Add(48 * time.Hour)
			legacyRun(t, fs, "run-inc", nil, func(r *store.Run) {
				r.Status, r.TenantID, r.RetryState = store.RunStatusFailedResumable, "team-1", &store.RunRetryState{RetryAfter: &at}
			})
			fence := &incarnationFence{RunStore: fs, runID: "run-inc"}
			s := newRetrySweeperServer(t, fence, nil)
			deliveries := webhooks.NewMemoryDeliveryStore()
			if err := deliveries.Insert(context.Background(), webhooks.Delivery{
				ID: "d-1", TenantID: cfg.TenantID, WebhookID: cfg.ID, IdempotencyKey: healIdempotencyKey(cfg, p),
				ProjectPath: p.ProjectPath, SubjectID: "pr:7", Status: webhooks.StatusLaunched, RunID: "run-inc",
			}); err != nil {
				t.Fatal(err)
			}
			s.webhookDeliveries = deliveries
			var disarmedFirst bool
			s.webhookCancelRun = func(string) error {
				disarmedFirst = fmt.Sprint(fence.writes) == "[AbandonRunRetry]"
				return nil
			}
			if n := stop(s); n != 1 || !disarmedFirst {
				t.Fatalf("the stop ended %d run(s), retry writes %v; want its retry disarmed, then the run cancelled", n, fence.writes)
			}
		})
	}
}
