package exactbirths_test

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/migrate/preflight"
	"github.com/iterion-cloud/iterion/pkg/migrate/steps/exactbirths"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// A run directory can lose its document with or without a deletion marker.
// The directory alone cannot tell the census how the data was encoded.
func TestRunDirectoryWithoutDocument(t *testing.T) {
	e := fsBackend{}.new(t)
	seedDrained(t, e)
	clean := mustCensus(t, e)
	add := func(id string, files ...string) {
		t.Helper()
		dir := filepath.Join(e.locator, store.FSRunsDir, id)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		for _, name := range files {
			if err := os.WriteFile(filepath.Join(dir, name), []byte("unread payload"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	add("empty")
	add("locks", ".lock", ".worktree-lifecycle.lock")
	add("gone", store.FSRunDeletionMarker, ".lock")
	add("marker", store.FSRunDeletionMarker)
	if got := mustCensus(t, e); got.Fingerprint != clean.Fingerprint {
		t.Fatal("empty, locked or fully deleted directories changed the run count")
	}

	before := mustEntry(t, e)
	add("a-missing", ".lock", "events.jsonl", "notes.jsonl")
	add("c-partial", store.FSRunDeletionMarker, ".lock")
	add(filepath.Join("c-partial", "artifact_files-v2"), "report.txt")
	add("d-data", "events.lock")
	add(filepath.Join("e-dir", ".record.lock"), "events.jsonl")
	step := exactbirths.Step{}
	if _, err := step.ApplyCensused(t.Context(), e.handles.Target(), 0, clean.Fingerprint); !errors.Is(err, migrate.ErrSnapshotMoved) || !errors.Is(err, exactbirths.ErrNotDrained) {
		t.Fatalf("apply must refuse the newly orphaned data: %v", err)
	}
	if _, err := apply(t, e, withToken, false); !errors.Is(err, exactbirths.ErrNotDrained) {
		t.Fatalf("the migration runner accepted the changed store or reported the wrong refusal: %v", err)
	}
	if after := mustEntry(t, e); canon(t, after) != canon(t, before) {
		t.Fatal("a refused apply changed the ledger entry")
	}

	e.writeRun(t, runDoc{id: "b-live", status: store.RunStatusRunning})
	_, err := census(t, e)
	nd := notDrained(t, err)
	want := []string{"run-dir:a-missing", "run:b-live", "run-dir:c-partial", "run-dir:d-data", "run-dir:e-dir"}
	if got := offenders(nd); !slices.Equal(got, want) {
		t.Fatalf("offenders = %v, want %v", got, want)
	}
	for i, entry := range []string{"events.jsonl", "", "artifact_files-v2", "events.lock", ".record.lock"} {
		if entry != "" && (!strings.Contains(nd.Offenders[i].Detail, entry) || !strings.Contains(nd.Offenders[i].Detail, store.FSRunDocument)) {
			t.Errorf("missing entry or document name in %v", nd.Offenders[i])
		}
	}
	if strings.Contains(err.Error(), "unread payload") {
		t.Fatal("the refusal included file contents")
	}
}

// Directory and entry names come from disk, even when they could never
// have been written by the run store. Preserve the ID in the structured
// answer but keep the human-readable refusal on one line.
func TestRunDirectoryWithoutDocumentQuotesNames(t *testing.T) {
	const id = "unrecognised\nrun"
	src := migrate.Source{Backend: migrate.BackendFS, FS: fstest.MapFS{
		store.FSRunsDir + "/" + id + "/entry\nname": {},
	}}
	_, err := (exactbirths.Step{}).Census(t.Context(), src)
	nd := notDrained(t, err)
	if len(nd.Offenders) != 1 || nd.Offenders[0].Name != id || strings.ContainsAny(err.Error(), "\r\n") {
		t.Errorf("unexpected directory diagnostic %q", err)
	}
}

func TestRunDirectoryWithoutDocumentBrokenLink(t *testing.T) {
	e := fsBackend{}.new(t)
	dir := filepath.Join(e.locator, store.FSRunsDir, "broken")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing-file", filepath.Join(dir, store.FSRunDocument)); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	_, err := census(t, e)
	nd := notDrained(t, err)
	if len(nd.Offenders) != 1 || nd.Offenders[0].Name != "broken" || !strings.Contains(nd.Offenders[0].Detail, "no readable run.json") {
		t.Errorf("expected a missing readable document, got %v", nd)
	}
}

type unreadableRunDir struct{ fs.FS }

func (f unreadableRunDir) ReadDir(name string) ([]fs.DirEntry, error) {
	if name == store.FSRunsDir+"/unreadable" {
		return nil, fs.ErrPermission
	}
	return fs.ReadDir(f.FS, name)
}

func TestRunDirectoryWithoutDocumentMustBeListable(t *testing.T) {
	e := fsBackend{}.new(t)
	if err := os.Mkdir(filepath.Join(e.locator, store.FSRunsDir, "unreadable"), 0o700); err != nil {
		t.Fatal(err)
	}
	e.writeRun(t, runDoc{id: "valid", status: store.RunStatusFinished})
	src := e.handles.Source()
	src.FS = unreadableRunDir{src.FS}
	// Document-only callers can still read the other runs without
	// listing this directory. The Exact census must inspect it.
	var ids []string
	err := preflight.EachRunDocument(t.Context(), src, func(d preflight.RunDocument) error {
		ids = append(ids, d.ID)
		return nil
	})
	if err != nil || !slices.Equal(ids, []string{"valid"}) {
		t.Fatalf("document walk = %q, %v, want only valid", ids, err)
	}
	if _, err := (exactbirths.Step{}).Census(t.Context(), src); !errors.Is(err, fs.ErrPermission) || !strings.Contains(err.Error(), "unreadable") {
		t.Fatalf("want the directory and its read error, got %v", err)
	}
}
