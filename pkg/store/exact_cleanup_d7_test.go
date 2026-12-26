//go:build iterion_exact

package store

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// The filesystem half of the Exact P10 cleanup gate: for each domain of
// ADR-181 D7's appendix (testdata/exact-layout-d7.tsv) that has a location
// under the FS protocol 1 column, the cleanup owner its "cleanup owner" cell
// names (DeleteRun, finished by the decided delete or the prune, which also
// reaps the tombstone) removes every byte protocol-1 birth A wrote there, and
// none of successor B's, born under the same run ID once A's tombstone is
// reaped. While A's cleanup is pending no birth takes the ID, and a deletion
// that stopped after its marker is finished by the next prune or the retried
// delete. The seq, IR, S3 objects and scratch rows have no FS location (their
// FS protocol 1 cell reads "none"); the Mongo store's gate holds them
// (pkg/store/mongo exact_cleanup_d7_test.go).

// exactCleanupRun is the run ID both births share.
const exactCleanupRun = "cleanup-run"

// fsCleanupWrite writes, bound to one birth, the record mark names in one
// domain of the run id.
type fsCleanupWrite func(ctx context.Context, s *FilesystemRunStore, id, mark string) error

// fsCleanupWrites are the writers of each payload domain, keyed by the D7
// row their record lands in.
var fsCleanupWrites = map[string]fsCleanupWrite{
	"events": func(ctx context.Context, s *FilesystemRunStore, id, mark string) error {
		_, err := s.AppendEvent(ctx, id, Event{Type: EventNodeStarted, NodeID: mark})
		return err
	},
	"logs": func(ctx context.Context, s *FilesystemRunStore, id, mark string) error {
		return s.AppendRunLog(ctx, id, 0, []byte(mark+"\n"))
	},
	"plans": func(ctx context.Context, s *FilesystemRunStore, id, mark string) error {
		_, _, err := s.AppendPlanSnapshot(ctx, id, PlanSnapshot{NodeID: mark, Timestamp: time.Unix(1, 0).UTC(), Todos: []PlanTodo{{Content: mark, Status: "pending"}}})
		return err
	},
	"notes": func(ctx context.Context, s *FilesystemRunStore, id, mark string) error {
		_, err := s.AppendRunNote(ctx, id, RunNote{Author: "a", Body: mark, Timestamp: time.Unix(1, 0).UTC()})
		return err
	},
	"inbox": func(ctx context.Context, s *FilesystemRunStore, id, mark string) error {
		return s.AppendQueuedMessage(ctx, id, QueuedUserMessage{ID: mark, RunID: id, Text: mark, QueuedAt: time.Unix(1, 0).UTC(), Status: QueuedMessageStatusQueued})
	},
	"artifacts": func(ctx context.Context, s *FilesystemRunStore, id, mark string) error {
		return s.WriteArtifact(ctx, &Artifact{RunID: id, NodeID: mark, Version: 0, Data: map[string]any{"mark": mark}})
	},
	"FS run files": func(ctx context.Context, s *FilesystemRunStore, id, mark string) error {
		dir, err := s.EnsureRunFilesDir(ctx, id)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dir, mark+".txt"), []byte(mark), 0o600)
	},
}

// fsCleanupDomains are the appendix rows with an FS protocol 1 location,
// each with what a birth writes in it: the run document is the birth's own
// run.json, and the birth root holds every payload domain at once.
var fsCleanupDomains = []struct {
	domain string
	write  fsCleanupWrite
}{
	{"run document", nil},
	{"events", fsCleanupWrites["events"]},
	{"logs", fsCleanupWrites["logs"]},
	{"plans", fsCleanupWrites["plans"]},
	{"notes", fsCleanupWrites["notes"]},
	{"inbox", fsCleanupWrites["inbox"]},
	{"artifacts", fsCleanupWrites["artifacts"]},
	{"FS run files", fsCleanupWrites["FS run files"]},
	{"FS .run-data-v1 root", func(ctx context.Context, s *FilesystemRunStore, id, mark string) error {
		for _, domain := range []string{"events", "logs", "plans", "notes", "inbox", "artifacts", "FS run files"} {
			if err := fsCleanupWrites[domain](ctx, s, id, mark); err != nil {
				return err
			}
		}
		return nil
	}},
}

