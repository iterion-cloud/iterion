package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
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
	}}, 30, nil, nil)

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

// A failed cost scan is never silent (#4643): the dashboard still answers,
// with the partial figure, so the log says so, naming the run and the cause —
// once per run version, since a failed scan is never cached and a terminal
// run is re-scanned on every dashboard load.
func TestAggregateRunStatsWarnsOncePerRunVersionOnAFailedCostScan(t *testing.T) {
	created := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name        string
		status      store.RunStatus
		breakScan   func(t *testing.T, rs store.RunStore, root string, runID string)
		shownCost   float64
		wantInAlert string
		// alerts is how many alerts one run version earns (0 for a scan
		// that succeeds: nothing is said of a whole cost).
		alerts int
	}{
		{"a terminal run, a legacy cost refused at the read", store.RunStatusFinished,
			refuseACost, 1.25, "1e400", 1},
		{"a running run, a legacy cost refused at the read", store.RunStatusRunning,
			refuseACost, 1.25, "1e400", 1},
		{"a terminal run, an events file that cannot be read", store.RunStatusFinished,
			anUnreadableEventsFile, 0, "permission denied", 1},
		{"a terminal run whose scan succeeds", store.RunStatusFinished,
			func(*testing.T, store.RunStore, string, string) {}, 1.25, "", 0},
		{"a running run whose scan succeeds", store.RunStatusRunning,
			func(*testing.T, store.RunStore, string, string) {}, 1.25, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			root := t.TempDir()
			rs, err := store.New(root)
			if err != nil {
				t.Fatalf("store.New: %v", err)
			}
			svc := newTestRunviewService(t, "", runview.WithStore(rs))
			run := seedCostRun(t, rs, "run-cost", "wf", tc.status, created, 1.25)
			tc.breakScan(t, rs, root, run.ID)
			var alerts bytes.Buffer
			logger := iterlog.New(iterlog.LevelWarn, &alerts)
			cache := newRunStatsCache()
			sum := summaryOf(run)
			load := func() StatsResponse {
				return aggregateRunStats(ctx, svc, []runview.RunSummary{sum}, 30, cache, logger)
			}

			// The dashboard answers with what the scan summed before failing.
			if out := load(); out.TotalCostUSD != tc.shownCost || len(out.Workflows) != 1 {
				t.Fatalf("first load = %+v, want the figure %v shown", out, tc.shownCost)
			}
			_ = load()
			got := alertLines(&alerts)
			if len(got) != tc.alerts {
				t.Fatalf("two loads of one run version = %q, want %d alert(s)", got, tc.alerts)
			}
			// The alert names the run in its own words: the store's error
			// carries the run's path too, so "run-cost" alone would pass.
			if tc.alerts > 0 && (!strings.Contains(got[0], "runs stats: run run-cost: the cost scan failed") || !strings.Contains(got[0], tc.wantInAlert)) {
				t.Fatalf("alert = %q, want it naming run-cost and %q", got[0], tc.wantInAlert)
			}

			// The run moves to a new version (a forced resume re-finishing it):
			// its scan fails anew, and is said anew.
			sum.UpdatedAt = sum.UpdatedAt.Add(time.Second)
			_ = load()
			if got := alertLines(&alerts); len(got) != 2*tc.alerts {
				t.Fatalf("after a new run version = %q, want %d alert(s)", got, 2*tc.alerts)
			}
		})
	}
}

// A load the request abandons says nothing: its context cancelled, the scan
// stopped — the run's trail is not what failed — and the version is still
// unsaid when a load that runs to its end finds the refusal.
func TestAggregateRunStatsSaysNothingOfAnAbandonedScan(t *testing.T) {
	rs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	svc := newTestRunviewService(t, "", runview.WithStore(rs))
	created := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	run := seedCostRun(t, rs, "run-cost", "wf", store.RunStatusFinished, created, 1.25)
	refuseACost(t, rs, "", run.ID)
	var alerts bytes.Buffer
	logger := iterlog.New(iterlog.LevelWarn, &alerts)
	cache := newRunStatsCache()
	runs := []runview.RunSummary{summaryOf(run)}

	abandoned, cancel := context.WithCancel(context.Background())
	cancel()
	_ = aggregateRunStats(abandoned, svc, runs, 30, cache, logger)
	if got := alertLines(&alerts); len(got) != 0 {
		t.Fatalf("an abandoned scan = %q, want nothing said", got)
	}
	_ = aggregateRunStats(context.Background(), svc, runs, 30, cache, logger)
	if got := alertLines(&alerts); len(got) != 1 || !strings.Contains(got[0], "1e400") {
		t.Fatalf("after the abandoned load = %q, want the refusal said once", got)
	}
}

// flakingScanStore fails every ScanEvents while failing is set, and reads
// the real store otherwise: a scan that fails, heals and fails again at the
// same run version.
type flakingScanStore struct {
	store.RunStore
	failing *int32
}

