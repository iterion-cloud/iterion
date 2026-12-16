//go:build !iterion_exact

package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/iterion-cloud/iterion/pkg/cloud/metrics"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/queue"
	natsq "github.com/iterion-cloud/iterion/pkg/queue/nats"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// TestAReleaseRunnerParksAnExactMessage drives a well-formed
// queue.ExactSchemaVersion message, the wire a consumer built with the
// iterion_exact tag reads, through a release runner's real JetStream path.
// The release runner reads up to queue.SchemaVersion: the delivery is the
// typed schema refusal (queue.ErrSchemaVersion), never a decode. It is left
// to a runner that reads it with a delayed Nak, and its final delivery is
// parked verbatim on the DLQ, the run flipped to failed_resumable with the
// schema mismatch named: what the fence does to any version a build does not
// speak (docs/cloud-queue-schema-rollout.md).
func TestAReleaseRunnerParksAnExactMessage(t *testing.T) {
	uri := schemaRolloutNATSURI(t)
	conn, _ := schemaRolloutConn(t, uri)
	ctx := context.Background()
	runID := fmt.Sprintf("run-exact-wire-%d", time.Now().UnixNano())
	fs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := fs.SaveRun(ctx, &store.Run{FormatVersion: store.RunFormatVersion, ID: runID, WorkflowName: "wf", Status: store.RunStatusQueued,
		CreatedAt: now, UpdatedAt: now, TenantID: "team-1", OwnerID: "u1"}); err != nil {
		t.Fatal(err)
	}
	msg := &queue.RunMessage{
		V: queue.ExactSchemaVersion, RunID: runID, WorkflowName: "wf", IRCompiled: json.RawMessage(`{}`), TenantID: "team-1", OwnerID: "u1",
		PublishedAtRFC: now.Add(time.Second).Format(time.RFC3339Nano),
		RunData:        &queue.RunDataHeader{Format: store.ExactValueFormat, Protocol: store.IncarnationRunData, BirthID: "birth-a"},
		Vars:           map[string]any{"big": json.Number("9007199254740993")},
	}
	if err := msg.Validate(); !errors.Is(err, queue.ErrSchemaVersion) {
		t.Fatalf("fixture: a release build validates the v%d message as %v, want %v", queue.ExactSchemaVersion, err, queue.ErrSchemaVersion)
	}
	payload, err := queue.EncodeRunMessage(ctx, msg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.JetStream().Publish(ctx, natsq.SubjectRuns, payload, jetstream.WithMsgID(runID)); err != nil {
		t.Fatalf("publish: %v", err)
	}
	cons, err := conn.NewConsumer(ctx)
	if err != nil {
		t.Fatal(err)
	}
	mreg := metrics.New()
	r := &Runner{cfg: Config{NATS: conn, Store: fs, Logger: iterlog.Nop(), SchemaMismatchDelay: schemaRolloutTestNakDelay, Metrics: mreg}}

	d1, err := cons.Fetch(ctx, 5*time.Second)
	if err != nil {
		t.Fatalf("first fetch: %v", err)
	}
	if got, ok := r.decodeOrTerm(d1); ok || got != nil {
		t.Fatalf("a release runner decodes a v%d message (ok=%t): %+v", queue.ExactSchemaVersion, ok, got)
	}
	assertAdmissionRejectedCounter(t, mreg, "schema", 1)
	if _, err := cons.Fetch(ctx, 150*time.Millisecond); !errors.Is(err, natsq.ErrNoMessage) {
		t.Fatalf("the v%d delivery came back at once (fetch err = %v), want a delayed Nak", queue.ExactSchemaVersion, err)
	}
	d2, err := cons.Fetch(ctx, 5*time.Second)
	if err != nil {
		t.Fatalf("redelivery fetch: %v", err)
	}
	if got, ok := r.decodeOrTerm(d2); ok || got != nil {
		t.Fatalf("a release runner decodes the final v%d delivery (ok=%t): %+v", queue.ExactSchemaVersion, ok, got)
	}
	if _, err := cons.Fetch(ctx, 300*time.Millisecond); !errors.Is(err, natsq.ErrNoMessage) {
		t.Fatalf("the final v%d delivery is still queued (fetch err = %v), want it Termed after its park", queue.ExactSchemaVersion, err)
	}
	parked, _, err := conn.ListDLQ(ctx, 0, 10)
	if err != nil || len(parked) != 1 || parked[0].RunID != runID || !strings.Contains(parked[0].Reason, "schema version") {
		t.Fatalf("DLQ = %+v (%v), want the v%d message parked for its schema version", parked, err, queue.ExactSchemaVersion)
	}
	_, raw, err := conn.PeekDLQ(ctx, parked[0].Seq)
	if err != nil || string(raw) != string(payload) {
		t.Fatalf("the parked payload = %s (%v), want it verbatim: %s", raw, err, payload)
	}
	run, err := fs.LoadRun(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != store.RunStatusFailedResumable || !strings.Contains(run.Error, "schema version") || !strings.Contains(run.Error, fmt.Sprintf("v%d", queue.ExactSchemaVersion)) {
		t.Fatalf("run = %s %q, want failed_resumable naming the v%d schema mismatch", run.Status, run.Error, queue.ExactSchemaVersion)
	}
}
