package mongo

import (
	"testing"

	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

func TestOutcomeEpochCASMongo(t *testing.T) {
	storetest.RunOutcomeEpochCAS(t, correctionMongoStore(t))
}
