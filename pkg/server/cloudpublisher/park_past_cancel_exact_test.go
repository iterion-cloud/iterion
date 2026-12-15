//go:build iterion_exact

package cloudpublisher

import (
	"testing"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// The tests of this file hold the process-wide exact-births grant: none calls
// t.Parallel (storetest.GrantExactBirths).

// TestAnExactParkKeepsItsRetryPastACancelledRequest is
// TestALegacyParkKeepsItsRetryPastACancelledRequest on a filesystem store
// whose birth policy is exact, which hosts no capacity park: the launch is
// born queued, and its park is the granular writers' (the status write, the
// retry's arming) after the birth. The request cancelled past the birth
// refuses nothing the park needs: the run stays parked, born Exact ×
// Incarnation, with its retry armed.
func TestAnExactParkKeepsItsRetryPastACancelledRequest(t *testing.T) {
	f, s := exactCappedFixture(t, 1)
	w := parkedLaunchWake{ctx: f.ctx, runs: s, published: f.published, keyID: f.keyID}
	sub, err := w.parkPastCancel(t, exactPublisher(f, s))
	requireBornExact(t, w.requireParkedPastCancel(t, sub, err))
	if armed, ok := f.spy.armedFor("parked"); !ok || armed.reason != store.RetryReasonCredSlot {
		t.Fatalf("run parked has its retry armed %+v (%v), want the credential-slot retry", armed, ok)
	}
}

// TestAnExactParkKeepsItsRetryPastACancelledRequestMongo is
// TestAnExactParkKeepsItsRetryPastACancelledRequest on Mongo: the park and its
// retry are the birth's own insert, and the request cancelled past it refuses
// nothing the park needs.
func TestAnExactParkKeepsItsRetryPastACancelledRequestMongo(t *testing.T) {
	w, p := exactMongoWake(t)
	sub, err := w.parkPastCancel(t, p)
	r := w.requireParkedPastCancel(t, sub, err)
	requireBornExact(t, r)
	requireRetryArmed(t, r)
}
