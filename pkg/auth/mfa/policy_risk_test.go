package mfa

import (
	"slices"
	"testing"
	"time"
)

func TestRiskRulesPolicy(t *testing.T) {
	platform := Scope{Kind: ScopePlatform}
	org := ScopeForOrg("o1")
	def := Defaults()
	if def.Mode != "every_login" || !slices.Equal(def.RiskRules, AllRiskRules()) {
		t.Fatalf("defaults: mode=%q rules=%v", def.Mode, def.RiskRules)
	}
	for _, mode := range []string{"", "every_login", "on_risk"} {
		spec := Defaults()
		spec.Mode = mode
		if err := spec.Validate(platform, Defaults()); err != nil {
			t.Errorf("platform mode %q refused: %v", mode, err)
		}
	}
	bad := Defaults()
	bad.Mode = "sometimes"
	if bad.Validate(platform, Defaults()) == nil {
		t.Error("unknown mode accepted")
	}
	tenant := PolicySpec{Mode: "on_risk"}
	if tenant.Validate(org, def) == nil {
		t.Error("tenant set mode")
	}
	unknown := Defaults()
	unknown.RiskRules = []RiskRule{"not_a_rule"}
	if unknown.Validate(platform, Defaults()) == nil {
		t.Error("unknown risk rule accepted")
	}
	dupe := Defaults()
	dupe.RiskRules = []RiskRule{RiskNewDevice, RiskNewDevice}
	if dupe.Validate(platform, Defaults()) == nil {
		t.Error("duplicate risk rule accepted")
	}
	// The platform widens by removing a rule; the child may only add it back.
	parent := Defaults()
	parent.RiskRules = []RiskRule{RiskNewDevice}
	parentEff := Resolve([]Layer{{Scope: platform, Spec: parent}}).Effective
	if !slices.Equal(parentEff.RiskRules, []RiskRule{RiskNewDevice}) {
		t.Fatalf("platform narrowed list: %v", parentEff.RiskRules)
	}
	child := PolicySpec{RiskRules: []RiskRule{RiskNewDevice, RiskClassicalTransport}}
	if err := child.Validate(org, parentEff); err != nil {
		t.Fatalf("child add refused: %v", err)
	}
	remove := PolicySpec{RiskRules: []RiskRule{}}
	if remove.Validate(org, parentEff) == nil {
		t.Error("child removed a parent risk rule")
	}
	eff := Resolve([]Layer{{Scope: platform, Spec: parent}, {Scope: org, Spec: child}}).Effective
	if !slices.Equal(eff.RiskRules, []RiskRule{RiskNewDevice, RiskClassicalTransport}) {
		t.Fatalf("cascade result: %v", eff.RiskRules)
	}
	// A child cannot introduce a remembered device the parent disabled.
	enable := PolicySpec{RememberSeconds: ptr(int64(60))}
	if err := enable.Validate(org, Defaults()); err == nil {
		t.Error("child enabled remember-device under a parent that disables it")
	}
	lengthen := PolicySpec{RememberSeconds: ptr(int64(120))}
	if err := lengthen.Validate(org, Resolve([]Layer{{Scope: platform, Spec: PolicySpec{RememberSeconds: ptr(int64(60))}}}).Effective); err == nil {
		t.Error("child lengthened the parent remember duration")
	}
	shorten := PolicySpec{RememberSeconds: ptr(int64(30))}
	if err := shorten.Validate(org, Resolve([]Layer{{Scope: platform, Spec: PolicySpec{RememberSeconds: ptr(int64(60))}}}).Effective); err != nil {
		t.Errorf("child shortened the parent remember duration: %v", err)
	}
}

func TestRiskRulesAndModeCompare(t *testing.T) {
	tight := Defaults()
	wide := Defaults()
	wide.RiskRules = []RiskRule{RiskNewDevice}
	if _, proof := Compare(PlatformScope(), tight, wide); !proof {
		t.Error("removing a risk rule is not a relaxation")
	}
	if _, proof := Compare(PlatformScope(), wide, tight); proof {
		t.Error("adding a risk rule asked for a relaxation proof")
	}
	risky := Defaults()
	risky.Mode = "on_risk"
	if _, proof := Compare(PlatformScope(), tight, risky); !proof {
		t.Error("every_login to on_risk is not a relaxation")
	}
	if _, proof := Compare(PlatformScope(), risky, tight); proof {
		t.Error("back to every_login asked for a relaxation proof")
	}
	longer := Defaults()
	longer.RememberSeconds = ptr(int64(900))
	shorter := Defaults()
	shorter.RememberSeconds = ptr(int64(60))
	if _, proof := Compare(PlatformScope(), Defaults(), longer); !proof {
		t.Error("enabling remember-device is not a relaxation")
	}
	if _, proof := Compare(PlatformScope(), longer, shorter); proof {
		t.Error("shortening remember-device asked for a relaxation proof")
	}
	if _, proof := Compare(PlatformScope(), Defaults(), shorter); !proof {
		t.Error("enabling remember-device under a disabled default did not ask for a relaxation proof")
	}
	if _, proof := Compare(PlatformScope(), longer, Defaults()); proof {
		t.Error("disabling remember-device asked for a relaxation proof")
	}
}

func TestRiskSignalsMatchRules(t *testing.T) {
	s := SignalNewDevice | SignalClassicalTransport
	if !s.Matches([]RiskRule{RiskNewDevice}) || !s.Matches([]RiskRule{RiskCloneWarning, RiskClassicalTransport}) {
		t.Fatal("matching rule missed")
	}
	if s.Matches([]RiskRule{RiskCloneWarning}) || s.Matches(nil) {
		t.Fatal("absent rule matched")
	}
	if got := s.Rules(); !slices.Equal(got, []RiskRule{RiskNewDevice, RiskClassicalTransport}) {
		t.Fatalf("rules = %v", got)
	}
}

// LandingRequired marks a destination where the account's role owes a
// requirement, even while the grace leaves the binding floor empty.
func TestResolveForLandingRequired(t *testing.T) {
	platform, org, other := PlatformScope(), ScopeForOrg("Y"), ScopeForOrg("Z")
	now := time.Unix(1_800_000_000, 0).UTC()
	spec := PolicySpec{Roles: map[string]RoleRule{"org:member": {Required: ptr(true), Minimum: AAL2}}}
	snap := Snapshot{Current: map[string]Revision{
		platform.PolicyKey(): {Scope: platform, Policy: Defaults(), At: now.Add(-time.Hour)},
		org.PolicyKey():      {Scope: org, Policy: spec, At: now.Add(-time.Minute)},
	}}
	facts := Facts{Memberships: []Membership{{org, "org:member"}}, Account: Account{Credentials: []Credential{
		{ID: "pw", Version: 1, Method: KindPassword, Level: AAL1, Anchors: Anchors{}},
	}}}
	var line Timeline
	p, _ := snap.ResolveFor(&line, facts, org, "", now, now.Add(-time.Minute))
	if !p.LandingRequired || len(p.Binding) != 0 {
		t.Fatalf("in grace: landing=%v binding=%v; want required with an empty floor", p.LandingRequired, p.Binding)
	}
	p, _ = snap.ResolveFor(&line, facts, other, "", now, now.Add(-time.Minute))
	if p.LandingRequired {
		t.Fatal("landing required where no role owes a requirement")
	}
	p, _ = snap.ResolveFor(&line, Facts{Account: facts.Account}, org, "", now, now.Add(-time.Minute))
	if p.LandingRequired {
		t.Fatal("landing required without a role assignment")
	}
}
