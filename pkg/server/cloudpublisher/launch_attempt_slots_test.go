package cloudpublisher

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// The credential slots of a keyed launch's run stay with the attempt that
// holds the run (#4441): a completion whose admission fails on a later key
// leaves the run it completes the entries it re-admitted in place, and a
// superseded attempt's park and its re-assertion's undo leave the run its
// successor published as that successor wrote it.

// refusingKeyLedger refuses every reservation of one fingerprint, as a key
// full of other runs does, and serves every other call from the ledger it
// wraps.
type refusingKeyLedger struct {
	store.RunStore
	ledger    store.CredSlotStore
	refusedFP string
}

func (s *refusingKeyLedger) Unwrap() store.RunStore { return s.RunStore }
func (s *refusingKeyLedger) ReserveCredSlot(ctx context.Context, fp, runID string, max int) (store.CredSlotAdmission, error) {
	if fp == s.refusedFP {
		return store.CredSlotAdmission{Granted: false, Held: max}, nil
	}
	return s.ledger.ReserveCredSlot(ctx, fp, runID, max)
}
func (s *refusingKeyLedger) ReassertCredSlot(ctx context.Context, fp, runID string, token time.Time) (store.CredSlotReassertion, error) {
	return s.ledger.ReassertCredSlot(ctx, fp, runID, token)
}
func (s *refusingKeyLedger) ReleaseCredSlot(ctx context.Context, fp, runID string, at time.Time) error {
	return s.ledger.ReleaseCredSlot(ctx, fp, runID, at)
}
func (s *refusingKeyLedger) SettleCredSlotAdmission(ctx context.Context, runID string, queuedAt time.Time) error {
	return s.ledger.SettleCredSlotAdmission(ctx, runID, queuedAt)
}

// lostAtReassertLedger serves every reservation until its launch reaches the
// re-assertion before publishing; it holds that re-assertion until release
// closes, then answers every re-assertion lost, and refuses from then on the
// reservations of the fingerprints in refused (a key full of other runs):
// the ledger a launch meets when another admission took its slots while it
// stalled.
type lostAtReassertLedger struct {
	store.RunStore
	ledger           store.CredSlotStore
	refused          map[string]bool
	reached, release chan struct{}
	once             sync.Once
	mu               sync.Mutex
	lost             bool
}

func newLostAtReassertLedger(rs store.RunStore, refused ...string) *lostAtReassertLedger {
	l := &lostAtReassertLedger{RunStore: rs, ledger: store.AsCredSlotStore(rs), refused: map[string]bool{}, reached: make(chan struct{}), release: make(chan struct{})}
	for _, fp := range refused {
		l.refused[fp] = true
	}
	return l
}

func (s *lostAtReassertLedger) Unwrap() store.RunStore { return s.RunStore }
func (s *lostAtReassertLedger) ReserveCredSlot(ctx context.Context, fp, runID string, max int) (store.CredSlotAdmission, error) {
	s.mu.Lock()
	refused := s.lost && s.refused[fp]
	s.mu.Unlock()
	if refused {
		return store.CredSlotAdmission{Granted: false, Held: max}, nil
	}
	return s.ledger.ReserveCredSlot(ctx, fp, runID, max)
}
func (s *lostAtReassertLedger) ReassertCredSlot(context.Context, string, string, time.Time) (store.CredSlotReassertion, error) {
	s.once.Do(func() { close(s.reached) })
	<-s.release
	s.mu.Lock()
	s.lost = true
	s.mu.Unlock()
	return store.CredSlotReassertion{}, nil
}
func (s *lostAtReassertLedger) ReleaseCredSlot(ctx context.Context, fp, runID string, at time.Time) error {
	return s.ledger.ReleaseCredSlot(ctx, fp, runID, at)
}
func (s *lostAtReassertLedger) SettleCredSlotAdmission(ctx context.Context, runID string, queuedAt time.Time) error {
	return s.ledger.SettleCredSlotAdmission(ctx, runID, queuedAt)
}

// laterKeyFailure makes the admission of a completion fail on its later
// capped key, after it re-admitted the run's earlier one in place: over
// wraps the replica's store, under the context the completion is submitted
// under.
type laterKeyFailure struct {
	name  string
	over  func(rs store.RunStore) store.RunStore
	under func(a launchAttempts) context.Context
}

var laterKeyFailures = []laterKeyFailure{
	{
		name: "a store error on the later key",
		over: func(rs store.RunStore) store.RunStore {
			return &failingKeyLedger{RunStore: rs, ledger: store.AsCredSlotStore(rs), failFP: cappedFPLater}
		},
		under: func(a launchAttempts) context.Context { return a.ctx },
	},
	{
		name: "a refusal on the later key whose park is not persisted",
		over: func(rs store.RunStore) store.RunStore {
			return &refusingKeyLedger{RunStore: rs, ledger: store.AsCredSlotStore(rs), refusedFP: cappedFPLater}
		},
		under: func(a launchAttempts) context.Context {
			return store.WithLaunchPersistenceGuard(a.ctx, func(context.Context, func(context.Context) error) error {
				return errors.New("the launch's persistence guard refused the write")
			})
		},
	},
}

