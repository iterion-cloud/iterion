package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// `iterion inspect` reads its run through the door (store.ObserveRun), and
// the events and interactions it shows next under the binding that read
// observed. The command opens its own store, so the witness of the read is
// the one record a bare read served and the door refuses on the filesystem
// store: a run whose deletion began, its marker sitting beside its record.
func TestInspectRefusesARunWhoseDeletionBegan(t *testing.T) {
	dir := t.TempDir()
	s, err := store.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := s.CreateRun(ctx, "run-begun", "wf", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendEvent(ctx, "run-begun", store.Event{Type: store.EventRunStarted, RunID: "run-begun"}); err != nil {
		t.Fatal(err)
	}
	record := filepath.Join(s.Root(), "runs", "run-begun", "run.json")
	if _, err := os.Stat(record); err != nil {
		t.Fatalf("fixture: the run's record is not where the store keeps it: %v", err)
	}
	if err := os.WriteFile(filepath.Join(s.Root(), "runs", "run-begun", ".deleted"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if r, err := s.LoadRun(ctx, "run-begun"); err != nil || r == nil {
		t.Fatalf("fixture: a bare read of the run beside its marker = %v; the witness needs the record a bare read served", err)
	}

	for name, opts := range map[string]InspectOptions{
		"json":         {RunID: "run-begun", StoreDir: dir, Events: true},
		"json --full":  {RunID: "run-begun", StoreDir: dir, Full: true},
		"human":        {RunID: "run-begun", StoreDir: dir, Events: true},
		"human --full": {RunID: "run-begun", StoreDir: dir, Full: true},
	} {
		var out bytes.Buffer
		format := OutputHuman
		if strings.HasPrefix(name, "json") {
			format = OutputJSON
		}
		err := RunInspect(opts, &Printer{Format: format, W: &out})
		if err == nil || !strings.Contains(err.Error(), "run was deleted") {
			t.Fatalf("inspect %s of a run whose deletion began = %v, printed %q; want the door's refusal", name, err, out.String())
		}
		if out.Len() != 0 {
			t.Fatalf("inspect %s printed %q before refusing the run", name, out.String())
		}
	}
}
