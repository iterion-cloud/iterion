package store

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"
)

// The filesystem ledger's reconcile reads each holder's run through the read
// door (credslot_holder_read_exact_test.go for a protocol-1 holder). A read
// the door refuses for any reason but the run's absence or deletion says
// nothing of whether the run still spends the key: the holder keeps its slot,
// whatever its age.

// ageCredSlotHolder moves the instant of id's entry under fp past
// CredSlotGrace, so only the judgment of its run keeps it: an absent or
// deleted run past the grace is evicted.
func ageCredSlotHolder(t *testing.T, s *FilesystemRunStore, fp, id string) {
	t.Helper()
	s.credSlotMu.Lock()
	defer s.credSlotMu.Unlock()
	for i, h := range s.credSlots[fp] {
		if h.runID == id {
			s.credSlots[fp][i].at = time.Now().UTC().Add(-CredSlotGrace - time.Minute)
			return
		}
	}
	t.Fatalf("run %s holds no entry under %s to age", id, fp)
}

// TestCredSlotReconcileKeepsAHolderWhoseReadIsRefused: a holder whose run
// document no longer decodes, its entry past the grace, keeps its slot. The
// door refuses its read as undecodable, which is no answer to whether the run
// spends the key. Red when a door refusal evicts like a missing run.
func TestCredSlotReconcileKeepsAHolderWhoseReadIsRefused(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	const fp = "fp-capped"
	credSlotRun(t, s, "unreadable", RunStatusRunning, fp)
	if adm, err := s.ReserveCredSlot(ctx, fp, "unreadable", 1); err != nil || !adm.Granted {
		t.Fatalf("admit the holder: %+v, %v", adm, err)
	}
	if err := os.WriteFile(s.runJSONPath("unreadable"), []byte(`{"id": "unreadable", "status": `), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ObserveListedRun(ctx, s, "unreadable"); !errors.Is(err, ErrRunMetadataUndecodable) {
		t.Fatalf("fixture: the door's read of the holder = %v, want ErrRunMetadataUndecodable", err)
	}
	ageCredSlotHolder(t, s, fp, "unreadable")
	adm, err := s.ReserveCredSlot(ctx, fp, "late", 1)
	if err != nil {
		t.Fatalf("ReserveCredSlot(late): %v", err)
	}
	if adm.Granted || adm.Held != 1 {
		t.Fatalf("a holder whose run the door refuses to read lost its slot: %+v, want refused with the holder kept", adm)
	}
}
