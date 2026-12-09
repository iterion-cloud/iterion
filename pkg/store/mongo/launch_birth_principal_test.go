package mongo

import (
	"testing"

	"github.com/iterion-cloud/iterion/pkg/internal/appinfo"
	"github.com/iterion-cloud/iterion/pkg/store"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// TestMongoBirthCarriesThePrincipal is the Mongo twin of
// TestFilesystemBirthCarriesThePrincipal: a run born on an authenticated
// server carries the principal that owns it, through the creator and a launch
// preimage's birth (FreezeRunLaunch, PersistLaunchBirth) alike, and a launch
// that names its principal keeps it. Phase 0 stamps it on the launch
// (stampLaunchFacts), so a preimage records the same principal on both
// stores. The rule is read back from the stored document.
func TestMongoBirthCarriesThePrincipal(t *testing.T) {
	t.Parallel()
	s, ctx := valueFormatMongo(t, false)
	if _, err := s.CreateRun(ctx, "direct", "wf", nil); err != nil {
		t.Fatal(err)
	}
	for _, launch := range []*store.Run{
		{ID: "launched", WorkflowName: "wf"},
		{ID: "launched-named", WorkflowName: "wf", TenantID: "tenant-2", OwnerID: "user-2"},
	} {
		p, err := store.FreezeRunLaunch(ctx, launch)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.PersistLaunchBirth(ctx, s, p); err != nil {
			t.Fatal(err)
		}
	}
	for id, principal := range map[string][2]string{
		"direct":         {"format-tenant", "tester"},
		"launched":       {"format-tenant", "tester"},
		"launched-named": {"tenant-2", "user-2"},
	} {
		var row struct {
			TenantID string `bson:"tenant_id"`
			OwnerID  string `bson:"owner_id"`
		}
		if err := s.runs.FindOne(ctx, bson.M{"_id": id}).Decode(&row); err != nil {
			t.Fatalf("%s: read back: %v", id, err)
		}
		if row.TenantID != principal[0] || row.OwnerID != principal[1] {
			t.Errorf("%s stores tenant %q owner %q, want %q %q", id, row.TenantID, row.OwnerID, principal[0], principal[1])
		}
	}
}

// TestMongoBothConstructorsStampTheLauncher is the Mongo twin of
// TestBothConstructorsStampTheLauncher: a creator's birth and a launch
// preimage's record this process's version and launch environment.
func TestMongoBothConstructorsStampTheLauncher(t *testing.T) {
	t.Setenv("RESCUE_PROVIDER", "phase-zero")
	s, ctx := valueFormatMongo(t, false)
	if _, err := s.CreateRun(ctx, "created", "wf", nil); err != nil {
		t.Fatal(err)
	}
	p, err := store.FreezeRunLaunch(ctx, &store.Run{ID: "launched", WorkflowName: "wf"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.PersistLaunchBirth(ctx, s, p); err != nil {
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
