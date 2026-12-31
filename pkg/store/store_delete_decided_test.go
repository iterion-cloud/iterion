package store

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// refuseRemovalOf makes removeRunEntry refuse path with cause, as the
// platform refuses the removal of an entry a handle or a permission holds
// (Unix removes a held file, so the refusal is staged here). The returned
// func lets the entry go.
func refuseRemovalOf(t *testing.T, path string, cause error) (release func()) {
	t.Helper()
	orig := removeRunEntry
	removeRunEntry = func(p string) error {
		if p == path {
			return cause
		}
		return orig(p)
	}
	release = func() { removeRunEntry = orig }
	t.Cleanup(release)
	return release
}

// requireEntry stands: stat must find path.
func requireEntry(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("entry %s is gone: %v", path, err)
	}
}

// requireNoEntry fails when stat finds path.
func requireNoEntry(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("entry %s stands (stat err=%v), want it gone", path, err)
	}
}

// finishedRun seeds a finished run with one event.
func finishedRun(t *testing.T, s *FilesystemRunStore, ctx context.Context, id string) {
	t.Helper()
	if _, err := s.CreateRun(ctx, id, "wf", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendEvent(ctx, id, Event{Type: EventNodeStarted, Timestamp: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateRunStatus(ctx, id, RunStatusFinished, ""); err != nil {
		t.Fatal(err)
	}
}

// requireRefusedDecidedDelete fails unless the decided delete of id answered
// finished=false and a refusal wrapping ErrRunNotFound.
func requireRefusedDecidedDelete(t *testing.T, s *FilesystemRunStore, ctx context.Context, id string) {
	t.Helper()
	finished, err := s.DeleteDecidedRun(ctx, id)
	if finished || !errors.Is(err, ErrRunNotFound) {
		t.Fatalf("DeleteDecidedRun on %s = (%v, %v), want (false, a refusal wrapping %v)", id, finished, err, ErrRunNotFound)
	}
}

// TestDeleteDecidedRunFinishesAStoppedDeletion: a delete that stopped at an
// entry the platform refused to remove leaves its marker beside the record.
// The decided delete answers that refusal again while the entry stands,
// reporting nothing finished; once the entry goes it removes the record and
// the entry, leaves the marker as it was written, frees the run's credential
// slot as any delete does, and has nothing left on the next call.
func TestDeleteDecidedRunFinishesAStoppedDeletion(t *testing.T) {
	ctx := context.Background()
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	finishedRun(t, s, ctx, "r1")
	if _, err := s.ReserveCredSlot(ctx, "fp-decided", "r1", 1); err != nil {
		t.Fatal(err)
	}
	record, events := s.runJSONPath("r1"), filepath.Join(s.runDir("r1"), "events.jsonl")
	marker := filepath.Join(s.runDir("r1"), deletionMarkerName)
	release := refuseRemovalOf(t, events, fs.ErrPermission)
	if err := s.DeleteRun(ctx, "r1"); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("fixture: DeleteRun with a refused entry = %v, want the entry's refusal", err)
	}
	requireEntry(t, record)
	requireEntry(t, marker)
	written, err := os.ReadFile(marker)
	if err != nil {
		t.Fatal(err)
	}
	if held, err := s.HasCredSlotHolders(ctx, "fp-decided"); err != nil || !held {
		t.Fatalf("fixture: the stopped delete freed the run's slot (held=%v, %v)", held, err)
	}

	finished, err := s.DeleteDecidedRun(ctx, "r1")
	if finished || !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("DeleteDecidedRun while the entry is still refused = (%v, %v), want (false, the entry's refusal)", finished, err)
	}
	requireEntry(t, record)

	release()
	finished, err = s.DeleteDecidedRun(ctx, "r1")
	if err != nil || !finished {
		t.Fatalf("DeleteDecidedRun on the stopped deletion = (%v, %v), want it finished", finished, err)
	}
	requireNoEntry(t, record)
	requireNoEntry(t, events)
	requireEntry(t, marker)
	if after, err := os.ReadFile(marker); err != nil || string(after) != string(written) {
		t.Fatalf("the marker the stopped delete wrote was rewritten (%q -> %q, %v)", written, after, err)
	}
	if held, err := s.HasCredSlotHolders(ctx, "fp-decided"); err != nil || held {
		t.Fatalf("the call that finished the deletion left the run's slot held (held=%v, %v)", held, err)
	}

	finished, err = s.DeleteDecidedRun(ctx, "r1")
	if err != nil || finished {
		t.Fatalf("DeleteDecidedRun on the complete tombstone = (%v, %v), want (false, nil): nothing to finish", finished, err)
	}
	if _, err := s.LoadRun(ctx, "r1"); !errors.Is(err, ErrRunDeleted) {
		t.Fatalf("LoadRun after the decided delete = %v, want the tombstone's ErrRunDeleted", err)
	}
}

// TestDeleteDecidedRunRefusesAnIDWhoseMarkerIsGone: the marker is the only
// anchor of a decided deletion. A live run, an ID no run ever held and an ID
// whose tombstone a prune reaped are each refused with ErrRunNotFound before
// anything is read of them or removed, no tombstone is planted, and the ID
// stays (or becomes) free for a birth. A complete tombstone is nothing to do:
// it is left byte for byte as it stands.
func TestDeleteDecidedRunRefusesAnIDWhoseMarkerIsGone(t *testing.T) {
	ctx := context.Background()
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	finishedRun(t, s, ctx, "live")
	requireRefusedDecidedDelete(t, s, ctx, "live")
	if _, err := s.LoadRun(ctx, "live"); err != nil {
		t.Fatalf("the live run does not load after the refused decided delete: %v", err)
	}
	if events, err := s.LoadEvents(ctx, "live"); err != nil || len(events) != 1 {
		t.Fatalf("the live run's events after the refused decided delete = %d, %v; want 1, nil", len(events), err)
	}

	requireRefusedDecidedDelete(t, s, ctx, "never")
	requireNoEntry(t, filepath.Join(s.runDir("never"), deletionMarkerName))
	if _, err := s.CreateRun(ctx, "never", "wf", nil); err != nil {
		t.Fatalf("CreateRun under an ID the decided delete was refused on: %v", err)
	}

	finishedRun(t, s, ctx, "done")
	if err := s.DeleteRun(ctx, "done"); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(s.runDir("done"), deletionMarkerName)
	written, err := os.ReadFile(marker)
	if err != nil {
		t.Fatal(err)
	}
	if finished, err := s.DeleteDecidedRun(ctx, "done"); err != nil || finished {
		t.Fatalf("DeleteDecidedRun on a complete tombstone = (%v, %v), want (false, nil)", finished, err)
	}
	if after, err := os.ReadFile(marker); err != nil || string(after) != string(written) {
		t.Fatalf("the complete tombstone was rewritten (%q -> %q, %v)", written, after, err)
	}

	if n, err := s.PruneDeletionMarkers(ctx, time.Now().Add(time.Hour)); err != nil || n < 1 {
		t.Fatalf("PruneDeletionMarkers(future cutoff) = (%d, %v), want at least one tombstone reaped", n, err)
	}
	requireRefusedDecidedDelete(t, s, ctx, "done")
	requireNoEntry(t, filepath.Join(s.runDir("done"), deletionMarkerName))
	if _, err := s.LoadRun(ctx, "done"); !errors.Is(err, ErrRunNotFound) {
		t.Fatalf("LoadRun after the prune and the refused decided delete = %v, want ErrRunNotFound", err)
	}
	if _, err := s.CreateRun(ctx, "done", "wf", nil); err != nil {
		t.Fatalf("CreateRun under the reaped ID after the refused decided delete: %v", err)
	}
}

// TestDeleteDecidedRunConsultsNoBindingTheContextCarries: the read door
// refuses a deleted run, so no caller holds a binding for it, and a context
// bound to the run before its deletion (the origin an HTTP action was
// admitted on), or to another birth of its ID, is no verdict on the
// deletion. A delete bound to the run answers the deletion of a record-free
// tombstone (boundDeletionAbsence); the decided delete finishes it all the
// same, the binding left alone.
func TestDeleteDecidedRunConsultsNoBindingTheContextCarries(t *testing.T) {
	for _, tc := range []struct {
		name string
		bind func(t *testing.T, ctx context.Context, r *Run) context.Context
	}{
		{"bound to the deleted run", func(t *testing.T, ctx context.Context, r *Run) context.Context {
			t.Helper()
			binding, err := CaptureRunDataBinding(RunDataHeader{RunID: r.ID, Format: ValueFormat(r.FormatVersion), Protocol: r.DataProtocol, BirthID: r.BirthID})
			if err != nil {
				t.Fatal(err)
			}
			bound, err := WithRunDataBinding(ctx, binding)
			if err != nil {
				t.Fatal(err)
			}
			return bound
		}},
		{"bound to another birth of the ID", func(t *testing.T, ctx context.Context, r *Run) context.Context {
			t.Helper()
			header := RunDataHeader{RunID: r.ID, Format: ValueFormat(r.FormatVersion), Protocol: r.DataProtocol, BirthID: r.BirthID + "-stale"}
			binding, err := CaptureRunDataBinding(header)
			if err != nil {
				t.Fatal(err)
			}
			bound, err := WithRunDataBinding(ctx, binding)
			if err != nil {
				t.Fatal(err)
			}
			return bound
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			s, err := New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			finishedRun(t, s, ctx, "r1")
			r, err := s.LoadRun(ctx, "r1")
			if err != nil {
				t.Fatal(err)
			}
			bound := tc.bind(t, ctx, r)
			// The event log and the record sort before turns/: the delete
			// removes them first and stops at the directory.
			turns := filepath.Join(s.runDir("r1"), "turns")
			if err := os.MkdirAll(turns, dirPerm); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(turns, "0001.json"), []byte("{}"), filePerm); err != nil {
				t.Fatal(err)
			}
			release := refuseRemovalOf(t, turns, fs.ErrPermission)
			if err := s.DeleteRun(ctx, "r1"); !errors.Is(err, fs.ErrPermission) {
				t.Fatalf("fixture: DeleteRun with a refused entry = %v, want the entry's refusal", err)
			}
			requireNoEntry(t, s.runJSONPath("r1"))
			requireEntry(t, filepath.Join(s.runDir("r1"), deletionMarkerName))
			if _, boundNow := RunDataBindingFrom(bound); !boundNow {
				t.Fatal("fixture: the context carries no binding")
			}
			if err := s.DeleteRun(bound, "r1"); !errors.Is(err, ErrRunDeleted) {
				t.Fatalf("fixture premise: a bound DeleteRun of the record-free tombstone = %v, want ErrRunDeleted", err)
			}
			requireEntry(t, turns)
			release()

			finished, err := s.DeleteDecidedRun(bound, "r1")
			if err != nil || !finished {
				t.Fatalf("DeleteDecidedRun under a bound context = (%v, %v), want it finished", finished, err)
			}
			requireNoEntry(t, turns)
			requireEntry(t, filepath.Join(s.runDir("r1"), deletionMarkerName))
		})
	}
}
