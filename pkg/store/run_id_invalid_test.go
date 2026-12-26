package store

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// malformedRunIDs are run IDs the filesystem store cannot name a run by:
// SanitizePathComponent's refusals, and IDs longer than a file name may be.
var malformedRunIDs = map[string]string{
	"traversal":         "a..b",
	"backslash":         `a\b`,
	"slash":             "a/b",
	"the parent":        ".",
	"control character": "x\x01",
	"256 bytes":         strings.Repeat("x", 256),
	"300 bytes":         strings.Repeat("x", 300),
}

// TestSanitizePathComponentMarksARefusedRunIDInvalid: the sanitizer's refusal
// of a run ID is ErrInvalidRunID, its message the refusal's own; the refusal
// of any other component is not.
func TestSanitizePathComponentMarksARefusedRunIDInvalid(t *testing.T) {
	for _, id := range []string{"", "a..b", `a\b`, "a/b", ".", "x\x01"} {
		err := SanitizePathComponent("run ID", id)
		if !errors.Is(err, ErrInvalidRunID) {
			t.Errorf("SanitizePathComponent(run ID, %q) = %v, want %v", id, err, ErrInvalidRunID)
			continue
		}
		if want := pathComponentRefusal("run ID", id).Error(); err.Error() != want {
			t.Errorf("SanitizePathComponent(run ID, %q) says %q, want the refusal's own %q", id, err, want)
		}
		if other := SanitizePathComponent("node ID", id); other == nil || errors.Is(other, ErrInvalidRunID) {
			t.Errorf("SanitizePathComponent(node ID, %q) = %v, want a refusal that is not %v", id, other, ErrInvalidRunID)
		}
	}
	if err := SanitizePathComponent("run ID", "run-001"); err != nil {
		t.Errorf("SanitizePathComponent(run ID, run-001) = %v, want nil", err)
	}
}

// TestFilesystemReadDoorRefusesARunIDItCannotNameARunBy: the read door and
// LoadRun refuse, as ErrInvalidRunID and never as a run the store looked for
// and did not find, an ID the filesystem store cannot name a run by. An ID of
// 255 bytes, the longest a file name may be, is a valid one: a run the store
// does not hold.
func TestFilesystemReadDoorRefusesARunIDItCannotNameARunBy(t *testing.T) {
	s := tmpStore(t)
	ctx := context.Background()
	for name, id := range malformedRunIDs {
		t.Run(name, func(t *testing.T) {
			if _, _, err := ObserveRun(ctx, s, id); !errors.Is(err, ErrInvalidRunID) || errors.Is(err, ErrRunNotFound) {
				t.Fatalf("the read door on %.20q (%d bytes) = %v, want %v and not %v", id, len(id), err, ErrInvalidRunID, ErrRunNotFound)
			}
			if _, err := s.LoadRun(ctx, id); !errors.Is(err, ErrInvalidRunID) || errors.Is(err, ErrRunNotFound) {
				t.Fatalf("LoadRun of %.20q (%d bytes) = %v, want %v and not %v", id, len(id), err, ErrInvalidRunID, ErrRunNotFound)
			}
		})
	}
	longest := strings.Repeat("x", maxFilesystemRunIDBytes)
	if _, _, err := ObserveRun(ctx, s, longest); !errors.Is(err, ErrRunNotFound) || errors.Is(err, ErrInvalidRunID) {
		t.Fatalf("the read door on a %d-byte ID = %v, want %v", len(longest), err, ErrRunNotFound)
	}
}
