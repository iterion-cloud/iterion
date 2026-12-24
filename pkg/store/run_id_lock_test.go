package store

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// invalidIDDeadline bounds the answer to an ID the store cannot name a run by:
// a refusal made before any file is opened, never a lock retried on a name the
// OS refuses (10 s).
const invalidIDDeadline = time.Second

// TestRunWriteLockRefusesARunIDItCannotNameARunBy: the run write lock — the
// one every read and write under it takes — refuses, before it opens its
// ID-named file, an ID the store cannot name a run by: ErrInvalidRunID, the
// store's own refusal (a too-long ID is the store's bound, not the OS's
// ENAMETOOLONG), at once, and no lock file is created.
func TestRunWriteLockRefusesARunIDItCannotNameARunBy(t *testing.T) {
	s := tmpStore(t)
	for name, id := range malformedRunIDs {
		t.Run(name, func(t *testing.T) {
			start := time.Now()
			lock, err := s.acquireRunWriteLock(id)
			if lock != nil {
				_ = lock.Unlock()
			}
			if elapsed := time.Since(start); elapsed > invalidIDDeadline {
				t.Fatalf("acquireRunWriteLock(%.20q, %d bytes) answered after %s", id, len(id), elapsed)
			}
			if !errors.Is(err, ErrInvalidRunID) || errors.Is(err, syscall.ENAMETOOLONG) {
				t.Fatalf("acquireRunWriteLock(%.20q, %d bytes) = %v, want the store's refusal (%v), not the OS's", id, len(id), err, ErrInvalidRunID)
			}
		})
	}
	entries, err := os.ReadDir(filepath.Join(s.root, ".run-write-locks"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("the refused IDs left lock files: %v", entries)
	}
}

// TestAcquireFileLockRetryDoesNotRetryANameTheFileSystemRefuses: a lock file
// whose name the file system refuses is refused again on every attempt, so it
// is not retried for the timeout: the OS's refusal comes back at once,
// wrapped as ErrInvalidRunID.
func TestAcquireFileLockRetryDoesNotRetryANameTheFileSystemRefuses(t *testing.T) {
	path := filepath.Join(t.TempDir(), strings.Repeat("x", 300))
	start := time.Now()
	lock, err := acquireFileLockRetry(path, "a refused name", 5*time.Second)
	if lock != nil {
		_ = lock.Unlock()
		t.Fatal("a 300-byte lock file name was locked")
	}
	if elapsed := time.Since(start); elapsed > invalidIDDeadline {
		t.Fatalf("acquireFileLockRetry on a refused name answered after %s: %v", elapsed, err)
	}
	if !errors.Is(err, ErrInvalidRunID) || !lockNameRefused(err) {
		t.Fatalf("acquireFileLockRetry on a refused name = %v, want the OS's name refusal wrapped as %v", err, ErrInvalidRunID)
	}
}

// TestFilesystemStoreRefusesARunIDItCannotNameARunByAtEverySite: every
// filesystem store method that path-joins a run ID — under the run write lock
// or not — refuses an ID the store cannot name a run by with ErrInvalidRunID,
// within a second, never the OS's own words nor a run it looked for and did
// not find.
func TestFilesystemStoreRefusesARunIDItCannotNameARunByAtEverySite(t *testing.T) {
	s := tmpStore(t)
	ctx := context.Background()
	sites := map[string]func(id string) error{
		"LoadRun":         func(id string) error { _, err := s.LoadRun(ctx, id); return err },
		"LoadEvents":      func(id string) error { _, err := s.LoadEvents(ctx, id); return err },
		"LoadEventsRange": func(id string) error { _, err := s.LoadEventsRange(ctx, id, 0, 0, 10); return err },
		"ScanEvents": func(id string) error {
			return s.ScanEvents(ctx, id, func(*Event) bool { return true })
		},
		"AppendEvent":               func(id string) error { _, err := s.AppendEvent(ctx, id, Event{Type: EventRunStarted}); return err },
		"ListInteractions":          func(id string) error { _, err := s.ListInteractions(ctx, id); return err },
		"LoadInteraction":           func(id string) error { _, err := s.LoadInteraction(ctx, id, "i-1"); return err },
		"ListQueuedMessages":        func(id string) error { _, err := s.ListQueuedMessages(ctx, id); return err },
		"LoadPendingQueuedMessages": func(id string) error { _, err := s.LoadPendingQueuedMessages(ctx, id); return err },
		"AppendQueuedMessage": func(id string) error {
			return s.AppendQueuedMessage(ctx, id, QueuedUserMessage{ID: "m-1", RunID: id, Text: "hi"})
		},
		"ListAttachments": func(id string) error { _, err := s.ListAttachments(ctx, id); return err },
		"OpenAttachment": func(id string) error {
			rc, _, err := s.OpenAttachment(ctx, id, "n-1")
			if rc != nil {
				_ = rc.Close()
			}
			return err
		},
		"LoadArtifact":         func(id string) error { _, err := s.LoadArtifact(ctx, id, "node", 0); return err },
		"ListArtifactVersions": func(id string) error { _, err := s.ListArtifactVersions(ctx, id, "node"); return err },
		"ListRunFiles":         func(id string) error { _, err := s.ListRunFiles(ctx, id); return err },
		"OpenScratchBank": func(id string) error {
			rc, err := s.OpenScratchBank(ctx, id)
			if rc != nil {
				_ = rc.Close()
			}
			return err
		},
		"ReadRunLogRange": func(id string) error { _, err := s.ReadRunLogRange(ctx, id, 0, 10); return err },
		"RunLogSize":      func(id string) error { _, err := s.RunLogSize(ctx, id); return err },
		"LockRun": func(id string) error {
			lock, err := s.LockRun(ctx, id)
			if lock != nil {
				_ = lock.Unlock()
			}
			return err
		},
		"UpdateRunStatus":  func(id string) error { return s.UpdateRunStatus(ctx, id, RunStatusFinished, "") },
		"AddWatchedIssues": func(id string) error { _, err := s.AddWatchedIssues(ctx, id, []string{"c-1"}); return err },
		"DeleteRun":        func(id string) error { return s.DeleteRun(ctx, id) },
		"ObserveRun":       func(id string) error { _, _, err := ObserveRun(ctx, s, id); return err },
		"ObserveRunHeader": func(id string) error { _, err := s.ObserveRunDataHeader(ctx, id); return err },
		"WriteAttachmentFS": func(id string) error {
			return s.WriteAttachment(ctx, id, AttachmentRecord{Name: "n-1", OriginalFilename: "a.txt"}, io.LimitReader(strings.NewReader("x"), 1))
		},
	}
	for site, call := range sites {
		for name, id := range malformedRunIDs {
			start := time.Now()
			err := call(id)
			if elapsed := time.Since(start); elapsed > invalidIDDeadline {
				t.Errorf("%s(%s, %d bytes) answered after %s: %v", site, name, len(id), elapsed, err)
				continue
			}
			if !errors.Is(err, ErrInvalidRunID) || errors.Is(err, ErrRunNotFound) || errors.Is(err, syscall.ENAMETOOLONG) {
				t.Errorf("%s(%s, %d bytes) = %v, want the store's refusal (%v)", site, name, len(id), err, ErrInvalidRunID)
			}
		}
	}
}
