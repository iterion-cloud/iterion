package marketplace_test

import (
	"testing"

	"github.com/iterion-cloud/iterion/pkg/marketplace"
	"github.com/iterion-cloud/iterion/pkg/marketplace/marketplacetest"
)

// The JSON file store runs the guarded-write conformance suite.
func TestJSONStore_UpsertGuarded(t *testing.T) {
	marketplacetest.UpsertGuardedConformance(t, func(t *testing.T) marketplace.Store {
		s, err := marketplace.NewJSONStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		return s
	})
}
