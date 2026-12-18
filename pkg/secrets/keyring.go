package secrets

import (
	"crypto/hmac"
	"crypto/sha512"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
)

// KeyedSealer is the seam a caller uses when the KEY matters as much as
// the ciphertext: run-secret bundles record WHICH key sealed them (the
// record's KeyID) so rotation keeps old bundles openable and a runner
// never needs "whatever key the process holds" to match the sealing
// key. The plain Sealer methods keep their exact semantics (operate on
// the ring's CURRENT key) so single-key deployments read identically.
type KeyedSealer interface {
	Sealer
	// CurrentKeyID names the key Seal uses. Never empty for a ring.
	CurrentKeyID() string
	// SealWith seals under the NAMED key; an unknown id is an error.
	SealWith(keyID string, plaintext, aad []byte) ([]byte, error)
	// OpenWith opens under the NAMED key; an unknown id is an error.
	OpenWith(keyID string, sealed, aad []byte) ([]byte, error)
}

// KeyRingSealer implements KeyedSealer over a set of AES-GCM keys.
// Every key must be 32 bytes; the current id must name a ring entry.
type KeyRingSealer struct {
	derivations map[string][]byte
	current     string
	keys        map[string]Sealer
	checks      map[string]string
}

// keyCheckLabel is the message a key check value is the MAC of.
const keyCheckLabel = "iterion/secrets-key-check/v1"

// KeyCheckValue is the check value of key material: HMAC-SHA-384 of a fixed
// label under the key, hex. Two processes holding the same key under one id
// compute the same value; the value tells nothing of the key.
func KeyCheckValue(key []byte) string {
	m := hmac.New(sha512.New384, key)
	m.Write([]byte(keyCheckLabel))
	return hex.EncodeToString(m.Sum(nil))
}

