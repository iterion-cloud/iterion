package mongo

import (
	"context"
	"errors"
	"net/url"
	"os"
	"slices"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/iterion-cloud/iterion/pkg/internal/mongotest"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// commitFixture is a run with one queued message, a direct store handle and
// a faulty one whose client carries app, the name a failCommand failpoint
// selects so no other client of the shared replica set is affected.
func commitFixture(t *testing.T) (direct, faulty *Store, ctx context.Context, app string) {
	t.Helper()
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("isolated Mongo fixture required")
	}
	u, err := url.Parse(uri)
	if err != nil {
		t.Fatal(err)
	}
	app = "p12-commit-" + bsonNonce(t)
	q := u.Query()
	q.Set("appName", app)
	// The driver commits under a background context and retries an
	// unknown commit result until its 120 s transaction horizon, whatever
	// the call's deadline; a client timeout bounds the faulty writes.
	q.Set("timeoutMS", "3000")
	u.RawQuery = q.Encode()
	cfg := Config{URI: uri, Database: "d1_commit_" + bsonNonce(t), Blob: newInMemoryBlob()}
	direct, err = New(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	cfg.URI = u.String()
	faulty, err = New(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		c, cancel := mongotest.TeardownCtx()
		defer cancel()
		_ = direct.client.Database("admin").RunCommand(c, bson.D{{Key: "configureFailPoint", Value: "failCommand"}, {Key: "mode", Value: "off"}}).Err()
		_ = direct.db.Drop(c)
		_ = faulty.Close(c)
		_ = direct.Close(c)
	})
	ctx = store.WithTenant(t.Context(), "tenant-a")
	r, err := direct.CreateRunWithValueFormat(ctx, store.RunCreateSpec{ID: "run", Format: store.LegacyValueFormat, Status: store.RunStatusRunning})
	if err != nil {
		t.Fatal(err)
	}
	if ctx, err = store.BindRunValueFormat(ctx, r); err != nil {
		t.Fatal(err)
	}
	if err := direct.AppendQueuedMessage(ctx, "run", store.QueuedUserMessage{ID: "m1", Text: "answer", QueuedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	return direct, faulty, ctx, app
}

func failCommand(t *testing.T, s *Store, ctx context.Context, mode any, data bson.M) {
	t.Helper()
	cmd := bson.D{{Key: "configureFailPoint", Value: "failCommand"}, {Key: "mode", Value: mode}, {Key: "data", Value: data}}
	if err := s.client.Database("admin").RunCommand(ctx, cmd).Err(); err != nil {
		t.Fatalf("configure failCommand: %v", err)
	}
}

func rowStatus(t *testing.T, s *Store, ctx context.Context) store.QueuedMessageStatus {
	t.Helper()
	rows, err := s.ListQueuedMessages(ctx, "run")
	if err != nil || len(rows) != 1 {
		t.Fatalf("want the one row: %+v %v", rows, err)
	}
	return rows[0].Status
}

// A Mongo status write whose commit LANDED but reported a failure stays
// unmarked, so the drain re-reads the row and hands it on exactly once.
// failCommand with a writeConcernError runs commitTransaction, then answers
// the write concern error: the commit is applied, and the client cannot
// tell it from a failed one. The failpoint stays on, so the driver's commit
// retries all fail too, until the faulty client's timeoutMS (3 s).
//
// The error is a wtimeout (WriteConcernFailed, 64): the driver labels it an
// unknown commit result, as it does a lost majority, without taking the
// server for down. A "node is shutting down" code (91) would also mark the
// server unknown and fail the next operation's server selection, before
// any commit.
func TestMongoQueuedDeliveryLandedAtACommitThatFailed(t *testing.T) {
	direct, faulty, ctx, app := commitFixture(t)
	failCommand(t, direct, ctx, "alwaysOn", bson.M{"appName": app, "failCommands": bson.A{"commitTransaction"},
		"writeConcernError": bson.M{"code": 64, "codeName": "WriteConcernFailed", "errmsg": "injected after the commit applied", "errInfo": bson.M{"wtimeout": true}}})
	cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	err := faulty.UpdateQueuedMessageStatus(cctx, "run", "m1", store.QueuedMessageStatusDelivered, store.QueuedMessageStatusQueued)
	if err == nil || errors.Is(err, store.ErrQueuedWriteNotApplied) || !hasServerCode(err, 64) {
		t.Fatalf("a commit that may have landed must come back unmarked, carrying the injected write concern error, got %v", err)
	}
	if got := rowStatus(t, direct, ctx); got != store.QueuedMessageStatusDelivered {
		t.Fatalf("the commit did not land (row %s): the failpoint does not exercise a landed commit", got)
	}
	// The same failure inside a drain: the row is settled and returned
	// once. Only the delivery write goes through the failing client: its
	// reads (the load, the settle's re-read) run read transactions whose
	// commit the failpoint would fail as well.
	if err := direct.UpdateQueuedMessageStatus(ctx, "run", "m1", store.QueuedMessageStatusQueued); err != nil {
		t.Fatal(err)
	}
	dctx, dcancel := context.WithTimeout(ctx, 3*time.Second)
	defer dcancel()
	_, ids, err := store.DrainPendingMessagesForNode(dctx, &writesThrough{RunStore: direct, writer: faulty}, nil, "run", "")
	if err != nil || !slices.Equal(ids, []string{"m1"}) {
		t.Fatalf("drained %v err %v, want m1 handed on once", ids, err)
	}
}

// A Mongo status write that failed before its commit (the update inside the
// transaction refused, the transaction aborted) is marked not applied, and
// the row is unchanged.
func TestMongoQueuedDeliveryFailedBeforeTheCommitIsMarked(t *testing.T) {
	direct, faulty, ctx, app := commitFixture(t)
	failCommand(t, direct, ctx, bson.M{"times": 1}, bson.M{"appName": app, "failCommands": bson.A{"update"}, "errorCode": 2})
	err := faulty.UpdateQueuedMessageStatus(ctx, "run", "m1", store.QueuedMessageStatusDelivered, store.QueuedMessageStatusQueued)
	if !errors.Is(err, store.ErrQueuedWriteNotApplied) || !hasServerCode(err, 2) {
		t.Fatalf("a write that aborted before its commit on the injected update error must be marked not applied, got %v", err)
	}
	if got := rowStatus(t, direct, ctx); got != store.QueuedMessageStatusQueued {
		t.Fatalf("the aborted write changed the row: %s", got)
	}
}

// writesThrough reads through its RunStore and writes queued-message
// statuses through writer.
type writesThrough struct {
	store.RunStore
	writer store.RunStore
}

func (w *writesThrough) UpdateQueuedMessageStatus(ctx context.Context, runID, msgID string, status store.QueuedMessageStatus, from ...store.QueuedMessageStatus) error {
	return w.writer.UpdateQueuedMessageStatus(ctx, runID, msgID, status, from...)
}

// hasServerCode reports whether err carries a server error with code: the
// failpoint's own error, not a failure before any command ran (a server
// selection error carries none).
func hasServerCode(err error, code int) bool {
	var se mongo.ServerError
	return errors.As(err, &se) && se.HasErrorCode(code)
}
