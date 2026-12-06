package runner

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"

	"github.com/iterion-cloud/iterion/pkg/backend/credroute"
	"github.com/iterion-cloud/iterion/pkg/cloud/metrics"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// failingHolders is the fixture's store with a ledger that cannot say
// whether a credential is in use.
type failingHolders struct{ *parkingStore }

func (s *failingHolders) Unwrap() store.RunStore { return s.parkingStore }

func (s *failingHolders) HasCredSlotHolders(context.Context, string) (bool, error) {
	return false, errors.New("mongo: connection reset")
}

func unheldCounter(t *testing.T, f *guardFixture) float64 {
	t.Helper()
	var got float64
	for _, kind := range []string{metrics.CapacityKindKey, metrics.CapacityKindGateway} {
		got += counterValue(t, f.reg.CapacityReassertTotal.WithLabelValues(metrics.CapacityStageDelivery, metrics.CapacityUnheldOutOfTransit, kind))
	}
	return got
}

// A redelivery resumes a run in place while the ledger counts a holder on a
// subject the run's stamp names and its message holds no place for (ADR-167
// T4b, #3870): the key was capped after the admission, and someone is on
// it. The ledger keeps no cap, so the runner cannot reserve. The run is not
// resumed by this delivery. A failed_resumable run parks on CRED_SLOT_WAIT,
// from the transit the delivery begins, for the retry sweeper, whose resume
// is an admission's; an operator's pause, which no park takes, is left where
// it is. A run whose unheld subject the ledger counts nobody on proceeds as
// before, and so does a queued launch, whose admission decided. Red when
// such a run resumes, when one nobody is on is kept, or when the park is
// not the sweeper's.
func TestCapacityPickup_AnUnheldSubjectWithAHolderIsNotResumed(t *testing.T) {
	const capped = "fp-capped-after-the-admission"
	lapsed := time.Now().Add(-time.Second)
	for _, tc := range []struct {
		name string
		// empty: the admission reserved nothing; legacy: a message from
		// before the guard, which carries no capacity at all. Otherwise the
		// message holds capFP.
		empty, legacy bool
		// release drops the fixture's own reservation of capFP: the ledger
		// counts nobody there.
		release bool
		// holder reserves capped for another run; holderLeft releases it
		// again before the redelivery.
		holder, holderLeft bool
		paused, queued     bool
		stamp              []string
		// parkedOn is the subject the run parks on; leftPaused: the run
		// stays paused; "" and false: the delivery proceeds, and
		// unheld is what its counter reads.
		parkedOn   string
		leftPaused bool
		unheld     float64
	}{
		{name: "empty admission, a holder on the capped subject", empty: true, release: true, holder: true, stamp: []string{capFP, capped}, parkedOn: capped},
		{name: "the run is the holder its own message lost", empty: true, stamp: []string{capFP}, parkedOn: capFP},
		{name: "partial holds, a holder on the extra subject", holder: true, stamp: []string{capFP, capped}, parkedOn: capped},
		{name: "a legacy message", legacy: true, stamp: []string{capFP, capped}, parkedOn: capFP},
		{name: "an operator's pause", empty: true, paused: true, stamp: []string{capFP, capped}, leftPaused: true},
		{name: "nobody on the stamp", empty: true, release: true, stamp: []string{capFP, capped}, unheld: 2},
		{name: "the holder left before the redelivery", empty: true, release: true, holder: true, holderLeft: true, stamp: []string{capFP, capped}, unheld: 2},
		{name: "a queued launch", empty: true, queued: true, holder: true, stamp: []string{capFP, capped}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newGuardFixture(t, "cap-unheld-held", store.FailureInterrupted, "")
			ctx := idCtx()
			ledger := store.AsCredSlotStore(f.fs)
			if tc.release {
				if err := ledger.ReleaseCredSlot(ctx, capFP, f.msg.RunID, f.token); err != nil {
					t.Fatalf("release the fixture's place: %v", err)
				}
			}
			if tc.holder {
				adm, err := ledger.ReserveCredSlot(ctx, capped, "another-run", 1)
				if err != nil || !adm.Granted {
					t.Fatalf("another run takes the capped key: %+v %v", adm, err)
				}
				if tc.holderLeft {
					if err := ledger.ReleaseCredSlot(ctx, capped, "another-run", adm.At); err != nil {
						t.Fatalf("the other run leaves: %v", err)
					}
				}
			}
			if err := f.fs.SetRunCredStamp(ctx, f.msg.RunID, store.RunCredStamp{Fingerprints: tc.stamp, CapacityStamped: true}); err != nil {
				t.Fatalf("SetRunCredStamp: %v", err)
			}
			if _, err := f.fs.UpdateRunOutcome(ctx, f.msg.RunID, store.RunStatusFailedResumable, "",
				store.RunOutcomeMeta{Continuation: store.ContinuationRedeliveryPending, ContinuationUntil: lapsed},
				[]store.RunStatus{store.RunStatusFailedResumable}); err != nil {
				t.Fatalf("park the run: %v", err)
			}
			if tc.paused || tc.queued {
				run := f.load(t)
				run.Status, run.ContinuationState, run.ContinuationUntil = store.RunStatusQueued, "", nil
				if tc.paused {
					run.Status = store.RunStatusPausedOperator
				}
				if err := f.fs.SaveRun(ctx, run); err != nil {
					t.Fatalf("move the run to %s: %v", run.Status, err)
				}
			}
			switch {
			case tc.legacy:
				f.msg.Capacity = nil
			case tc.empty:
				f.msg.Capacity = &queue.CapacityAdmission{}
			}
			pre := f.load(t)
			_, out, proceed := f.r.capacityAtPickup(context.Background(), f.msg, pre, 2, iterlog.Nop())
			run := f.load(t)
			parks := f.park.recordedParks()
			if tc.leftPaused {
				if proceed || out.action != actionAck || out.op != "ack-capacity-subject-unheld-paused_operator" {
					t.Fatalf("pickup: proceed %v, %+v; want the delivery acked without executing", proceed, out)
				}
				if run.Status != store.RunStatusPausedOperator || len(parks) != 0 {
					t.Fatalf("run %s, parks %+v; want the operator's pause kept and nothing written", run.Status, parks)
				}
				if got := counterValue(t, f.reg.CapacityReassertTotal.WithLabelValues(metrics.CapacityStageDelivery, metrics.CapacityMissing, metrics.CapacityKindKey)); got != 1 {
					t.Fatalf("missing at delivery %v, want 1: the subject the run was not resumed on", got)
				}
				if got := unheldCounter(t, f); got != 0 {
					t.Fatalf("unheld_out_of_transit %v, want 0: nothing resumed unguarded", got)
				}
				return
			}
			if tc.parkedOn == "" {
				if !proceed {
					t.Fatalf("pickup: %+v, want the delivery to proceed", out)
				}
				if len(parks) != 0 {
					t.Fatalf("parks %+v, want none", parks)
				}
				if got := unheldCounter(t, f); got != tc.unheld {
					t.Fatalf("unheld_out_of_transit %v, want %v", got, tc.unheld)
				}
				return
			}
			if proceed || out.action != actionAck || out.op != "ack-capacity-place-lost" || out.finalStatus != "capacity_parked" {
				t.Fatalf("pickup: proceed %v, %+v; want the run parked and the delivery acked, NOT resumed", proceed, out)
			}
			if run.Status != store.RunStatusFailedResumable || run.FailureCode != store.FailureCredSlotWait || run.ContinuationState != store.ContinuationRetryArmed {
				t.Fatalf("run %s/%s continuation %q, want parked CRED_SLOT_WAIT retry_armed for the retry sweeper", run.Status, run.FailureCode, run.ContinuationState)
			}
			if len(parks) != 1 || parks[0].From != store.RunStatusFailedResumable || parks[0].TransitUntil.IsZero() {
				t.Fatalf("parks %+v, want one park from the delivery's transit", parks)
			}
			// The subject is a credential fingerprint: the run's error, which
			// every member of the team reads, never names it; the timeline
			// carries it under the key the read side shows its administrators.
			if strings.Contains(parks[0].Error, tc.parkedOn) || strings.Contains(run.Error, tc.parkedOn) {
				t.Fatalf("the park's error names the credential %s: %q", tc.parkedOn, parks[0].Error)
			}
			events, err := f.fs.LoadEvents(ctx, f.msg.RunID)
			if err != nil {
				t.Fatal(err)
			}
			named := false
			for _, ev := range events {
				if ev.Type == store.EventRunRetryScheduled {
					named = named || ev.Data[credroute.EventKeyFingerprint] == tc.parkedOn
					if _, ok := ev.Data["subject"]; ok {
						t.Fatalf("run_retry_scheduled names the credential under a key every reader sees: %v", ev.Data)
					}
				}
			}
			if !named {
				t.Fatalf("no run_retry_scheduled names %s under %s: %+v", tc.parkedOn, credroute.EventKeyFingerprint, events)
			}
			if got := counterValue(t, f.reg.CapacityReassertTotal.WithLabelValues(metrics.CapacityStageDelivery, metrics.CapacityMissing, metrics.CapacityKindKey)); got != 1 {
				t.Fatalf("missing at delivery %v, want 1 on %s", got, tc.parkedOn)
			}
			if got := unheldCounter(t, f); got != 0 {
				t.Fatalf("unheld_out_of_transit %v, want 0: the residual road did not proceed", got)
			}
		})
	}
}

