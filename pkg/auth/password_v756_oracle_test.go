package auth

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/crypto/argon2"
)

// The v7.56.x verifier, the oracle of the expand phase: VerifyPassword and
// parseArgonParams as `git show a1a10eef0:pkg/auth/password.go` has them,
// renamed v756* (parseArgonParams has another signature today) and nothing
// else changed. A release still running it must read every hash written
// before sealing is armed.

// v756VerifyPassword reports whether pw matches the encoded hash. Uses
// constant-time compare on the derived key to avoid timing leaks.
func v756VerifyPassword(pw, encoded string) (bool, error) {
	parts := strings.Split(encoded, "$")
	// Expected: ["", "argon2id", "v=19", "m=65536,t=2,p=1", salt, key]
	if len(parts) != 6 || parts[1] != "argon2id" {
		return false, ErrInvalidPasswordHash
	}
	var version int
	if _, err := fmt.Sscanf(parts[2], "v=%d", &version); err != nil || version != argon2.Version {
		return false, ErrInvalidPasswordHash
	}
	var memory, time uint32
	var parallelism uint8
	if err := v756ParseArgonParams(parts[3], &memory, &time, &parallelism); err != nil {
		return false, ErrInvalidPasswordHash
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil {
		return false, ErrInvalidPasswordHash
	}
	want, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil {
		return false, ErrInvalidPasswordHash
	}
	got := argon2.IDKey([]byte(pw), salt, time, memory, parallelism, uint32(len(want)))
	if subtle.ConstantTimeCompare(got, want) == 1 {
		return true, nil
	}
	return false, nil
}

// v756ParseArgonParams parses the "m=N,t=N,p=N" fragment inline.
func v756ParseArgonParams(s string, m, t *uint32, p *uint8) error {
	for _, kv := range strings.Split(s, ",") {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			return fmt.Errorf("invalid param %q", kv)
		}
		n, err := strconv.ParseUint(v, 10, 32)
		if err != nil {
			return fmt.Errorf("invalid number for %s: %w", k, err)
		}
		switch k {
		case "m":
			*m = uint32(n)
		case "t":
			*t = uint32(n)
		case "p":
			*p = uint8(n)
		default:
			return fmt.Errorf("unknown param %q", k)
		}
	}
	// argon2.IDKey panics when time or threads is 0 (and memory must be
	// non-zero too). A crafted encoded hash with t=0 / p=0 / m=0 would
	// otherwise crash v756VerifyPassword instead of being rejected as malformed.
	if *m == 0 || *t == 0 || *p == 0 {
		return fmt.Errorf("argon2 params must be non-zero (m=%d, t=%d, p=%d)", *m, *t, *p)
	}
	return nil
}

// Before sealing is armed, a hasher holding the key ring writes what the
// v7.56.x release reads: a bare PHC string under the configured cost, which
// that release's verifier parses and accepts — a rollback to it keeps every
// password written meanwhile.
func TestHashBeforeArmingIsReadByTheV756Verifier(t *testing.T) {
	ctx := context.Background()
	h := newTestHasher(t, PasswordHasherOptions{
		Config: PasswordHashConfig{MemoryKiB: 256, Time: 3, Threads: 4},
		Sealer: sealerOver(t, testKeyRing(t, "k1"), "k1"),
	})
	stored, err := h.Hash(ctx, "u1", "rollback-safe-password")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(stored, "$argon2id$v=19$m=256,t=3,p=4$") {
		t.Fatalf("stored before arming = %q, want a bare PHC string under the configured cost", stored)
	}
	ok, err := v756VerifyPassword("rollback-safe-password", stored)
	if err != nil || !ok {
		t.Fatalf("the v7.56.x verifier on a hash written before arming: ok %v, err %v", ok, err)
	}
	if ok, _ := v756VerifyPassword("another-password", stored); ok {
		t.Fatal("the v7.56.x verifier accepted a wrong password")
	}
}
