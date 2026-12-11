package runops

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// A run parked on a lost capacity place by a runner that still named the
// capped key in the run's Error. The runs.read tools answer an assistant's
// model, which administers no credential: none of them serves the key.
const (
	legacyParkKey   = "fp-capped-runops"
	legacyParkError = "parked: the capacity place its admission reserved on " + legacyParkKey +
		" was taken while the queue redelivered it — the run resumes by itself once a slot frees"
)

func seedLegacyParkedRun(t *testing.T, runError string, events ...store.Event) store.RunStore {
	t.Helper()
	ctx := context.Background()
	rs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	run, err := rs.CreateRun(ctx, "run-parked", "wf", nil)
	if err != nil {
		t.Fatal(err)
	}
	run.Status = store.RunStatusFailedResumable
	run.Error = runError
	if err := rs.SaveRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	for _, evt := range events {
		if _, err := rs.AppendEvent(ctx, run.ID, evt); err != nil {
			t.Fatal(err)
		}
	}
	return rs
}

func callRunOp(t *testing.T, rs store.RunStore, name, args string) string {
	t.Helper()
	raw, err := Call(context.Background(), rs, NewCapabilities(CapRunsRead), name, json.RawMessage(args))
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return string(raw)
}

func wantNoParkKey(t *testing.T, tool, out string) {
	t.Helper()
	if strings.Contains(out, legacyParkKey) {
		t.Fatalf("%s serves the capped key %q: %s", tool, legacyParkKey, out)
	}
	if !strings.Contains(out, "reserved on one of its capped credentials was taken") {
		t.Fatalf("%s no longer serves the park's sentence: %s", tool, out)
	}
}

func TestRunGet_LegacyParkErrorNamesNoKey(t *testing.T) {
	rs := seedLegacyParkedRun(t, legacyParkError)
	wantNoParkKey(t, "run_get", callRunOp(t, rs, "run_get", `{"run_id":"run-parked"}`))
}

func TestRunsList_LegacyParkErrorNamesNoKey(t *testing.T) {
	rs := seedLegacyParkedRun(t, legacyParkError)
	wantNoParkKey(t, "runs_list", callRunOp(t, rs, "runs_list", `{}`))
}

func TestRunEvents_LegacyParkErrorNamesNoKey(t *testing.T) {
	rs := seedLegacyParkedRun(t, "", store.Event{Type: store.EventRunFailed, Data: map[string]any{
		"code": string(store.FailureCredSlotWait), "error": legacyParkError,
	}})
	wantNoParkKey(t, "run_events", callRunOp(t, rs, "run_events", `{"run_id":"run-parked"}`))
}

// A live payload's string list (a store that hands the typed value back)
// goes through the same mask as a lone string.
func TestRunEvents_StringListNamesNoKey(t *testing.T) {
	got := projectRunEvent(&store.Event{Type: store.EventRunFailed, Data: map[string]any{
		"reason": []string{legacyParkError},
	}})
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	wantNoParkKey(t, "a projected string list", string(raw))
}