// The ledger that cannot say whether a credential is in use is a ledger the
// delivery does not resume past: it is re-offered while the queue still
// redelivers, and on its last delivery the run is left failed_resumable,
// its continuation final, for an operator — never resumed unproven. Red
// when the read's failure reads as "nobody on the subject".
func TestCapacityPickup_AnUnheldSubjectTheLedgerCannotAnswerIsNotResumed(t *testing.T) {
	lapsed := time.Now().Add(-time.Second)
	for _, tc := range []struct {
		name      string
		delivered int
		last      bool
	}{
		{"re-offered while the queue redelivers", 2, false},
		{"left for an operator on the last delivery", 8, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newGuardFixture(t, "cap-unheld-unreadable", store.FailureInterrupted, "")
			ctx := idCtx()
			if err := f.fs.SetRunCredStamp(ctx, f.msg.RunID, store.RunCredStamp{Fingerprints: []string{"fp-never-capped"}, CapacityStamped: true}); err != nil {
				t.Fatalf("SetRunCredStamp: %v", err)
			}
			if _, err := f.fs.UpdateRunOutcome(ctx, f.msg.RunID, store.RunStatusFailedResumable, "",
				store.RunOutcomeMeta{Continuation: store.ContinuationRedeliveryPending, ContinuationUntil: lapsed},
				[]store.RunStatus{store.RunStatusFailedResumable}); err != nil {
				t.Fatalf("park the run: %v", err)
			}
			f.msg.Capacity = &queue.CapacityAdmission{}
			f.r.cfg.Store = &failingHolders{parkingStore: f.park}
			pre := f.load(t)
			_, out, proceed := f.r.capacityAtPickup(context.Background(), f.msg, pre, tc.delivered, iterlog.Nop())
			if proceed {
				t.Fatalf("pickup: %+v, want the delivery NOT to resume a run whose places the ledger could not answer for", out)
			}
			if len(f.park.recordedParks()) != 0 {
				t.Fatalf("parks %+v, want none: a store that cannot answer cannot park either", f.park.recordedParks())
			}
			run := f.load(t)
			if tc.last {
				if out.action != actionAck || run.ContinuationState != store.ContinuationFinal || run.Status != store.RunStatusFailedResumable {
					t.Fatalf("last delivery: %+v, run %s continuation %q; want it acked and the run left failed_resumable, final, for an operator", out, run.Status, run.ContinuationState)
				}
			} else {
				if out.action != actionNakDelayed || out.op != "nak-capacity-ledger-unavailable" || run.ContinuationState != store.ContinuationRedeliveryPending {
					t.Fatalf("delivery %d: %+v, run continuation %q; want it re-offered with the run as it was", tc.delivered, out, run.ContinuationState)
				}
			}
			if got := unheldCounter(t, f); got != 0 {
				t.Fatalf("unheld_out_of_transit %v, want 0: nothing resumed", got)
			}
		})
	}
}

