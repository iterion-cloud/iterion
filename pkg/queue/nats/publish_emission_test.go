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

// exactEmissionMessage is a well-formed ExactSchemaVersion message, one a
// consumer built with the iterion_exact tag reads.
func exactEmissionMessage() *queue.RunMessage {
	return &queue.RunMessage{
		V: queue.ExactSchemaVersion, RunID: "run-exact", WorkflowName: "wf", IRCompiled: []byte(`{}`), TenantID: "team-1",
		RunData: &queue.RunDataHeader{Format: store.ExactValueFormat, Protocol: store.IncarnationRunData, BirthID: "birth-a"},
	}
}

// requireEmissionCeilingRefuses publishes msg through a connection whose
// broker counts what it receives, and fails unless PublishRun refuses it
// with the emission ceiling's error and hands the broker nothing.
func requireEmissionCeilingRefuses(t *testing.T, msg *queue.RunMessage) {
	t.Helper()
	js := &countingJetStream{}
	conn := &Conn{cfg: Config{RunnerEpoch: 1}, epochClaimed: true, nc: &gonats.Conn{}, js: js}
	if _, err := conn.PublishRun(t.Context(), msg); err == nil || !strings.Contains(err.Error(), "above the emitted wire version") || js.published != 0 {
		t.Fatalf("PublishRun of a v%d message = %v with %d message(s) handed to the broker, want the emission ceiling's refusal and none", msg.V, err, js.published)
	}
}

// TestPublishRunEmitsNoVersionAboveSchemaVersion: the producer emits
// queue.SchemaVersion in every build. A well-formed ExactSchemaVersion
// message is refused at publication, by the emission ceiling, and never
// reaches the broker: its emission ships with the switch, not with the
// consumer's window. In a build without the iterion_exact tag the message's
// own validation refuses v36 too; the tagged build, where it does not, runs
// TestTheEmissionCeilingAloneRefusesAMessageTheTaggedWindowReads.
func TestPublishRunEmitsNoVersionAboveSchemaVersion(t *testing.T) {
	requireEmissionCeilingRefuses(t, exactEmissionMessage())
}
