package server

import (
	"context"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/bundle"
	forgegithub "github.com/iterion-cloud/iterion/pkg/forge/github"
)

// orgAlertsManifest declares the organization alert read, as the
// vulnerability sentinel's does.
func orgAlertsManifest() *bundle.Manifest {
	return &bundle.Manifest{Forge: &bundle.ForgeRequirements{TokenScopes: map[string]string{
		"repository": "write", bundle.ForgeScopeSecurityAlertsOrg: "read",
	}}}
}

// enableSecurityRead flips the world's App connection's security read.
func (w *alertsWorld) enableSecurityRead(t *testing.T, on bool) {
	t.Helper()
	w.conn.SecurityReadEnabled = on
	if err := w.conns.Update(context.Background(), w.conn); err != nil {
		t.Fatal(err)
	}
}

func (w *alertsWorld) readOrgAlerts(t *testing.T, token, runID, org string) (int, securityAlertsResponse, string) {
	t.Helper()
	return w.readAlerts(t, token, runID, "acme/widgets", "", map[string]any{"kind": "org_alerts", "org": org})
}

// The security_alerts_org scope mints the org read on the schedule grant —
// a read, which the operator's kill switch leaves standing — and names the
// alert endpoint.
func TestSecurityAlerts_TheOrgScopeMintsTheOrgReadCapability(t *testing.T) {
	if got := scheduledGrantCapabilities(orgAlertsManifest()); !slices.Equal(got, []string{publishCapSecurityAlertsOrgRead}) {
		t.Fatalf("capabilities = %v, want only %s", got, publishCapSecurityAlertsOrgRead)
	}
	w := newAlertsWorld(t)
	sb := w.schedule(t, "sch-org", "integ1", map[string]string{publishMutationKillSwitchVar: "false"})
	vars := w.launch(t, sb, orgAlertsManifest(), "run-org")
	g, _ := w.s.forgePublishTokens.lookup(vars[forgePublishVarToken])
	if !slices.Equal(g.Capabilities, []string{publishCapSecurityAlertsOrgRead}) {
		t.Fatalf("disarmed grant capabilities = %v, want the org read kept", g.Capabilities)
	}
	if vars[forgePublishVarAlerts] != "https://iterion.example"+forgeSecurityAlertsPath {
		t.Fatalf("minted alert endpoint = %q", vars[forgePublishVarAlerts])
	}
}

// The org read lists every repository's Dependabot alerts of the
// organization with a token minted for the call from the security-read
// connection: installation-wide, alert read only. The answer never carries
// the token.
func TestSecurityAlerts_TheOrgReadMintsAPerCallTokenFromTheSecurityReadConnection(t *testing.T) {
	w := newAlertsWorld(t)
	w.enableSecurityRead(t, true)
	w.f.dependabot["gadgets"] = []map[string]any{dbAlert("gadgets", 21, "open", "critical", alertsEpoch)}
	sb := w.schedule(t, "sch-org", "integ1", nil)
	vars := w.launch(t, sb, orgAlertsManifest(), "run-org")
	w.f.reset()

	code, out, raw := w.readOrgAlerts(t, vars[forgePublishVarToken], "run-org", "acme")
	if code != http.StatusOK || out.Code != "" || out.Count == nil || *out.Count != 3 || out.Org != "acme" {
		t.Fatalf("org read = %d %s, want 200 with the 3 open alerts of acme", code, raw)
	}
	repos := map[string]int{}
	for _, a := range alertsOf(out) {
		repos[a.Repository]++
	}
	if want := map[string]int{"acme/widgets": 2, "acme/gadgets": 1}; !maps.Equal(repos, want) {
		t.Fatalf("alerts by repository = %v, want %v", repos, want)
	}
	mints, _, requests := w.f.snapshot()
	if len(mints) != 1 || !maps.Equal(mints[0].Permissions, forgegithub.SecurityReadInstallationPermissions()) || len(mints[0].Repositories) != 0 {
		t.Fatalf("mints = %+v, want one installation-wide security-read token", mints)
	}
	if !slices.ContainsFunc(requests, func(r string) bool { return strings.HasPrefix(r, "GET /api/v3/orgs/acme/dependabot/alerts?") }) {
		t.Fatalf("requests %v: the organization list was not read", requests)
	}
	if strings.Contains(raw, "ghs_") {
		t.Fatalf("the answer carries a minted token: %s", raw)
	}
}

// The org read is refused, typed and before any forge call, to a grant
// without the org capability, for an organization no security-read
// connection of the team is installed on, and when the connection installed
// there has security read disabled.
func TestSecurityAlerts_TheOrgReadIsRefusedOutsideItsGrantAndConnection(t *testing.T) {
	w := newAlertsWorld(t)
	w.enableSecurityRead(t, true)
	repoOnly := w.launch(t, w.schedule(t, "sch-repo", "integ1", nil), securityManifest("read"), "run-repo")
	orgVars := w.launch(t, w.schedule(t, "sch-org", "integ1", nil), orgAlertsManifest(), "run-org")

	w.f.reset()
	if code, out, raw := w.readOrgAlerts(t, repoOnly[forgePublishVarToken], "run-repo", "acme"); code != http.StatusForbidden || out.Code != alertsRefusedNoCapability {
		t.Fatalf("org read on a repository-read grant = %d %s, want 403 %s", code, raw, alertsRefusedNoCapability)
	}
	w.assertForgeUntouched(t)

	if code, out, raw := w.readOrgAlerts(t, orgVars[forgePublishVarToken], "run-org", "other-org"); code != http.StatusForbidden || out.Code != alertsRefusedOrgNotEnabled {
		t.Fatalf("org read of another organization = %d %s, want 403 %s", code, raw, alertsRefusedOrgNotEnabled)
	}
	w.assertForgeUntouched(t)

	w.enableSecurityRead(t, false)
	if code, out, raw := w.readOrgAlerts(t, orgVars[forgePublishVarToken], "run-org", "acme"); code != http.StatusForbidden || out.Code != alertsRefusedOrgNotEnabled {
		t.Fatalf("org read with security read disabled = %d %s, want 403 %s", code, raw, alertsRefusedOrgNotEnabled)
	}
	w.assertForgeUntouched(t)
}
