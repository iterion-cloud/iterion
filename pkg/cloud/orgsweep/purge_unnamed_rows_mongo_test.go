package orgsweep

import (
	"errors"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// TestPurgeOrg_Mongo_NamesTheRowsNoDeleteCanTake: rows of the team whose _id
// is not a string never break the purge's listing. A complete tombstone among
// them (the historical protocol's, recording no cleanup state) withholds
// nothing. A pending tombstone — an int64 or an ObjectID _id — which no delete
// can finish, withholds the pass, named, while every run the listing names is
// deleted with its objects; ForceSweep sweeps past it.
func TestPurgeOrg_Mongo_NamesTheRowsNoDeleteCanTake(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Millisecond)
	tombstone := func(team string, id any, state ...any) bson.D {
		doc := bson.D{{Key: "_id", Value: id}, {Key: "tenant_id", Value: team}, {Key: "workflow_name", Value: "wf"}, {Key: "status", Value: "deleted"}, {Key: "deleted_at", Value: now}}
		if len(state) == 1 {
			doc = append(doc, bson.E{Key: "value_cleanup_pending", Value: state[0]})
		}
		return doc
	}
	t.Run("complete", func(t *testing.T) {
		o := newOddRecordOrg(t)
		if _, err := o.runs.DB().Collection("runs").InsertMany(o.ctx, []any{tombstone(o.team, int64(41)), tombstone(o.team, bson.NewObjectID(), false)}); err != nil {
			t.Fatal(err)
		}
		if n, err := o.purger.PurgeOrg(o.ctx, "org-odd"); err != nil || !o.cascaded {
			t.Fatalf("PurgeOrg beside complete tombstones under non-string _ids = (%d, %v), cascaded %v; want the org swept", n, err, o.cascaded)
		}
	})
	t.Run("pending", func(t *testing.T) {
		o := newOddRecordOrg(t)
		tctx := store.WithTenant(o.ctx, o.team)
		if _, err := o.runs.CreateRun(tctx, "ok-finished", "wf", nil); err != nil {
			t.Fatal(err)
		}
		if err := o.runs.UpdateRunStatus(tctx, "ok-finished", store.RunStatusFinished, ""); err != nil {
			t.Fatal(err)
		}
		objectID := bson.NewObjectID()
		if _, err := o.runs.DB().Collection("runs").InsertMany(o.ctx, []any{tombstone(o.team, int64(42), true), tombstone(o.team, objectID, true)}); err != nil {
			t.Fatal(err)
		}

		n, err := o.purger.PurgeOrg(o.ctx, "org-odd")
		if err == nil || o.cascaded || !errors.Is(err, store.ErrRunMetadataUndecodable) {
			t.Fatalf("PurgeOrg beside pending tombstones under non-string _ids = (%d, %v), cascaded %v; want the pass withheld on them", n, err, o.cascaded)
		}
		for _, want := range []string{`_id {"$numberLong":"42"} (BSON 64-bit integer)`, `(BSON objectID)`, objectID.Hex(), "withheld"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("the withheld pass %q does not name %s", err, want)
			}
		}
		if n != 1 || o.blobs.dropCount("ok-finished") == 0 {
			t.Fatalf("the withheld pass deleted %d run(s) and %d object space(s) of ok-finished; want the listed run deleted with its objects", n, o.blobs.dropCount("ok-finished"))
		}
		if left, err := o.runs.DB().Collection("runs").CountDocuments(o.ctx, bson.M{"tenant_id": o.team, "_id": bson.M{"$in": bson.A{int64(42), objectID}}}); err != nil || left != 2 {
			t.Fatalf("the withheld pass left %d of the 2 unnamed rows (%v), want both", left, err)
		}

		o.purger.ForceSweep = map[string]bool{"org-odd": true}
		if _, err := o.purger.PurgeOrg(o.ctx, "org-odd"); err != nil || !o.cascaded {
			t.Fatalf("the forced PurgeOrg = %v, cascaded %v; want it to sweep past the unnamed rows", err, o.cascaded)
		}
		if left, err := o.runs.DB().Collection("runs").CountDocuments(o.ctx, bson.M{"tenant_id": o.team}); err != nil || left != 0 {
			t.Fatalf("the forced sweep left %d run row(s) of the team (%v), want none", left, err)
		}
	})
}
