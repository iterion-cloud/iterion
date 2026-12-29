// Package sealtest makes the sealers and rings of tests.
package sealtest

import (
	"bytes"
	"crypto/rand"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/secure/seal"
)

// New returns a sealer with a key of its own.
func New(t testing.TB) *seal.AESGCMSealer {
	t.Helper()
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	s, err := seal.NewAESGCMSealer(key)
	if err != nil {
		t.Fatalf("NewAESGCMSealer: %v", err)
	}
	return s
}

// Ring returns the keys of a ring: the same id has the same key in every ring.
func Ring(ids ...string) map[string][]byte {
	ring := map[string][]byte{}
	for _, id := range ids {
		ring[id] = bytes.Repeat([]byte{id[0]}, 32)
	}
	return ring
}
