package secrets

import (
	"errors"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/secure/seal"

	"github.com/iterion-cloud/iterion/pkg/secure/seal/sealtest"
)

// The names of this package are pkg/secure/seal's own: an error returned by
// one package is recognized by a caller of the other.
func TestSealingErrorsAreThoseOfTheSealPackage(t *testing.T) {
	for _, pair := range [][2]error{
		{ErrSealedFormat, seal.ErrSealedFormat},
		{ErrSealedVersion, seal.ErrSealedVersion},
		{ErrSealedAuthenticate, seal.ErrSealedAuthenticate},
		{errNilSealer, seal.ErrNilSealer},
	} {
		if !errors.Is(pair[1], pair[0]) {
			t.Errorf("%v is not %v", pair[1], pair[0])
		}
	}
	sealed, err := sealtest.New(t).Seal([]byte("v"), []byte("a"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sealtest.New(t).Open(sealed, []byte("a")); !errors.Is(err, ErrSealedAuthenticate) {
		t.Fatalf("opened under another key: %v", err)
	}
}

func TestFingerprintIsStableAndShort(t *testing.T) {
	a := FingerprintSHA256("hello")
	b := FingerprintSHA256("hello")
	if a != b {
		t.Fatalf("fingerprint not stable: %s vs %s", a, b)
	}
	if len(a) != 16 {
		t.Fatalf("fingerprint length %d, want 16", len(a))
	}
	if FingerprintSHA256("hello") == FingerprintSHA256("world") {
		t.Fatalf("fingerprint collision on different inputs")
	}
	// Make sure it's hex (no underscore / slash).
	if strings.ContainsAny(a, "_/+= ") {
		t.Fatalf("fingerprint not hex: %s", a)
	}
}
