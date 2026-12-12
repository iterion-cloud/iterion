package store

import (
	"os"
	"testing"
)

// A local run born on an authenticated server carries the principal that owns
// it, through both filesystem births: the creator and the reserved publish.
// With no identity, the ordinary CLI's, both stay empty. The launch carries
// them (phase 0), so the rule is read back from the stored run.
func TestFilesystemBirthCarriesThePrincipal(t *testing.T) {
	if !runBirthAtomicPublicationSupported() {
		t.Skip("atomic no-replace publication is unavailable on this platform")
	}
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	anonymous := t.Context()
	identified := WithIdentity(anonymous, "tenant-1", "user-1")
	if _, err = s.CreateRun(identified, "direct", "wf", map[string]any{"a": 1}); err != nil {
		t.Fatal(err)
	}
	if _, err = s.CreateRun(anonymous, "cli", "wf", map[string]any{}); err != nil {
		t.Fatal(err)
	}
	spec := RunCreateSpec{ID: "reserved", WorkflowName: "wf", Format: LegacyValueFormat}
	bound, err := WithRunValueFormat(identified, RunValueFormat{RunID: spec.ID, Format: spec.Format})
	if err != nil {
		t.Fatal(err)
	}
	reservation, err := s.BeginRunBirth(bound, spec.ID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reservation.Unlock() })
	if _, err = reservation.Publish(bound, spec); err != nil {
		t.Fatal(err)
	}
	if err = reservation.Unlock(); err != nil {
		t.Fatal(err)
	}
	want := map[string][2]string{
		"direct":   {"tenant-1", "user-1"},
		"reserved": {"tenant-1", "user-1"},
		"cli":      {"", ""},
	}
	for id, principal := range want {
		if _, err = os.Stat(s.runJSONPath(id)); err != nil {
			t.Fatalf("%s: no stored run: %v", id, err)
		}
		r, err := s.LoadRun(anonymous, id)
		if err != nil {
			t.Fatalf("%s: read back: %v", id, err)
		}
		if r.TenantID != principal[0] || r.OwnerID != principal[1] {
			t.Errorf("%s stores tenant %q owner %q, want %q %q", id, r.TenantID, r.OwnerID, principal[0], principal[1])
		}
	}
}
