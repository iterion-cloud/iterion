package secrets

import (
	"crypto/hkdf"
	"crypto/sha512"
	"errors"
)

func extractDerivationKey(material []byte) ([]byte, error) {
	return hkdf.Extract(sha512.New384, material, nil)
}

// DeriveKey expands the per-key HKDF-SHA-384 PRK under a protocol label.
// The caller owns the returned bytes. Never fall back to the current key
// when opening a record from an earlier rotation.
func (s *KeyRingSealer) DeriveKey(kid, label string) ([]byte, error) {
	if s == nil || kid == "" || label == "" || len(s.derivations[kid]) == 0 {
		return nil, errors.New("key ring: missing derivation key or label")
	}
	return hkdf.Expand(sha512.New384, s.derivations[kid], label, sha512.Size384)
}
