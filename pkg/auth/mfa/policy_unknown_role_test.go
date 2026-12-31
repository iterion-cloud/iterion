package mfa

import (
	"slices"
	"testing"
	"time"
)

// TestResolveUnknownRole: a stored policy of a later binary may name a role
// this one lacks. It resolves, over a role's own default, and its rule reaches
// the holders of roles this binary does not know in the same scope, no other.
func TestResolveUnknownRole(t *testing.T) {
	for name, tc := range map[string]struct {
		rule    RoleRule
		unknown Level
	}{
		"Required":    {RoleRule{Required: ptr(true), Minimum: AAL2}, AAL2},
		"MinimumOnly": {RoleRule{Minimum: AAL1}, ""},
		"Empty":       {RoleRule{}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			layer := Layer{Scope: PlatformScope(), Spec: PolicySpec{Roles: map[string]RoleRule{"org:auditor": tc.rule}}}
			effective := Resolve([]Layer{layer}).Effective
			got := effective.Roles["org:auditor"]
			if got.Required == nil || *got.Required != (tc.unknown != "") || got.Minimum == "" {
				t.Fatalf("resolved to %+v", got)
			}
			for role, want := range map[string]Level{"org:auditor": tc.unknown, "org:reviewer": tc.unknown, "org:admin": "", "team:reviewer": ""} {
				if level := layer.RequirementsAt(effective, role); level != want {
					t.Errorf("%s owes %q, want %q", role, level, want)
				}
			}
			// A level below resolves and requires over it as over a known role.
			org := Layer{Scope: ScopeForOrg("ox"), Spec: PolicySpec{Roles: map[string]RoleRule{"org:auditor": {Required: ptr(true)}}}}
			below := Resolve([]Layer{layer, org}).Effective
			if level := org.RequirementsAt(below, "org:auditor"); level == "" {
				t.Errorf("an organization's own requirement of the role reads as none")
			}
		})
	}
}

