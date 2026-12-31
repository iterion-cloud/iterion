package server

import (
	"os"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/iterion-cloud/iterion/pkg/internal/mongotest"
	"github.com/iterion-cloud/iterion/pkg/marketplace"
	"github.com/iterion-cloud/iterion/pkg/marketplace/marketplacetest"
)

// The Mongo marketplace store runs the guarded-write conformance suite the
// JSON store runs (pkg/marketplace), each case on a database of its own.
// It lives in this package because the mongo-conformance job runs it.
func TestMongoMarketplaceStore_UpsertGuarded(t *testing.T) {
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("ITERION_TEST_MONGO_URI not set; the Mongo marketplace store's guarded write is unverified")
	}
	marketplacetest.UpsertGuardedConformance(t, func(t *testing.T) marketplace.Store {
		ctx, cancel := mongotest.Ctx(t)
		defer cancel()
		client, err := mongo.Connect(options.Client().ApplyURI(uri))
		if err != nil {
			t.Fatal(err)
		}
		db := client.Database("iterion_marketplace_guard_" + bson.NewObjectID().Hex())
		t.Cleanup(func() {
			clean, c := mongotest.TeardownCtx()
			defer c()
			_ = db.Drop(clean)
			_ = client.Disconnect(clean)
		})
		if err := marketplace.EnsureSchema(ctx, db); err != nil {
			t.Fatal(err)
		}
		return marketplace.NewMongoStore(db)
	})
}
