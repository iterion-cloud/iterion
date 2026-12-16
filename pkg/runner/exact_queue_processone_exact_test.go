//go:build iterion_exact

package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/cloud/metrics"
	"github.com/iterion-cloud/iterion/pkg/dsl/ast"
	"github.com/iterion-cloud/iterion/pkg/dsl/parser/parsertest"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/queue"
	natsq "github.com/iterion-cloud/iterion/pkg/queue/nats"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

// queueExactProcessOneRun creates a queued Exact run of a one-step workflow
// and publishes its queue.ExactSchemaVersion message, which names the run's
// birth. It returns the store and the created run.
func queueExactProcessOneRun(t *testing.T, conn *natsq.Conn, name string) (*store.FilesystemRunStore, *store.Run) {
	t.Helper()
	t.Setenv("ITERION_SANDBOX_DEFAULT", "none")
	storetest.RequireIncarnation(t)
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	id := fmt.Sprintf("run-exact-processone-%s-%d", name, time.Now().UnixNano())
	created, err := store.CreateRunWithValueFormat(store.WithIdentity(context.Background(), "team-1", "u1"), st,
		store.RunCreateSpec{ID: id, WorkflowName: "main", Status: store.RunStatusQueued, Format: store.ExactValueFormat, DataProtocol: store.IncarnationRunData})
	if err != nil {
		t.Fatal(err)
	}
	pr := parsertest.Parse("main.bot", "vars:\n  n: int = 0\n\nworkflow main:\n  entry: done\n")
	body, err := ast.MarshalFile(pr.File)
	if err != nil {
		t.Fatal(err)
	}
	publishWire(t, conn, &queue.RunMessage{
		V: queue.ExactSchemaVersion, RunID: id, WorkflowName: "main", IRCompiled: body, TenantID: created.TenantID, OwnerID: created.OwnerID,
		PublishedAtRFC: time.Now().UTC().Add(time.Second).Format(time.RFC3339Nano),
		RunData:        &queue.RunDataHeader{Format: store.ExactValueFormat, Protocol: store.IncarnationRunData, BirthID: created.BirthID},
		Vars:           map[string]any{"n": json.Number("9007199254740993")},
	}, id)
	return st, created
}

// runOutcomes is the scrape of the runner's run_duration histogram: one
// count line per final status processOne observed.
func runOutcomes(t *testing.T, mreg *metrics.Registry) string {
	t.Helper()
	rec := httptest.NewRecorder()
	mreg.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	var lines []string
	for _, line := range strings.Split(rec.Body.String(), "\n") {
		if strings.HasPrefix(line, "iterion_run_duration_seconds_count{") {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n")
}

// TestProcessOne_anExactFirstDeliveryIsServed drives the first JetStream
// delivery of a queued Exact run's queue.ExactSchemaVersion message through
// processOne. Bound to the birth its message names, which the ID still
// holds, the delivery is served: the run finishes under that birth, and the
// message is not offered again.
func TestProcessOne_anExactFirstDeliveryIsServed(t *testing.T) {
	conn, _ := schemaRolloutConn(t, exactQueueNATSURI(t))
	st, created := queueExactProcessOneRun(t, conn, "first")
	cons, err := conn.NewConsumer(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	d := fetchOrNil(t, cons, 5*time.Second)
	if d == nil {
		t.Fatal("no delivery")
	}
	r := &Runner{cfg: Config{NATS: conn, Store: st, WorkDir: t.TempDir(), Logger: iterlog.Nop()}}
	r.processOne(context.Background(), d)
	_, run, err := store.ObserveRun(store.WithIdentity(context.Background(), created.TenantID, created.OwnerID), st, created.ID)
	if err != nil {
		t.Fatalf("observe the run after its delivery: %v", err)
	}
	if run.Status != store.RunStatusFinished || run.BirthID != created.BirthID {
		t.Fatalf("the first delivery of Exact birth %s left the run %s under birth %s, want it served: finished under its birth", created.BirthID, run.Status, run.BirthID)
	}
	if again := fetchOrNil(t, cons, 3*time.Second); again != nil {
		t.Fatalf("the served delivery was handed back (delivery %d)", again.NumDelivered())
	}
}

// TestProcessOne_anExactRedeliveryNeverServesASuccessor drives a real
// JetStream redelivery through processOne. The queue.ExactSchemaVersion
// message of a queued Exact run names the run's birth; its first delivery is
// handed back, as an attempt lost before its ack, and the ID is born again
// before the redelivery reaches processOne. Bound to the birth its message
// names before its pickup, the redelivery is dropped as incarnation_changed,
// the one final status processOne observes for it, and acknowledged: the
// successor is neither executed nor written, and the message is never
// offered again.
func TestProcessOne_anExactRedeliveryNeverServesASuccessor(t *testing.T) {
	conn, _ := schemaRolloutConn(t, exactQueueNATSURI(t))
	st, created := queueExactProcessOneRun(t, conn, "reborn")
	id := created.ID
	cons, err := conn.NewConsumer(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	d1 := fetchOrNil(t, cons, 5*time.Second)
	if d1 == nil {
		t.Fatal("no delivery")
	}
	if err := d1.Nak(); err != nil {
		t.Fatal(err)
	}
	successor := bornAgain(t, st, id)
	born := readRunJSON(t, st, id)
	d2 := fetchOrNil(t, cons, 5*time.Second)
	if d2 == nil || d2.NumDelivered() != 2 {
		t.Fatalf("redelivery = %v, want delivery 2 of the message", d2)
	}
	mreg := metrics.New()
	r := &Runner{cfg: Config{NATS: conn, Store: st, WorkDir: t.TempDir(), Logger: iterlog.Nop(), Metrics: mreg}}
	r.processOne(context.Background(), d2)
	if after := readRunJSON(t, st, id); !bytes.Equal(born, after) {
		t.Fatalf("the redelivery of birth %s acted on its successor %s:\nborn  %s\nafter %s", created.BirthID, successor, born, after)
	}
	if got, want := runOutcomes(t, mreg), `iterion_run_duration_seconds_count{status="incarnation_changed"} 1`; got != want {
		t.Fatalf("processOne observed the redelivery of birth %s as\n%s\nwant it dropped as incarnation_changed alone:\n%s", created.BirthID, got, want)
	}
	if again := fetchOrNil(t, cons, 3*time.Second); again != nil {
		t.Fatalf("the redelivery was handed back (delivery %d): a successor born under the ID drops it", again.NumDelivered())
	}
}
