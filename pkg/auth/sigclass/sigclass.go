// Package sigclass is the one table of ADR-191 §5's signature classes: the
// classes of a public key that verifies under an algorithm. It imports the
// standard library only (TestSigClassIsALeaf), so the OIDC connector can
// classify the key that verified an ID token without pkg/auth/mfa's store
// dependencies, and the policy's key check reads the same table.
package sigclass

// Class is a signature class of ADR-191 §5.
type Class string

const (
	// PQ is a post-quantum signature (ML-DSA).
	PQ Class = "pq"
	// Interim is RSA of 3072 bits or more, ECDSA on P-384 or P-521.
	Interim Class = "interim"
	// Legacy is RSA below 3072 bits.
	Legacy Class = "legacy"
	// Classical256 is a 256-bit elliptic curve: P-256, secp256k1, Ed25519.
	Classical256 Class = "classical_256"
	// EdDSA is an Edwards-curve signature, Ed25519 or Ed448.
	EdDSA Class = "eddsa"
)

// Classes returns the classes of a key verifying under alg: on curve crv,
// or of rsaBits bits for RSA (zero for every other key). False means alg
// names another key type, curve or size than the key's. A key carries
// every class it returns; a policy accepts it only if it accepts them all.
func Classes(alg, crv string, rsaBits int) ([]Class, bool) {
	switch alg {
	case "RS256", "RS384", "RS512", "PS256", "PS384", "PS512":
		switch {
		case crv != "" || rsaBits <= 0:
			return nil, false
		case rsaBits < 3072:
			return []Class{Legacy}, true
		}
		return []Class{Interim}, true
	}
	if rsaBits != 0 {
		return nil, false
	}
	on := func(curve string, classes ...Class) ([]Class, bool) {
		if crv != curve {
			return nil, false
		}
		return classes, true
	}
	switch alg {
	case "ES256", "ESP256":
		return on("P-256", Classical256)
	case "ES384", "ESP384":
		return on("P-384", Interim)
	case "ES512", "ESP512":
		return on("P-521", Interim)
	case "ES256K":
		return on("secp256k1", Classical256)
	case "EdDSA":
		if crv == "Ed448" {
			return []Class{EdDSA}, true
		}
		return on("Ed25519", Classical256, EdDSA)
	case "Ed25519":
		return on("Ed25519", Classical256, EdDSA)
	case "Ed448":
		return on("Ed448", EdDSA)
	case "ML-DSA-44", "ML-DSA-65", "ML-DSA-87":
		return on("", PQ)
	}
	return nil, false
}
