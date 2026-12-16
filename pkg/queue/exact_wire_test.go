package queue

import (
	"bytes"
	"encoding/json"
	"errors"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/valuecodec"
)

// exactMessage is a well-formed ExactSchemaVersion message of an Exact run
// (value format 2, data protocol 1, birth "birth-a"): its Vars and its
// resume's Answers and HostInputs hold numbers whose lexemes a float64 does
// not keep.
func exactMessage() *RunMessage {
	return &RunMessage{
		V:              ExactSchemaVersion,
		RunID:          "run-exact",
		WorkflowName:   "wf",
		IRCompiled:     json.RawMessage(`{"n":9007199254740993}`),
		TenantID:       "team-1",
		OwnerID:        "u1",
		PublishedAtRFC: "2026-12-16T18:00:00Z",
		RunData:        &RunDataHeader{Format: store.ExactValueFormat, Protocol: store.IncarnationRunData, BirthID: "birth-a"},
		Vars: map[string]any{
			"big":    json.Number("9007199254740993"),
			"lexeme": json.Number("1.10"),
			"nested": map[string]any{"wide": json.Number("1e400"), "list": []any{json.Number("-0.0"), "text"}},
		},
		Resume: &ResumeSpec{
			Answers:    map[string]any{"q": json.Number("0.30000000000000004441")},
			HostInputs: map[string]any{"h": json.Number("18446744073709551617")},
		},
	}
}

// withField returns body, a JSON object, with key's value replaced by raw.
func withField(t *testing.T, body []byte, key, raw string) []byte {
	t.Helper()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		t.Fatal(err)
	}
	if _, ok := fields[key]; !ok {
		t.Fatalf("fixture: the payload names no %q to replace", key)
	}
	fields[key] = json.RawMessage(raw)
	out, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// TestEncodeRunMessageWritesEachVersionsWire: below ExactSchemaVersion the
// wire is encoding/json's, byte for byte; at it, the three payloads are
// exact-value frames, and the identity envelope a rejecting consumer parks
// the message by still reads from the bytes.
func TestEncodeRunMessageWritesEachVersionsWire(t *testing.T) {
	legacy := exactMessage()
	legacy.V, legacy.RunData = SchemaVersion, nil
	legacy.Vars = map[string]any{"n": 1.5}
	legacy.Resume = nil
	got, err := EncodeRunMessage(t.Context(), legacy)
	if err != nil {
		t.Fatal(err)
	}
	want, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("a v%d message encodes as\n%s\nwant encoding/json's\n%s", SchemaVersion, got, want)
	}

	body, err := EncodeRunMessage(t.Context(), exactMessage())
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		t.Fatal(err)
	}
	var frame []any
	if err := json.Unmarshal(fields["vars"], &frame); err != nil || len(frame) == 0 || frame[0] != valuecodec.Version {
		t.Fatalf("a v%d message's vars = %s, want an exact-value frame of version %q (%v)", ExactSchemaVersion, fields["vars"], valuecodec.Version, err)
	}
	if !bytes.Contains(fields["run_data"], []byte(`"birth_id":"birth-a"`)) {
		t.Fatalf("a v%d message's run_data = %s, want the birth it names", ExactSchemaVersion, fields["run_data"])
	}
	env, err := PeekEnvelope(body)
	if err != nil || env.V != ExactSchemaVersion || env.RunID != "run-exact" || env.TenantID != "team-1" || env.PublishedAtRFC != "2026-12-16T18:00:00Z" {
		t.Fatalf("the envelope of a v%d message = %+v (%v), want its identity readable for a park", ExactSchemaVersion, env, err)
	}
}

// TestARunDataHeaderBelongsToTheExactVersionOnly: a message below
// ExactSchemaVersion names no header, and one that carries a header is a
// corrupt publication, never a version mismatch.
func TestARunDataHeaderBelongsToTheExactVersionOnly(t *testing.T) {
	m := exactMessage()
	m.V = SchemaVersion
	err := m.Validate()
	if err == nil || errors.Is(err, ErrSchemaVersion) {
		t.Fatalf("a v%d message carrying a run data header validates as %v, want a malformed message", SchemaVersion, err)
	}
	m.RunData = nil
	if _, ok, err := m.RunDataBinding(); ok || err != nil {
		t.Fatalf("a v%d message names a binding (ok=%t, err=%v), want none", SchemaVersion, ok, err)
	}
}
