package mfa

import "testing"

// A level can only tighten (ADR-191 §4), and ValidateEdit judges an edit,
// not the whole document: a value the level already held, which an
// ancestor's later tightening overtook, is kept, while a choice looser than
// both the parent and what the level held is refused, and with nothing held
// the stale value is refused as before. Each case isolates one guard.
//
// Mutants: each guard's held exemption removed → its case's kept edit is
// refused; each exemption widened past what was held → its loosening edit is
// accepted.
func TestValidateEditKeepsWhatTheLevelHeldUnderAStrongerParent(t *testing.T) {
	org := ScopeForOrg("org-y")
	member := func(r RoleRule) map[string]RoleRule { return map[string]RoleRule{"org:member": r} }
	credentials := func(c CategoryRule) map[Category]CategoryRule { return map[Category]CategoryRule{Credentials: c} }
	for _, tc := range []struct {
		name string
		// platform is the ancestor's tightened document.
		platform PolicySpec
		// held is the level's document, written before the tightening;
		// kept is the same value carried by the level's next edit.
		held func() PolicySpec
		// loosen goes past what the level held; nil when no looser
		// value exists.
		loosen func() PolicySpec
	}{
		{"Methods", PolicySpec{Methods: []Kind{KindTOTP}},
			func() PolicySpec { return PolicySpec{Methods: []Kind{KindTOTP, KindRecovery}} },
			func() PolicySpec { return PolicySpec{Methods: []Kind{KindTOTP, KindRecovery, KindEmailOTP}} }},
		{"Classes", PolicySpec{Classes: []Class{"pq"}},
			func() PolicySpec { return PolicySpec{Classes: []Class{"pq", "interim"}} },
			func() PolicySpec { return PolicySpec{Classes: []Class{"pq", "interim", Symmetric}} }},
		{"Algorithms", PolicySpec{Algorithms: []string{SHA512}},
			func() PolicySpec { return PolicySpec{Algorithms: []string{SHA512, SHA1}} },
			func() PolicySpec { return PolicySpec{Algorithms: []string{SHA512, SHA1, HMACSHA384}} }},
		{"TOTPAlgorithms", PolicySpec{TOTPAlgorithms: []string{SHA512}},
			func() PolicySpec { return PolicySpec{TOTPAlgorithms: []string{SHA512, SHA1}} },
			nil},
		{"PasswordlessClasses", PolicySpec{PasswordlessClasses: []Class{"pq"}},
			func() PolicySpec { return PolicySpec{PasswordlessClasses: []Class{"pq", "interim"}} },
			func() PolicySpec { return PolicySpec{PasswordlessClasses: []Class{"pq", "interim", "legacy"}} }},
		{"PasswordlessAlgorithms", PolicySpec{PasswordlessAlgorithms: []string{"ML-DSA-87"}},
			func() PolicySpec { return PolicySpec{PasswordlessAlgorithms: []string{"ML-DSA-87", "ES384"}} },
			func() PolicySpec { return PolicySpec{PasswordlessAlgorithms: []string{"ML-DSA-87", "ES384", "PS256"}} }},
		{"RequirePQTransport", PolicySpec{RequirePQTransport: ptr(true)},
			func() PolicySpec { return PolicySpec{RequirePQTransport: ptr(false)} },
			nil},
		{"RememberSeconds", PolicySpec{RememberSeconds: ptr(int64(60))},
			func() PolicySpec { return PolicySpec{RememberSeconds: ptr(int64(120))} },
			func() PolicySpec { return PolicySpec{RememberSeconds: ptr(int64(180))} }},
		{"RiskRules", PolicySpec{RiskRules: []RiskRule{RiskNewDevice, RiskNewNetwork}},
			func() PolicySpec { return PolicySpec{RiskRules: []RiskRule{RiskNewDevice}} },
			func() PolicySpec { return PolicySpec{RiskRules: []RiskRule{}} }},
		{"RoleRequired", PolicySpec{Roles: member(RoleRule{Required: ptr(true), Minimum: AAL2})},
			func() PolicySpec { return PolicySpec{Roles: member(RoleRule{Required: ptr(false)})} },
			nil},
		{"RoleMinimum", PolicySpec{Roles: member(RoleRule{Required: ptr(true), Minimum: AAL2})},
			func() PolicySpec { return PolicySpec{Roles: member(RoleRule{Required: ptr(true), Minimum: AAL1})} },
			nil},
		{"CategoryMinimum", PolicySpec{Categories: credentials(CategoryRule{Minimum: AAL2})},
			func() PolicySpec { return PolicySpec{Categories: credentials(CategoryRule{Minimum: AAL1})} },
			nil},
		{"CategoryMaxAge", PolicySpec{Categories: credentials(CategoryRule{MaxAgeSeconds: ptr(int64(600))})},
			func() PolicySpec {
				return PolicySpec{Categories: credentials(CategoryRule{MaxAgeSeconds: ptr(int64(1800))})}
			},
			func() PolicySpec {
				return PolicySpec{Categories: credentials(CategoryRule{MaxAgeSeconds: ptr(int64(2400))})}
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent := Resolve([]Layer{{Scope: PlatformScope(), Spec: tc.platform}}).Effective
			held := tc.held()
			// The level's next edit keeps the held value and tightens
			// something unrelated.
			kept := tc.held()
			if kept.Roles == nil {
				kept.Roles = map[string]RoleRule{}
			}
			kept.Roles["org:admin"] = RoleRule{Required: ptr(true)}
			if err := kept.ValidateEdit(org, parent, held); err != nil {
				t.Errorf("an edit keeping the held value under the stronger parent: %v, want it accepted", err)
			}
			if err := tc.held().ValidateEdit(org, parent, PolicySpec{}); err == nil {
				t.Error("the same value with nothing held was accepted, want the refusal a looser value gets")
			}
			if err := tc.held().Validate(org, parent); err == nil {
				t.Error("Validate (a first document) accepted the looser value")
			}
			if tc.loosen != nil {
				if err := tc.loosen().ValidateEdit(org, parent, held); err == nil {
					t.Error("an edit looser than both the parent and what the level held was accepted")
				}
			}
		})
	}
}

