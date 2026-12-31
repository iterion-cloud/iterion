package mfa

import (
	"slices"

	"github.com/iterion-cloud/iterion/pkg/auth/sigclass"
)

// Compare considers a loss of feasibility a relaxation too, judged for a
// requirement bound at scope. Callers check the entire affected subtree
// while holding the policy edit fence.
func Compare(scope Scope, old, next PolicySpec) (rises []string, proof bool) {
	change := func(field string, narrow, wide bool) {
		if narrow {
			rises = append(rises, field)
		}
		proof = proof || wide
	}
	change("primaries", !subset(old.Primaries, next.Primaries), !subset(next.Primaries, old.Primaries))
	change("methods", !subset(old.Methods, next.Methods), !subset(next.Methods, old.Methods))
	change("classes", !subset(old.Classes, next.Classes), !subset(next.Classes, old.Classes))
	change("algorithms", !subset(old.Algorithms, next.Algorithms), !subset(next.Algorithms, old.Algorithms))
	change("totp_algorithms", !subset(old.TOTPAlgorithms, next.TOTPAlgorithms), !subset(next.TOTPAlgorithms, old.TOTPAlgorithms))
	change("passwordless_classes", !subset(old.PasswordlessClasses, next.PasswordlessClasses), !subset(next.PasswordlessClasses, old.PasswordlessClasses))
	change("passwordless_algorithms", !subset(old.PasswordlessAlgorithms, next.PasswordlessAlgorithms), !subset(next.PasswordlessAlgorithms, old.PasswordlessAlgorithms))
	change("require_pq_transport", !*old.RequirePQTransport && *next.RequirePQTransport, *old.RequirePQTransport && !*next.RequirePQTransport)
	proof = proof || !subset(old.Broken, next.Broken) || !subset(next.Broken, old.Broken) || *next.FloorSeconds > *old.FloorSeconds || *next.GraceSeconds > *old.GraceSeconds
	// on_risk asks fewer challenges than every_login, which a mode this binary
	// does not know reads as; removing a risk rule widens; adding one tightens
	// without a hold.
	if old.Mode != "on_risk" && next.Mode == "on_risk" {
		proof = true
	}
	proof = proof || !subset(old.RiskRules, next.RiskRules)
	if (old.RememberSeconds == nil && next.RememberSeconds != nil && *next.RememberSeconds > 0) ||
		(old.RememberSeconds != nil && next.RememberSeconds != nil && *next.RememberSeconds > *old.RememberSeconds) {
		proof = true
	}
	for k, rule := range next.Roles {
		prev, known := old.Roles[k]
		if !known {
			prev = defaultRole(k)
		}
		if *prev.Required && (!*rule.Required || rule.Minimum.rank() < prev.Minimum.rank()) ||
			*rule.Required && !next.CanMeetAt(scope, rule.Minimum) && (len(rises) > 0 || !*prev.Required || prev.Minimum != rule.Minimum) {
			proof = true
		}
	}
	for k, rule := range next.Categories {
		prev := old.Categories[k]
		if *prev.MaxAgeSeconds > 0 && (*rule.MaxAgeSeconds == 0 || *rule.MaxAgeSeconds > *prev.MaxAgeSeconds) ||
			rule.Minimum.rank() < prev.Minimum.rank() || rule.Minimum != "" && !next.CanMeetAt(scope, rule.Minimum) && (len(rises) > 0 || rule.Minimum != prev.Minimum) {
			proof = true
		}
	}
	return rises, proof
}

// KeyAllowed reserves the all-of semantics of §5 for future key methods.
// It tests policy only and does not add a credential kind to the gate.
func (p PolicySpec) KeyAllowed(passwordless bool, algorithm, curve string, rsaBits int) bool {
	allowed, algs := p.Classes, p.Algorithms
	if passwordless {
		allowed, algs = p.PasswordlessClasses, p.PasswordlessAlgorithms
	}
	if !slices.Contains(publicAlgorithms, algorithm) || !slices.Contains(algs, algorithm) {
		return false
	}
	classes, ok := sigclass.Classes(algorithm, curve, rsaBits)
	if !ok {
		return false
	}
	for _, c := range classes {
		if !slices.Contains(allowed, Class(c)) || slices.Contains(p.Broken, Class(c)) {
			return false
		}
	}
	return true
}
