//go:build iterion_exact

package cloudpublisher

import (
	"testing"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// The tests of this file hold the process-wide exact-births grant: none calls
// t.Parallel (storetest.GrantExactBirths).

// The launch attempt rollback of launch_attempt_rollback_test.go on stores
// whose birth policy is exact: each run is born Exact × Incarnation, its
// completion written over that incarnation (launchBirth.complete), and the
// store mints each attempt's marker at its own clock.

func exactFilesystemLaunchAttempts(t *testing.T, max int) launchAttempts {
	t.Helper()
	f, s := exactCappedFixture(t, max)
	return launchAttempts{ctx: f.ctx, runs: s, keyID: f.keyID, replica: func() *Publisher { return exactPublisher(f, s) }, seedLaterKey: f.seedLaterCappedKey}
}

func exactMongoLaunchAttempts(t *testing.T, max int) launchAttempts {
	t.Helper()
	f := newExactMongoFixture(t, max)
	return launchAttempts{ctx: f.ctx, runs: f.rst, keyID: f.keyID, replica: f.publisher, seedLaterKey: f.seedLaterCappedKey}
}

// bornExactThenPast checks the first attempt's run is born Exact ×
// Incarnation, then waits out its marker's millisecond, so the completion's
// marker is the store's clock rather than its floor (store.LaunchCompletionOf
// mints the next marker after the first attempt's).
func bornExactThenPast(t *testing.T, first *store.Run) {
	t.Helper()
	requireBornExact(t, first)
	pastInstant(t, *first.QueuedAt)
}

func TestExactSupersededLaunchAttemptRollbackLeavesItsSuccessorsRun(t *testing.T) {
	rollbackOrders(t, func(t *testing.T, rollbackFirst bool) {
		exactFilesystemLaunchAttempts(t, 1).requireSupersededRollbackLeavesTheSuccessor(t, rollbackFirst, bornExactThenPast)
	})
}

func TestMongoExactSupersededLaunchAttemptRollbackLeavesItsSuccessorsRun(t *testing.T) {
	rollbackOrders(t, func(t *testing.T, rollbackFirst bool) {
		exactMongoLaunchAttempts(t, 1).requireSupersededRollbackLeavesTheSuccessor(t, rollbackFirst, bornExactThenPast)
	})
}

func TestExactFailedCompletionKeepsTheSlotsOfTheRunItCompletes(t *testing.T) {
	for _, fail := range completionFailures {
		t.Run(fail.name, func(t *testing.T) {
			exactFilesystemLaunchAttempts(t, 1).requireRedeliveryAfterFailure(t, fail)
		})
	}
}

func TestMongoExactFailedCompletionKeepsTheSlotsOfTheRunItCompletes(t *testing.T) {
	for _, fail := range completionFailures {
		t.Run(fail.name, func(t *testing.T) {
			exactMongoLaunchAttempts(t, 1).requireRedeliveryAfterFailure(t, fail)
		})
	}
}

func TestExactKeptCompletionSlotGoesBackOnceItsRunStopsSpending(t *testing.T) {
	exactFilesystemLaunchAttempts(t, 1).requireKeptSlotGoesBackOnceTheRunStopsSpending(t)
}

func TestMongoExactKeptCompletionSlotGoesBackOnceItsRunStopsSpending(t *testing.T) {
	exactMongoLaunchAttempts(t, 1).requireKeptSlotGoesBackOnceTheRunStopsSpending(t)
}

// TestExactFailedLaunchBirthIsEndedAndGivesItsSlotBack: the marker an Exact
// birth holds is the store's clock as it read it, kept by each store at its
// own precision, and the birth's rollback ends the run it persisted.
func TestExactFailedLaunchBirthIsEndedAndGivesItsSlotBack(t *testing.T) {
	for _, key := range []string{"keyed-birth", ""} {
		t.Run("key="+key, func(t *testing.T) { exactFilesystemLaunchAttempts(t, 1).requireFailedBirthIsEnded(t, key) })
	}
}

func TestMongoExactFailedLaunchBirthIsEndedAndGivesItsSlotBack(t *testing.T) {
	for _, key := range []string{"keyed-birth", ""} {
		t.Run("key="+key, func(t *testing.T) { exactMongoLaunchAttempts(t, 1).requireFailedBirthIsEnded(t, key) })
	}
}

// TestExactKeyedCompletionQueuesAfterTheAttemptItCompletes: an Exact
// completion's marker is the store's own mint (store.LaunchCompletionOf),
// the marker that retires the first attempt as a legacy one's is: two
// milliseconds past it, here a second ahead of this replica's clock.
func TestExactKeyedCompletionQueuesAfterTheAttemptItCompletes(t *testing.T) {
	exactFilesystemLaunchAttempts(t, 1).requireCompletionQueuesAfterTheAttemptItCompletes(t)
}

func TestMongoExactKeyedCompletionQueuesAfterTheAttemptItCompletes(t *testing.T) {
	exactMongoLaunchAttempts(t, 1).requireCompletionQueuesAfterTheAttemptItCompletes(t)
}

func TestExactCompletionFailedOnALaterKeyKeepsTheRunsSlot(t *testing.T) {
	for _, fail := range laterKeyFailures {
		t.Run(fail.name, func(t *testing.T) {
			exactFilesystemLaunchAttempts(t, 1).requireCompletionFailedOnALaterKeyKeepsTheRunsSlot(t, fail)
		})
	}
}

func TestMongoExactCompletionFailedOnALaterKeyKeepsTheRunsSlot(t *testing.T) {
	for _, fail := range laterKeyFailures {
		t.Run(fail.name, func(t *testing.T) {
			exactMongoLaunchAttempts(t, 1).requireCompletionFailedOnALaterKeyKeepsTheRunsSlot(t, fail)
		})
	}
}

// TestExactSupersededLaunchAttemptParkLeavesItsSuccessorsRun: the park of an
// Exact birth on the filesystem store (no capacity park) is fenced on the
// marker the store minted below the millisecond, which the completion's
// replaced.
func TestExactSupersededLaunchAttemptParkLeavesItsSuccessorsRun(t *testing.T) {
	exactFilesystemLaunchAttempts(t, 1).requireSupersededParkLeavesTheSuccessor(t)
}

func TestMongoExactSupersededLaunchAttemptParkLeavesItsSuccessorsRun(t *testing.T) {
	exactMongoLaunchAttempts(t, 1).requireSupersededParkLeavesTheSuccessor(t)
}

func TestExactSupersededLaunchAttemptReassertKeepsItsSuccessorsSlot(t *testing.T) {
	exactFilesystemLaunchAttempts(t, 1).requireSupersededReassertKeepsTheSuccessorsSlot(t)
}

func TestMongoExactSupersededLaunchAttemptReassertKeepsItsSuccessorsSlot(t *testing.T) {
	exactMongoLaunchAttempts(t, 1).requireSupersededReassertKeepsTheSuccessorsSlot(t)
}

func TestExactReassertParkGivesBackTheOtherSlots(t *testing.T) {
	exactFilesystemLaunchAttempts(t, 1).requireReassertParkGivesBackTheOtherSlots(t)
}

func TestMongoExactReassertParkGivesBackTheOtherSlots(t *testing.T) {
	exactMongoLaunchAttempts(t, 1).requireReassertParkGivesBackTheOtherSlots(t)
}

func TestExactTwinBirthKeepsSlot(t *testing.T) {
	exactFilesystemLaunchAttempts(t, 1).requireTwinBirthKeepsSlot(t)
}

func TestMongoExactTwinBirthKeepsSlot(t *testing.T) {
	exactMongoLaunchAttempts(t, 1).requireTwinBirthKeepsSlot(t)
}

func TestExactBothBirthsRefused(t *testing.T) {
	exactFilesystemLaunchAttempts(t, 1).requireBothBirthsRefused(t)
}
func TestMongoExactBothBirthsRefused(t *testing.T) {
	exactMongoLaunchAttempts(t, 1).requireBothBirthsRefused(t)
}
