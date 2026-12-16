package subbottest

import (
	"os"
	"testing"

	"github.com/iterion-cloud/iterion/internal/pricingtest"
)

func TestMain(m *testing.M) { os.Exit(pricingtest.Run(m.Run)) }
