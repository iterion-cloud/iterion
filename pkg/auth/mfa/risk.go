package mfa

import "slices"

// RiskRule names one adaptive signal an on_risk sign-in acts on. The
// vocabulary is closed: a rule becomes effective only when its signal is
// present, and a level below the platform can add a rule the platform
// removed, never remove one.
type RiskRule string

const (
	RiskNewDevice          RiskRule = "new_device"
	RiskNewNetwork         RiskRule = "new_network"
	RiskNewUserAgent       RiskRule = "new_user_agent"
	RiskRecentFailures     RiskRule = "recent_failures"
	RiskCloneWarning       RiskRule = "clone_warning"
	RiskStaleStrongProof   RiskRule = "stale_strong_proof"
	RiskClassicalTransport RiskRule = "classical_transport"
)

// AllRiskRules returns the closed vocabulary in display order.
func AllRiskRules() []RiskRule {
	return []RiskRule{
		RiskNewDevice, RiskNewNetwork, RiskNewUserAgent, RiskRecentFailures,
		RiskCloneWarning, RiskStaleStrongProof, RiskClassicalTransport,
	}
}

func validRiskRule(r RiskRule) bool { return slices.Contains(AllRiskRules(), r) }

// AllSignals marks every signal as present: the fail-closed answer when a
// risk read cannot be completed.
func AllSignals() RiskSignals {
	var s RiskSignals
	for _, rule := range AllRiskRules() {
		s |= s.bit(rule)
	}
	return s
}

// RiskSignals is the set of signals one sign-in attempt presented. The
// built-in evaluator fills it; the gate only asks whether the effective
// policy's rules match it.
type RiskSignals uint8

const (
	SignalNewDevice RiskSignals = 1 << iota
	SignalNewNetwork
	SignalNewUserAgent
	SignalRecentFailures
	SignalCloneWarning
	SignalStaleStrongProof
	SignalClassicalTransport
)

func (s RiskSignals) bit(r RiskRule) RiskSignals {
	switch r {
	case RiskNewDevice:
		return SignalNewDevice
	case RiskNewNetwork:
		return SignalNewNetwork
	case RiskNewUserAgent:
		return SignalNewUserAgent
	case RiskRecentFailures:
		return SignalRecentFailures
	case RiskCloneWarning:
		return SignalCloneWarning
	case RiskStaleStrongProof:
		return SignalStaleStrongProof
	case RiskClassicalTransport:
		return SignalClassicalTransport
	}
	return 0
}

// Matches reports whether one of the effective rules saw its signal.
func (s RiskSignals) Matches(rules []RiskRule) bool {
	for _, rule := range rules {
		if bit := s.bit(rule); bit != 0 && s&bit != 0 {
			return true
		}
	}
	return false
}

// Rules returns the vocabulary entries present in s, in display order.
func (s RiskSignals) Rules() []RiskRule {
	var out []RiskRule
	for _, rule := range AllRiskRules() {
		if bit := s.bit(rule); bit != 0 && s&bit != 0 {
			out = append(out, rule)
		}
	}
	return out
}

func unionRiskRules(a, b []RiskRule) []RiskRule {
	out := slices.Clone(a)
	for _, rule := range b {
		if !slices.Contains(out, rule) {
			out = append(out, rule)
		}
	}
	return out
}
