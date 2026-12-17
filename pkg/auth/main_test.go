package auth

import (
	"os"
	"testing"
)

// TestMain makes the suite's password hashing cheap: the tests that are
// about the costs build their hashers with explicit parameters, or set the
// previous release's legacy cost on the hasher they examine.
func TestMain(m *testing.M) {
	UseCheapPasswordHashingForTests()
	os.Exit(m.Run())
}