// fsCleanupLocation is where birth r keeps the domain, as the appendix's FS
// protocol 1 cell spells it with r's run and birth IDs: a file, or a
// directory when the cell ends in a slash.
func fsCleanupLocation(t *testing.T, s *FilesystemRunStore, domain string, r *Run) string {
	t.Helper()
	cell := exactLayoutCells(t)[domain]["FS protocol 1"]
	if cell == "" || cell == "none" {
		t.Fatalf("%s: the D7 appendix locates no FS protocol 1 data (%q)", domain, cell)
	}
	rel := strings.ReplaceAll(strings.ReplaceAll(cell, "<run>", r.ID), "<birth>", r.BirthID)
	return filepath.Join(s.root, filepath.FromSlash(rel))
}

// fsCleanupFootprint reads every file at the location, keyed by its path
// relative to the store root: the bytes a birth holds in the domain. An
// absent location holds none.
func fsCleanupFootprint(t *testing.T, s *FilesystemRunStore, location string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(location, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(s.root, path)
		if err != nil {
			return err
		}
		out[filepath.ToSlash(rel)] = string(data)
		return nil
	})
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]string{}
	}
	if err != nil {
		t.Fatalf("read %s: %v", location, err)
	}
	return out
}

// fsCleanupBirth births run exactCleanupRun on protocol 1 in the exact
// format, writes mark in the domain bound to the birth, and answers the run,
// its binding and the footprint the write left at the domain's location.
func fsCleanupBirth(t *testing.T, s *FilesystemRunStore, ctx context.Context, domain string, write fsCleanupWrite, mark string) (*Run, context.Context, map[string]string) {
	t.Helper()
	r, err := s.CreateRunWithValueFormat(ctx, RunCreateSpec{ID: exactCleanupRun, WorkflowName: "wf", Format: ExactValueFormat, DataProtocol: IncarnationRunData})
	if err != nil {
		t.Fatalf("birth %s of %s: %v", mark, exactCleanupRun, err)
	}
	bound := bindFilesystemProtocolOne(t, ctx, r, ExactValueFormat)
	if write != nil {
		if err := write(bound, s, r.ID, mark); err != nil {
			t.Fatalf("birth %s's write in %s: %v", mark, domain, err)
		}
	}
	footprint := fsCleanupFootprint(t, s, fsCleanupLocation(t, s, domain, r))
	if len(footprint) == 0 {
		t.Fatalf("fixture: birth %s's write left nothing at the D7 location of %s", mark, domain)
	}
	return r, bound, footprint
}

// requireFSCleanupGone fails unless the domain's location holds nothing of
// birth a: the owner the appendix names removed every byte a wrote there.
func requireFSCleanupGone(t *testing.T, s *FilesystemRunStore, domain string, a *Run, when string) {
	t.Helper()
	owner := exactLayoutCells(t)[domain]["cleanup owner"]
	if left := fsCleanupFootprint(t, s, fsCleanupLocation(t, s, domain, a)); len(left) != 0 {
		t.Errorf("%s of birth %s %s: %d file(s) stand at its D7 location, which its cleanup owner (%s) removes: %v", domain, a.BirthID, when, len(left), owner, slices.Sorted(maps.Keys(left)))
	}
	if domain == "FS .run-data-v1 root" {
		runDir := filepath.Dir(filepath.Clean(fsCleanupLocation(t, s, domain, a)))
		if _, err := os.Lstat(runDir); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("the run directory %s of the protocol-1 data stands %s with no birth left in it (stat err=%v): a census reads it as a run holding incarnation data", runDir, when, err)
		}
	}
}

// requireFSCleanupIntact fails unless the domain's location holds, byte for
// byte, what birth b wrote there.
func requireFSCleanupIntact(t *testing.T, s *FilesystemRunStore, domain string, b *Run, want map[string]string, when string) {
	t.Helper()
	got := fsCleanupFootprint(t, s, fsCleanupLocation(t, s, domain, b))
	if len(got) != len(want) {
		t.Errorf("%s of successor %s %s: %d file(s), want its %d: %v", domain, b.BirthID, when, len(got), len(want), slices.Sorted(maps.Keys(got)))
		return
	}
	for path, data := range want {
		if got[path] != data {
			t.Errorf("%s of successor %s %s: %s changed or went (%q, want %q)", domain, b.BirthID, when, path, got[path], data)
		}
	}
}