// TestEditKeepsWhatALaterBinaryWrote: a document holding values this binary
// does not know is still edited, online and by the offline recovery. The edit
// neither adds such a value nor changes one.
func TestEditKeepsWhatALaterBinaryWrote(t *testing.T) {
	later := func() PolicySpec {
		return PolicySpec{
			Mode: "later", Primaries: []Kind{KindPassword, "later"}, Methods: []Kind{KindTOTP, "later"}, Classes: []Class{Symmetric, "later"}, Broken: []Class{"later"},
			PasswordlessClasses: []Class{"pq", "later"}, Algorithms: append(slices.Clone(secondAlgorithms), "later"), PasswordlessAlgorithms: append(slices.Clone(publicAlgorithms), "later"),
			TOTPAlgorithms: []string{SHA512, "later"}, RiskRules: append(AllRiskRules(), "later"),
			Roles:           map[string]RoleRule{"org:auditor": {Required: ptr(true), Minimum: AAL2}, "org:reviewer": {Minimum: AAL1}},
			Categories:      map[Category]CategoryRule{"later": {Minimum: AAL2, MaxAgeSeconds: ptr(int64(60))}},
			ProviderClasses: []ProviderReopen{{Key: DeploymentKey("sso"), Issuer: "https://idp.example", Epoch: 1, Classes: []Class{"later", ClassLegacy}}},
		}
	}
	held := later()
	edited := later()
	edited.GraceSeconds = ptr(int64(60))
	if err := edited.ValidateEdit(PlatformScope(), Defaults(), held); err != nil {
		t.Fatalf("an edit of another field: %v", err)
	}
	if err := edited.Validate(PlatformScope(), Defaults()); err == nil {
		t.Fatal("a first document of unknown values was accepted")
	}
	// What loosens a value of a later binary owes the proof of any loosening,
	// at the level that drops it, whatever an ancestor still holds.
	org := ScopeForOrg("ox")
	proves := func(scope Scope, platform, was, is PolicySpec) bool {
		snap := func(spec PolicySpec) Snapshot {
			current := map[string]Revision{PlatformScope().PolicyKey(): {Key: PlatformScope().PolicyKey(), Policy: platform}}
			current[scope.PolicyKey()] = Revision{Key: scope.PolicyKey(), Policy: spec}
			return Snapshot{Current: current}
		}
		_, proof := CompareAt(snap(was), snap(is), scope, time.Unix(1_800_000_000, 0))
		return proof
	}
	if proves(PlatformScope(), held, held, edited) {
		t.Error("an edit that loosens nothing asks for the proof of one that does")
	}
	Compare(PlatformScope(), Defaults(), Resolve([]Layer{{Scope: PlatformScope(), Spec: held}}).Effective)
	rules := func() PolicySpec { return PolicySpec{Roles: later().Roles, Categories: later().Categories} }
	for name, edit := range map[string]func(*PolicySpec){
		"ToOnRisk":       func(p *PolicySpec) { p.Mode = "on_risk" },
		"DropsARoleRule": func(p *PolicySpec) { delete(p.Roles, "org:auditor") },
		"DropsARole":     func(p *PolicySpec) { delete(p.Roles, "org:reviewer") },
		"DropsEveryRole": func(p *PolicySpec) { p.Roles = nil },
		"DropsACategory": func(p *PolicySpec) { delete(p.Categories, "later") },
	} {
		next := later()
		edit(&next)
		if err := next.ValidateEdit(PlatformScope(), Defaults(), held); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if !proves(PlatformScope(), held, held, next) {
			t.Errorf("%s asks for no proof", name)
		}
		if name == "ToOnRisk" {
			continue // The mode is the platform's alone.
		}
		own := rules()
		edit(&own)
		for ancestor, platform := range map[string]PolicySpec{"over a platform that holds it": held, "over one that does not": {}} {
			if !proves(org, platform, rules(), own) {
				t.Errorf("%s asks an organization for no proof, %s", name, ancestor)
			}
			if proves(org, platform, rules(), rules()) {
				t.Errorf("an organization's edit that drops nothing asks for a proof, %s", ancestor)
			}
		}
	}
	// A rule this binary knows is judged on what it asks.
	idle := PolicySpec{Roles: map[string]RoleRule{"org:member": {Minimum: AAL2}}, Categories: map[Category]CategoryRule{Members: {}}}
	if proves(org, PolicySpec{}, idle, PolicySpec{}) {
		t.Error("dropping known rules that asked nothing more asks for a proof")
	}
	strict := later()
	strict.Mode = "every_login"
	if proves(PlatformScope(), held, held, strict) {
		t.Error("the stricter mode asks for a proof")
	}
	change, err := OfflineChange{Role: "super_admin", Required: ptr(false)}.Change(Revision{Policy: held})
	if err == nil {
		err = change.Policy.ValidateEdit(PlatformScope(), Defaults(), held)
	}
	if err != nil {
		t.Errorf("the offline recovery: %v", err)
	}
	for name, edit := range map[string]func(*PolicySpec){
		"Mode":            func(p *PolicySpec) { p.Mode = "other" },
		"Primary":         func(p *PolicySpec) { p.Primaries = append(p.Primaries, "other") },
		"Method":          func(p *PolicySpec) { p.Methods = append(p.Methods, "other") },
		"MethodTwice":     func(p *PolicySpec) { p.Methods = append(p.Methods, "later") },
		"Class":           func(p *PolicySpec) { p.Classes = append(p.Classes, "other") },
		"Broken":          func(p *PolicySpec) { p.Broken = append(p.Broken, "other") },
		"Passwordless":    func(p *PolicySpec) { p.PasswordlessClasses = append(p.PasswordlessClasses, "other") },
		"Algorithm":       func(p *PolicySpec) { p.Algorithms = append(p.Algorithms, "other") },
		"PublicAlgorithm": func(p *PolicySpec) { p.PasswordlessAlgorithms = append(p.PasswordlessAlgorithms, "other") },
		"TOTPAlgorithm":   func(p *PolicySpec) { p.TOTPAlgorithms = append(p.TOTPAlgorithms, "other") },
		"RiskRule":        func(p *PolicySpec) { p.RiskRules = append(p.RiskRules, "other") },
		"Role":            func(p *PolicySpec) { p.Roles["org:other"] = RoleRule{} },
		"RoleRequired":    func(p *PolicySpec) { p.Roles["org:auditor"] = RoleRule{Required: ptr(false), Minimum: AAL2} },
		"RoleUnset":       func(p *PolicySpec) { p.Roles["org:auditor"] = RoleRule{Minimum: AAL2} },
		"RoleMinimum":     func(p *PolicySpec) { p.Roles["org:auditor"] = RoleRule{Required: ptr(true), Minimum: AAL1} },
		"Reopened":        func(p *PolicySpec) { p.ProviderClasses[0].Classes = []Class{"later", ClassLegacy, "other"} },
		"ReopenedEpoch":   func(p *PolicySpec) { p.ProviderClasses[0].Epoch = 2 },
		"ReopenedIssuer":  func(p *PolicySpec) { p.ProviderClasses[0].Issuer = "https://other.example" },
		"ReopenedKey":     func(p *PolicySpec) { p.ProviderClasses[0].Key = DeploymentKey("tso") },
		"Category":        func(p *PolicySpec) { p.Categories["other"] = CategoryRule{} },
		"CategoryAge": func(p *PolicySpec) {
			p.Categories["later"] = CategoryRule{Minimum: AAL2, MaxAgeSeconds: ptr(int64(61))}
		},
		"CategoryMinimum": func(p *PolicySpec) {
			p.Categories["later"] = CategoryRule{Minimum: AAL1, MaxAgeSeconds: ptr(int64(60))}
		},
	} {
		next := later()
		edit(&next)
		if err := next.ValidateEdit(PlatformScope(), Defaults(), held); err == nil {
			t.Errorf("%s: an unknown value was added or changed", name)
		}
	}
	// An organization holds its own, over a platform that knows none of them.
	own := PolicySpec{Roles: later().Roles, Categories: later().Categories}
	if err := own.ValidateEdit(ScopeForOrg("ox"), Defaults(), own); err != nil {
		t.Errorf("an organization's edit: %v", err)
	}
}
