package benchmark

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// accumulateUsage reads _tokens and _cost_usd the way a legacy decode reads
// them, also when an Exact run's decoded event keeps them as json.Number
// lexemes (ADR-181). A legacy Mongo BSON decode yields int64 for wire
// integers; that form reads too.
func TestAccumulateUsage_ReadsLegacyAndExactNumbers(t *testing.T) {
	for _, tc := range []struct {
		name       string
		data       map[string]any
		wantTokens int
		wantCost   float64
	}{
		{"legacy int tokens and float64 cost", map[string]any{"_tokens": 100, "_cost_usd": 0.01}, 100, 0.01},
		{"legacy int64 tokens from Mongo BSON decode", map[string]any{"_tokens": int64(1200)}, 1200, 0},
		{"legacy float64 tokens truncate", map[string]any{"_tokens": float64(200.9)}, 200, 0},
		{"exact integer tokens and decimal cost", map[string]any{"_tokens": json.Number("1200"), "_cost_usd": json.Number("0.42")}, 1200, 0.42},
		{"exact fractional tokens truncate", map[string]any{"_tokens": json.Number("1200.9")}, 1200, 0},
		{"exact exponent lexemes", map[string]any{"_tokens": json.Number("1e3"), "_cost_usd": json.Number("1.25e-2")}, 1000, 0.0125},
		{"exact unreadable lexemes are ignored", map[string]any{"_tokens": json.Number("many"), "_cost_usd": json.Number("free")}, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &RunMetrics{}
			accumulateUsage(m, tc.data)
			if m.TotalTokens != tc.wantTokens || m.TotalCostUSD != tc.wantCost {
				t.Errorf("accumulateUsage = (%d, %v), want (%d, %v)", m.TotalTokens, m.TotalCostUSD, tc.wantTokens, tc.wantCost)
			}
		})
	}
}

// CollectMetrics walks an Exact run's persisted node_finished events: their
// decoded _tokens and _cost_usd are json.Number lexemes, and the totals
// count them as the legacy float64 values they spell.
func TestCollectMetrics_ReadsAnExactRunsDecodedUsage(t *testing.T) {
	ctx := context.Background()
	s, err := store.New(t.TempDir())
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	run, err := s.CreateRunWithValueFormat(ctx, store.RunCreateSpec{
		ID: "run-exact-m", WorkflowName: "wf", Format: store.ExactValueFormat,
	})
	if err != nil {
		t.Fatalf("CreateRunWithValueFormat: %v", err)
	}
	bound, err := store.BindRunValueFormat(ctx, run)
	if err != nil {
		t.Fatalf("BindRunValueFormat: %v", err)
	}
	for i, ev := range []store.Event{
		{Type: store.EventNodeStarted, NodeID: "analyze"},
		{Type: store.EventNodeFinished, NodeID: "analyze", Data: map[string]any{
			"output":  map[string]any{"text": "ok"},
			"_tokens": json.Number("200"), "_cost_usd": json.Number("0.01"),
		}},
		{Type: store.EventNodeFinished, NodeID: "judge", Data: map[string]any{
			"output":  map[string]any{"approved": true},
			"_tokens": json.Number("100.9"), "_cost_usd": json.Number("5e-3"),
		}},
	} {
		if _, err := s.AppendEvent(bound, run.ID, ev); err != nil {
			t.Fatalf("AppendEvent %d: %v", i, err)
		}
	}
	if err := s.UpdateRunStatus(ctx, run.ID, store.RunStatusFinished, ""); err != nil {
		t.Fatalf("UpdateRunStatus: %v", err)
	}

	m, err := CollectMetrics(ctx, s, run.ID, "exact_recipe", "approved")
	if err != nil {
		t.Fatalf("CollectMetrics: %v", err)
	}
	if m.TotalTokens != 300 {
		t.Errorf("tokens = %d, want 300", m.TotalTokens)
	}
	if m.TotalCostUSD != 0.015 {
		t.Errorf("cost = %.4f, want 0.0150", m.TotalCostUSD)
	}
	if m.Iterations != 2 {
		t.Errorf("iterations = %d, want 2", m.Iterations)
	}
}
