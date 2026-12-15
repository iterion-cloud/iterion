package botreplay

import (
	"context"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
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

// TestRecordBirthKeepsTheLegacyRecordOfAnInputTheExactCodecRefuses: a
// scenario input the exact codec refuses (a string that is no UTF-8, a
// time.Time a YAML fixture decodes) is born on a legacy store (#3953), and
// Record's run is the record the creation spec's legacy birth of the same
// input gives (store.NewLegacyRunInvocation, Record's birth before the port),
// each such input as the legacy JSON record reads it back.
func TestRecordBirthKeepsTheLegacyRecordOfAnInputTheExactCodecRefuses(t *testing.T) {
	input := func() map[string]any {
		return map[string]any{"diff": "caf\xe9", "at": time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)}
	}
	ctx := context.Background()
	born := func(birth func(store.RunStore) error) *store.Run {
		t.Helper()
		st, err := store.New(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if err := birth(st); err != nil {
			t.Fatalf("birth: %v", err)
		}
		_, r, err := store.ObserveRun(ctx, st, "record-bot-case")
		if err != nil {
			t.Fatalf("ObserveRun: %v", err)
		}
		return r
	}
	got := born(func(st store.RunStore) error {
		preparation, err := recordLaunch(ctx, &store.Run{ID: "record-bot-case", WorkflowName: "wf", Inputs: input()})
		if err != nil {
			return err
		}
		_, err = store.PrepareRunInvocation(ctx, st, preparation)
		return err
	})
	want := born(func(st store.RunStore) error {
		_, err := store.PrepareRunInvocation(ctx, st, store.NewLegacyRunInvocation{Spec: store.RunCreateSpec{ID: "record-bot-case", WorkflowName: "wf", Inputs: input()}})
		return err
	})
	if got.Inputs["diff"] != "caf\uFFFD" || got.Inputs["at"] != "2024-01-02T03:04:05Z" {
		t.Fatalf("the record's run reads inputs %q, want them as a legacy record reads them back", got.Inputs)
	}
	storetest.RequireSameRunRecord(t, want, got)
}
