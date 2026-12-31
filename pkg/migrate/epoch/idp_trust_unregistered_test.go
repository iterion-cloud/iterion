package epoch_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/migrate/epoch"
	"github.com/iterion-cloud/iterion/pkg/migrate/steps/mfaidptrust"
)

// TestIdPTrustStepUnregistered: mfa-idp-trust-armed ships unregistered
// until the slice's last commit, so no binary arms what it cannot yet
// protect (ADR-191 L2106-2108): the epoch neither lists the step nor
// compiles its capability, and `migrate epoch --apply --step` refuses it.
func TestIdPTrustStepUnregistered(t *testing.T) {
	if slices.Contains(epoch.StepIDs(), mfaidptrust.StepID) {
		t.Fatal("the epoch lists mfa-idp-trust-armed")
	}
	if slices.Contains(epoch.CapabilityNames(), mfaidptrust.Capability) {
		t.Fatal("the binary compiles mfa-idp-trust-v1")
	}
	reg, err := epoch.Registry()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := reg.Lookup(mfaidptrust.StepID); ok {
		t.Fatal("the registry knows mfa-idp-trust-armed")
	}
	if _, err := reg.Select([]string{mfaidptrust.StepID}); err == nil || !strings.Contains(err.Error(), "not registered in this binary") {
		t.Fatalf("selecting the step: %v", err)
	}
}