// KeyIDs returns the ids of the ring's keys, sorted.
func (s *KeyRingSealer) KeyIDs() []string {
	ids := make([]string, 0, len(s.keys))
	for id := range s.keys {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// KeyChecks returns the check value (KeyCheckValue) of every ring key by
// id: what processes compare to agree they hold the same ring, never the
// keys.
func (s *KeyRingSealer) KeyChecks() map[string]string {
	out := make(map[string]string, len(s.checks))
	for id, v := range s.checks {
		out[id] = v
	}
	return out
}

// NewKeyRingSealer builds a ring. The map is copied; mutation by the
// caller after return does not affect the ring.
func NewKeyRingSealer(ring map[string][]byte, current string) (*KeyRingSealer, error) {
	if len(ring) == 0 {
		return nil, fmt.Errorf("secrets: empty key ring")
	}
	if current == "" {
		return nil, fmt.Errorf("secrets: key ring needs a current key id")
	}
	if _, ok := ring[current]; !ok {
		return nil, fmt.Errorf("secrets: current key id %q is not in the ring", current)
	}
	keys := make(map[string]Sealer, len(ring))
	checks := make(map[string]string, len(ring))
	derivations := make(map[string][]byte, len(ring))
	for id, material := range ring {
		prk, derivationErr := extractDerivationKey(material)
		if derivationErr != nil {
			return nil, derivationErr
		}
		derivations[id] = prk
		if id == "" {
			return nil, fmt.Errorf("secrets: key ring ids must be non-empty")
		}
		s, err := NewAESGCMSealer(material)
		if err != nil {
			return nil, fmt.Errorf("secrets: ring key %q: %w", id, err)
		}
		keys[id] = s
		checks[id] = KeyCheckValue(material)
	}
	return &KeyRingSealer{current: current, keys: keys, checks: checks, derivations: derivations}, nil
}

// CurrentKeyID implements KeyedSealer.
func (s *KeyRingSealer) CurrentKeyID() string { return s.current }

// Seal implements Sealer over the current key.
func (s *KeyRingSealer) Seal(plaintext, aad []byte) ([]byte, error) {
	return s.keys[s.current].Seal(plaintext, aad)
}

// Open implements Sealer over the current key. A miss falls back to
// the rest of the ring: the id-less records (api_keys, oauth,
// generic_secrets — nothing on them names their key) were sealed under
// whichever key was current when they were written, and rotation moves
// that pointer. GCM authentication gates every attempt, so trying the
// ring is not a weakening; it is what keeps a rotation non-destructive
// for at-rest records that cannot be rewritten on the spot.
func (s *KeyRingSealer) Open(sealed, aad []byte) ([]byte, error) {
	pt, err := s.keys[s.current].Open(sealed, aad)
	if err == nil {
		return pt, nil
	}
	return s.OpenAny(sealed, aad)
}

// SealWith implements KeyedSealer.
func (s *KeyRingSealer) SealWith(keyID string, plaintext, aad []byte) ([]byte, error) {
	key, ok := s.keys[keyID]
	if !ok {
		return nil, fmt.Errorf("secrets: key %q is not in the ring", keyID)
	}
	return key.Seal(plaintext, aad)
}

// OpenWith implements KeyedSealer.
func (s *KeyRingSealer) OpenWith(keyID string, sealed, aad []byte) ([]byte, error) {
	key, ok := s.keys[keyID]
	if !ok {
		return nil, fmt.Errorf("secrets: key %q is not in the ring (rotation removed it?)", keyID)
	}
	return key.Open(sealed, aad)
}

// OpenAny attempts every ring key in sorted-id order — the legacy
// bundle path, where the record predates key ids and the sealing key
// is only known to have been in the ring at some point. GCM
// authentication gates each attempt; trying keys is not a weakening.
func (s *KeyRingSealer) OpenAny(sealed, aad []byte) ([]byte, error) {
	ids := make([]string, 0, len(s.keys))
	for id := range s.keys {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var firstErr error
	for _, id := range ids {
		pt, err := s.keys[id].Open(sealed, aad)
		if err == nil {
			return pt, nil
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	return nil, firstErr
}

// DefaultKeyID is the ring id of a bare ITERION_SECRETS_KEY.
const DefaultKeyID = "default"

// NewKeyRingFromConfig builds the sealer a cloud process seals and
// opens run bundles with. The ring spec ("id=base64,id=base64" with
// ITERION_SECRETS_KEY_ID naming the current key) is the rotation
// surface; a bare single key (the pre-ring configuration) becomes a
// one-entry ring under the id "default". Local desktop processes never
// seal run bundles and keep their own master-key path.
func NewKeyRingFromConfig(singleB64, ringSpec, currentID string) (KeyedSealer, error) {
	ring, err := ParseKeyRingKeys(singleB64, ringSpec)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(ringSpec) == "" {
		return NewKeyRingSealer(ring, DefaultKeyID)
	}
	if currentID == "" {
		return nil, fmt.Errorf("secrets: ITERION_SECRETS_KEYS set but ITERION_SECRETS_KEY_ID does not name the current key")
	}
	return NewKeyRingSealer(ring, currentID)
}

// ParseKeyRingKeys is the key ring's configuration read exactly as a server
// reads it: the ring spec (ITERION_SECRETS_KEYS, comma-separated id=base64
// entries, each trimmed, empty ones skipped) when set, else the bare key
// (ITERION_SECRETS_KEY) under DefaultKeyID. It returns each id's key.
// Refusals name an entry by its position, never its text.
func ParseKeyRingKeys(singleB64, ringSpec string) (map[string][]byte, error) {
	ringSpec = strings.TrimSpace(ringSpec)
	if ringSpec == "" {
		if strings.TrimSpace(singleB64) == "" {
			return nil, fmt.Errorf("secrets: no key material (ITERION_SECRETS_KEY or ITERION_SECRETS_KEYS)")
		}
		key, err := DecodeBase64Lenient(singleB64)
		if err != nil {
			return nil, fmt.Errorf("secrets: decode ITERION_SECRETS_KEY: %w", err)
		}
		return map[string][]byte{DefaultKeyID: key}, nil
	}
	ring := map[string][]byte{}
	for i, part := range strings.Split(ringSpec, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		// Every refusal names the entry by its position, never its text: a
		// malformed entry may be key material, its "id" included (a bare
		// base64 key carries "=" padding).
		n := i + 1
		id, material, found := strings.Cut(part, "=")
		id = strings.TrimSpace(id)
		if !found || id == "" {
			return nil, fmt.Errorf("secrets: ITERION_SECRETS_KEYS entry %d (counting from 1) is not id=base64", n)
		}
		key, err := DecodeBase64Lenient(material)
		if err != nil {
			return nil, fmt.Errorf("secrets: ITERION_SECRETS_KEYS entry %d (counting from 1): %w", n, err)
		}
		if len(key) != 32 {
			return nil, fmt.Errorf("secrets: ITERION_SECRETS_KEYS entry %d (counting from 1): the key is %d bytes, want 32 (is the entry id=base64?)", n, len(key))
		}
		if _, dup := ring[id]; dup {
			return nil, fmt.Errorf("secrets: ITERION_SECRETS_KEYS entry %d (counting from 1) repeats an earlier id", n)
		}
		ring[id] = key
	}
	return ring, nil
}
