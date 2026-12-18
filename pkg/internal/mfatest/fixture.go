// Package mfatest supplies an independent authenticator to integration tests.
package mfatest

import (
	"crypto/hmac"
	"crypto/sha512"
	"encoding/base32"
	"encoding/binary"
	"fmt"
	"net/url"
	"testing"
	"time"
)

func Code(t *testing.T, uri string, now time.Time) string {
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
	h := hmac.New(sha512.New, seed)
	h.Write(binary.BigEndian.AppendUint64(nil, uint64(now.Unix()/30)))
	d := h.Sum(nil)
	code := binary.BigEndian.Uint32(d[d[len(d)-1]&15:]) & 0x7fffffff
	return fmt.Sprintf("%06d", code%1000000)
}
