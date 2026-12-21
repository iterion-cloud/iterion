package store

import (
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
)

// A legacy events file decodes its data into float64s. A whole line holding
// a number beyond that range — json.Number("1e400"), which AppendEvent writes
// as written — is no torn write: LoadEvents still returns every other event,
// and reports the trail as corrupted, naming the line and the number, instead
// of reading the event back as absent with no error.
func TestLoadEventsLegacyLineBeyondFloat64IsCorruption(t *testing.T) {
	s := tmpStore(t)
	ctx := t.Context()
	if _, err := s.CreateRun(ctx, "r", "wf", nil); err != nil {
		t.Fatal(err)
	}
	for _, evt := range []Event{
		{Type: EventRunStarted},
		{Type: EventNodeFinished, NodeID: "a", Data: map[string]any{"_tokens": json.Number("1e400")}},
		{Type: EventRunFinished},
	} {
		if _, err := s.AppendEvent(ctx, "r", evt); err != nil {
			t.Fatalf("append %s: %v", evt.Type, err)
		}
	}
	events, err := s.LoadEvents(ctx, "r")
	if !errors.Is(err, ErrEventsCorrupted) {
		t.Fatalf("LoadEvents = %d events, %v; want ErrEventsCorrupted", len(events), err)
	}
	if !strings.Contains(err.Error(), "line 2") || !strings.Contains(err.Error(), "1e400") {
		t.Fatalf("the corruption %q does not name the line and its number", err)
	}
	var types []EventType
	for _, e := range events {
		types = append(types, e.Type)
	}
	if !slices.Equal(types, []EventType{EventRunStarted, EventRunFinished}) {
		t.Fatalf("LoadEvents returned %v, want every other event: run_started, run_finished", types)
	}
}

// The one-line tolerance the corruption threshold grants a torn write is
// unchanged: a truncated tail line is still skipped without an error.
func TestLoadEventsLegacyStillToleratesOneTornLine(t *testing.T) {
	s := tmpStore(t)
	ctx := t.Context()
	if _, err := s.CreateRun(ctx, "r", "wf", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendEvent(ctx, "r", Event{Type: EventRunStarted}); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(s.eventsPath("r"), os.O_WRONLY|os.O_APPEND, filePerm)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"seq":1,"type":"node_finished","data":{"_tokens":1e4` + "\n"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	events, err := s.LoadEvents(ctx, "r")
	if err != nil || len(events) != 1 {
		t.Fatalf("LoadEvents = %d events, %v; want the torn line skipped and run_started kept", len(events), err)
	}
}

// An Exact events file keeps every number as its lexeme: the same event reads
// back whole, with 1e400 as written.
func TestLoadEventsExactKeepsANumberBeyondFloat64(t *testing.T) {
	s, ctx := valueFS(t)
	if _, err := s.AppendEvent(ctx, "r", Event{Type: EventNodeFinished, NodeID: "a", Data: map[string]any{"_tokens": json.Number("1e400")}}); err != nil {
		t.Fatal(err)
	}
	events, err := s.LoadEvents(ctx, "r")
	if err != nil || len(events) != 1 {
		t.Fatalf("LoadEvents = %d events, %v; want the event", len(events), err)
	}
	if got := events[0].Data["_tokens"]; got != json.Number("1e400") {
		t.Fatalf("_tokens = %T(%v), want the lexeme 1e400", got, got)
	}
}