// replayPredecessorCleanup runs every cleanup actor of the deleted birth a
// again once successor b holds the ID: the delete bound to a, the decided
// delete and the prune. Each is refused or finds nothing, and b's data in
// the domain stays as b wrote it.
func replayPredecessorCleanup(t *testing.T, s *FilesystemRunStore, ctx, boundA context.Context, domain string, b *Run, footprint map[string]string) {
	t.Helper()
	if err := s.DeleteRun(boundA, exactCleanupRun); !errors.Is(err, ErrRunDataIdentityChanged) {
		t.Errorf("the delete bound to the reaped birth, on its successor = %v, want ErrRunDataIdentityChanged", err)
	}
	if finished, err := s.DeleteDecidedRun(ctx, exactCleanupRun); finished || !errors.Is(err, ErrRunNotFound) {
		t.Errorf("the decided delete once the successor holds the ID = (%v, %v), want (false, ErrRunNotFound)", finished, err)
	}
	if n, err := s.PruneDeletionMarkers(ctx, time.Now().Add(time.Hour)); err != nil || n != 0 {
		t.Errorf("the prune once the successor holds the ID = (%d, %v), want (0, nil)", n, err)
	}
	requireFSCleanupIntact(t, s, domain, b, footprint, "after its predecessor's cleanup actors ran again")
}

// TestExactCleanupGateFilesystem is the gate's main path, one subtest per
// domain: A's bound delete tombstones the run and removes the domain, the
// decided delete finds nothing left, the prune reaps the tombstone; then B,
// born under the ID, keeps its own data through every cleanup actor of A.
func TestExactCleanupGateFilesystem(t *testing.T) {
	requireIncarnation(t)
	for _, d := range fsCleanupDomains {
		t.Run(d.domain, func(t *testing.T) {
			s, err := New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			a, boundA, _ := fsCleanupBirth(t, s, ctx, d.domain, d.write, "A")
			if err := s.DeleteRun(boundA, a.ID); err != nil {
				t.Fatalf("the bound delete of A: %v", err)
			}
			if _, err := s.LoadRun(boundA, a.ID); !errors.Is(err, ErrRunDeleted) {
				t.Errorf("A after its delete = %v, want its tombstone (ErrRunDeleted)", err)
			}
			requireFSCleanupGone(t, s, d.domain, a, "after its delete")
			if finished, err := s.DeleteDecidedRun(ctx, a.ID); finished || err != nil {
				t.Errorf("the decided delete after a completed delete = (%v, %v), want (false, nil): nothing left to finish", finished, err)
			}
			if n, err := s.PruneDeletionMarkers(ctx, time.Now().Add(time.Hour)); err != nil || n != 1 {
				t.Fatalf("the prune of A's tombstone = (%d, %v), want (1, nil)", n, err)
			}
			requireFSCleanupGone(t, s, d.domain, a, "after its delete and the prune")
			if _, err := os.Lstat(s.runDir(a.ID)); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("the run directory of A stands after the prune (stat err=%v)", err)
			}
			b, _, footprint := fsCleanupBirth(t, s, ctx, d.domain, d.write, "B")
			if b.BirthID == a.BirthID {
				t.Fatalf("the successor reuses A's birth %s", a.BirthID)
			}
			replayPredecessorCleanup(t, s, ctx, boundA, d.domain, b, footprint)
		})
	}
}

// The points where A's deletion stops in the gate's pending window.
const (
	// fsStopAfterMarker: the deletion wrote its marker and lost its process
	// before removing anything.
	fsStopAfterMarker = "after its marker"
	// fsStopAtRunJSON: the platform refused the removal of run.json
	// (removeRunEntry), once the birth root was gone.
	fsStopAtRunJSON = "at run.json"
	// fsStopAfterRunJSON: run.json went, then the deletion lost its process.
	fsStopAfterRunJSON = "after run.json"
)

// errFSDeletionLost is the deletion that loses its process once run.json
// went (fsStopAfterRunJSON).
var errFSDeletionLost = errors.New("the deletion lost its process once run.json went")

