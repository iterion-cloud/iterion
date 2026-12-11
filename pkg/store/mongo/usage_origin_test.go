package mongo

import (
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
	"testing"
)

func TestUsageOriginMongo(t *testing.T) {
	storetest.RunUsageOriginConformance(t, func(t *testing.T) store.RunStore { return correctionMongoStore(t) })
}
