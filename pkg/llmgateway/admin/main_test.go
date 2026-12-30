package admin

import (
	"os"
	"testing"

	"github.com/iterion-cloud/iterion/internal/pricingtest"
)

// The price feeds this package declares bring the live pricing tiers with them.
func TestMain(m *testing.M) { os.Exit(pricingtest.Run(m.Run)) }
