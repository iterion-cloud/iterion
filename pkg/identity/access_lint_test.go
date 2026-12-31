package identity

import (
	"strings"
	"testing"
)

// What ends an access goes through the store of auth.Service, which closes it at
// the LLM gateway first (ADR-196, decision 2). pkg/auth and pkg/server hold no
// other store.
func TestWhatEndsAnAccessGoesThroughTheGuardedStore(t *testing.T) {
	const migration = "pkg/cli/migrate_orgs.go" // refuses to run once a gateway was connected
	for _, method := range []string{"DeleteMembership", "DeleteTeam", "DeleteOrg", "UpdateOrg", "MarkUserErased", "EraseUser"} {
		hits, err := lintProductionCallers("../..", method, map[string]string{migration: ""})
		if err != nil {
			t.Fatal(err)
		}
		guarded := 0
		for _, path := range hits {
			if strings.HasPrefix(path, "pkg/auth/") || strings.HasPrefix(path, "pkg/server/") {
				guarded++
				continue
			}
			t.Errorf("%s calls %s: use the store of auth.Service, or the member keeps their access to the LLM gateway", path, method)
		}
		if guarded == 0 {
			t.Errorf("nothing calls %s: the lint reads nothing", method)
		}
	}
	// A key carries the organization of its team, and pays from its budget.
	moves, err := lintProductionText("../..", "TeamPatch{OrgID", map[string]string{migration: ""})
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range moves {
		t.Errorf("%s moves a team to another organization: its keys at the LLM gateway go on paying from the former one until the reconciliation turns them off", path)
	}
	// The store itself is in few hands.
	hits, err := lintProductionText("../..", "identity.NewMongoStore(", map[string]string{
		"cmd/iterion/server.go":          "gives it to auth.Service and to readers, and to the boot of the declared administrator, which only gives an access back",
		"cmd/iterion/admin_mfa_reset.go": "gives it to auth.Service",
		"cmd/iterion/migrate.go":         migration,
		"pkg/auth/backfill.go":           "writes provenances, no status",
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range hits {
		t.Errorf("%s opens a store of its own: what it ends stays open at the LLM gateway; say here why it ends nothing", path)
	}
}
