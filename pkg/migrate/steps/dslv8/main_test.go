package dslv8_test

import (
	"os"
	"testing"

	"github.com/iterion-cloud/iterion/internal/pricingtest"
)

// The parity witness links the CLI, and through it a live model-pricing
// tier: isolate it from the host's cache and the network (#3257).
func TestMain(m *testing.M) { os.Exit(pricingtest.Run(m.Run)) }
