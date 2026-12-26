package server

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/store"
)

func TestAggregateRunStatsBucketsCostByEventDay(t *testing.T) {
	ctx := context.Background()
	rs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	svc := newTestRunviewService(t, "", runview.WithStore(rs))

	created := time.Date(2026, 5, 1, 23, 30, 0, 0, time.UTC)
	nextDay := created.Add(2 * time.Hour)
	finished := nextDay.Add(time.Minute)
	run, err := rs.CreateRun(ctx, "run-1", "wf", nil)
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	run.CreatedAt = created
	run.UpdatedAt = finished
	run.FinishedAt = &finished
	run.Status = store.RunStatusFinished
	if err := rs.SaveRun(ctx, run); err != nil {
		t.Fatalf("SaveRun: %v", err)
	}
	if _, err := rs.AppendEvent(ctx, run.ID, store.Event{
		Type:      store.EventNodeFinished,
		Timestamp: created,
		Data:      map[string]any{"_cost_usd": 1.25},
	}); err != nil {
		t.Fatalf("AppendEvent day 1: %v", err)
	}
	if _, err := rs.AppendEvent(ctx, run.ID, store.Event{
		Type:      store.EventNodeFinished,
		Timestamp: nextDay,
		Data:      map[string]any{"_cost_usd": 2.50},
	}); err != nil {
		t.Fatalf("AppendEvent day 2: %v", err)
	}

	out := aggregateRunStats(ctx, svc, []runview.RunSummary{{
		ID:           run.ID,
		WorkflowName: run.WorkflowName,
		Status:       run.Status,
		CreatedAt:    run.CreatedAt,
		UpdatedAt:    run.UpdatedAt,
		FinishedAt:   run.FinishedAt,
	}}, 30, nil)

	if len(out.CostByDay) != 2 {
		t.Fatalf("want 2 cost buckets, got %+v", out.CostByDay)
	}
	if out.CostByDay[0].Day != "2026-05-01" || out.CostByDay[0].Total != 1.25 {
		t.Fatalf("first bucket = %+v", out.CostByDay[0])
	}
	if out.CostByDay[1].Day != "2026-05-02" || out.CostByDay[1].Total != 2.50 {
		t.Fatalf("second bucket = %+v", out.CostByDay[1])
	}
	if len(out.Workflows) != 1 || out.Workflows[0].TotalCostUSD != 3.75 {
		t.Fatalf("workflow totals = %+v", out.Workflows)
	}
}

// sumRunCostByDay reads _cost_usd as the legacy float64 decode reads it,
// also when an Exact run's decoded event keeps the spend as a json.Number
// lexeme (ADR-181).
func TestSumRunCostByDay_ReadsAnExactRunsDecodedCost(t *testing.T) {
	for _, tc := range []struct {
		name   string
		format store.ValueFormat
		costs  []any
	}{
		{"legacy float64", store.LegacyValueFormat, []any{float64(1.25), float64(2.5)}},
		{"exact json.Number lexemes", store.ExactValueFormat, []any{json.Number("1.2500"), json.Number("2.5000")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			rs, err := store.New(t.TempDir())
			if err != nil {
				t.Fatalf("store.New: %v", err)
			}
			svc := newTestRunviewService(t, "", runview.WithStore(rs))
			created := time.Date(2026, 5, 1, 23, 30, 0, 0, time.UTC)
			nextDay := created.Add(2 * time.Hour)
			run, err := rs.CreateRunWithValueFormat(ctx, store.RunCreateSpec{
				ID: "run-cost", WorkflowName: "wf", Format: tc.format,
			})
			if err != nil {
				t.Fatalf("CreateRunWithValueFormat: %v", err)
			}
			bound, err := store.BindRunValueFormat(ctx, run)
			if err != nil {
				t.Fatalf("BindRunValueFormat: %v", err)
			}
			for i, cost := range tc.costs {
				ts := created
				if i == 1 {
					ts = nextDay
				}
				if _, err := rs.AppendEvent(bound, run.ID, store.Event{
					Type:      store.EventNodeFinished,
					Timestamp: ts,
					Data:      map[string]any{"_cost_usd": cost},
				}); err != nil {
					t.Fatalf("AppendEvent %d: %v", i, err)
				}
			}
			byDay, err := sumRunCostByDay(ctx, svc, run.ID, created)
			if err != nil {
				t.Fatalf("sumRunCostByDay: %v", err)
			}
			if len(byDay) != 2 || byDay["2026-05-01"] != 1.25 || byDay["2026-05-02"] != 2.5 {
				t.Fatalf("sumRunCostByDay = %+v, want 2026-05-01:1.25 and 2026-05-02:2.5", byDay)
			}
		})
	}
}

// A legacy run's cost beyond float64 is refused at the read, never bucketed
// as zero: sumRunCostByDay reports the trail corrupted, so the caller keeps
// the partial sum out of the cache.
func TestSumRunCostByDay_RefusesALegacyCostBeyondFloat64(t *testing.T) {
	ctx := context.Background()
	rs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	svc := newTestRunviewService(t, "", runview.WithStore(rs))
	run, err := rs.CreateRun(ctx, "run-cost", "wf", nil)
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	created := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	for _, cost := range []any{1.25, json.Number("1e400")} {
		if _, err := rs.AppendEvent(ctx, run.ID, store.Event{Type: store.EventNodeFinished, Timestamp: created, Data: map[string]any{"_cost_usd": cost}}); err != nil {
			t.Fatalf("AppendEvent %v: %v", cost, err)
		}
	}
	byDay, err := sumRunCostByDay(ctx, svc, run.ID, created)
	if !errors.Is(err, store.ErrEventsCorrupted) || !strings.Contains(err.Error(), "1e400") {
		t.Fatalf("sumRunCostByDay = %v, %v; want ErrEventsCorrupted naming 1e400", byDay, err)
	}
}
