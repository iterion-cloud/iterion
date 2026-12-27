package main

import (
	"os"
	"strings"
	"testing"
)

// The server process chooses where the provider trust observers' writes
// are audited before any connector or the boot can observe: a service
// with no audit chosen refuses those writes, so a missing or late call
// would leave every void refused, and an earlier observation could void
// before it.
func TestTrustAuditSetBeforeObserversRun(t *testing.T) {
	src, err := os.ReadFile("server.go")
	if err != nil {
		t.Fatal(err)
	}
	body := string(src)
	const set = "authStack.authSvc.SetTrustAudit(server.TrustAuditWriter(stores.audit, logger.Warn))"
	at := strings.Index(body, set)
	if at < 0 || strings.Count(body, "SetTrustAudit(") != 1 {
		t.Fatalf("server.go sets the trust audit %d times, want once as %q", strings.Count(body, "SetTrustAudit("), set)
	}
	for _, later := range []string{"buildOIDCRegistry(cfg, ", "bootIdPTrust(rootCtx, "} {
		i := strings.Index(body, later)
		if i < 0 || i < at {
			t.Errorf("%q runs before the trust audit is set (or is gone)", later)
		}
	}
}

// TestDeploymentBindingsRecordedAtBoot: the boot records the configured
// deployment bindings, which alone let a deployment connector's flag assess
// On (liveConfig), before it starts the comparisons.
func TestDeploymentBindingsRecordedAtBoot(t *testing.T) {
	src, err := os.ReadFile("idp_trust_boot.go")
	if err != nil {
		t.Fatal(err)
	}
	body := string(src)
	const set = "svc.SetDeploymentBindings(bindings)"
	at := strings.Index(body, set)
	if at < 0 || strings.Count(body, "SetDeploymentBindings(") != 1 {
		t.Fatalf("idp_trust_boot.go records the deployment bindings %d times, want once as %q", strings.Count(body, "SetDeploymentBindings("), set)
	}
	if loop := strings.Index(body, "for _, slug := range oidc.DeploymentSlugs()"); loop < 0 || loop < at {
		t.Fatal("the boot comparisons start before the bindings are recorded (or are gone)")
	}
}
