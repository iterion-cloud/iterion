package nats

import (
	"context"
	"strings"
	"testing"

	gonats "github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// countingJetStream counts the messages handed to the broker and accepts
// them.
type countingJetStream struct {
	jetstream.JetStream
	published int
}

func (j *countingJetStream) PublishMsg(context.Context, *gonats.Msg, ...jetstream.PublishOpt) (*jetstream.PubAck, error) {
	j.published++
	return &jetstream.PubAck{}, nil
}

// TestPublishRunEmitsNoVersionAboveSchemaVersion: the producer emits
// queue.SchemaVersion in every build. A well-formed ExactSchemaVersion
// message, one a consumer built with the iterion_exact tag reads, is refused
// at publication and never reaches the broker: its emission ships with the
// switch, not with the consumer's window.
func TestPublishRunEmitsNoVersionAboveSchemaVersion(t *testing.T) {
	js := &countingJetStream{}
	conn := &Conn{cfg: Config{RunnerEpoch: 1}, epochClaimed: true, nc: &gonats.Conn{}, js: js}
	msg := &queue.RunMessage{
		V: queue.ExactSchemaVersion, RunID: "run-exact", WorkflowName: "wf", IRCompiled: []byte(`{}`), TenantID: "team-1",
		RunData: &queue.RunDataHeader{Format: store.ExactValueFormat, Protocol: store.IncarnationRunData, BirthID: "birth-a"},
	}
	if _, err := conn.PublishRun(t.Context(), msg); err == nil || !strings.Contains(err.Error(), "above the emitted wire version") || js.published != 0 {
		t.Fatalf("PublishRun of a v%d message = %v with %d message(s) handed to the broker, want the emission ceiling's refusal and none", queue.ExactSchemaVersion, err, js.published)
	}
}
