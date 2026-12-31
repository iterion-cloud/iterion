package server

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// The response says what the log alone said until now (#4819): a run whose
// cost scan failed is counted, so the dashboard knows the figure is partial.
func TestAggregateRunStatsCountsARunWhoseCostScanFailed(t *testing.T) {
	created := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name      string
		status    store.RunStatus
		breakScan func(t *testing.T, rs store.RunStore, root string, runID string)
		wantCount int
	}{
		{"a terminal run, a legacy cost refused at the read", store.RunStatusFinished,
			refuseACost, 1},
		{"a running run, a legacy cost refused at the read", store.RunStatusRunning,
			refuseACost, 1},
		{"a terminal run, an events file that cannot be read", store.RunStatusFinished,
			anUnreadableEventsFile, 1},
		{"a terminal run whose scan succeeds", store.RunStatusFinished,
			func(*testing.T, store.RunStore, string, string) {}, 0},
		{"a running run whose scan succeeds", store.RunStatusRunning,
			func(*testing.T, store.RunStore, string, string) {}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			rs, err := store.New(root)
			if err != nil {
				t.Fatalf("store.New: %v", err)
			}
			svc := newTestRunviewService(t, "", runview.WithStore(rs))
			run := seedCostRun(t, rs, "run-cost", "wf", tc.status, created, 1.25)
			tc.breakScan(t, rs, root, run.ID)
			var alerts bytes.Buffer
			out := aggregateRunStats(context.Background(), svc, []runview.RunSummary{summaryOf(run)}, 30, newRunStatsCache(), iterlog.New(iterlog.LevelWarn, &alerts))
			if out.PartialCostRuns != tc.wantCount {
				t.Fatalf("PartialCostRuns = %d, want %d (cost shown %v)", out.PartialCostRuns, tc.wantCount, out.TotalCostUSD)
			}
		})
	}
}

// The count is per run, not a flag: one clean run beside two refused ones
// makes two.
func TestAggregateRunStatsCountsPartialRunsPerRun(t *testing.T) {
	root := t.TempDir()
	rs, err := store.New(root)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	svc := newTestRunviewService(t, "", runview.WithStore(rs))
	created := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	clean := seedCostRun(t, rs, "run-clean", "wf", store.RunStatusFinished, created, 1.25)
	refusedA := seedCostRun(t, rs, "run-refused-a", "wf", store.RunStatusFinished, created, 1.25)
	refuseACost(t, rs, root, refusedA.ID)
	refusedB := seedCostRun(t, rs, "run-refused-b", "wf", store.RunStatusFinished, created, 1.25)
	refuseACost(t, rs, root, refusedB.ID)
	runs := []runview.RunSummary{summaryOf(clean), summaryOf(refusedA), summaryOf(refusedB)}

	out := aggregateRunStats(context.Background(), svc, runs, 30, newRunStatsCache(), iterlog.New(iterlog.LevelWarn, &bytes.Buffer{}))
	if out.TotalRuns != 3 || out.PartialCostRuns != 2 {
		t.Fatalf("three runs, two refused: total %d, partial %d — want 3 and 2", out.TotalRuns, out.PartialCostRuns)
	}
}

// A load the request abandons counts nothing: its context cancelled, the scan
// stopped — the run's trail is not what failed — and the next load that runs
// to its end counts it.
func TestAggregateRunStatsCountsNothingOfAnAbandonedScan(t *testing.T) {
	rs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	svc := newTestRunviewService(t, "", runview.WithStore(rs))
	created := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	run := seedCostRun(t, rs, "run-cost", "wf", store.RunStatusFinished, created, 1.25)
	refuseACost(t, rs, "", run.ID)
	cache := newRunStatsCache()
	logger := iterlog.New(iterlog.LevelWarn, &bytes.Buffer{})
	runs := []runview.RunSummary{summaryOf(run)}

	abandoned, cancel := context.WithCancel(context.Background())
	cancel()
	if out := aggregateRunStats(abandoned, svc, runs, 30, cache, logger); out.PartialCostRuns != 0 {
		t.Fatalf("an abandoned scan counted %d, want nothing", out.PartialCostRuns)
	}
	if out := aggregateRunStats(context.Background(), svc, runs, 30, cache, logger); out.PartialCostRuns != 1 {
		t.Fatalf("after the abandoned load, PartialCostRuns = %d, want the refusal counted", out.PartialCostRuns)
	}
}

