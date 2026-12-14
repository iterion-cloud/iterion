//go:build iterion_exact

package cloudpublisher

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"sync"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

// The tests of this file hold the process-wide exact-births grant: none calls
// t.Parallel (storetest.GrantExactBirths).

// saveCountingSpy is the capped fixture's store with every whole-document
// save counted: an Exact birth makes none.
type saveCountingSpy struct {
	*ledgerRetrySpy
	mu    sync.Mutex
	saves int
}

func (s *saveCountingSpy) SaveRun(ctx context.Context, r *store.Run) error {
	s.mu.Lock()
	s.saves++
	s.mu.Unlock()
	return s.ledgerRetrySpy.SaveRun(ctx, r)
}

func (s *saveCountingSpy) savesSeen() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saves
}

// exactCappedFixture is the capped fixture on a filesystem store whose birth
// policy is exact: the test grant and an applied exact-births ledger.
func exactCappedFixture(t *testing.T, max int) (*cappedFixture, *saveCountingSpy) {
	t.Helper()
	storetest.RequireIncarnation(t)
	f := newCappedFixture(t, max)
	storetest.GrantExactBirths(t)
	storetest.SetExactBirthsLedger(t, f.spy.RunStore, store.ExactBirthsApplied)
	return f, &saveCountingSpy{ledgerRetrySpy: f.spy}
}

// loadExact reads run id through store.ObserveRun, the read a protocol-1 run
// requires.
func loadExact(t *testing.T, f *cappedFixture, id string) *store.Run {
	t.Helper()
	_, r, err := store.ObserveRun(f.ctx, f.spy, id)
	if err != nil {
		t.Fatalf("ObserveRun %s: %v", id, err)
	}
	return r
}

// exactPublisher is the fixture's publisher over the save-counting store.
func exactPublisher(f *cappedFixture, s *saveCountingSpy) *Publisher {
	return cappedKeyPublisher(s, f.keys, f.sealer, f.caps, f.published)
}

// requireBornExact fails unless r is bound Exact × Incarnation with a
// minted birth.
func requireBornExact(t *testing.T, r *store.Run) {
	t.Helper()
	format, protocol := store.ExactBirths.Binding()
	if store.ValueFormat(r.FormatVersion) != format || r.DataProtocol != protocol || r.BirthID == "" {
		t.Fatalf("run %s is born format %d × protocol %d, birth %q: want Exact × Incarnation with a minted birth", r.ID, r.FormatVersion, r.DataProtocol, r.BirthID)
	}
}

// TestExactCloudLaunchIsBornOnceThroughTheBirthPort is ADR-181 D3 on the
// cloud launch (Exact P8a): on a store whose birth policy is exact, a fresh
// launch is born by store.PersistLaunchBirth, Exact × Incarnation, with the
// admission outputs joined to its preimage (execution context, credential
// stamp, content boundary), and no whole-document save: a launch that kept
// SaveRun would be refused by the store's creation boundary.
func TestExactCloudLaunchIsBornOnceThroughTheBirthPort(t *testing.T) {
	f, s := exactCappedFixture(t, 2)
	p := exactPublisher(f, s)
	id := runview.SubmissionRunID(cappedTeam, "exact-key")
	spec := goldenLaunchSpec()
	spec.SubmissionKey = "exact-key"
	spec.KeyOverrides = map[string]string{"anthropic": f.keyID}
	sub, err := p.SubmitLaunch(f.ctx, id, spec, cappedWorkflow(), &runview.CompiledSource{Hash: "hash"})
	if err != nil {
		t.Fatalf("an exact cloud launch: %v", err)
	}
	if sub.Status != store.RunStatusQueued {
		t.Fatalf("submission status %s, want queued", sub.Status)
	}
	r := loadExact(t, f, id)
	if r.Status != store.RunStatusQueued || !slicesContains(f.published.ids(), id) {
		t.Fatalf("run %s is %s, published %v: want queued and published", id, r.Status, f.published.ids())
	}
	requireBornExact(t, r)
	if n := s.savesSeen(); n != 0 {
		t.Fatalf("the exact launch made %d whole-document saves, want none: its birth is one insert", n)
	}
	if r.CASVersion != 1 || r.QueuedAt == nil || r.SubmissionAttemptAt == nil || !r.SubmissionAttemptAt.Equal(*r.QueuedAt) {
		t.Fatalf("born version %d, queued_at %v, submission attempt %v: want version 1 and the queued attempt as the submission's", r.CASVersion, r.QueuedAt, r.SubmissionAttemptAt)
	}
	if want := map[string]any{"target": "main", "count": "3"}; !reflect.DeepEqual(r.Inputs, want) {
		t.Fatalf("born inputs %v, want %v", r.Inputs, want)
	}
	if r.ExecutionContext == nil || r.ExecutionContext.LaunchSurface != "cloudpublisher" {
		t.Fatalf("born execution context %+v, want the publisher's", r.ExecutionContext)
	}
	if len(r.CredFingerprints) != 1 || r.CredFingerprints[0] != cappedFP || r.CapacityStampedFor == "" || r.ContentBoundary == nil {
		t.Fatalf("born credential stamp %v / %q / boundary %+v: want the sealed key's stamp and its boundary", r.CredFingerprints, r.CapacityStampedFor, r.ContentBoundary)
	}
	if r.BotID != spec.BotID || r.RepoURL != spec.RepoURL || r.RetryPolicy == nil || r.RetryPolicy.MaxAttempts != 4 || r.TenantID != cappedTeam {
		t.Fatalf("born launch facts bot %q repo %q retry %+v tenant %q: want the launch's", r.BotID, r.RepoURL, r.RetryPolicy, r.TenantID)
	}
}

