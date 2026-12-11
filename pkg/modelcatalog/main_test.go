package modelcatalog

import (
	"os"
	"testing"

	"github.com/iterion-cloud/iterion/internal/hometest"
	"github.com/iterion-cloud/iterion/internal/pricingtest"
)

// The model-specs cache this catalog fetches lands in the iterion home; hometest keeps it off the operator's and removes it at exit.
func TestMain(m *testing.M) {
	os.Exit(hometest.Isolate(func() int { return pricingtest.Run(m.Run) }))
}