// What a level held is no licence to weaken it: a held stronger rule edited
// down below a parent still stronger than the new value is refused, as with
// nothing held.
//
// Mutants: a role's required, a role's minimum or a category's minimum
// exempted whenever the level held any value → its weakening is accepted.
func TestValidateEditRefusesWeakeningWhatTheLevelHeld(t *testing.T) {
	org := ScopeForOrg("org-y")
	member := func(r RoleRule) map[string]RoleRule { return map[string]RoleRule{"org:member": r} }
	credentials := func(c CategoryRule) map[Category]CategoryRule { return map[Category]CategoryRule{Credentials: c} }
	for _, tc := range []struct {
		name                   string
		platform, held, weaker PolicySpec
	}{
		{"RoleRequired",
			PolicySpec{Roles: member(RoleRule{Required: ptr(true), Minimum: AAL2})},
			PolicySpec{Roles: member(RoleRule{Required: ptr(true)})},
			PolicySpec{Roles: member(RoleRule{Required: ptr(false)})}},
		{"RoleMinimum",
			PolicySpec{Roles: member(RoleRule{Required: ptr(true), Minimum: AAL2})},
			PolicySpec{Roles: member(RoleRule{Required: ptr(true), Minimum: AAL2})},
			PolicySpec{Roles: member(RoleRule{Required: ptr(true), Minimum: AAL1})}},
		{"CategoryMinimum",
			PolicySpec{Categories: credentials(CategoryRule{Minimum: AAL2})},
			PolicySpec{Categories: credentials(CategoryRule{Minimum: AAL2})},
			PolicySpec{Categories: credentials(CategoryRule{Minimum: AAL1})}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent := Resolve([]Layer{{Scope: PlatformScope(), Spec: tc.platform}}).Effective
			if err := tc.held.ValidateEdit(org, parent, tc.held); err != nil {
				t.Fatalf("the held rule itself: %v, want it accepted", err)
			}
			if err := tc.weaker.ValidateEdit(org, parent, tc.held); err == nil {
				t.Error("weakening the held rule below the parent was accepted")
			}
		})
	}
}
