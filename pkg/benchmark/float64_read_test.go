package benchmark

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// The usage totals sum the spend node outputs declare: on a legacy run, a
// spend beyond the float64 range is refused at the read, never summed as
// zero.
func TestCollectMetrics_RefusesALegacySpendBeyondFloat64(t *testing.T) {
	ctx := context.Background()
	s, err := store.New(t.TempDir())
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	if _, err := s.CreateRun(ctx, "r", "wf", nil); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	for _, evt := range []store.Event{
		{Type: store.EventNodeFinished, NodeID: "a", Data: map[string]any{"_tokens": json.Number("1e400"), "_cost_usd": 0.5}},
		{Type: store.EventRunFinished},
	} {
		if _, err := s.AppendEvent(ctx, "r", evt); err != nil {
			t.Fatalf("AppendEvent %s: %v", evt.Type, err)
		}
	}
	m, err := CollectMetrics(ctx, s, "r", "recipe", "")
	if !errors.Is(err, store.ErrEventsCorrupted) || !strings.Contains(err.Error(), "1e400") {
		t.Fatalf("CollectMetrics = %+v, %v; want ErrEventsCorrupted naming 1e400", m, err)
	}
}