func (f flakingScanStore) ScanEvents(ctx context.Context, runID string, visit func(*store.Event) bool) error {
	if atomic.LoadInt32(f.failing) == 1 {
		return errors.New("scan boom")
	}
	return f.RunStore.ScanEvents(ctx, runID, visit)
}

// A failure after an intervening success is a new episode, said anew at the
// same version: "once per version" quiets a failure that persists across
// loads; it does not license a live run's version to go quiet for good.
func TestAggregateRunStatsSaysANewEpisodeOfAFailedScan(t *testing.T) {
	ctx := context.Background()
	rs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	created := time.Now().Add(-time.Hour)
	run := seedCostRun(t, rs, "run-cost", "wf", store.RunStatusRunning, created, 1.25)
	var failing int32
	svc := newTestRunviewService(t, "", runview.WithStore(flakingScanStore{RunStore: rs, failing: &failing}))
	var alerts bytes.Buffer
	logger := iterlog.New(iterlog.LevelWarn, &alerts)
	cache := newRunStatsCache()
	runs := []runview.RunSummary{summaryOf(run)}
	load := func(scanFails bool) {
		if scanFails {
			atomic.StoreInt32(&failing, 1)
		} else {
			atomic.StoreInt32(&failing, 0)
		}
		_ = aggregateRunStats(ctx, svc, runs, 30, cache, logger)
	}

	load(true)
	load(false)
	if got := alertLines(&alerts); len(got) != 1 {
		t.Fatalf("a failure then a healing = %q, want the one alert", got)
	}
	load(true)
	if got := alertLines(&alerts); len(got) != 2 {
		t.Fatalf("a failure after a healing = %q, want a new episode said anew", got)
	}
}

// A silenced load (a nil logger) marks nothing: the version is still unsaid
// when a load that can speak finds the same failure.
func TestAggregateRunStatsASilencedLoadMarksNothing(t *testing.T) {
	ctx := context.Background()
	rs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	svc := newTestRunviewService(t, "", runview.WithStore(rs))
	created := time.Now().Add(-time.Hour)
	run := seedCostRun(t, rs, "run-cost", "wf", store.RunStatusFinished, created, 1.25)
	refuseACost(t, rs, "", run.ID)
	cache := newRunStatsCache()
	runs := []runview.RunSummary{summaryOf(run)}
	_ = aggregateRunStats(ctx, svc, runs, 30, cache, nil)
	var alerts bytes.Buffer
	logger := iterlog.New(iterlog.LevelWarn, &alerts)
	_ = aggregateRunStats(ctx, svc, runs, 30, cache, logger)
	if got := alertLines(&alerts); len(got) != 1 || !strings.Contains(got[0], "1e400") {
		t.Fatalf("after a silenced load = %q, want the refusal said once", got)
	}
}

// Without a cache nothing remembers having warned: every load of a run
// whose cost scan fails says it again.
func TestAggregateRunStatsWarnsEveryLoadWithoutACache(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	rs, err := store.New(root)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	svc := newTestRunviewService(t, "", runview.WithStore(rs))
	created := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	run := seedCostRun(t, rs, "run-cost", "wf", store.RunStatusFinished, created, 1.25)
	refuseACost(t, rs, root, run.ID)
	var alerts bytes.Buffer
	logger := iterlog.New(iterlog.LevelWarn, &alerts)
	runs := []runview.RunSummary{summaryOf(run)}
	_ = aggregateRunStats(ctx, svc, runs, 30, nil, logger)
	_ = aggregateRunStats(ctx, svc, runs, 30, nil, logger)
	if got := alertLines(&alerts); len(got) != 2 {
		t.Fatalf("two loads without a cache = %q, want two alerts", got)
	}
}

// refuseACost appends a second node_finished event whose legacy cost is
// beyond float64: the scan visits every other event, then refuses the trail.
func refuseACost(t *testing.T, rs store.RunStore, _ string, runID string) {
	t.Helper()
	if _, err := rs.AppendEvent(context.Background(), runID, store.Event{
		Type: store.EventNodeFinished, Timestamp: time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC), Data: map[string]any{"_cost_usd": json.Number("1e400")},
	}); err != nil {
		t.Fatalf("AppendEvent 1e400: %v", err)
	}
}

// anUnreadableEventsFile strips the run's events.jsonl of its read bits: every
// read of the trail fails. Skipped where this user reads it anyway (root,
// Windows), as server_files_save_test does.
func anUnreadableEventsFile(t *testing.T, _ store.RunStore, root string, runID string) {
	t.Helper()
	p := filepath.Join(root, "runs", runID, "events.jsonl")
	if err := os.Chmod(p, 0o000); err != nil {
		t.Fatalf("chmod events.jsonl: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(p, 0o600) })
	if f, err := os.Open(p); err == nil {
		_ = f.Close()
		t.Skip("this user reads a file with no permission bits: nothing to make unreadable")
	}
}

func alertLines(buf *bytes.Buffer) []string {
	s := strings.TrimSpace(buf.String())
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}