// requireCompletionFailedOnALaterKeyKeepsTheRunsSlot launches key, queued and
// published, holding a slot of both capped keys; then the next submission of
// the key completes its run, re-admits the run's entry on the first key in
// place and fails on the later one, as fail makes it. The run stays queued by
// its first attempt, and the ledger still names it on the first key.
func (a launchAttempts) requireCompletionFailedOnALaterKeyKeepsTheRunsSlot(t *testing.T, fail laterKeyFailure) {
	t.Helper()
	a.seedLaterKey(t)
	const key = "completed-then-refused-later"
	id := runview.SubmissionRunID(cappedTeam, key)
	if sub, err := a.submit(a.ctx, a.replica(), key); err != nil || sub.Status != store.RunStatusQueued {
		t.Fatalf("the keyed launch: %+v, %v: want queued", sub, err)
	}
	_, launched := a.observe(t, id)
	if !launched.StampsCapacity(cappedFP) || !launched.StampsCapacity(cappedFPLater) || !a.holdsSlot(t) {
		t.Fatalf("premise: the keyed launch stamps %v, the first key held=%v: want both capped keys stamped and the first held", launched.CredFingerprints, a.holdsSlot(t))
	}
	p := a.replica()
	p.store = fail.over(p.store)
	if sub, err := a.submit(fail.under(a), p, key); err == nil {
		t.Fatalf("the completion failed by %s returned %+v and no error", fail.name, sub)
	}
	_, after := a.observe(t, id)
	if after.Status != store.RunStatusQueued || after.QueuedAt == nil || !after.QueuedAt.Equal(*launched.QueuedAt) || !runview.QueuedBySubmission(after) {
		t.Fatalf("run %s is %s/%s queued %v after the failed completion: want it queued by its first attempt, at %v", id, after.Status, after.FailureCode, after.QueuedAt, launched.QueuedAt)
	}
	if !a.holdsSlot(t) {
		t.Fatalf("the completion failed by %s gave back the first key's slot run %s holds, the run still queued by its first attempt", fail.name, id)
	}
}

// supersededAtReassert runs two attempts of one key. The first persists its
// run and stalls at the re-assertion before publishing, over ledger; the
// second, the next submission of the key, completes that run and publishes
// it; then the first attempt's re-assertion finds its slots lost. It returns
// the run as the second attempt wrote it and the first attempt's outcome.
func (a launchAttempts) supersededAtReassert(t *testing.T, key string, ledger func(rs store.RunStore) *lostAtReassertLedger) (*store.Run, *pendingSubmission) {
	t.Helper()
	id := runview.SubmissionRunID(cappedTeam, key)
	p := a.replica()
	l := ledger(p.store)
	p.store = l
	first := a.start(p, key)
	reachedWithin(t, l.reached, "the first attempt's re-assertion")
	_, persistedFirst := a.observe(t, id)
	if !runview.QueuedBySubmission(persistedFirst) {
		t.Fatalf("premise: the first attempt's run %+v is not queued by its own attempt", persistedFirst)
	}
	if sub, err := a.submit(a.ctx, a.replica(), key); err != nil || sub.AlreadySubmitted || sub.Status != store.RunStatusQueued {
		t.Fatalf("the second attempt: %+v, %v: want it completed and published", sub, err)
	}
	_, persistedSecond := a.observe(t, id)
	if persistedSecond.CASVersion != persistedFirst.CASVersion+1 || !persistedSecond.QueuedAt.After(*persistedFirst.QueuedAt) || !runview.QueuedBySubmission(persistedSecond) {
		t.Fatalf("premise: the second attempt left run %s at version %d, queued %v: want it completed at version %d, queued after %v",
			id, persistedSecond.CASVersion, persistedSecond.QueuedAt, persistedFirst.CASVersion+1, persistedFirst.QueuedAt)
	}
	if !a.holdsSlot(t) {
		t.Fatalf("premise: the second attempt's run %s holds no slot of the first key", id)
	}
	close(l.release)
	reachedWithin(t, first.done, "the first attempt's end")
	return persistedSecond, first
}

// requireSupersededParkLeavesTheSuccessor: the first attempt's re-assertion
// finds its slot lost and none free, and parks its run — a park fenced on
// that attempt's queued_at, which the second attempt replaced: the run stays
// queued as the second attempt wrote it, holding its slot.
func (a launchAttempts) requireSupersededParkLeavesTheSuccessor(t *testing.T) {
	t.Helper()
	const key = "parked-superseded"
	second, first := a.supersededAtReassert(t, key, func(rs store.RunStore) *lostAtReassertLedger {
		return newLostAtReassertLedger(rs, cappedFP)
	})
	if first.err == nil {
		t.Fatalf("the superseded first attempt, whose slot was lost and its park refused, returned %+v and no error", first.sub)
	}
	_, after := a.observe(t, second.ID)
	requireSameAttempt(t, after, second, "after the superseded attempt's park")
	if !a.holdsSlot(t) {
		t.Fatalf("the superseded attempt's park gave back the slot run %s holds for the attempt that superseded it", second.ID)
	}
}

