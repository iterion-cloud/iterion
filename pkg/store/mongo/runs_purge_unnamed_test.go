package mongo

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// nonStringRunIDs are _id values of every BSON kind an import or a hand edit
// can leave in the runs collection where the store writes a string.
var nonStringRunIDs = map[string]func(n int) any{
	"int64":    func(n int) any { return int64(4200 + n) },
	"objectID": func(int) any { return bson.NewObjectID() },
}

// TestListRunIDsForPurge_MongoNamesTheRowsNoDeleteCanTake: rows of the tenant
// whose _id is not a string — an int64 or an ObjectID — never break the
// purge listing. A complete tombstone among them (its cleanup state false,
// or, recording none, one of the historical protocol) is skipped, as under a
// string _id. A pending tombstone, or one whose cleanup state no delete
// reads, which no delete can finish since a run is named by a string, is
// named — its _id and the _id's BSON type — in an UnnamedRunRowsError
// returned beside the listing, which is complete otherwise.
func TestListRunIDsForPurge_MongoNamesTheRowsNoDeleteCanTake(t *testing.T) {
	for kind, newID := range nonStringRunIDs {
		t.Run(kind, func(t *testing.T) {
			s, ctx := valueFormatMongo(t, false)
			tenant, _ := store.TenantFromContext(ctx)
			finishedMongoRun(t, s, ctx, "live")
			finishedMongoRun(t, s, ctx, "stopped")
			stageStoppedMongoDeletion(ctx, t, s, "stopped")
			deletedAt := time.Now().UTC().Add(-time.Hour).Truncate(time.Millisecond)
			tombstone := func(id any, state ...any) bson.D {
				doc := bson.D{{Key: "_id", Value: id}, {Key: "tenant_id", Value: tenant}, {Key: "workflow_name", Value: "wf"}, {Key: "status", Value: "deleted"}, {Key: "deleted_at", Value: deletedAt}}
				if len(state) == 1 {
					doc = append(doc, bson.E{Key: valueCleanupPendingField, Value: state[0]})
				}
				return doc
			}
			complete := []any{newID(1), newID(2)}
			if _, err := s.runs.InsertMany(ctx, []any{tombstone(complete[0], false), tombstone(complete[1])}); err != nil {
				t.Fatalf("seed the complete tombstones: %v", err)
			}
			ids, err := s.ListRunIDsForPurge(ctx)
			slices.Sort(ids)
			if err != nil || !slices.Equal(ids, []string{"live", "stopped"}) {
				t.Fatalf("ListRunIDsForPurge beside complete tombstones under %s _ids = %v (%v), want live and stopped, nothing else", kind, ids, err)
			}

			pending, unreadable := newID(3), newID(4)
			if _, err := s.runs.InsertMany(ctx, []any{tombstone(pending, true), tombstone(unreadable, "yes")}); err != nil {
				t.Fatalf("seed the unfinished tombstones: %v", err)
			}
			ids, err = s.ListRunIDsForPurge(ctx)
			slices.Sort(ids)
			if !slices.Equal(ids, []string{"live", "stopped"}) {
				t.Fatalf("ListRunIDsForPurge beside unfinished tombstones under %s _ids listed %v, want live and stopped", kind, ids)
			}
			var unnamed *UnnamedRunRowsError
			if !errors.As(err, &unnamed) || !errors.Is(err, store.ErrRunMetadataUndecodable) {
				t.Fatalf("ListRunIDsForPurge beside unfinished tombstones under %s _ids = %v, want an UnnamedRunRowsError (store.ErrRunMetadataUndecodable)", kind, err)
			}
			if len(unnamed.UnnamedRunRows()) != 2 {
				t.Fatalf("the refusal names %d row(s), want the pending and the unreadable tombstone: %v", len(unnamed.UnnamedRunRows()), err)
			}
			for _, id := range []any{pending, unreadable} {
				raw, merr := bson.Marshal(bson.D{{Key: "_id", Value: id}})
				if merr != nil {
					t.Fatal(merr)
				}
				v := bson.Raw(raw).Lookup("_id")
				if want := fmt.Sprintf("_id %s (BSON %s)", v.String(), v.Type); !strings.Contains(err.Error(), want) {
					t.Fatalf("the refusal %q does not name %s", err, want)
				}
			}
			for _, id := range complete {
				raw, merr := bson.Marshal(bson.D{{Key: "_id", Value: id}})
				if merr != nil {
					t.Fatal(merr)
				}
				if v := bson.Raw(raw).Lookup("_id"); strings.Contains(err.Error(), v.String()) {
					t.Fatalf("the refusal %q names the complete tombstone %s", err, v)
				}
			}
		})
	}
}
