package main

import (
	"os"
	"testing"

	"github.com/iterion-cloud/iterion/internal/pricingtest"
	iterauth "github.com/iterion-cloud/iterion/pkg/auth"
)

// The test binary links a live model-pricing tier: isolate it from the
// host's cache and the network (#3257). Password hashing is cheap here
// (iterauth.UseCheapPasswordHashingForTests): pkg/auth tests the costs.
func TestMain(m *testing.M) {
	iterauth.UseCheapPasswordHashingForTests()
	os.Exit(pricingtest.Run(m.Run))
}
