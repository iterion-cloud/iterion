// Package secrets holds the credentials iterion keeps at rest (BYOK API
// keys, OAuth credentials, generic secrets, run bundles), each sealed under
// the server's key ring. The sealing itself is pkg/secure/seal; the names
// below are that package's own, kept here for the callers of this one.
package secrets

import "github.com/iterion-cloud/iterion/pkg/secure/seal"

type (
	// Sealer seals and opens secret payloads.
	Sealer = seal.Sealer
	// AESGCMSealer is the Sealer of a single AES-256-GCM master key.
	AESGCMSealer = seal.AESGCMSealer
	// KeyedSealer is a Sealer that names the key it seals under.
	KeyedSealer = seal.KeyedSealer
	// KeyRingSealer is the KeyedSealer of a set of AES-GCM keys.
	KeyRingSealer = seal.KeyRingSealer
)

// Errors a Sealer returns.
var (
	ErrSealedFormat       = seal.ErrSealedFormat
	ErrSealedVersion      = seal.ErrSealedVersion
	ErrSealedAuthenticate = seal.ErrSealedAuthenticate
	errNilSealer          = seal.ErrNilSealer
)

// DefaultKeyID is the ring id of a bare ITERION_SECRETS_KEY.
const DefaultKeyID = seal.DefaultKeyID

// NewAESGCMSealer constructs a sealer from a 32-byte master key.
func NewAESGCMSealer(masterKey []byte) (*AESGCMSealer, error) {
	return seal.NewAESGCMSealer(masterKey)
}

// NewAESGCMSealerFromBase64 constructs a sealer from a base64 master key.
func NewAESGCMSealerFromBase64(b64 string) (*AESGCMSealer, error) {
	return seal.NewAESGCMSealerFromBase64(b64)
}

// DecodeBase64Lenient accepts std/URL/raw variants of base64.
func DecodeBase64Lenient(b64 string) ([]byte, error) { return seal.DecodeBase64Lenient(b64) }

// KeyCheckValue is the check value of key material.
func KeyCheckValue(key []byte) string { return seal.KeyCheckValue(key) }

// NewKeyRingSealer builds a ring.
func NewKeyRingSealer(ring map[string][]byte, current string) (*KeyRingSealer, error) {
	return seal.NewKeyRingSealer(ring, current)
}

// NewKeyRingFromConfig builds the ring a cloud process seals and opens with.
func NewKeyRingFromConfig(singleB64, ringSpec, currentID string) (KeyedSealer, error) {
	return seal.NewKeyRingFromConfig(singleB64, ringSpec, currentID)
}

// ParseKeyRingKeys reads the key ring's configuration as a server does.
func ParseKeyRingKeys(singleB64, ringSpec string) (map[string][]byte, error) {
	return seal.ParseKeyRingKeys(singleB64, ringSpec)
}

// Last4 returns the last four characters of a secret for display.
func Last4(secret string) string { return seal.Last4(secret) }

// FingerprintSHA256 returns a stable 16-char hex fingerprint of a
// secret value: the audit identity of WHICH credential a record or a
// measurement belongs to, without ever revealing it. Correlating logs is
// one use; the usage-cap meter key is another. See fingerprintHex for
// what the value may and may not stand in for.
func FingerprintSHA256(secret string) string {
	return fingerprintHex(secret)
}
