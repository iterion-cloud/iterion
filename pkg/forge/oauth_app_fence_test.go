package forge

import (
	"context"
	"errors"
	"os"
	"reflect"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
	"github.com/iterion-cloud/iterion/pkg/internal/mongotest"
)

func TestOAuthAppPublicationFence(t *testing.T) {
	t.Run("Memory", func(t *testing.T) {
		oauthAppPublicationFence(t, NewMemoryOAuthAppStore(), credentialtx.SharedMemory())
	})
	t.Run("Mongo", func(t *testing.T) {
		uri := os.Getenv("ITERION_TEST_MONGO_URI")
		if uri == "" {
			t.Skip("requires a Mongo replica set")
		}
		client, err := mongo.Connect(options.Client().ApplyURI(uri))
		if err != nil {
			t.Fatal("Mongo setup failed")
		}
		db := client.Database("iterion_app_fence_" + bson.NewObjectID().Hex())
		t.Cleanup(func() {
			ctx, cancel := mongotest.TeardownCtx()
			defer cancel()
			if db.Drop(ctx) != nil {
				t.Error("could not drop database")
			}
			if client.Disconnect(ctx) != nil {
				t.Error("could not disconnect client")
			}
		})
		apps := NewMongoOAuthAppStore(db)
		if apps.EnsureSchema(t.Context()) != nil {
			t.Fatal("schema setup failed")
		}
		oauthAppPublicationFence(t, apps, credentialtx.NewMongo(db))
	})
}

func oauthAppPublicationFence(t *testing.T, apps OAuthAppStore, runner credentialtx.Runner) {
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)
	app := ForgeOAuthApp{ID: "app", TenantID: "team", Provider: ProviderGitLab, ClientID: "example", CreatedAt: now, UpdatedAt: now, LastUsedAt: &now, WriteID: "original"}
	if apps.Create(ctx, app) != nil {
		t.Fatal("application setup")
	}
	before, err := apps.Get(ctx, app.ID)
	if err != nil {
		t.Fatal("application missing")
	}
	if apps.FencePublication(ctx, app.TenantID, app.ID) == nil {
		t.Error("accepted a non-transactional fence")
	}
	for _, target := range []struct{ owner, id string }{{"elsewhere", app.ID}, {app.TenantID, "absent"}} {
		err := runner.Run(ctx, func(tx context.Context) error { return apps.FencePublication(tx, target.owner, target.id) })
		if !errors.Is(err, ErrOAuthAppNotFound) {
			t.Error("wrong tenant or missing record accepted")
		}
	}
	abort := errors.New("stop publication")
	err = runner.Run(ctx, func(tx context.Context) error {
		if err := apps.FencePublication(tx, app.TenantID, app.ID); err != nil {
			return err
		}
		if err := apps.Delete(tx, app.ID); err != nil {
			return err
		}
		return abort
	})
	if !errors.Is(err, abort) {
		t.Fatal("failed to stage deletion")
	}
	if runner.Run(ctx, func(tx context.Context) error { return apps.FencePublication(tx, app.TenantID, app.ID) }) != nil {
		t.Fatal("fence rejected a live application")
	}
	after, err := apps.Get(ctx, app.ID)
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatal("fence changed the application")
	}
}
