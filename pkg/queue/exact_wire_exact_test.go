//go:build iterion_exact

package queue

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// TestATaggedConsumerReadsTheWindowUpToExact: under the iterion_exact tag
// the consumer's window is [MinSchemaVersion, ExactSchemaVersion]. Every
// version below ExactSchemaVersion still validates without a header,
// ExactSchemaVersion validates with one, and both edges outside the window
// stay the typed refusal.
func TestATaggedConsumerReadsTheWindowUpToExact(t *testing.T) {
	if MaxSchemaVersion != ExactSchemaVersion || SchemaVersion >= ExactSchemaVersion {
		t.Fatalf("a tagged build reads up to v%d and emits v%d, want it to read v%d and emit below it", MaxSchemaVersion, SchemaVersion, ExactSchemaVersion)
	}
	for v := MinSchemaVersion; v < ExactSchemaVersion; v++ {
		m := &RunMessage{V: v, RunID: "r1", WorkflowName: "w", IRCompiled: json.RawMessage(`{}`), TenantID: "t1"}
		if err := m.Validate(); err != nil {
			t.Errorf("v%d: a version inside the window refused: %v", v, err)
		}
	}
	if err := exactMessage().Validate(); err != nil {
		t.Fatalf("v%d with its run data header refused: %v", ExactSchemaVersion, err)
	}
	for _, v := range []int{MinSchemaVersion - 1, ExactSchemaVersion + 1} {
		m := exactMessage()
		m.V = v
		if err := m.Validate(); !errors.Is(err, ErrSchemaVersion) {
			t.Errorf("v%d: %v, want %v", v, err, ErrSchemaVersion)
		}
	}
}

// TestATaggedConsumerDecodesAnExactMessageExactly: an ExactSchemaVersion
// message reads back field for field, every number of its payloads as the
// lexeme it was written with (a 2^53+1, a trailing zero, a magnitude no
// float64 holds, a negative zero), and names the birth of its run. A v35
// message reads as it always did: through encoding/json, its numbers as
// float64, 2^53+1 rounded.
func TestATaggedConsumerDecodesAnExactMessageExactly(t *testing.T) {
	src := exactMessage()
	body, err := EncodeRunMessage(t.Context(), src)
	if err != nil {
		t.Fatal(err)
	}
	got, err := DecodeRunMessage(t.Context(), body)
	if err != nil {
		t.Fatalf("a tagged consumer refuses a v%d message: %v", ExactSchemaVersion, err)
	}
	if !reflect.DeepEqual(got, src) {
		t.Fatalf("a v%d message decodes as\n%#v\nwant\n%#v", ExactSchemaVersion, got, src)
	}
	b, ok, err := got.RunDataBinding()
	want := store.RunDataHeader{RunID: "run-exact", Format: store.ExactValueFormat, Protocol: store.IncarnationRunData, BirthID: "birth-a"}
	if err != nil || !ok || b.Header() != want {
		t.Fatalf("the decoded message binds %+v (ok=%t, err=%v), want %+v", b.Header(), ok, err, want)
	}

	legacy := &RunMessage{V: SchemaVersion, RunID: "run-legacy", WorkflowName: "wf", IRCompiled: json.RawMessage(`{}`), TenantID: "team-1",
		Vars: map[string]any{"big": json.Number("9007199254740993"), "lexeme": json.Number("1.10")}}
	body, err = EncodeRunMessage(t.Context(), legacy)
	if err != nil {
		t.Fatal(err)
	}
	old, err := DecodeRunMessage(t.Context(), body)
	if err != nil {
		t.Fatalf("a tagged consumer refuses a v%d message: %v", SchemaVersion, err)
	}
	if wantVars := map[string]any{"big": float64(9007199254740992), "lexeme": 1.1}; !reflect.DeepEqual(old.Vars, wantVars) || old.RunData != nil {
		t.Fatalf("a v%d message decodes vars %#v and header %+v, want encoding/json's %#v and no header", SchemaVersion, old.Vars, old.RunData, wantVars)
	}
}