// stopFSDeletion leaves A's deletion of the run stopped at stop and reports
// whether A's data in the domain stands then: all of it after the marker
// alone, run.json alone at run.json (the birth root goes before it), none
// after run.json. The refused and the lost removals go through the store's
// removal seam (removeRunEntry), restored before it returns.
func stopFSDeletion(t *testing.T, s *FilesystemRunStore, boundA context.Context, a *Run, domain, stop string) (kept bool) {
	t.Helper()
	runJSON := s.runJSONPath(a.ID)
	switch stop {
	case fsStopAfterMarker:
		if err := os.WriteFile(filepath.Join(s.runDir(a.ID), deletionMarkerName), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		return true
	case fsStopAtRunJSON:
		release := refuseRemovalOf(t, runJSON, fs.ErrPermission)
		err := s.DeleteRun(boundA, a.ID)
		release()
		if !errors.Is(err, fs.ErrPermission) {
			t.Fatalf("the delete of A meant to stop at run.json = %v, want its refused removal", err)
		}
		return domain == "run document"
	case fsStopAfterRunJSON:
		orig := removeRunEntry
		removeRunEntry = func(p string) error {
			if err := orig(p); err != nil || p != runJSON {
				return err
			}
			return errFSDeletionLost
		}
		t.Cleanup(func() { removeRunEntry = orig })
		err := s.DeleteRun(boundA, a.ID)
		removeRunEntry = orig
		if !errors.Is(err, errFSDeletionLost) {
			t.Fatalf("the delete of A meant to stop once run.json went = %v, want %v", err, errFSDeletionLost)
		}
		return false
	}
	t.Fatalf("fixture: unknown stop %q", stop)
	return false
}

// requireFSCleanupStopped fails unless A's data in the domain is what its
// deletion stopped at leaves: every byte when kept, none otherwise.
func requireFSCleanupStopped(t *testing.T, s *FilesystemRunStore, domain string, a *Run, kept bool, footprint map[string]string, when string) {
	t.Helper()
	if kept {
		requireFSCleanupIntact(t, s, domain, a, footprint, when)
		return
	}
	requireFSCleanupGone(t, s, domain, a, when)
}

// TestExactCleanupGateFilesystemStoppedDeletion is the gate's pending
// window, one subtest per stop, finisher and domain: A's deletion stops
// after its marker, at run.json or once run.json went, leaving what it had
// not removed beside the marker. No birth takes the ID then, and the refused
// birth removes nothing of A. The next prune, or the retried (decided) delete
// followed by the prune, removes every byte of A in the domain, whether the
// birth root still stands or already went; B, born afterwards, keeps its own
// through every cleanup actor of A.
func TestExactCleanupGateFilesystemStoppedDeletion(t *testing.T) {
	requireIncarnation(t)
	for _, stop := range []string{fsStopAfterMarker, fsStopAtRunJSON, fsStopAfterRunJSON} {
		for _, finisher := range []string{"prune", "retried delete"} {
			for _, d := range fsCleanupDomains {
				t.Run(stop+"/"+finisher+"/"+d.domain, func(t *testing.T) {
					s, err := New(t.TempDir())
					if err != nil {
						t.Fatal(err)
					}
					ctx := context.Background()
					a, boundA, footprintA := fsCleanupBirth(t, s, ctx, d.domain, d.write, "A")
					kept := stopFSDeletion(t, s, boundA, a, d.domain, stop)
					requireFSCleanupStopped(t, s, d.domain, a, kept, footprintA, "after its deletion stopped "+stop)
					if b, err := s.CreateRunWithValueFormat(ctx, RunCreateSpec{ID: a.ID, WorkflowName: "wf", Format: ExactValueFormat, DataProtocol: IncarnationRunData}); err == nil {
						t.Fatalf("successor %s born while A's cleanup is pending", b.BirthID)
					}
					requireFSCleanupStopped(t, s, d.domain, a, kept, footprintA, "after a birth was refused over its pending cleanup")
					switch finisher {
					case "prune":
						if n, err := s.PruneDeletionMarkers(ctx, time.Now().Add(time.Hour)); err != nil || n != 1 {
							t.Fatalf("the prune of A's stopped deletion = (%d, %v), want (1, nil)", n, err)
						}
						requireFSCleanupGone(t, s, d.domain, a, "after the prune finished its stopped deletion")
					case "retried delete":
						// The deletion lost once run.json went left the marker
						// alone: a complete tombstone, nothing to finish.
						want := stop != fsStopAfterRunJSON
						if finished, err := s.DeleteDecidedRun(ctx, a.ID); finished != want || err != nil {
							t.Fatalf("the decided delete of A's stopped deletion = (%v, %v), want (%v, nil)", finished, err, want)
						}
						requireFSCleanupGone(t, s, d.domain, a, "after the decided delete finished its stopped deletion")
						if n, err := s.PruneDeletionMarkers(ctx, time.Now().Add(time.Hour)); err != nil || n != 1 {
							t.Fatalf("the prune after the decided delete = (%d, %v), want (1, nil)", n, err)
						}
						requireFSCleanupGone(t, s, d.domain, a, "after the decided delete and the prune")
					}
					b, _, footprint := fsCleanupBirth(t, s, ctx, d.domain, d.write, "B")
					replayPredecessorCleanup(t, s, ctx, boundA, d.domain, b, footprint)
				})
			}
		}
	}
}
