package seal_test

import (
	"bytes"
	"encoding/base64"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/secure/seal"
	"github.com/iterion-cloud/iterion/pkg/secure/seal/sealtest"
)

func TestKeyRingFromConfig(t *testing.T) {
	b64 := func(id byte) string { return base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{id}, 32)) }

	// Bare single key: a one-entry ring under "default".
	s, err := seal.NewKeyRingFromConfig(b64(1), "", "")
	if err != nil {
		t.Fatal(err)
	}
	if s.CurrentKeyID() != "default" {
		t.Fatalf("single-key ring current %q, want default", s.CurrentKeyID())
	}

	// Ring spec: current must name an entry; ids must not repeat.
	if _, err := seal.NewKeyRingFromConfig("", "a="+b64(1)+",b="+b64(2), "missing"); err == nil {
		t.Fatal("current id outside the ring accepted")
	}
	if _, err := seal.NewKeyRingFromConfig("", "a="+b64(1)+",a="+b64(2), "a"); err == nil {
		t.Fatal("duplicate ring ids accepted")
	}
	if _, err := seal.NewKeyRingFromConfig("", "novalue", "x"); err == nil {
		t.Fatal("entry without id=base64 shape accepted")
	}
	// An entry missing its "id=" is bare key material: the refusal names
	// its position, never its text.
	if _, err := seal.NewKeyRingFromConfig("", "a="+b64(1)+","+b64(2), "a"); err == nil || strings.Contains(err.Error(), b64(2)) || !strings.Contains(err.Error(), "entry 2") {
		t.Fatalf("an entry without its id: %v, want it refused by position, never echoing the key", err)
	}
	if _, err := seal.NewKeyRingFromConfig("", "a="+b64(1)+",b="+b64(2), ""); err == nil {
		t.Fatal("ring without a current id accepted")
	}

	dual, err := seal.NewKeyRingFromConfig("", "a="+b64(1)+",b="+b64(2), "b")
	if err != nil {
		t.Fatal(err)
	}
	if dual.CurrentKeyID() != "b" {
		t.Fatalf("dual ring current %q, want b", dual.CurrentKeyID())
	}
	if _, err := seal.NewKeyRingFromConfig("", "", ""); err == nil {
		t.Fatal("no key material accepted")
	}
}

// At-rest records (api_keys, oauth, generic) carry no key id: rotation
// moves the ring's current key out from under them, and their opens
// must fall back across the ring while the old key remains — the
// reviewer's finding: a "non-destructive" rotation that bricks every
// stored credential is neither.
func TestKeyRingOpenFallsBackAfterRotation(t *testing.T) {
	atRest := []byte("sealed-vendor-credential")
	aad := []byte("api_key:k1")

	pre, err := seal.NewKeyRingSealer(sealtest.Ring("a"), "a")
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := pre.Seal(atRest, aad)
	if err != nil {
		t.Fatal(err)
	}

	rotated, err := seal.NewKeyRingSealer(sealtest.Ring("a", "b"), "b")
	if err != nil {
		t.Fatal(err)
	}
	got, err := rotated.Open(sealed, aad)
	if err != nil {
		t.Fatalf("at-rest record refused after rotation: %v", err)
	}
	if !bytes.Equal(got, atRest) {
		t.Fatal("round-trip lost the payload")
	}

	retired, err := seal.NewKeyRingSealer(sealtest.Ring("b"), "b")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := retired.Open(sealed, aad); err == nil {
		t.Fatal("a record whose key left the ring must refuse")
	}
}