// TestAnExactMessageOfALegacyRunKeepsTheLegacyValueClass: a v36 message
// whose header names the legacy value format delivers its payload values as
// a v35 message of the same values does: a legacy run executes what it
// always did, whatever version carried it.
func TestAnExactMessageOfALegacyRunKeepsTheLegacyValueClass(t *testing.T) {
	values := func() map[string]any {
		return map[string]any{"big": json.Number("9007199254740993"), "lexeme": json.Number("1.10"), "bytes": []byte("hi"), "list": []any{json.Number("2")}}
	}
	v35 := &RunMessage{V: SchemaVersion, RunID: "run-legacy", WorkflowName: "wf", IRCompiled: json.RawMessage(`{}`), TenantID: "team-1",
		Vars: values(), Resume: &ResumeSpec{Answers: values(), HostInputs: values()}}
	v36 := *v35
	v36.V = ExactSchemaVersion
	v36.RunData = &RunDataHeader{Format: store.LegacyValueFormat, Protocol: store.HistoricalRunData, BirthID: "birth-l"}
	v36.Resume = &ResumeSpec{Answers: values(), HostInputs: values()}
	v36.Vars = values()
	var decoded [2]*RunMessage
	for i, m := range []*RunMessage{v35, &v36} {
		body, err := EncodeRunMessage(t.Context(), m)
		if err != nil {
			t.Fatal(err)
		}
		if decoded[i], err = DecodeRunMessage(t.Context(), body); err != nil {
			t.Fatalf("v%d: %v", m.V, err)
		}
	}
	for name, pair := range map[string][2]map[string]any{
		"vars":        {decoded[0].Vars, decoded[1].Vars},
		"answers":     {decoded[0].Resume.Answers, decoded[1].Resume.Answers},
		"host inputs": {decoded[0].Resume.HostInputs, decoded[1].Resume.HostInputs},
	} {
		if !reflect.DeepEqual(pair[0], pair[1]) {
			t.Errorf("%s of a legacy run: v%d delivers %#v, v%d %#v", name, SchemaVersion, pair[0], ExactSchemaVersion, pair[1])
		}
		if _, isFloat := pair[1]["big"].(float64); !isFloat {
			t.Errorf("%s of a legacy run's v%d message: big = %#v, want encoding/json's float64", name, ExactSchemaVersion, pair[1]["big"])
		}
	}
}

// TestAnExactMessageWithoutABindableHeaderIsMalformed: an ExactSchemaVersion
// message that names no header, one that does not state its value format,
// one the store cannot bind, or a payload that is not an exact-value frame
// is a corrupt publication: refused, and never as the version mismatch a
// park retries. A header that omits its format would otherwise read as a
// legacy run's and deliver an Exact run's numbers rounded to float64: the
// payloads below hold only values the legacy class accepts.
func TestAnExactMessageWithoutABindableHeaderIsMalformed(t *testing.T) {
	encode := func(edit func(*RunMessage)) []byte {
		m := exactMessage()
		edit(m)
		body, err := EncodeRunMessage(t.Context(), m)
		if err != nil {
			t.Fatal(err)
		}
		return body
	}
	plainVars := withField(t, encode(func(*RunMessage) {}), "vars", `{"n":1}`)
	roundable := func(m *RunMessage) {
		m.Vars = map[string]any{"big": json.Number("9007199254740993"), "lexeme": json.Number("1.10")}
		m.Resume = nil
	}
	for name, payload := range map[string][]byte{
		"no header":                    encode(func(m *RunMessage) { m.RunData = nil }),
		"an empty header":              withField(t, encode(roundable), "run_data", `{}`),
		"a header without its format":  withField(t, encode(roundable), "run_data", `{"protocol":1,"birth_id":"birth-a"}`),
		"a header of format zero":      encode(func(m *RunMessage) { roundable(m); m.RunData.Format = 0 }),
		"an incarnation with no birth": encode(func(m *RunMessage) { m.RunData.BirthID = "" }),
		"an unknown protocol":          encode(func(m *RunMessage) { m.RunData.Protocol = 7 }),
		"an unknown value format":      encode(func(m *RunMessage) { m.RunData.Format = 9 }),
		"vars as plain JSON":           plainVars,
	} {
		msg, err := DecodeRunMessage(t.Context(), payload)
		if msg != nil || err == nil || errors.Is(err, ErrSchemaVersion) {
			t.Errorf("%s: decodes as %+v (%v), want a malformed message", name, msg, err)
		}
	}
}

// TestAnExactMessagesHeaderRefusalKeepsItsStoreType: a v36 header the store
// cannot bind is refused with the store's typed error, the one a store read
// of the same header returns: a format of zero is an invalid format, any
// other format outside {1, 2} an unsupported one, a protocol outside the
// store's an unsupported protocol.
func TestAnExactMessagesHeaderRefusalKeepsItsStoreType(t *testing.T) {
	for _, c := range []struct {
		name string
		edit func(*RunDataHeader)
		want error
	}{
		{"format zero", func(h *RunDataHeader) { h.Format = 0 }, store.ErrInvalidValueFormat},
		{"format 3", func(h *RunDataHeader) { h.Format = 3 }, store.ErrUnsupportedValueFormat},
		{"format 9", func(h *RunDataHeader) { h.Format = 9 }, store.ErrUnsupportedValueFormat},
		{"format -1", func(h *RunDataHeader) { h.Format = -1 }, store.ErrUnsupportedValueFormat},
		{"protocol 7", func(h *RunDataHeader) { h.Protocol = 7 }, store.ErrUnsupportedRunDataProtocol},
	} {
		m := exactMessage()
		c.edit(m.RunData)
		body, err := EncodeRunMessage(t.Context(), m)
		if err != nil {
			t.Fatal(err)
		}
		msg, err := DecodeRunMessage(t.Context(), body)
		if msg != nil || !errors.Is(err, c.want) {
			t.Errorf("%s: decodes as %+v (%v), want a refusal wrapping %v", c.name, msg, err, c.want)
		}
	}
}
