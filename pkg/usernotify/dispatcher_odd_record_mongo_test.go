package usernotify

import (
	"crypto/rand"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/iterion-cloud/iterion/pkg/internal/mongotest"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/blob"
	mongostore "github.com/iterion-cloud/iterion/pkg/store/mongo"
	"github.com/iterion-cloud/iterion/pkg/trigger"
)

// unreadBlob is the blob client of a run store whose test reads no object:
// any call panics on the nil interface it embeds.
type unreadBlob struct{ blob.Client }

// TestDispatcherNotifiesTheOwnerOfAnOddRecord_Mongo: on the real Mongo run
// store, a finished run whose header is spelled oddly (a schema version stored
// as a double, a repeated deletion mark) is read by the dispatcher through
// the read door, which decodes it as the store's own load does: the
// notification of a bare event is addressed to the run's owner in its team,
// never dropped as a run the door cannot serve. Gated on
// ITERION_TEST_MONGO_URI.
func TestDispatcherNotifiesTheOwnerOfAnOddRecord_Mongo(t *testing.T) {
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("ITERION_TEST_MONGO_URI not set; skipping Mongo usernotify witness")
	}
	for _, c := range []struct {
		name   string
		header bson.D
	}{
		{"schema version stored as a double", bson.D{{Key: "v", Value: 1.0}}},
		{"deletion mark repeated", bson.D{{Key: "deleted_at", Value: nil}, {Key: "deleted_at", Value: nil}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx, cancel := mongotest.Ctx(t)
			t.Cleanup(cancel)
			nonce := make([]byte, 4)
			if _, err := rand.Read(nonce); err != nil {
				t.Fatal(err)
			}
			runs, err := mongostore.New(ctx, mongostore.Config{
				URI:                uri,
				Database:           "iterion_usernotify_odd_" + hex.EncodeToString(nonce),
				Blob:               unreadBlob{},
				RunFilesScratchDir: filepath.Join(t.TempDir(), "runfiles"),
			})
			if err != nil {
				t.Fatalf("mongostore.New: %v", err)
			}
			t.Cleanup(func() {
				teardown, teardownCancel := mongotest.TeardownCtx()
				defer teardownCancel()
				_ = runs.DB().Drop(teardown)
				_ = runs.Close(teardown)
			})
			doc := bson.D{
				{Key: "_id", Value: "odd-run"}, {Key: "tenant_id", Value: "team-odd"}, {Key: "owner_id", Value: "owner-odd"},
				{Key: "name", Value: "Odd release"}, {Key: "workflow_name", Value: "wf"}, {Key: "status", Value: "finished"},
				{Key: "birth_id", Value: "birth-odd-run"},
			}
			if _, err := runs.DB().Collection("runs").InsertOne(ctx, append(doc, c.header...)); err != nil {
				t.Fatalf("insert the raw run: %v", err)
			}
			if _, err := runs.LoadRun(store.WithTenant(ctx, "team-odd"), "odd-run"); err != nil {
				t.Fatalf("fixture: the store's load refuses the raw run: %v", err)
			}

			sink := &captureSink{name: "capture"}
			d := NewDispatcher(runs, nil, NewMemSentStore(), "https://iterion.example", nil, sink)
			ev := trigger.Event{ID: "run-outcome-odd-run", Kind: trigger.KindRunFinished, Subject: trigger.Subject{Type: "run", ID: "odd-run"}}
			if err := d.Handle(ctx, ev); err != nil {
				t.Fatalf("Handle: %v", err)
			}
			if len(sink.seen) != 1 {
				t.Fatalf("the sink was told %+v; want one notification of the odd run", sink.seen)
			}
			if n := sink.seen[0]; len(n.UserIDs) != 1 || n.UserIDs[0] != "owner-odd" || n.TenantID != "team-odd" {
				t.Fatalf("the notification = %+v; want it addressed to owner-odd in team-odd, read from the run", n)
			}
		})
	}
}
