package exactbirths_test

import (
	"context"
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/iterion-cloud/iterion/pkg/migrate/preflight"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// mongoRunRaw is a runs document as stored: its id, its status, the legacy
// format header and its updated_at, then extra, in order, a repeated key
// included.
func mongoRunRaw(t *testing.T, status store.RunStatus, extra ...bson.E) bson.Raw {
	t.Helper()
	doc := append(bson.D{{Key: "_id", Value: "r1"}, {Key: "status", Value: string(status)}, {Key: "format_version", Value: int32(1)}, {Key: "updated_at", Value: at}}, extra...)
	raw, err := bson.Marshal(doc)
	if err != nil {
		t.Fatalf("marshal %v: %v", doc, err)
	}
	return raw
}

// The census reads a Mongo run document whole, as LoadRun does: a deletion
// mark of null or undefined is no mark, a key in another ASCII case names
// the same field, the last entry of a repeated key wins, and a header key in
// another case refuses the document. pkg/store/mongo holds LoadRun to the
// same shapes on a replica set (TestExactBirthsCensusJudgesARunDocumentAsLoadRunDoes).
func TestTheCensusReadsAMongoRunDocumentAsLoadRunDoes(t *testing.T) {
	for _, c := range []struct {
		name       string
		raw        bson.Raw
		status     store.RunStatus
		tombstoned bool
	}{
		{"no deletion mark", mongoRunRaw(t, store.RunStatusRunning), store.RunStatusRunning, false},
		{"a deletion date", mongoRunRaw(t, store.RunStatusRunning, bson.E{Key: "deleted_at", Value: at}), store.RunStatusRunning, true},
		{"a null deletion mark", mongoRunRaw(t, store.RunStatusRunning, bson.E{Key: "deleted_at", Value: nil}), store.RunStatusRunning, false},
		{"an undefined deletion mark", mongoRunRaw(t, store.RunStatusFailedResumable, bson.E{Key: "deleted_at", Value: bson.Undefined{}}), store.RunStatusFailedResumable, false},
		{"a repeated deletion mark, null last", mongoRunRaw(t, store.RunStatusPausedWaitingHuman, bson.E{Key: "deleted_at", Value: at}, bson.E{Key: "deleted_at", Value: nil}), store.RunStatusPausedWaitingHuman, false},
		{"a repeated deletion mark, a date last", mongoRunRaw(t, store.RunStatusRunning, bson.E{Key: "deleted_at", Value: nil}, bson.E{Key: "deleted_at", Value: at}), store.RunStatusRunning, true},
		{"a deletion date in another case", mongoRunRaw(t, store.RunStatusRunning, bson.E{Key: "Deleted_At", Value: at}), store.RunStatusRunning, true},
		{"a status in another case", mongoRunRaw(t, store.RunStatusFinished, bson.E{Key: "Status", Value: string(store.RunStatusRunning)}), store.RunStatusRunning, false},
		{"a repeated status, running last", mongoRunRaw(t, store.RunStatusFinished, bson.E{Key: "status", Value: string(store.RunStatusRunning)}), store.RunStatusRunning, false},
		{"a repeated status, finished last", mongoRunRaw(t, store.RunStatusRunning, bson.E{Key: "status", Value: string(store.RunStatusFinished)}), store.RunStatusFinished, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			d, err := preflight.MongoRunDocument(context.Background(), c.raw)
			if err != nil {
				t.Fatalf("MongoRunDocument: %v", err)
			}
			if d.ID != "r1" || d.Status != c.status || d.Tombstoned != c.tombstoned || !d.UpdatedAt.Equal(at) || d.Premature() {
				t.Fatalf("MongoRunDocument = %+v, want run r1 in status %s, tombstoned %v, updated at %s, legacy", d, c.status, c.tombstoned, at)
			}
		})
	}
	for _, c := range []struct {
		name string
		key  string
		val  any
	}{
		{"a format_version in another case", "Format_Version", int32(2)},
		{"a data_protocol in another case", "Data_Protocol", int32(1)},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := preflight.MongoRunDocument(context.Background(), mongoRunRaw(t, store.RunStatusFinished, bson.E{Key: c.key, Value: c.val}))
			if err == nil || !strings.Contains(err.Error(), "read its data header") || !strings.Contains(err.Error(), `"r1"`) {
				t.Fatalf("MongoRunDocument over a %s key: %v, want a refusal naming run r1 and its data header", c.key, err)
			}
		})
	}
}
