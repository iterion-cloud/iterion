package store

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/valuecodec"
)

// everyFieldSet fails unless each field of v holds something: a fixture that
// leaves a new field out would compare two forms that both miss it.
func everyFieldSet(t *testing.T, v any) {
	t.Helper()
	rv := reflect.ValueOf(v)
	for i := range rv.NumField() {
		if rv.Field(i).IsZero() {
			t.Fatalf("fixture: %s.%s is not set", rv.Type(), rv.Type().Field(i).Name)
		}
	}
}

func jsonOf(t *testing.T, v any) any {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var out any
	if err := dec.Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

// The store's own types reach an event in the form both value formats accept,
// and its readers see the JSON those types encode to.
func TestEventDataBuildersHoldPlainJSONValues(t *testing.T) {
	paris := time.FixedZone("CET", 3600)
	at := time.Date(2026, 6, 23, 12, 0, 0, 123456789, paris)
	msg := QueuedUserMessage{ID: "m1", Text: "hi", Status: QueuedMessageStatusConsumed, QueuedAt: at, DeliveredAt: &at, ConsumedAt: &at, CancelledAt: &at}
	full := InteractionTurn{Role: "companion", Content: "looks fine", Verdict: map[string]any{"decision": "approved", "blockers": []any{"none"}}, At: at}
	everyFieldSet(t, full)
	turns := []InteractionTurn{full, {Role: "human", At: at}, {Role: "human", Verdict: map[string]any{}, At: at}}

	inbox := InboxEventFor(EventUserMessageConsumed, "run", msg).Data
	for _, c := range []struct {
		name      string
		got, want any
	}{
		{"inbox instants", map[string]any{"q": inbox["queued_at"], "d": inbox["delivered_at"], "c": inbox["consumed_at"], "x": inbox["cancelled_at"]},
			map[string]any{"q": at, "d": &at, "c": &at, "x": &at}},
		{"turns", InteractionTurnsEventData(turns), turns},
		{"a turn without its instant", InteractionTurnsEventData([]InteractionTurn{{Role: "human"}}), []InteractionTurn{{Role: "human"}}},
		{"no turn yet", InteractionTurnsEventData([]InteractionTurn{}), []InteractionTurn{}},
		{"no dialogue", InteractionTurnsEventData(nil), []InteractionTurn(nil)},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got, want := jsonOf(t, c.got), jsonOf(t, c.want); !reflect.DeepEqual(got, want) {
				t.Errorf("an event reader sees %v, want %v", got, want)
			}
			if _, err := valuecodec.EncodeValue(context.Background(), c.got); err != nil {
				t.Errorf("the exact value format refuses it: %v", err)
			}
		})
	}
}

// An Exact event holds what a reader of its JSON gets, whatever bytes a tool
// printed, on both transports and whichever control value the event carries:
// it is never refused for them. The caller's data keeps its bytes.
func TestAnExactEventHoldsTheTextAReaderOfItsJSONGets(t *testing.T) {
	codec, err := ExactRecordCodec(ExactEvent)
	if err != nil {
		t.Fatal(err)
	}
	printed := func() map[string]any {
		return map[string]any{
			"output": "caf\xe9 \xff\xfe", "whole": "café", "n": json.Number("1.10"),
			"nested": []any{map[string]any{"k\xe8": "first", "k\xe9": "last", "s": []string{"ok", "\xe2\x82"}}},
			"\xff":   "a name",
		}
	}
	with := func(key string, v any) map[string]any {
		data := printed()
		data[key] = v
		return data
	}
	at := time.Date(2026, 6, 23, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name string
		typ  EventType
		data map[string]any
	}{
		{"a tool's output", EventToolCalled, printed()},
		{"no data", EventToolCalled, nil},
		{"an artifact", EventArtifactWritten, with("written_at", at)},
		{"a start without its attempt", EventRunStarted, printed()},
		{"a start", EventRunStarted, with("attempt", RunAttempt{ID: "a1", StartedAt: at, Cause: &AttemptCause{Kind: AttemptStarted, NodeID: "n"}})},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := Event{Type: c.typ, RunID: "r", NodeID: "n", Timestamp: at, Data: c.data}
			want := jsonOf(t, c.data)
			before, err := json.Marshal(c.data["output"])
			if err != nil {
				t.Fatal(err)
			}
			for transport, crossing := range map[string]struct {
				encode func(context.Context, any) ([]byte, error)
				decode func(context.Context, []byte, any) error
			}{"json": {codec.EncodeJSON, codec.DecodeJSON}, "bson": {codec.EncodeBSON, codec.DecodeBSON}} {
				raw, err := crossing.encode(t.Context(), e)
				if err != nil {
					t.Fatalf("%s: the event is refused, and lost: %v", transport, err)
				}
				var got Event
				if err := crossing.decode(t.Context(), raw, &got); err != nil {
					t.Fatalf("%s: %v", transport, err)
				}
				if c.data == nil {
					if len(got.Data) != 0 {
						t.Errorf("%s: no data reads back as %v", transport, got.Data)
					}
					continue
				}
				if !reflect.DeepEqual(jsonOf(t, got.Data), want) {
					t.Errorf("%s: the event reads back as %#v, a reader of its JSON gets %#v", transport, got.Data, want)
				}
			}
			if after, _ := json.Marshal(c.data["output"]); !bytes.Equal(after, before) || (c.data != nil && c.data["output"] != "caf\xe9 \xff\xfe") {
				t.Errorf("the caller's data was changed: output is %q", c.data["output"])
			}
		})
	}
}
