package mfa

import (
	"slices"
	"testing"
)

// keyAllowedBeforeSigClass is KeyAllowed as it read before the class table
// moved to sigclass: the oracle of TestKeyAllowedOnSigClass.
func keyAllowedBeforeSigClass(p PolicySpec, passwordless bool, algorithm, curve string, rsaBits int) bool {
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

// TestKeyAllowedOnSigClass: KeyAllowed reads the one class table and
// answers as it did before, over every algorithm, curve, size and class
// set a policy can hold.
func TestKeyAllowedOnSigClass(t *testing.T) {
	curves := []string{"", "P-256", "P-384", "P-521", "secp256k1", "Ed25519", "Ed448", "X25519"}
	bits := []int{0, -1, 1024, 2048, 3071, 3072, 4096}
	algs := append(slices.Clone(publicAlgorithms), "HS256", "none", "")
	var classSets [][]Class
	for mask := 0; mask < 1<<len(publicClasses); mask++ {
		var set []Class
		for i, c := range publicClasses {
			if mask&(1<<i) != 0 {
				set = append(set, c)
			}
		}
		classSets = append(classSets, set)
	}
	// The passwordless side holds the complement of the other side's set,
	// so a check reading the wrong side answers differently; Broken ranges
	// over every subset of the classes.
	complement := func(set []Class) []Class {
		var out []Class
		for _, c := range publicClasses {
			if !slices.Contains(set, c) {
				out = append(out, c)
			}
		}
		return out
	}
	cases, accepted := 0, 0
	for _, set := range classSets {
		for _, broken := range classSets {
			for _, passwordless := range []bool{false, true} {
				p := PolicySpec{Classes: set, Algorithms: publicAlgorithms, PasswordlessClasses: complement(set), PasswordlessAlgorithms: publicAlgorithms, Broken: broken}
				for _, alg := range algs {
					for _, crv := range curves {
						for _, b := range bits {
							cases++
							want := keyAllowedBeforeSigClass(p, passwordless, alg, crv, b)
							if got := p.KeyAllowed(passwordless, alg, crv, b); got != want {
								t.Fatalf("KeyAllowed(%v, %q, %q, %d) under %v broken %v = %v, before %v", passwordless, alg, crv, b, set, broken, got, want)
							}
							if want {
								accepted++
							}
						}
					}
				}
			}
		}
	}
	if accepted == 0 || accepted == cases {
		t.Fatalf("the grid is degenerate: %d accepted of %d", accepted, cases)
	}
	if ClassPQ != "pq" || ClassInterim != "interim" || ClassLegacy != "legacy" || ClassClassical256 != "classical_256" || ClassEdDSA != "eddsa" {
		t.Fatal("the class names moved")
	}
}
