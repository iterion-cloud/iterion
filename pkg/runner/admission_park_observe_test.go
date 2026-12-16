package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/queue"
	natsq "github.com/iterion-cloud/iterion/pkg/queue/nats"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// unreadableOnceStore is a filesystem store whose first LoadRun fails: the
// admission park's observation of its run (observeParkedRun).
type unreadableOnceStore struct {
	*store.FilesystemRunStore
	failed atomic.Bool
}

var errUnreadableOnce = errors.New("unreadableOnceStore: the first read fails")

func (s *unreadableOnceStore) LoadRun(ctx context.Context, id string) (*store.Run, error) {
	if s.failed.CompareAndSwap(false, true) {
		return nil, errUnreadableOnce
	}
	return s.FilesystemRunStore.LoadRun(ctx, id)
}

// TestTheAdmissionParkOfALegacyRunDependsOnNoRead is the admission park of a
// protocol-0 run whose observation fails (observeParkedRun): the park still
// flips it, unbound, so the run reads failed_resumable DLQ_PARKED and a
// replay of the parked copy stays refused.
func TestTheAdmissionParkOfALegacyRunDependsOnNoRead(t *testing.T) {
	uri := schemaRolloutNATSURI(t)
	conn, _ := schemaRolloutConn(t, uri)
	ctx := context.Background()
	runID := fmt.Sprintf("run-park-unread-%d", time.Now().UnixNano())
	const tenantID, ownerID = "tenant-park-unread", "owner-park-unread"
	publishedAt := time.Now().UTC()
	fs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	if err := fs.SaveRun(ctx, &store.Run{
		FormatVersion: store.RunFormatVersion,
		ID:            runID,
		WorkflowName:  "wf-park-unread",
		Status:        store.RunStatusQueued,
		CreatedAt:     publishedAt,
		UpdatedAt:     publishedAt,
		TenantID:      tenantID,
		OwnerID:       ownerID,
	}); err != nil {
		t.Fatalf("save queued run: %v", err)
	}
	st := &unreadableOnceStore{FilesystemRunStore: fs}
	payload, err := json.Marshal(&queue.RunMessage{
		V:              queue.SchemaVersion,
		RunnerEpoch:    1,
		RunID:          runID,
		WorkflowName:   "wf-park-unread",
		IRCompiled:     json.RawMessage(`{}`),
		TenantID:       tenantID,
		OwnerID:        ownerID,
		PublishedAtRFC: publishedAt.Format(time.RFC3339Nano),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.JetStream().Publish(ctx, natsq.SubjectRuns, payload, jetstream.WithMsgID(runID)); err != nil {
		t.Fatalf("publish: %v", err)
	}
	cons, err := conn.NewConsumer(ctx)
	if err != nil {
		t.Fatalf("consumer: %v", err)
	}
	r := &Runner{cfg: Config{
		NATS:               conn,
		Store:              st,
		Logger:             iterlog.Nop(),
		EpochMismatchDelay: schemaRolloutTestNakDelay,
	}}
	for want := 1; want <= 2; want++ {
		d, err := cons.Fetch(ctx, 5*time.Second)
		if err != nil {
			t.Fatalf("fetch delivery %d: %v", want, err)
		}
		if got := d.NumDelivered(); got != want {
			t.Fatalf("NumDelivered = %d, want %d", got, want)
		}
		if msg, ok := r.decodeOrTerm(d); ok || msg != nil {
			t.Fatalf("an epoch-0 runner admitted delivery %d of an epoch-1 message", want)
		}
	}
	if !st.failed.Load() {
		t.Fatal("fixture: the park never read the run, so its failed observation is untested")
	}
	run, err := fs.LoadRun(ctx, runID)
	if err != nil {
		t.Fatalf("load parked run: %v", err)
	}
	if run.Status != store.RunStatusFailedResumable || run.FailureCode != store.FailureDLQParked {
		t.Fatalf("the parked run reads %s (%s, %q), want %s %s: its flip depended on the observation", run.Status, run.FailureCode, run.Error, store.RunStatusFailedResumable, store.FailureDLQParked)
	}
}
