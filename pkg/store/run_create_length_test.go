package store

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// A run this store cannot stream must never be created: the ID bound the
// stream open enforces binds creation too (a 256-byte multi-byte ID would
// otherwise be created here and refused by every event or log stream).
func TestCreateRunRefusesAnIDTooLongForItsStreams(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.CreateRun(t.Context(), strings.Repeat("é", 128), "wf", nil)
	if !errors.Is(err, ErrInvalidRunDataIdentity) || !errors.Is(err, ErrInvalidRunID) {
		t.Fatalf("CreateRun = %v, want ErrInvalidRunDataIdentity and ErrInvalidRunID", err)
	}
	if _, err := s.CreateRun(t.Context(), strings.Repeat("é", 125), "wf", nil); err != nil {
		t.Fatalf("a 250-byte ID is legal: %v", err)
	}
}

// A run CreateRun creates leaves room for the ".lock" git writes beside the
// run's storage branch (refs/heads/iterion/run/<id>): 250 bytes are created,
// 251 are refused at creation, typed, the refusal naming the limit and why. A run
// already stored under an ID of 251 to 255 bytes — the file name bound, which
// every read and write keeps — stays readable, writable and deletable.
func TestCreateRunBoundsANewRunIDBelowItsBranchLockName(t *testing.T) {
	s := tmpStore(t)
	ctx := t.Context()
	if _, err := s.CreateRun(ctx, strings.Repeat("r", maxNewRunIDBytes), "wf", nil); err != nil {
		t.Fatalf("CreateRun of a %d-byte ID = %v, want it created", maxNewRunIDBytes, err)
	}
	for _, n := range []int{maxNewRunIDBytes + 1, maxFilesystemRunIDBytes} {
		id := strings.Repeat("n", n)
		_, err := s.CreateRun(ctx, id, "wf", nil)
		if !errors.Is(err, ErrInvalidRunID) || !errors.Is(err, ErrInvalidRunDataIdentity) {
			t.Fatalf("CreateRun of a %d-byte ID = %v, want ErrInvalidRunID and ErrInvalidRunDataIdentity", n, err)
		}
		for _, want := range []string{strconv.Itoa(n) + " bytes", "(" + strconv.Itoa(maxNewRunIDBytes) + ")", "iterion/run/<id>", "<id>.lock"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("the refusal of a %d-byte ID says %q, want it to name %q", n, err, want)
			}
		}
		if _, statErr := os.Stat(filepath.Join(s.root, "runs", id)); !os.IsNotExist(statErr) {
			t.Fatalf("the refused creation of a %d-byte ID left its run directory: %v", n, statErr)
		}
	}

	for n := maxNewRunIDBytes + 1; n <= maxFilesystemRunIDBytes; n++ {
		id := strings.Repeat("o", n)
		storedUnder(t, s, id)
		if r, err := s.LoadRun(ctx, id); err != nil || r.ID != id {
			t.Fatalf("LoadRun of the stored %d-byte ID = (%v, %v), want the run", n, r, err)
		}
		if _, _, err := ObserveRun(ctx, s, id); err != nil {
			t.Fatalf("the read door on the stored %d-byte ID = %v, want the run", n, err)
		}
		if _, err := s.AppendEvent(ctx, id, Event{Type: EventRunStarted}); err != nil {
			t.Fatalf("AppendEvent on the stored %d-byte ID = %v, want it written", n, err)
		}
		if events, err := s.LoadEventsRange(ctx, id, 0, 0, 0); err != nil || len(events) != 1 {
			t.Fatalf("LoadEventsRange of the stored %d-byte ID = (%d events, %v), want the one written", n, len(events), err)
		}
		if err := s.DeleteRun(ctx, id); err != nil {
			t.Fatalf("DeleteRun of the stored %d-byte ID = %v, want it deleted", n, err)
		}
		if _, err := s.LoadRun(ctx, id); !errors.Is(err, ErrRunDeleted) {
			t.Fatalf("LoadRun of the deleted %d-byte ID = %v, want ErrRunDeleted", n, err)
		}
	}
}

