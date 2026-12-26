package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// seedLegacySpendBeyondFloat64 writes a legacy run whose node "a" finishes
// declaring a spend beyond the float64 range, between two plain events.
func seedLegacySpendBeyondFloat64(t *testing.T) (string, *store.FilesystemRunStore) {
	t.Helper()
	dir := t.TempDir()
	s, err := store.New(dir)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	ctx := context.Background()
	if _, err := s.CreateRun(ctx, "r", "wf", nil); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	for _, evt := range []store.Event{
		{Type: store.EventNodeStarted, NodeID: "a"},
		{Type: store.EventNodeFinished, NodeID: "a", Data: map[string]any{"_tokens": json.Number("1e400"), "_cost_usd": 0.5}},
		{Type: store.EventRunFinished},
	} {
		if _, err := s.AppendEvent(ctx, "r", evt); err != nil {
			t.Fatalf("AppendEvent %s: %v", evt.Type, err)
		}
	}
	return dir, s
}

func wantSpendBeyondFloat64Refused(t *testing.T, what string, err error) {
	t.Helper()
	if !errors.Is(err, store.ErrEventsCorrupted) || !strings.Contains(err.Error(), "1e400") {
		t.Fatalf("%s = %v; want ErrEventsCorrupted naming 1e400, never a total that reads the spend as zero", what, err)
	}
}

// The report totals the spend node outputs declare: a legacy spend beyond
// float64 is refused, not totalled as zero.
func TestRunReport_RefusesALegacySpendBeyondFloat64(t *testing.T) {
	dir, _ := seedLegacySpendBeyondFloat64(t)
	var buf bytes.Buffer
	err := RunReport(ReportOptions{RunID: "r", StoreDir: dir, Output: dir + "/report.md"}, &Printer{W: &buf, Format: OutputJSON})
	wantSpendBeyondFloat64Refused(t, "RunReport", err)
}

// An execution's events feed its token and cost sums: a legacy spend beyond
// float64 is refused, not summed as zero.
func TestLoadExecEvents_RefusesALegacySpendBeyondFloat64(t *testing.T) {
	_, s := seedLegacySpendBeyondFloat64(t)
	exec := &runview.ExecutionState{IRNodeID: "a", BranchID: runview.MainBranch, FirstSeq: 0, LastSeq: 2}
	_, err := loadExecEvents(s, "r", exec)
	wantSpendBeyondFloat64Refused(t, "loadExecEvents", err)
}
