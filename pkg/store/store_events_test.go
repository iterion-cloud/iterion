package store

import (
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
)

// seedBeyondFloat64Run appends, to a legacy run, a node_finished event whose
// data holds a number beyond the float64 range — json.Number("1e400"), which
// AppendEvent writes as written — beside numbers float64 holds, between two
// plain events.
func seedBeyondFloat64Run(t *testing.T) *FilesystemRunStore {
	t.Helper()
	s := tmpStore(t)
	ctx := t.Context()
	if _, err := s.CreateRun(ctx, "r", "wf", nil); err != nil {
		t.Fatal(err)
	}
	for _, evt := range []Event{
		{Type: EventRunStarted},
		{Type: EventNodeFinished, NodeID: "a", Data: map[string]any{
			"_tokens":   json.Number("1e400"),
			"_cost_usd": json.Number("0.5"),
			"output":    map[string]any{"iteration": json.Number("3"), "list": []any{json.Number("-1e400"), json.Number("2")}},
		}},
		{Type: EventRunFinished},
	} {
		if _, err := s.AppendEvent(ctx, "r", evt); err != nil {
			t.Fatalf("append %s: %v", evt.Type, err)
		}
	}
	return s
}

// A legacy events file decodes its data into float64s. A whole line holding
// a number beyond that range is no torn write: every reader delivers it,
// with that number kept as its lexeme — as the streamed reader and an Exact
// run deliver it — and every other number of the line read as the float64
// any legacy line gives, never read back as absent with no error.
func TestLoadEventsLegacyLineBeyondFloat64KeepsTheNumberAsWritten(t *testing.T) {
	s := seedBeyondFloat64Run(t)
	ctx := t.Context()
	all, err := s.LoadEvents(ctx, "r")
	if err != nil {
		t.Fatalf("LoadEvents: %v", err)
	}
	page, err := s.LoadEventsRange(ctx, "r", 1, 2, 0)
	if err != nil {
		t.Fatalf("LoadEventsRange: %v", err)
	}
	var scanned []*Event
	if err := s.ScanEvents(ctx, "r", func(e *Event) bool { scanned = append(scanned, e); return true }); err != nil {
		t.Fatalf("ScanEvents: %v", err)
	}
	if len(all) != 3 || len(scanned) != 3 || len(page) != 1 {
		t.Fatalf("LoadEvents %d, ScanEvents %d, LoadEventsRange [1,2) %d events; want 3, 3 and the node_finished", len(all), len(scanned), len(page))
	}
	for name, evt := range map[string]*Event{"LoadEvents": all[1], "ScanEvents": scanned[1], "LoadEventsRange": page[0]} {
		if evt.Type != EventNodeFinished || evt.Seq != 1 {
			t.Fatalf("%s delivered %s seq %d, want node_finished seq 1", name, evt.Type, evt.Seq)
		}
		if got := evt.Data["_tokens"]; got != json.Number("1e400") {
			t.Fatalf("%s: _tokens = %T(%v), want the lexeme 1e400", name, got, got)
		}
		if got := evt.Data["_cost_usd"]; got != 0.5 {
			t.Fatalf("%s: _cost_usd = %T(%v), want float64 0.5 as a legacy decode reads it", name, got, got)
		}
		out, _ := evt.Data["output"].(map[string]any)
		list, _ := out["list"].([]any)
		if out["iteration"] != float64(3) || len(list) != 2 || list[0] != json.Number("-1e400") || list[1] != float64(2) {
			t.Fatalf("%s: output = %#v, want iteration float64 3 and list [lexeme -1e400, float64 2]", name, out)
		}
	}
}

// A caller that turns event numbers into float64 quantities reads under
// WithFloat64EventNumbers: the same line is then refused. Every other event
// is still delivered, and the scan reports the trail as corrupted, naming
// the line and the number.
func TestLoadEventsLegacyLineBeyondFloat64RefusedToAFloat64Read(t *testing.T) {
	s := seedBeyondFloat64Run(t)
	events, err := s.LoadEvents(WithFloat64EventNumbers(t.Context()), "r")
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
