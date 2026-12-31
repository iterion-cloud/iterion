package orgsweep

import (
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// TestPurgeOrg_Mongo_WithholdsATombstoneWhoseCleanupStateIsAnArray: a
// tombstone whose cleanup state is an array holding false and no true is a
// state no delete reads. The purge lists it, its decided delete refuses it
// named, and the pass is withheld, the row left in place, rather than swept
// from under the objects its cleanup may have left; ForceSweep sweeps past
// it.
func TestPurgeOrg_Mongo_WithholdsATombstoneWhoseCleanupStateIsAnArray(t *testing.T) {
	o := newOddRecordOrg(t)
	tctx := store.WithTenant(o.ctx, o.team)
	const id = "state-array"
	if _, err := o.runs.CreateRun(tctx, id, "wf", nil); err != nil {
		t.Fatal(err)
	}
	if err := o.runs.UpdateRunStatus(tctx, id, store.RunStatusFinished, ""); err != nil {
		t.Fatal(err)
	}
	if err := o.runs.DeleteRun(tctx, id); err != nil {
		t.Fatalf("fixture: delete %s: %v", id, err)
	}
	runs := o.runs.DB().Collection("runs")
	if res, err := runs.UpdateOne(o.ctx, bson.M{"_id": id, "tenant_id": o.team}, bson.M{"$set": bson.M{"value_cleanup_pending": bson.A{false}}}); err != nil || res.MatchedCount != 1 {
		t.Fatalf("fixture: set the cleanup state of %s to [false] = (%v, %v), want one record matched", id, res, err)
	}

	n, err := o.purger.PurgeOrg(o.ctx, "org-odd")
	if err == nil || o.cascaded {
		t.Fatalf("PurgeOrg beside a tombstone whose cleanup state is [false] = (%d, %v), cascaded %v; want the pass withheld on it", n, err, o.cascaded)
	}
	for _, want := range []string{"run " + id, "invalid cleanup state", "value_cleanup_pending is BSON array, not a boolean", "withheld"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("the withheld pass %q does not say %q", err, want)
		}
	}
	requireRunRows(t, o, runs, 1)

	o.purger.ForceSweep = map[string]bool{"org-odd": true}
	if _, err := o.purger.PurgeOrg(o.ctx, "org-odd"); err != nil || !o.cascaded {
		t.Fatalf("the forced PurgeOrg = %v, cascaded %v; want it to sweep past the tombstone", err, o.cascaded)
	}
	requireRunRows(t, o, runs, 0)
}

// requireRunRows states how many run rows of the team stand.
func requireRunRows(t *testing.T, o *oddRecordOrg, runs *mongo.Collection, want int64) {
	t.Helper()
	if left, err := runs.CountDocuments(o.ctx, bson.M{"tenant_id": o.team}); err != nil || left != want {
		t.Fatalf("%d run row(s) of the team stand (%v), want %d", left, err, want)
	}
}
