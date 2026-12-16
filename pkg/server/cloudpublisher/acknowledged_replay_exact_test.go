//go:build iterion_exact

package cloudpublisher

import (
	"testing"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// The tests of this file hold the process-wide exact-births grant: none calls
// t.Parallel (storetest.GrantExactBirths).

// TestAnExactAcknowledgedReplayWritesNothing is the acknowledged path on a
// filesystem store whose birth policy is exact: the replay reads each run
// born Exact × Incarnation through the door (observeIncarnation) and answers
// from it, writing nothing.
func TestAnExactAcknowledgedReplayWritesNothing(t *testing.T) {
	f, s := exactCappedFixture(t, 1)
	p := exactPublisher(f, s)
	w := installReplayTripwire(t, p)
	root := f.spy.RunStore.(*store.FilesystemRunStore).Root()
	a := acknowledgedReplay{ctx: f.ctx, pub: p, runs: s, published: f.published, keyID: f.keyID, durable: func(t *testing.T) string {
		return filesystemDigest(t, root) + "\n" + retrySpyDigest(f.spy)
	}}
	claimed, parked := a.handOn(t)
	requireBornExact(t, claimed)
	requireBornExact(t, parked)
	a.requireReplaysWriteNothing(t, w, claimed, parked)
}

// TestMongoExactAcknowledgedReplayWritesNothing is the acknowledged path on a
// Mongo store whose birth policy is exact, the parked launch born parked by
// its one insert.
func TestMongoExactAcknowledgedReplayWritesNothing(t *testing.T) {
	f := newExactMongoFixture(t, 1)
	p := f.publisher()
	w := installReplayTripwire(t, p)
	a := acknowledgedReplay{ctx: f.ctx, pub: p, runs: f.rst, published: f.published, keyID: f.keyID, durable: func(t *testing.T) string {
		return mongoDigest(t, f.ctx, f.rst.DB())
	}}
	claimed, parked := a.handOn(t)
	requireBornExact(t, claimed)
	requireBornExact(t, parked)
	a.requireReplaysWriteNothing(t, w, claimed, parked)
}
