package mongo

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// TestDeleteMongoNamesATombstoneItCannotFinish: a pending tombstone the
// decided delete can never finish answers a refusal that says so, never the
// bare words of a race to retry. One that marks its deletion off the
// canonical deleted_at — under another spelling, or stored as a string —
// matches no cleanup claim: the refusal names the run and what the record
// holds, and stays store.ErrRunConflict for the callers that answer it as a
// conflict. One whose cleanup state is not a boolean names the run, the field
// and its BSON type, and is store.ErrRunMetadataUndecodable.
func TestDeleteMongoNamesATombstoneItCannotFinish(t *testing.T) {
	t.Run("deletion instant off the canonical key", func(t *testing.T) {
		for _, c := range []struct {
			name  string
			stage func(raw bson.Raw) bson.M
			holds string
		}{
			{"under another spelling", func(bson.Raw) bson.M { return bson.M{"$rename": bson.M{"deleted_at": "Deleted_At"}} }, "its deletion is marked under Deleted_At alone"},
			{"as a string", func(raw bson.Raw) bson.M {
				at, _ := raw.Lookup("deleted_at").TimeOK()
				return bson.M{"$set": bson.M{"deleted_at": at.UTC().Format(time.RFC3339Nano)}}
			}, "deleted_at is BSON string, not the date"},
		} {
			t.Run(c.name, func(t *testing.T) {
				const id = "off-canonical"
				s, ctx := valueFormatMongo(t, false)
				finishedMongoRun(t, s, ctx, id)
				stageStoppedMongoDeletion(ctx, t, s, id)
				raw, err := s.runs.FindOne(ctx, bson.M{"_id": id}).Raw()
				if err != nil {
					t.Fatal(err)
				}
				if _, err := s.runs.UpdateOne(ctx, bson.M{"_id": id}, c.stage(raw)); err != nil {
					t.Fatalf("fixture: %v", err)
				}
				requireDoorRefusesDeleted(t, ctx, s, id)
				for _, attempt := range []string{"the decided delete", "its retry"} {
					finished, err := s.DeleteDecidedRun(ctx, id)
					if finished || !errors.Is(err, store.ErrRunConflict) {
						t.Fatalf("%s of the tombstone %s = (%v, %v), want a refusal that is store.ErrRunConflict", attempt, c.name, finished, err)
					}
					for _, want := range []string{"delete run " + id, "does not hold its canonical deleted_at", c.holds, "permanent", "not a race to retry"} {
						if !strings.Contains(err.Error(), want) {
							t.Fatalf("%s of the tombstone %s says %q, want it to say %q", attempt, c.name, err, want)
						}
					}
				}
				requireCleanupState(t, s, ctx, id, true)
				requireNoCleanupClaim(t, s, ctx, id)
			})
		}
	})
	t.Run("cleanup state not a boolean", func(t *testing.T) {
		for _, c := range []struct {
			name  string
			state any
			bson  string
		}{{"string", "yes", "string"}, {"null", nil, "null"}, {"int32", int32(1), "32-bit integer"}} {
			t.Run(c.name, func(t *testing.T) {
				const id = "state-odd"
				s, ctx := valueFormatMongo(t, false)
				finishedMongoRun(t, s, ctx, id)
				stageStoppedMongoDeletion(ctx, t, s, id)
				if _, err := s.runs.UpdateOne(ctx, bson.M{"_id": id}, bson.M{"$set": bson.M{valueCleanupPendingField: c.state}}); err != nil {
					t.Fatal(err)
				}
				finished, err := s.DeleteDecidedRun(ctx, id)
				if finished || !errors.Is(err, store.ErrRunMetadataUndecodable) {
					t.Fatalf("the decided delete of a tombstone whose cleanup state is a %s = (%v, %v), want store.ErrRunMetadataUndecodable", c.name, finished, err)
				}
				want := "run " + id + ": invalid cleanup state: " + valueCleanupPendingField + " is BSON " + c.bson + ", not a boolean"
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("the decided delete of a tombstone whose cleanup state is a %s says %q, want %q", c.name, err, want)
				}
			})
		}
	})
}

// TestListRunIDsForPurge_MongoListsATombstoneWhoseCleanupStateIsNotABoolean:
// a stopped deletion whose cleanup state is not a boolean — a scalar of
// another BSON type, a document, or an array whatever its elements, an array
// holding false and no true included — is listed by the purge beside the live
// run, and the decided delete that follows refuses it, naming the field's
// BSON type, so the pass that meets it is withheld rather than the tombstone
// left out of the listing.
func TestListRunIDsForPurge_MongoListsATombstoneWhoseCleanupStateIsNotABoolean(t *testing.T) {
	for _, c := range []struct {
		name  string
		state any
		bson  string
	}{
		{"string", "yes", "string"},
		{"null", nil, "null"},
		{"int32 zero", int32(0), "32-bit integer"},
		{"document", bson.D{}, "embedded document"},
		{"empty array", bson.A{}, "array"},
		{"array of true", bson.A{true}, "array"},
		{"array of true and false", bson.A{true, false}, "array"},
		{"array of false", bson.A{false}, "array"},
		{"array of false and a string", bson.A{false, "x"}, "array"},
	} {
		t.Run(c.name, func(t *testing.T) {
			const id = "state-odd"
			s, ctx := valueFormatMongo(t, false)
			finishedMongoRun(t, s, ctx, "live")
			finishedMongoRun(t, s, ctx, id)
			stageStoppedMongoDeletion(ctx, t, s, id)
			if _, err := s.runs.UpdateOne(ctx, bson.M{"_id": id}, bson.M{"$set": bson.M{valueCleanupPendingField: c.state}}); err != nil {
				t.Fatal(err)
			}
			requireDoorRefusesDeleted(t, ctx, s, id)
			ids, err := s.ListRunIDsForPurge(ctx)
			slices.Sort(ids)
			if err != nil || !slices.Equal(ids, []string{"live", id}) {
				t.Fatalf("ListRunIDsForPurge beside a tombstone whose cleanup state is a %s = %v (%v), want [live %s]", c.name, ids, err, id)
			}
			finished, err := s.DeleteDecidedRun(ctx, id)
			if finished || !errors.Is(err, store.ErrRunMetadataUndecodable) {
				t.Fatalf("the decided delete of the listed tombstone whose cleanup state is a %s = (%v, %v), want store.ErrRunMetadataUndecodable", c.name, finished, err)
			}
			if want := valueCleanupPendingField + " is BSON " + c.bson + ", not a boolean"; !strings.Contains(err.Error(), want) {
				t.Fatalf("the decided delete of the listed tombstone whose cleanup state is a %s says %q, want %q", c.name, err, want)
			}
		})
	}
}
