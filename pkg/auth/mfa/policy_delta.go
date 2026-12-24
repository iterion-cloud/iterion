package mfa

import "slices"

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
	// on_risk asks fewer challenges than every_login; removing a risk rule
	// widens; adding one tightens without a hold.
	if old.Mode == "every_login" && next.Mode == "on_risk" {
		proof = true
	}
	proof = proof || !subset(old.RiskRules, next.RiskRules)
	if (old.RememberSeconds == nil && next.RememberSeconds != nil && *next.RememberSeconds > 0) ||
		(old.RememberSeconds != nil && next.RememberSeconds != nil && *next.RememberSeconds > *old.RememberSeconds) {
		proof = true
	}
	for k, rule := range next.Roles {
		prev := old.Roles[k]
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
	accepts := func(c Class) bool { return slices.Contains(allowed, c) && !slices.Contains(p.Broken, c) }
	switch algorithm {
	case "ML-DSA-44", "ML-DSA-65", "ML-DSA-87":
		return accepts("pq") && curve == "" && rsaBits == 0
	case "PS256", "PS384", "PS512", "RS256", "RS384", "RS512":
		if curve != "" || rsaBits <= 0 {
			return false
		}
		if rsaBits < 3072 {
			return accepts("legacy")
		}
		return accepts("interim")
	}
	if rsaBits != 0 {
		return false
	}
	switch algorithm {
	case "ESP384", "ES384":
		return curve == "P-384" && accepts("interim")
	case "ESP512", "ES512":
		return curve == "P-521" && accepts("interim")
	case "ES256", "ESP256":
		return curve == "P-256" && accepts("classical_256")
	case "ES256K":
		return curve == "secp256k1" && accepts("classical_256")
	case "Ed25519", "Ed448", "EdDSA":
		if algorithm != "EdDSA" && algorithm != curve {
			return false
		}
		return accepts("eddsa") && (curve == "Ed448" || curve == "Ed25519" && accepts("classical_256"))
	}
	return false
}
