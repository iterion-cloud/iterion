package mfa

import (
	"slices"
	"testing"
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
}

func TestRiskRulesAndModeCompare(t *testing.T) {
	tight := Defaults()
	wide := Defaults()
	wide.RiskRules = []RiskRule{RiskNewDevice}
	if _, proof := Compare(tight, wide); !proof {
		t.Error("removing a risk rule is not a relaxation")
	}
	if _, proof := Compare(wide, tight); proof {
		t.Error("adding a risk rule asked for a relaxation proof")
	}
	risky := Defaults()
	risky.Mode = "on_risk"
	if _, proof := Compare(tight, risky); !proof {
		t.Error("every_login to on_risk is not a relaxation")
	}
	if _, proof := Compare(risky, tight); proof {
		t.Error("back to every_login asked for a relaxation proof")
	}
	longer := Defaults()
	longer.RememberSeconds = ptr(int64(900))
	shorter := Defaults()
	shorter.RememberSeconds = ptr(int64(60))
	if _, proof := Compare(Defaults(), longer); !proof {
		t.Error("enabling remember-device is not a relaxation")
	}
	if _, proof := Compare(longer, shorter); proof {
		t.Error("shortening remember-device asked for a relaxation proof")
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
