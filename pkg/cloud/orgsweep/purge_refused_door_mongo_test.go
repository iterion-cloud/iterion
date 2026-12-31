package orgsweep

import (
	"errors"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// TestPurgeOrg_Mongo_FinishesAPendingTombstoneTheDoorCannotDecode: a pending
// tombstone whose schema version is stored as a string is refused by the read
// door (the metadata does not decode), not reported deleted; the purge's own
// decided delete, which reads no schema version, finishes it. The pass deletes
// its objects and sweeps, and the next pass is not withheld either.
func TestPurgeOrg_Mongo_FinishesAPendingTombstoneTheDoorCannotDecode(t *testing.T) {
	o := newOddRecordOrg(t)
	const id = "odd-pending-vstring"
	now := time.Now().UTC().Truncate(time.Millisecond)
	err := o.rawRun(t, id, bson.D{{Key: "v", Value: "1"}, {Key: "status", Value: "deleted"}, {Key: "deleted_at", Value: now}, {Key: "value_cleanup_pending", Value: true}})
	if !errors.Is(err, store.ErrRunMetadataUndecodable) {
		t.Fatalf("fixture: the store's load answers %v on the raw pending tombstone, want store.ErrRunMetadataUndecodable", err)
	}
	if err := o.doorVerdict(id); !errors.Is(err, store.ErrRunMetadataUndecodable) || errors.Is(err, store.ErrRunDeleted) {
		t.Fatalf("fixture: the read door answers %v on the raw pending tombstone, want its metadata refused, not reported deleted", err)
	}
	ids, err := o.runs.ListRunIDsForPurge(store.WithTenant(o.ctx, o.team))
	if err != nil || len(ids) != 1 || ids[0] != id {
		t.Fatalf("fixture: the purge listing = %v (%v), want the pending tombstone %s", ids, err, id)
	}

	// PurgeOrg counts the runs it deleted and the rows it swept.
	if n, err := o.purger.PurgeOrg(o.ctx, "org-odd"); err != nil || n < 1 || !o.cascaded {
		t.Fatalf("PurgeOrg = (%d, %v), cascaded %v; want the pending tombstone finished and the org swept", n, err, o.cascaded)
	}
	if o.blobs.dropCount(id) == 0 {
		t.Fatalf("the objects of the pending tombstone %s were not deleted", id)
	}
	o.cascaded = false
	if n, err := o.purger.PurgeOrg(o.ctx, "org-odd"); err != nil || !o.cascaded {
		t.Fatalf("the next PurgeOrg = (%d, %v), cascaded %v; want a pass with nothing left to withhold it", n, err, o.cascaded)
	}
}
