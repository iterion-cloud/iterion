package seal_test

import (
	"bytes"
	"encoding/base64"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/secure/seal"
	"github.com/iterion-cloud/iterion/pkg/secure/seal/sealtest"
)

func TestSealOpenRoundTrip(t *testing.T) {
	s := sealtest.New(t)
	plaintext := []byte("sk-ant-api03-redacted-very-secret")
	aad := []byte("api_key:abc-123")

	sealed, err := s.Seal(plaintext, aad)
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	if len(sealed) <= len(plaintext) {
		t.Fatalf("sealed length %d <= plaintext %d (no auth tag?)", len(sealed), len(plaintext))
	}
	if sealed[0] != 0x01 {
		t.Fatalf("expected version %x, got %x", 0x01, sealed[0])
	}

	recovered, err := s.Open(sealed, aad)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if !bytes.Equal(recovered, plaintext) {
		t.Fatalf("plaintext mismatch: got %q want %q", recovered, plaintext)
	}
}

func TestSealNonceUniqueness(t *testing.T) {
	s := sealtest.New(t)
	pt := []byte("same-plaintext")
	a, _ := s.Seal(pt, nil)
	b, _ := s.Seal(pt, nil)
	if bytes.Equal(a, b) {
		t.Fatalf("identical sealed outputs for same plaintext (nonce reused?)")
	}
}

func TestOpenRejectsTampering(t *testing.T) {
	s := sealtest.New(t)
	sealed, err := s.Seal([]byte("hello"), []byte("ctx"))
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	// Flip a byte in the ciphertext.
	tampered := make([]byte, len(sealed))
	copy(tampered, sealed)
	tampered[len(tampered)-1] ^= 0x01
	if _, err := s.Open(tampered, []byte("ctx")); err == nil {
		t.Fatal("Open accepted tampered ciphertext")
	}
}

func TestOpenRejectsWrongAAD(t *testing.T) {
	s := sealtest.New(t)
	sealed, _ := s.Seal([]byte("payload"), []byte("ctx-A"))
	if _, err := s.Open(sealed, []byte("ctx-B")); err == nil {
		t.Fatal("Open accepted wrong AAD")
	}
}

func TestOpenRejectsShortInput(t *testing.T) {
	s := sealtest.New(t)
	if _, err := s.Open([]byte{0x01, 0x00}, nil); err != seal.ErrSealedFormat {
		t.Fatalf("expected seal.ErrSealedFormat, got %v", err)
	}
}

func TestOpenRejectsUnknownVersion(t *testing.T) {
	s := sealtest.New(t)
	sealed, _ := s.Seal([]byte("payload"), nil)
	sealed[0] = 0xff
	if _, err := s.Open(sealed, nil); err != seal.ErrSealedVersion {
		t.Fatalf("expected seal.ErrSealedVersion, got %v", err)
	}
}

func TestNewAESGCMSealer_KeyLength(t *testing.T) {
	if _, err := seal.NewAESGCMSealer(make([]byte, 16)); err == nil {
		t.Fatal("expected error for 16-byte key")
	}
	if _, err := seal.NewAESGCMSealer(make([]byte, 32)); err != nil {
		t.Fatalf("32-byte key rejected: %v", err)
	}
}

func TestNewAESGCMSealerFromBase64(t *testing.T) {
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i)
	}
	for name, encoded := range map[string]string{
		"std":     base64.StdEncoding.EncodeToString(key),
		"raw":     base64.RawStdEncoding.EncodeToString(key),
		"url":     base64.URLEncoding.EncodeToString(key),
		"raw_url": base64.RawURLEncoding.EncodeToString(key),
	} {
		t.Run(name, func(t *testing.T) {
			s, err := seal.NewAESGCMSealerFromBase64(encoded)
			if err != nil {
				t.Fatalf("NewAESGCMSealerFromBase64(%q): %v", name, err)
			}
			pt := []byte("hello")
			sealed, _ := s.Seal(pt, nil)
			got, err := s.Open(sealed, nil)
			if err != nil || !bytes.Equal(got, pt) {
				t.Fatalf("roundtrip failed: %v", err)
			}
		})
	}

	if _, err := seal.NewAESGCMSealerFromBase64("not_base64$$$"); err == nil {
		t.Fatal("expected error for invalid base64")
	}
}

func TestLast4(t *testing.T) {
	cases := map[string]string{
		"":                  "****",
		"short":             "****",
		"abcdefgh":          "efgh",
		"sk-ant-api03-XYZW": "XYZW",
	}
	for input, want := range cases {
		if got := seal.Last4(input); got != want {
			t.Errorf("Last4(%q) = %q, want %q", input, got, want)
		}
	}
}