// TestExactCloudLaunchRefusedAtItsBirthGivesItsAdmissionBack: a launch whose
// birth the persistence guard refuses (ADR-181 D3, phase 2) leaves no row,
// returns the refusal, and runs phase 1's compensations: the credential slot
// its admission reserved is given back, so the next launch on the key's one
// slot is queued, not parked.
func TestExactCloudLaunchRefusedAtItsBirthGivesItsAdmissionBack(t *testing.T) {
	f, s := exactCappedFixture(t, 1)
	p := exactPublisher(f, s)
	refused := errors.New("the schedule's admission is withdrawn")
	guarded := store.WithLaunchPersistenceGuard(f.ctx, func(context.Context, func(context.Context) error) error { return refused })
	if _, err := p.SubmitLaunch(guarded, "refused-birth", launchSpec(map[string]string{"anthropic": f.keyID}), cappedWorkflow(), &runview.CompiledSource{Hash: "hash"}); !errors.Is(err, refused) {
		t.Fatalf("a launch whose birth the guard refuses: %v, want the guard's refusal", err)
	}
	if _, r, err := store.ObserveRun(f.ctx, f.spy, "refused-birth"); !errors.Is(err, store.ErrRunNotFound) {
		t.Fatalf("after the refused birth the store reads run %+v, err %v: want no row", r, err)
	}
	if sub := f.launchSub(t, p, "after-refusal", map[string]string{"anthropic": f.keyID}); sub.Status != store.RunStatusQueued {
		t.Fatalf("the next launch on the key's one slot is %s: the refused birth kept its credential slot", sub.Status)
	}
	requireBornExact(t, loadExact(t, f, "after-refusal"))
}

// TestExactCloudLaunchCancelledAfterItsBirthEndsTheRow: a request cancelled
// once its birth committed (the guard's write returned nil) refuses the
// launch's binding to the birth, and the launch fails. The birth is adopted
// at its commit, so the rollback ends the row it committed: the row reads
// failed/LAUNCH_FAILED, nothing is published, and the credential slot its
// admission reserved is given back, so the next launch on the key's one slot
// is queued. A row left queued would be a run no queue message backs,
// holding the key's slot.
func TestExactCloudLaunchCancelledAfterItsBirthEndsTheRow(t *testing.T) {
	f, s := exactCappedFixture(t, 1)
	p := exactPublisher(f, s)
	request, cancel := context.WithCancel(f.ctx)
	defer cancel()
	guarded := store.WithLaunchPersistenceGuard(request, func(gctx context.Context, write func(context.Context) error) error {
		if err := write(gctx); err != nil {
			return err
		}
		cancel()
		return nil
	})
	const id = "cancelled-after-birth"
	if _, err := p.SubmitLaunch(guarded, id, launchSpec(map[string]string{"anthropic": f.keyID}), cappedWorkflow(), &runview.CompiledSource{Hash: "hash"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("a launch whose request is cancelled after its birth: %v, want context.Canceled", err)
	}
	r := loadExact(t, f, id)
	requireBornExact(t, r)
	if r.Status != store.RunStatusFailed || r.FailureCode != store.FailureLaunchFailed {
		t.Fatalf("run %s reads %s/%s after its launch failed past the birth, want failed/%s: the rollback left the row it committed", id, r.Status, r.FailureCode, store.FailureLaunchFailed)
	}
	if slicesContains(f.published.ids(), id) {
		t.Fatalf("run %s was published by a launch that failed", id)
	}
	if sub := f.launchSub(t, p, "after-cancel", map[string]string{"anthropic": f.keyID}); sub.Status != store.RunStatusQueued {
		t.Fatalf("the next launch on the key's one slot is %s: the ended row kept its credential slot", sub.Status)
	}
}

// TestExactCloudLaunchParkedOnAStoreWithoutAParkIsBornThenParked: on a store
// that hosts no capacity park, a launch its credential-slot admission parks
// is born queued through the birth port, then parked by the granular writers
// (the status write and the retry's arming), never published.
func TestExactCloudLaunchParkedOnAStoreWithoutAParkIsBornThenParked(t *testing.T) {
	f, s := exactCappedFixture(t, 1)
	p := exactPublisher(f, s)
	if sub := f.launchSub(t, p, "holder", map[string]string{"anthropic": f.keyID}); sub.Status != store.RunStatusQueued {
		t.Fatalf("the first launch is %s, want queued", sub.Status)
	}
	sub := f.launchSub(t, p, "parked", map[string]string{"anthropic": f.keyID})
	if sub.Status != store.RunStatusFailedResumable || sub.FailureCode != store.FailureCredSlotWait {
		t.Fatalf("the launch on the full key is %s/%s, want failed_resumable/%s", sub.Status, sub.FailureCode, store.FailureCredSlotWait)
	}
	r := loadExact(t, f, "parked")
	requireBornExact(t, r)
	if r.Status != store.RunStatusFailedResumable || r.FailureCode != store.FailureCredSlotWait {
		t.Fatalf("run parked reads %s/%s, want failed_resumable/%s", r.Status, r.FailureCode, store.FailureCredSlotWait)
	}
	if armed, ok := f.spy.armedFor("parked"); !ok || armed.reason != store.RetryReasonCredSlot {
		t.Fatalf("run parked has its retry armed %+v (%v), want the credential-slot retry", armed, ok)
	}
	if slicesContains(f.published.ids(), "parked") {
		t.Fatal("run parked was parked and published")
	}
	if n := s.savesSeen(); n != 0 {
		t.Fatalf("the exact launches made %d whole-document saves, want none", n)
	}
}

func slicesContains(ids []string, id string) bool { return slices.Contains(ids, id) }
