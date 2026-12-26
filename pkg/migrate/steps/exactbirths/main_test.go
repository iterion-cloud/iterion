package exactbirths_test

import (
	"os"
	"testing"

	"github.com/iterion-cloud/iterion/internal/pricingtest"
)

// The test binary links a live model-pricing tier through the preflight
// census the step reads with: isolate it from the host's cache and the
// network (#3257).
func TestMain(m *testing.M) { os.Exit(pricingtest.Run(m.Run)) }
