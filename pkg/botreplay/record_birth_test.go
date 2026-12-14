package botreplay

import (
	"context"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// bornRecordRun births a record's run (recordLaunch, then the birth Record
// makes of it) into a fresh filesystem store and reads it back through the
// read door.
func bornRecordRun(t *testing.T, policy func(store.RunStore)) *store.Run {
	t.Helper()
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if policy != nil {
		policy(st)
	}
	ctx := context.Background()
	preparation, err := recordLaunch(ctx, &store.Run{ID: "record-bot-case", WorkflowName: "wf", Inputs: map[string]any{"diff": "x", "n": 2}})
	if err != nil {
		t.Fatalf("recordLaunch: %v", err)
	}
	invocation, err := store.PrepareRunInvocation(ctx, st, preparation)
	if err != nil {
		t.Fatalf("the birth of recordLaunch's preparation: %v", err)
	}
	if invocation.Run == nil || invocation.Context == nil {
		t.Fatalf("the birth returned run %v context %v, want the born run and its context", invocation.Run, invocation.Context)
	}
	_, got, err := store.ObserveRun(ctx, st, "record-bot-case")
	if err != nil {
		t.Fatalf("ObserveRun: %v", err)
	}
	if got.WorkflowName != "wf" || got.Inputs["diff"] != "x" || got.ParentRunID != "" {
		t.Fatalf("the record's run reads workflow %q inputs %v parent %q, want a root of workflow wf carrying the scenario's input", got.WorkflowName, got.Inputs, got.ParentRunID)
	}
	return got
}

// TestRecordBirthIsLegacyOnALegacyStore: Record's run is born through the
// launch preimage port (recordLaunch) under its store's policy, which in a
// build without the iterion_exact tag births legacy.
func TestRecordBirthIsLegacyOnALegacyStore(t *testing.T) {
	got := bornRecordRun(t, nil)
	if store.ValueFormat(got.FormatVersion) != store.LegacyValueFormat || got.BirthBudget != nil {
		t.Fatalf("the record's run reads format %d birth budget %+v, want a legacy birth", got.FormatVersion, got.BirthBudget)
	}
}
