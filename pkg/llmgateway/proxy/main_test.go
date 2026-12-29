package proxy

import (
	"os"
	"testing"

	"github.com/iterion-cloud/iterion/internal/pricingtest"
)

// The tests read the gateway's answers with claw's own client, which links its
// price tables: no verdict may depend on the host's cache of them.
func TestMain(m *testing.M) { os.Exit(pricingtest.Run(m.Run)) }
