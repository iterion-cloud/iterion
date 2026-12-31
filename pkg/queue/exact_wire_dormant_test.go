//go:build !iterion_exact

package queue

import (
	"errors"
	"testing"
)

// TestAReleaseBuildRefusesAnExactMessageTyped: a build without the
// iterion_exact tag, every release build, reads up to SchemaVersion. A
// well-formed ExactSchemaVersion message is refused with ErrSchemaVersion,
// the transient refusal the runner parks and a resume recovers, and before
// any of its fields is read: one whose payload is not even a frame is the
// same typed refusal, never a decode into this build's RunMessage.
func TestAReleaseBuildRefusesAnExactMessageTyped(t *testing.T) {
	body, err := EncodeRunMessage(t.Context(), exactMessage())
	if err != nil {
		t.Fatal(err)
	}
	for name, payload := range map[string][]byte{"well-formed": body, "garbled vars": withField(t, body, "vars", "42")} {
		msg, err := DecodeRunMessage(t.Context(), payload)
		if msg != nil || !errors.Is(err, ErrSchemaVersion) {
			t.Fatalf("a release build decodes a %s v%d message (a message back: %t, err %v), want %v", name, ExactSchemaVersion, msg != nil, err, ErrSchemaVersion)
		}
	}
	if err := exactMessage().Validate(); !errors.Is(err, ErrSchemaVersion) {
		t.Fatalf("a release build validates a v%d message as %v, want %v", ExactSchemaVersion, err, ErrSchemaVersion)
	}
	if MaxSchemaVersion != SchemaVersion {
		t.Fatalf("a release build reads up to v%d, want the emitted v%d", MaxSchemaVersion, SchemaVersion)
	}
}
