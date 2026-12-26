// Package mfatest supplies an independent authenticator to integration tests.
package mfatest

import (
	"crypto/hmac"
	"crypto/sha1" // #nosec G505 -- test the existing legacy authenticator compatibility path.
	"crypto/sha512"
	"encoding/base32"
	"encoding/binary"
	"fmt"
	"hash"
	"net/url"
	"testing"
	"time"
)

func Code(t *testing.T, uri string, now time.Time) string {
	t.Helper()
	return code(t, uri, now, sha512.New)
}

// LegacyCode emulates a legacy app that ignored the requested algorithm.
func LegacyCode(t *testing.T, uri string, now time.Time) string {
	t.Helper()
	return code(t, uri, now, sha1.New)
}

func code(t *testing.T, uri string, now time.Time, algorithm func() hash.Hash) string {
	t.Helper()
	u, err := url.Parse(uri)
	if err != nil {
		t.Fatal("invalid enrollment URI")
	}
	seed, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(u.Query().Get("secret"))
	if err != nil {
		t.Fatal("invalid test seed")
	}
	defer clear(seed)
	h := hmac.New(algorithm, seed)
	h.Write(binary.BigEndian.AppendUint64(nil, uint64(now.Unix()/30)))
	d := h.Sum(nil)
	code := binary.BigEndian.Uint32(d[d[len(d)-1]&15:]) & 0x7fffffff
	return fmt.Sprintf("%06d", code%1000000)
}