// The birth path opens an ID-named lock file before publication: the new
// run's bound applies before that open, so an ID longer than a new run's may
// be is refused typed, not by the OS in its own words.
func TestBeginRunBirthRefusesAnIDTooLongForItsStreams(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []int{maxNewRunIDBytes + 1, 300} {
		id := strings.Repeat("x", n)
		ctx, _ := WithRunValueFormat(t.Context(), RunValueFormat{RunID: id, Format: LegacyValueFormat})
		b, err := s.BeginRunBirth(ctx, id)
		if err == nil {
			_ = b.Unlock()
			t.Fatalf("BeginRunBirth accepted a %d-byte ID", n)
		}
		if !errors.Is(err, ErrInvalidRunDataIdentity) || !errors.Is(err, ErrInvalidRunID) || !strings.Contains(err.Error(), "("+strconv.Itoa(maxNewRunIDBytes)+")") {
			t.Fatalf("BeginRunBirth of a %d-byte ID = %v, want ErrInvalidRunDataIdentity and ErrInvalidRunID naming the bound", n, err)
		}
		if _, statErr := os.Stat(filepath.Join(s.root, ".run-birth-locks", id)); !os.IsNotExist(statErr) {
			t.Fatalf("the refused birth of a %d-byte ID opened its birth lock: %v", n, statErr)
		}
	}
	id := strings.Repeat("x", maxNewRunIDBytes)
	ctx, _ := WithRunValueFormat(t.Context(), RunValueFormat{RunID: id, Format: LegacyValueFormat})
	b, err := s.BeginRunBirth(ctx, id)
	if err != nil {
		if errors.Is(err, ErrRunBirthUnavailable) {
			t.Skip("atomic birth publication is unavailable on this platform")
		}
		t.Fatalf("BeginRunBirth of a %d-byte ID = %v, want a reservation", maxNewRunIDBytes, err)
	}
	if err := b.Unlock(); err != nil {
		t.Fatalf("release the reservation: %v", err)
	}
}

// storedUnder writes, under id, the run.json of a finished run this store
// created under a short ID: a run an earlier binary stored under an ID a new
// run may no longer take.
func storedUnder(t *testing.T, s *FilesystemRunStore, id string) {
	t.Helper()
	ctx := t.Context()
	seed := "seed-" + strconv.Itoa(len(id))
	if _, err := s.CreateRun(ctx, seed, "wf", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateRunStatus(ctx, seed, RunStatusFinished, ""); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(s.runJSONPath(seed))
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	quoted, err := json.Marshal(id)
	if err != nil {
		t.Fatal(err)
	}
	doc["id"] = quoted
	raw, err = json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(s.runDir(id), dirPerm); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.runJSONPath(id), raw, filePerm); err != nil {
		t.Fatal(err)
	}
}

// The stream open refuses, before any syscall, a run ID longer than a file
// name may be — single-byte or multi-byte — typed ErrInvalidRunDataIdentity
// and ErrInvalidRunID and naming the bound, never the OS's ENAMETOOLONG. The
// refusal is the one every filesystem site shares (sanitizePathComponent).
func TestOpenFilesystemStreamRefusesAnIDLongerThanAFileName(t *testing.T) {
	s := tmpStore(t)
	for _, id := range []string{strings.Repeat("x", maxFilesystemRunIDBytes+1), strings.Repeat("é", 128), strings.Repeat("x", 4096)} {
		sel, observed, err := s.OpenFilesystemStream(t.Context(), id, FilesystemStreamOpenOptions{})
		if sel != nil || observed {
			t.Fatalf("OpenFilesystemStream of a %d-byte ID opened a selection (observed %v)", len(id), observed)
		}
		if !errors.Is(err, ErrInvalidRunDataIdentity) || !errors.Is(err, ErrInvalidRunID) || errors.Is(err, syscall.ENAMETOOLONG) {
			t.Fatalf("OpenFilesystemStream of a %d-byte ID = %v, want ErrInvalidRunDataIdentity and ErrInvalidRunID, not ENAMETOOLONG", len(id), err)
		}
		if want := strconv.Itoa(len(id)) + " bytes, longer than a file name may be (" + strconv.Itoa(maxFilesystemRunIDBytes) + ")"; !strings.Contains(err.Error(), want) {
			t.Fatalf("OpenFilesystemStream of a %d-byte ID says %q, want %q", len(id), err, want)
		}
	}
}
