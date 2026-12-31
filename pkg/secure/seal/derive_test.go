package seal_test

import (
	"bytes"
	"crypto/hkdf"
	"crypto/sha512"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/secure/seal"
)

func TestDeriveKey(t *testing.T) {
	key := bytes.Repeat([]byte{1}, 32)
	ring, err := seal.NewKeyRingSealer(map[string][]byte{"first": key, "current": bytes.Repeat([]byte{2}, 32)}, "current")
	if err != nil {
		t.Fatal(err)
	}
	const label = "iterion/act-id/v1"
	expected, err := hkdf.Key(sha512.New384, key, nil, label, sha512.Size384)
	if err != nil {
		t.Fatal(err)
	}
	clear(key)
	for _, tc := range []struct {
		id, label   string
		same, valid bool
	}{
		{"first", label, true, true}, {"current", label, false, true}, {"first", "iterion/recovery/v1", false, true},
		{"retired", label, false, false}, {"first", "", false, false}, {"", label, false, false},
	} {
		got, err := ring.DeriveKey(tc.id, tc.label)
		if (err == nil) != tc.valid || (tc.valid && (len(got) != sha512.Size384 || bytes.Equal(got, expected) != tc.same)) {
			t.Fatal("key selection or derivation domain mismatch")
		}
		clear(got)
	}
	again, err := ring.DeriveKey("first", label)
	if err != nil || !bytes.Equal(again, expected) {
		t.Fatal("derivation aliased a caller buffer")
	}
}
