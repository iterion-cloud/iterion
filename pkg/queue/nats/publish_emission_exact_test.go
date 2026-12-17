//go:build iterion_exact

package nats

import (
	"testing"

	"github.com/iterion-cloud/iterion/pkg/queue"
)

// TestTheEmissionCeilingAloneRefusesAMessageTheTaggedWindowReads: under the
// iterion_exact tag the consumer window reads ExactSchemaVersion, so a
// well-formed v36 message passes its own validation and the emission ceiling
// is the one guard between it and the broker. This is the build where a
// ceiling read from the consumer window (queue.MaxSchemaVersion) and one read
// from queue.SchemaVersion differ; the iterion_exact lane (task test:exact)
// runs this package for it.
func TestTheEmissionCeilingAloneRefusesAMessageTheTaggedWindowReads(t *testing.T) {
	if queue.MaxSchemaVersion <= queue.SchemaVersion {
		t.Fatalf("a tagged build reads up to v%d and emits v%d, want its window above the emitted version", queue.MaxSchemaVersion, queue.SchemaVersion)
	}
	msg := exactEmissionMessage()
	if err := msg.Validate(); err != nil {
		t.Fatalf("fixture: the tagged window refuses the v%d message (%v), so the ceiling is not the only guard", msg.V, err)
	}
	requireEmissionCeilingRefuses(t, msg)
}