// ledgerlessStore hides the run-admission ledger a store may host: nothing
// can be reserved on it, so nothing can be on a credential.
type ledgerlessStore struct{ store.RunStore }

// ledgerWithoutRead hosts the run-admission ledger behind a decorator that
// carries its admissions but not its occupancy: a store that can reserve and
// cannot say who holds a place.
type ledgerWithoutRead struct {
	store.RunStore
	store.CredSlotStore
}

// A ledger the store hosts but cannot answer is not read as "nobody on the
// subject": the delivery does not resume a run whose places it cannot
// tell. Red when a decorator that hides the ledger's occupancy turns the
// fail-closed road into a resume.
func TestCapacityPickup_ALedgerWithoutItsReadIsNotTrusted(t *testing.T) {
	f := newGuardFixture(t, "cap-unheld-noread", store.FailureInterrupted, "")
	ctx := idCtx()
	if err := f.fs.SetRunCredStamp(ctx, f.msg.RunID, store.RunCredStamp{Fingerprints: []string{"fp-any"}, CapacityStamped: true}); err != nil {
		t.Fatalf("SetRunCredStamp: %v", err)
	}
	if _, err := f.fs.UpdateRunOutcome(ctx, f.msg.RunID, store.RunStatusFailedResumable, "",
		store.RunOutcomeMeta{Continuation: store.ContinuationRedeliveryPending, ContinuationUntil: time.Now().Add(-time.Second)},
		[]store.RunStatus{store.RunStatusFailedResumable}); err != nil {
		t.Fatalf("park the run: %v", err)
	}
	f.msg.Capacity = &queue.CapacityAdmission{}
	f.r.cfg.Store = ledgerWithoutRead{RunStore: f.fs, CredSlotStore: store.AsCredSlotStore(f.fs)}
	pre := f.load(t)
	_, out, proceed := f.r.capacityAtPickup(context.Background(), f.msg, pre, 2, iterlog.Nop())
	if proceed || out.action != actionNakDelayed || out.op != "nak-capacity-ledger-unavailable" {
		t.Fatalf("pickup on a ledger without its read: proceed %v, %+v; want the delivery re-offered, NOT resumed", proceed, out)
	}
	if run := f.load(t); run.ContinuationState != store.ContinuationRedeliveryPending {
		t.Fatalf("run continuation %q, want it as it was", run.ContinuationState)
	}
}

