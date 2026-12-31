package store

import (
	"os"
	"reflect"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/internal/appinfo"
)

// A local run born on an authenticated server carries the principal that owns
// it, through every filesystem birth: the creator, the reserved publish and a
// launch preimage's birth (FreezeRunLaunch, PersistLaunchBirth). With no
// identity, the ordinary CLI's, they stay empty, and a launch that names its
// principal keeps it. Phase 0 stamps them on the launch (stampLaunchFacts),
// so the rule is read back from the stored run. The Mongo twin is
// TestMongoBirthCarriesThePrincipal.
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
	for _, l := range []struct {
		launch     *Run
		identified bool
	}{
		{&Run{ID: "launched", WorkflowName: "wf"}, true},
		{&Run{ID: "launched-cli", WorkflowName: "wf"}, false},
		{&Run{ID: "launched-named", WorkflowName: "wf", TenantID: "tenant-2", OwnerID: "user-2"}, true},
	} {
		ctx := anonymous
		if l.identified {
			ctx = identified
		}
		before := *l.launch
		p, err := FreezeRunLaunch(ctx, l.launch)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(*l.launch, before) {
			t.Fatalf("%s: FreezeRunLaunch changed the caller's launch: tenant %q owner %q version %q, was %q %q %q", before.ID, l.launch.TenantID, l.launch.OwnerID, l.launch.IterionVersion, before.TenantID, before.OwnerID, before.IterionVersion)
		}
		if _, err = PersistLaunchBirth(ctx, s, p); err != nil {
			t.Fatal(err)
		}
	}
	want := map[string][2]string{
		"direct":         {"tenant-1", "user-1"},
		"reserved":       {"tenant-1", "user-1"},
		"cli":            {"", ""},
		"launched":       {"tenant-1", "user-1"},
		"launched-cli":   {"", ""},
		"launched-named": {"tenant-2", "user-2"},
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

// TestBothConstructorsStampTheLauncher: a creator's birth
// (FreezeRunCreateSpec) and a launch preimage's (FreezeRunLaunch) record the
// same facts of the process that launched them: its version and its launch
// environment. The launch stamps them on a copy, never on the caller's run.
func TestBothConstructorsStampTheLauncher(t *testing.T) {
	t.Setenv("RESCUE_PROVIDER", "phase-zero")
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if _, err := s.CreateRun(ctx, "created", "wf", nil); err != nil {
		t.Fatal(err)
	}
	launch := &Run{ID: "launched", WorkflowName: "wf"}
	p, err := FreezeRunLaunch(ctx, launch)
	if err != nil {
		t.Fatal(err)
	}
	if launch.IterionVersion != "" || launch.LaunchEnv != nil {
		t.Fatalf("FreezeRunLaunch stamped the caller's launch: version %q, environment %v", launch.IterionVersion, launch.LaunchEnv)
	}
	if _, err := PersistLaunchBirth(ctx, s, p); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"created", "launched"} {
		r, err := s.LoadRun(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if r.IterionVersion != appinfo.FullVersion() || r.LaunchEnv["RESCUE_PROVIDER"] != "phase-zero" {
			t.Errorf("%s stores version %q and launch environment %v, want this process's %q and RESCUE_PROVIDER", id, r.IterionVersion, r.LaunchEnv, appinfo.FullVersion())
		}
	}
}
