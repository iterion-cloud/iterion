package auth

import (
	"errors"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
)

// An org that holds its members to aal1, which the platform later raises to
// aal2, still edits its other rules: the edit is judged against the
// document the org holds, so the requirement it kept, overtaken by the
// platform's, does not block it. The platform's requirement binds beside it
// (ADR-191 §4: none is merged into another). A first write of the same aal1
// under the raised platform is refused as before.
//
// Mutant: PutMFAPolicy judging the edit with nothing held → the org's
// unrelated edit is refused as an override.
func TestAnOrgEditsItsRulesWhileKeepingAMinimumThePlatformOvertook(t *testing.T) {
	a, _, actor, target := memoryActPods(t)
	org := mfa.ScopeForOrg(target.DefaultOrgID)
	member := func(r mfa.RoleRule) map[string]mfa.RoleRule { return map[string]mfa.RoleRule{"org:member": r} }

	own := mfa.PolicySpec{Roles: member(mfa.RoleRule{Required: boolPtr(true), Minimum: mfa.AAL1})}
	checkRecord(t, putPolicy(t, a, actor, org, own))
	checkRecord(t, putPolicy(t, a, actor, mfa.PlatformScope(), mfa.PolicySpec{Roles: member(mfa.RoleRule{Required: boolPtr(true), Minimum: mfa.AAL2})}))

	edit := mfa.PolicySpec{Roles: member(mfa.RoleRule{Required: boolPtr(true), Minimum: mfa.AAL1})}
	edit.Roles["org:admin"] = mfa.RoleRule{Required: boolPtr(true)}
	if err := putPolicy(t, a, actor, org, edit); err != nil {
		t.Fatalf("the org's edit keeping the aal1 it held: %v, want it accepted", err)
	}

	// Without the rule, the org holds nothing for its members: writing
	// aal1 again is a first write under the raised platform.
	checkRecord(t, putPolicy(t, a, actor, org, mfa.PolicySpec{}))
	if err := putPolicy(t, a, actor, org, own); !errors.Is(err, ErrPolicyInvalid) {
		t.Fatalf("a first write of aal1 under the platform's aal2: %v, want ErrPolicyInvalid", err)
	}
}