// requireSupersededReassertKeepsTheSuccessorsSlot: two capped keys. The
// first attempt's re-assertion finds both lost: the first key is reserved
// again — in place, over the entry the second attempt's admission wrote for
// the run — and the later one refused. The first attempt parks nothing (its
// park is fenced on its marker), and the run the second attempt published
// keeps the first key's slot: the re-assertion gives back what it holds only
// once its park landed.
func (a launchAttempts) requireSupersededReassertKeepsTheSuccessorsSlot(t *testing.T) {
	t.Helper()
	a.seedLaterKey(t)
	const key = "reasserted-superseded"
	second, first := a.supersededAtReassert(t, key, func(rs store.RunStore) *lostAtReassertLedger {
		return newLostAtReassertLedger(rs, cappedFPLater)
	})
	if !second.StampsCapacity(cappedFPLater) {
		t.Fatalf("premise: the second attempt stamps %v, want the later capped key", second.CredFingerprints)
	}
	if first.err == nil {
		t.Fatalf("the superseded first attempt, whose later slot was refused and its park refused, returned %+v and no error", first.sub)
	}
	_, after := a.observe(t, second.ID)
	requireSameAttempt(t, after, second, "after the superseded attempt's re-assertion")
	if !a.holdsSlot(t) {
		t.Fatalf("the superseded attempt's re-assertion gave back the first key's slot run %s holds for the attempt that superseded it", second.ID)
	}
}

// requireReassertParkGivesBackTheOtherSlots: two capped keys, no other
// attempt. The launch's re-assertion finds both lost: the first key is
// reserved again, the later one refused, and the launch parks its own run.
// Parked, the run spends no slot: the first key's entry goes back, counted
// on the ledger without a reconcile, which would hide an entry kept.
func (a launchAttempts) requireReassertParkGivesBackTheOtherSlots(t *testing.T) {
	t.Helper()
	a.seedLaterKey(t)
	const key = "reasserted-parked"
	id := runview.SubmissionRunID(cappedTeam, key)
	p := a.replica()
	l := newLostAtReassertLedger(p.store, cappedFPLater)
	close(l.release)
	p.store = l
	sub, err := a.submit(a.ctx, p, key)
	if err != nil || sub.Status != store.RunStatusFailedResumable || sub.FailureCode != store.FailureCredSlotWait {
		t.Fatalf("the launch whose later slot was lost and refused: %+v, %v: want it parked on %s", sub, err, store.FailureCredSlotWait)
	}
	_, r := a.observe(t, id)
	if r.Status != store.RunStatusFailedResumable || r.FailureCode != store.FailureCredSlotWait {
		t.Fatalf("run %s is %s/%s, want parked on %s", id, r.Status, r.FailureCode, store.FailureCredSlotWait)
	}
	if a.holdsSlot(t) {
		t.Fatalf("run %s, parked by its re-assertion, still holds the first key's slot it was granted again", id)
	}
}

func TestReassertParkGivesBackTheOtherSlots(t *testing.T) {
	filesystemLaunchAttempts(t, 1).requireReassertParkGivesBackTheOtherSlots(t)
}

func TestMongoReassertParkGivesBackTheOtherSlots(t *testing.T) {
	mongoLaunchAttempts(t, 1).requireReassertParkGivesBackTheOtherSlots(t)
}

func TestCompletionFailedOnALaterKeyKeepsTheRunsSlot(t *testing.T) {
	for _, fail := range laterKeyFailures {
		t.Run(fail.name, func(t *testing.T) {
			filesystemLaunchAttempts(t, 1).requireCompletionFailedOnALaterKeyKeepsTheRunsSlot(t, fail)
		})
	}
}

func TestMongoCompletionFailedOnALaterKeyKeepsTheRunsSlot(t *testing.T) {
	for _, fail := range laterKeyFailures {
		t.Run(fail.name, func(t *testing.T) {
			mongoLaunchAttempts(t, 1).requireCompletionFailedOnALaterKeyKeepsTheRunsSlot(t, fail)
		})
	}
}

func TestSupersededLaunchAttemptParkLeavesItsSuccessorsRun(t *testing.T) {
	filesystemLaunchAttempts(t, 1).requireSupersededParkLeavesTheSuccessor(t)
}

func TestMongoSupersededLaunchAttemptParkLeavesItsSuccessorsRun(t *testing.T) {
	mongoLaunchAttempts(t, 1).requireSupersededParkLeavesTheSuccessor(t)
}

func TestSupersededLaunchAttemptReassertKeepsItsSuccessorsSlot(t *testing.T) {
	filesystemLaunchAttempts(t, 1).requireSupersededReassertKeepsTheSuccessorsSlot(t)
}

func TestMongoSupersededLaunchAttemptReassertKeepsItsSuccessorsSlot(t *testing.T) {
	mongoLaunchAttempts(t, 1).requireSupersededReassertKeepsTheSuccessorsSlot(t)
}