// A store that hosts no ledger counts nobody on any subject: a redelivery
// resumes the run in place as before, and is counted. Red when the absence
// of a ledger reads as one that cannot answer.
func TestCapacityPickup_AnUnheldSubjectOnAStoreWithNoLedgerResumes(t *testing.T) {
	f := newGuardFixture(t, "cap-unheld-ledgerless", store.FailureInterrupted, "")
	ctx := idCtx()
	if err := f.fs.SetRunCredStamp(ctx, f.msg.RunID, store.RunCredStamp{Fingerprints: []string{"fp-any"}, CapacityStamped: true}); err != nil {
		t.Fatalf("SetRunCredStamp: %v", err)
	}
	if _, err := f.fs.UpdateRunOutcome(ctx, f.msg.RunID, store.RunStatusFailedResumable, "",
		store.RunOutcomeMeta{Continuation: store.ContinuationRedeliveryPending, ContinuationUntil: time.Now().Add(-time.Second)},
		[]store.RunStatus{store.RunStatusFailedResumable}); err != nil {
		t.Fatalf("park the run: %v", err)
	}
	f.msg.Capacity = &queue.CapacityAdmission{}
	f.r.cfg.Store = ledgerlessStore{RunStore: f.fs}
	pre := f.load(t)
	if _, out, proceed := f.r.capacityAtPickup(context.Background(), f.msg, pre, 2, iterlog.Nop()); !proceed {
		t.Fatalf("pickup on a store with no ledger: %+v, want the delivery to proceed", out)
	}
	if got := unheldCounter(t, f); got != 1 {
		t.Fatalf("unheld_out_of_transit %v, want 1", got)
	}
}
