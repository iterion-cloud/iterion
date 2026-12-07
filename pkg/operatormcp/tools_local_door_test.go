package operatormcp

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

// The local tools that read a run record (local_run_get, local_resume,
// local_run_cancel) read it through the door (store.ObserveRunFrom). The
// server holds a concrete filesystem store, so the witness is the one record
// a bare read served and the door refuses: a run whose deletion began, its
// marker sitting beside its record.

// deletionBegun writes a run's deletion marker beside its record: a
// deletion that wrote the marker and stopped before emptying the directory.
func deletionBegun(t *testing.T, st *store.FilesystemRunStore, runID string) {
	t.Helper()
	record := filepath.Join(st.Root(), "runs", runID, "run.json")
	if _, err := os.Stat(record); err != nil {
		t.Fatalf("fixture: the run's record is not where the store keeps it: %v", err)
	}
	if err := os.WriteFile(filepath.Join(st.Root(), "runs", runID, ".deleted"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if r, err := st.LoadRun(context.Background(), runID); err != nil || r == nil {
		t.Fatalf("fixture: a bare read of run %s beside its marker = %v; the witness needs the record a bare read served", runID, err)
	}
}

// TestLocalToolsRefuseARunWhoseDeletionBegan: each tool that reads a run
// refuses one whose deletion began, where a bare read answered its record:
// the get answers nothing, the resume judges no status, the cancel repairs
// nothing.
func TestLocalToolsRefuseARunWhoseDeletionBegan(t *testing.T) {
	s := newTestServer(t)
	st, err := s.store()
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, id := range []string{"run-get", "run-resume", "run-cancel"} {
		if _, err := st.CreateRun(ctx, id, "wf", nil); err != nil {
			t.Fatal(err)
		}
	}
	// Each run is one its tool would act on, had it read the record.
	if err := st.UpdateRunStatus(ctx, "run-resume", store.RunStatusFailedResumable, "boom"); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateRunStatus(ctx, "run-cancel", store.RunStatusRunning, ""); err != nil {
		t.Fatal(err)
	}
	if err := store.AsPIDStore(st).WritePIDFile("run-cancel", os.Getpid()); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"run-get", "run-resume", "run-cancel"} {
		deletionBegun(t, st, id)
	}

	text, isErr := call(t, s, "local_run_get", `{"run_id":"run-get"}`)
	if !isErr || !strings.Contains(text, "run was deleted") {
		t.Fatalf("local_run_get of a run whose deletion began = (isErr %v) %s, want the door's refusal", isErr, text)
	}
	text, isErr = call(t, s, "local_resume", `{"run_id":"run-resume"}`)
	if !isErr || !strings.Contains(text, "run was deleted") {
		t.Fatalf("local_resume of a run whose deletion began = (isErr %v) %s, want the door's refusal, not a judgment of its record", isErr, text)
	}
	text, isErr = call(t, s, "local_run_cancel", `{"run_id":"run-cancel"}`)
	if !isErr || !strings.Contains(text, "run was deleted") {
		t.Fatalf("local_run_cancel of a run whose deletion began = (isErr %v) %s, want the door's refusal, not a judgment of its record", isErr, text)
	}
	if pid, err := store.AsPIDStore(st).ReadPIDFile("run-cancel"); err != nil || pid == 0 {
		t.Fatalf("the refused cancel touched the run: its .pid reads %d (%v), want the one written", pid, err)
	}
}

// TestLocalReadToolsPlantNoLockFileForAnAbsentRun: `iterion mcp --read-only`
// creates nothing on disk (docs/mcp-server.md). The tools that read a run
// record observe its header without the run's write lock
// (store.LockFreeObservation): on an existing store, local_run_get under
// --read-only, and local_resume, asked about a run the store never held,
// answer not found and leave the store's lock files as they were. The door's
// default observation leaves one under the absent ID.
func TestLocalReadToolsPlantNoLockFileForAnAbsentRun(t *testing.T) {
	s := newTestServer(t)
	st, err := s.store()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateRun(context.Background(), "real", "wf", nil); err != nil {
		t.Fatal(err)
	}
	before := storetest.RunWriteLocks(t, s.StoreDir)
	if !slices.Equal(before, []string{"real"}) {
		t.Fatalf("fixture: the store holds lock files %v, want the one run's", before)
	}
	readOnly := &Server{StoreDir: s.StoreDir, WorkDir: t.TempDir(), ReadOnly: true}
	for _, c := range []struct {
		tool   string
		server *Server
	}{{"local_run_get", readOnly}, {"local_resume", s}} {
		text, isErr := call(t, c.server, c.tool, `{"run_id":"no-such-run"}`)
		if !isErr || !strings.Contains(text, "not found") {
			t.Fatalf("%s of a run the store never held = (isErr %v) %s, want the not-found refusal", c.tool, isErr, text)
		}
		if after := storetest.RunWriteLocks(t, s.StoreDir); !slices.Equal(after, before) {
			t.Fatalf("%s left the store's lock files %v, want %v: it took the run's write lock to observe an absent run", c.tool, after, before)
		}
	}
}