// A failed scan is never cached, so every load counts the run anew until the
// scan heals; the load after the healing counts nothing.
func TestAggregateRunStatsCountsAPartialRunOnEveryLoadUntilItHeals(t *testing.T) {
	rs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	created := time.Now().Add(-time.Hour)
	run := seedCostRun(t, rs, "run-cost", "wf", store.RunStatusRunning, created, 1.25)
	var failing int32
	svc := newTestRunviewService(t, "", runview.WithStore(flakingScanStore{RunStore: rs, failing: &failing}))
	logger := iterlog.New(iterlog.LevelWarn, &bytes.Buffer{})
	cache := newRunStatsCache()
	runs := []runview.RunSummary{summaryOf(run)}
	load := func(scanFails bool) int {
		var v int32
		if scanFails {
			v = 1
		}
		atomic.StoreInt32(&failing, v)
		return aggregateRunStats(context.Background(), svc, runs, 30, cache, logger).PartialCostRuns
	}
	for i, step := range []struct {
		scanFails bool
		want      int
	}{
		{true, 1}, {true, 1}, // never cached: said on every load
		{false, 0}, // healed
		{true, 1},  // a new episode
	} {
		if got := load(step.scanFails); got != step.want {
			t.Fatalf("load %d (scan fails %v): PartialCostRuns = %d, want %d", i+1, step.scanFails, got, step.want)
		}
	}
}

// A silenced load (a nil logger) says nothing in the log and still counts:
// the response does not depend on the log.
func TestAggregateRunStatsCountsAPartialRunWithNoLogger(t *testing.T) {
	rs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	svc := newTestRunviewService(t, "", runview.WithStore(rs))
	run := seedCostRun(t, rs, "run-cost", "wf", store.RunStatusFinished, time.Now().Add(-time.Hour), 1.25)
	refuseACost(t, rs, "", run.ID)
	out := aggregateRunStats(context.Background(), svc, []runview.RunSummary{summaryOf(run)}, 30, newRunStatsCache(), nil)
	if out.PartialCostRuns != 1 {
		t.Fatalf("a silenced load: PartialCostRuns = %d, want the refusal counted", out.PartialCostRuns)
	}
}

// The studio reads the field by its name.
func TestStatsResponseNamesPartialCostRunsInJSON(t *testing.T) {
	b, err := json.Marshal(StatsResponse{PartialCostRuns: 2})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"partial_cost_runs":2`) {
		t.Fatalf("StatsResponse as JSON = %s, want it to carry partial_cost_runs", b)
	}
}

// A whole cost served from the cache is still whole: the second load of a
// terminal run reads no trail, and counts nothing.
func TestAggregateRunStatsCountsNothingOfACachedScan(t *testing.T) {
	rs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	var scans int32
	svc := newTestRunviewService(t, "", runview.WithStore(countingStore{RunStore: rs, scans: &scans}))
	run := seedCostRun(t, rs, "run-cost", "wf", store.RunStatusFinished, time.Now().Add(-time.Hour), 1.25)
	cache := newRunStatsCache()
	logger := iterlog.New(iterlog.LevelWarn, &bytes.Buffer{})
	runs := []runview.RunSummary{summaryOf(run)}
	for load := 1; load <= 2; load++ {
		out := aggregateRunStats(context.Background(), svc, runs, 30, cache, logger)
		if out.TotalCostUSD != 1.25 || out.PartialCostRuns != 0 {
			t.Fatalf("load %d: cost %v, PartialCostRuns %d — want 1.25 and nothing", load, out.TotalCostUSD, out.PartialCostRuns)
		}
	}
	if got := atomic.LoadInt32(&scans); got != 1 {
		t.Fatalf("two loads of a terminal run scanned %d time(s), want one: the second is the cached whole cost", got)
	}
}
