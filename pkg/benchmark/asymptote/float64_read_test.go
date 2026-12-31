package asymptote

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// A judge's score is a number of its output: on a legacy run, a score beyond
// the float64 range is refused at the read, never scored as zero.
func TestParseRun_RefusesALegacyScoreBeyondFloat64(t *testing.T) {
	ctx := context.Background()
	s, err := store.New(t.TempDir())
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	if _, err := s.CreateRun(ctx, "r", "wf", nil); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	for _, evt := range []store.Event{
		{Type: store.EventNodeFinished, NodeID: "judge", Data: map[string]any{"output": map[string]any{"score": json.Number("1e400")}}},
		{Type: store.EventRunFinished},
	} {
		if _, err := s.AppendEvent(ctx, "r", evt); err != nil {
			t.Fatalf("AppendEvent %s: %v", evt.Type, err)
		}
	}
	series, err := ParseRun(ctx, s, "r", ParseOptions{JudgeNodeID: "judge", JudgeField: "score"})
	if !errors.Is(err, store.ErrEventsCorrupted) || !strings.Contains(err.Error(), "1e400") {
		t.Fatalf("ParseRun = %+v, %v; want ErrEventsCorrupted naming 1e400", series, err)
	}
}
