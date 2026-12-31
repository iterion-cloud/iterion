// Package auth implements the multitenant authentication core:
// password hashing, JWT issuance/verification, refresh token
// rotation, and the per-request Identity carried through ctx.
//
// Subpackage pkg/auth/oidc owns the SSO connectors (Google, GitHub,
// generic OIDC).
package auth

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"golang.org/x/crypto/argon2"
)

// Shape of the PHC strings this package writes. The cost parameters are
// the PasswordHasher's (PasswordHashConfig); salt and key lengths are
// fixed.
const (
	argonSaltLen int    = 16
	argonKeyLen  uint32 = 32
)

// Bounds a stored PHC string must respect before its parameters are
// spent: a stored hash never chooses how much the server computes.
const (
	// maxStoredArgonTime bounds the passes a stored hash may ask for.
	maxStoredArgonTime uint32 = 64
	// minStoredArgonPart/maxStoredArgonPart bound the decoded salt and key
	// lengths; argon2 allocates the key length it is asked for.
	minStoredArgonPart = 8
	maxStoredArgonPart = 64
)

// unsealedPHCPrefix starts every Argon2id PHC string, the format of an
// unsealed stored hash.
const unsealedPHCPrefix = "$argon2id$"

// ErrInvalidPasswordHash is returned when a stored hash is not in a
// format this package writes, or names parameters outside the bounds a
// verification may spend.
var ErrInvalidPasswordHash = errors.New("auth: invalid password hash")

// argonParams are the cost parameters of one Argon2id computation.
type argonParams struct {
	memoryKiB uint32
	time      uint32
	threads   uint8
}

// phc is a parsed Argon2id PHC string.
type phc struct {
	params argonParams
	salt   []byte
	key    []byte
}

// argonDerive is one Argon2id computation: the only call into argon2 the
// package makes, so a hasher can count them (PasswordHasher.derive).
func argonDerive(pw string, salt []byte, p argonParams, keyLen uint32) []byte {
	return argon2.IDKey([]byte(pw), salt, p.time, p.memoryKiB, p.threads, keyLen)
}

// newArgonSalt returns a fresh random salt.
func newArgonSalt() ([]byte, error) {
	salt := make([]byte, argonSaltLen)
	if _, err := rand.Read(salt); err != nil {
		return nil, fmt.Errorf("auth: rand: %w", err)
	}
	return salt, nil
}

// encodePHC encodes a derived key as a PHC string:
// $argon2id$v=19$m=<KiB>,t=<passes>,p=<lanes>$<salt>$<key>.
func encodePHC(p argonParams, salt, key []byte) string {
	return fmt.Sprintf(
		"$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version,
		p.memoryKiB,
		p.time,
		p.threads,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(key),
	)
}

// hashPHC derives pw under p with a fresh salt and encodes it as a PHC
// string, outside any hasher's budget: what a test seeds a store with.
func hashPHC(pw string, p argonParams) (string, error) {
	salt, err := newArgonSalt()
	if err != nil {
		return "", err
	}
	return encodePHC(p, salt, argonDerive(pw, salt, p, argonKeyLen)), nil
}

// parsePHC decodes an Argon2id PHC string. Every malformed input answers
// ErrInvalidPasswordHash; the parameter bounds are the caller's.
func parsePHC(encoded string) (phc, error) {
	parts := strings.Split(encoded, "$")
	// Expected: ["", "argon2id", "v=19", "m=65536,t=3,p=4", salt, key]
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" {
		return phc{}, fmt.Errorf("%w: not an argon2id PHC string", ErrInvalidPasswordHash)
	}
	var version int
	if _, err := fmt.Sscanf(parts[2], "v=%d", &version); err != nil || version != argon2.Version {
		return phc{}, fmt.Errorf("%w: unsupported argon2 version %q", ErrInvalidPasswordHash, parts[2])
	}
	var out phc
	if err := parseArgonParams(parts[3], &out.params); err != nil {
		return phc{}, fmt.Errorf("%w: %v", ErrInvalidPasswordHash, err)
	}
	var err error
	if out.salt, err = base64.RawStdEncoding.DecodeString(parts[4]); err != nil {
		return phc{}, fmt.Errorf("%w: salt: %v", ErrInvalidPasswordHash, err)
	}
	if out.key, err = base64.RawStdEncoding.DecodeString(parts[5]); err != nil {
		return phc{}, fmt.Errorf("%w: key: %v", ErrInvalidPasswordHash, err)
	}
	for name, b := range map[string][]byte{"salt": out.salt, "key": out.key} {
		if len(b) < minStoredArgonPart || len(b) > maxStoredArgonPart {
			return phc{}, fmt.Errorf("%w: %s of %d bytes (want %d..%d)", ErrInvalidPasswordHash, name, len(b), minStoredArgonPart, maxStoredArgonPart)
		}
	}
	return out, nil
}

// matches reports whether derived — pw derived under h's salt and
// parameters — is h's key, in constant time.
func (h phc) matches(derived []byte) bool {
	return subtle.ConstantTimeCompare(derived, h.key) == 1
}

// parseArgonParams parses the "m=N,t=N,p=N" fragment: each key exactly
// once, each value non-zero.
func parseArgonParams(s string, out *argonParams) error {
	seen := map[string]bool{}
	for _, kv := range strings.Split(s, ",") {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			return fmt.Errorf("invalid param %q", kv)
		}
		if seen[k] {
			return fmt.Errorf("param %q repeated", k)
		}
		seen[k] = true
		bits := 32
		if k == "p" {
			bits = 8
		}
		n, err := strconv.ParseUint(v, 10, bits)
		if err != nil {
			return fmt.Errorf("invalid number for %s: %w", k, err)
		}
		switch k {
		case "m":
			out.memoryKiB = uint32(n)
		case "t":
			out.time = uint32(n)
		case "p":
			out.threads = uint8(n)
		default:
			return fmt.Errorf("unknown param %q", k)
		}
	}
	if len(seen) != 3 {
		return fmt.Errorf("want m, t and p, got %q", s)
	}
	// argon2.IDKey panics when time or threads is 0 (and memory must be
	// non-zero too): a crafted stored hash with t=0 / p=0 / m=0 is refused
	// as malformed rather than crashing the verification.
	if out.memoryKiB == 0 || out.time == 0 || out.threads == 0 {
		return fmt.Errorf("argon2 params must be non-zero (m=%d, t=%d, p=%d)", out.memoryKiB, out.time, out.threads)
	}
	return nil
}

// GenerateRandomToken returns a base64-url-encoded n-byte secret
// suitable for invitation tokens, OAuth state, etc. Returns the raw
// bytes too so callers can hash or fingerprint without re-decoding.
func GenerateRandomToken(n int) (token string, raw []byte, err error) {
	raw = make([]byte, n)
	if _, err = rand.Read(raw); err != nil {
		return "", nil, err
	}
	return base64.RawURLEncoding.EncodeToString(raw), raw, nil
}
