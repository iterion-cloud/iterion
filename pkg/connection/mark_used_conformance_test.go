package connection_test

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/event"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/iterion-cloud/iterion/pkg/auth/orgsso"
	"github.com/iterion-cloud/iterion/pkg/connection"
	"github.com/iterion-cloud/iterion/pkg/forge"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
	"github.com/iterion-cloud/iterion/pkg/internal/mongotest"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
)

type usageStores struct {
	generic interface {
		secrets.GenericSecretStore
		UpdateIfFingerprint(context.Context, secrets.GenericSecret, string) error
	}
	sso              orgsso.Store
	connections      connection.Store
	forgeConnections connection.ForgeStore
	apps             forge.OAuthAppStore
}

type beforeMetadataWrite struct{}

// A read at the start of Update still leaves a gap before ReplaceOne. The
// driver calls Started synchronously with the write already built. Let a
// second client finish MarkUsed in that gap, without inspecting the command.
func TestMetadataUpdatePreservesConcurrentMarkUsed(t *testing.T) {
	t.Run("memory", func(t *testing.T) {
		s := usageStores{
			generic:          secrets.NewMemoryGenericSecretStore(),
			sso:              orgsso.NewMemoryStore(),
			connections:      connection.NewMemoryStore(),
			forgeConnections: connection.NewMemoryForgeStore(),
			apps:             forge.NewMemoryOAuthAppStore(),
		}
		checkUsageEdits(t, s, s, credentialtx.SharedMemory(), false)
	})
	t.Run("mongo", func(t *testing.T) {
		uri := os.Getenv("ITERION_TEST_MONGO_URI")
		if uri == "" {
			t.Skip("requires a Mongo replica set")
		}
		name := "iterion_edit_usage_" + bson.NewObjectID().Hex()
		connect := func(monitor *event.CommandMonitor) *mongo.Database {
			client, err := mongo.Connect(options.Client().ApplyURI(uri).SetMonitor(monitor))
			if err != nil {
				t.Fatal("Mongo setup failed")
			}
			t.Cleanup(func() {
				ctx, cancel := mongotest.TeardownCtx()
				defer cancel()
				if client.Disconnect(ctx) != nil {
					t.Error("could not disconnect Mongo client")
				}
			})
			return client.Database(name)
		}
		editor := connect(&event.CommandMonitor{Started: func(ctx context.Context, e *event.CommandStartedEvent) {
			if e.CommandName == "update" {
				if mark, ok := ctx.Value(beforeMetadataWrite{}).(func()); ok {
					mark()
				}
			}
		}})
		user := connect(nil)
		t.Cleanup(func() {
			ctx, cancel := mongotest.TeardownCtx()
			defer cancel()
			if editor.Drop(ctx) != nil {
				t.Error("could not drop test database")
			}
		})
		stores := func(db *mongo.Database) usageStores {
			return usageStores{
				generic:          secrets.NewMongoGenericSecretStore(db),
				sso:              orgsso.NewMongoStore(db),
				connections:      connection.NewMongoStore(db),
				forgeConnections: connection.NewMongoForgeStore(db),
				apps:             forge.NewMongoOAuthAppStore(db),
			}
		}
		checkUsageEdits(t, stores(editor), stores(user), credentialtx.NewMongo(editor), true)
	})
}

type usageEdit[T any] struct {
	seed   T
	create func(context.Context, T) error
	get    func(context.Context) (T, error)
	mark   func(context.Context, time.Time) error
	update func(context.Context, T) error
	fields func(*T) (*string, **time.Time)
}

const usageTenant = "team"

func checkUsageEdits(t *testing.T, a, b usageStores, runner credentialtx.Runner, monitored bool) {
	for _, method := range []string{"Update", "UpdateIfFingerprint"} {
		id := "generic-" + method
		edit := usageEdit[secrets.GenericSecret]{
			seed:   secrets.GenericSecret{ID: id, TenantID: usageTenant, ScopeTeamID: usageTenant, Name: "original", Fingerprint: "fp"},
			create: a.generic.Create,
			get:    func(ctx context.Context) (secrets.GenericSecret, error) { return a.generic.Get(ctx, id) },
			mark:   func(ctx context.Context, at time.Time) error { return b.generic.MarkUsed(ctx, id, at) },
			update: a.generic.Update,
			fields: func(s *secrets.GenericSecret) (*string, **time.Time) { return &s.Name, &s.LastUsedAt },
		}
		if method == "UpdateIfFingerprint" {
			edit.update = func(ctx context.Context, s secrets.GenericSecret) error {
				return a.generic.UpdateIfFingerprint(ctx, s, s.Fingerprint)
			}
		}
		t.Run("generic/"+method, func(t *testing.T) { edit.run(t, runner, monitored) })
	}
	const id = "record"
	t.Run("orgSSO", func(t *testing.T) {
		usageEdit[orgsso.OrgSSOProvider]{
			seed:   orgsso.OrgSSOProvider{ID: id, TenantID: usageTenant, Kind: orgsso.KindOIDC},
			create: a.sso.Create,
			get:    func(ctx context.Context) (orgsso.OrgSSOProvider, error) { return a.sso.Get(ctx, id) },
			mark:   func(ctx context.Context, at time.Time) error { return b.sso.MarkUsed(ctx, id, at) },
			update: a.sso.Update,
			fields: func(p *orgsso.OrgSSOProvider) (*string, **time.Time) { return &p.DisplayName, &p.LastUsedAt },
		}.run(t, runner, monitored)
	})
	t.Run("connection", func(t *testing.T) {
		usageEdit[connection.Connection]{
			seed:   conn(id, usageTenant, "probe"),
			create: a.connections.Create,
			get: func(ctx context.Context) (connection.Connection, error) {
				return a.connections.Get(ctx, usageTenant, id)
			},
			mark:   func(ctx context.Context, at time.Time) error { return b.connections.MarkUsed(ctx, usageTenant, id, at) },
			update: a.connections.Update,
			fields: func(c *connection.Connection) (*string, **time.Time) { return &c.DisplayName, &c.LastUsedAt },
		}.run(t, runner, monitored)
	})
	t.Run("forgeConnection", func(t *testing.T) {
		usageEdit[connection.ForgeConnection]{
			seed:   connection.ForgeConnection{ID: id, TenantID: usageTenant, Provider: connection.ProviderGitLab, Kind: connection.KindPAT},
			create: a.forgeConnections.Create,
			get: func(ctx context.Context) (connection.ForgeConnection, error) {
				return a.forgeConnections.Get(ctx, usageTenant, id)
			},
			mark: func(ctx context.Context, at time.Time) error {
				return b.forgeConnections.MarkUsed(ctx, usageTenant, id, at)
			},
			update: a.forgeConnections.Update,
			fields: func(c *connection.ForgeConnection) (*string, **time.Time) { return &c.DisplayName, &c.LastUsedAt },
		}.run(t, runner, monitored)
	})
	t.Run("oauthApp", func(t *testing.T) {
		usageEdit[forge.ForgeOAuthApp]{
			seed:   forge.ForgeOAuthApp{ID: id, TenantID: usageTenant, Provider: forge.ProviderGitLab},
			create: a.apps.Create,
			get:    func(ctx context.Context) (forge.ForgeOAuthApp, error) { return a.apps.Get(ctx, id) },
			mark:   func(ctx context.Context, at time.Time) error { return b.apps.MarkUsed(ctx, id, at) },
			update: a.apps.Update,
			fields: func(a *forge.ForgeOAuthApp) (*string, **time.Time) { return &a.ClientID, &a.LastUsedAt },
		}.run(t, runner, monitored)
	})
}

func (edit usageEdit[T]) run(t *testing.T, runner credentialtx.Runner, monitored bool) {
	ctx, cancel := mongotest.Ctx(t)
	defer cancel()
	ctx = store.WithTenant(ctx, usageTenant)
	if edit.create(ctx, edit.seed) != nil {
		t.Fatal("could not create fixture")
	}
	read := func() T {
		t.Helper()
		s, err := edit.get(ctx)
		if err != nil {
			t.Fatal("could not read fixture")
		}
		return s
	}
	check := func(want string, at time.Time) {
		t.Helper()
		s := read()
		name, used := edit.fields(&s)
		if *name != want || *used == nil || !(*used).Equal(at) {
			t.Fatalf("metadata = %q, last_used_at = %v, want %q and %v", *name, *used, want, at)
		}
	}

	// Only MarkUsed may set the first timestamp. Even a caller-supplied
	// date must be ignored when the field is absent from the document.
	initial := time.Date(2026, 12, 8, 14, 0, 0, 0, time.UTC)
	snapshot := read()
	name, used := edit.fields(&snapshot)
	*name, *used = "$unused", &initial
	if edit.update(ctx, snapshot) != nil {
		t.Fatal("could not update unused fixture")
	}
	fresh := read()
	if name, used := edit.fields(&fresh); *name != "$unused" || *used != nil {
		t.Errorf("metadata = %q, last_used_at = %v, want $unused and no use", *name, *used)
	}
	if edit.mark(ctx, initial) != nil {
		t.Fatal("could not mark fixture")
	}

	// The '$' prefix must survive as literal data in a Mongo update pipeline.
	race := func(value string, at time.Time, apply func(context.Context, T) error) {
		t.Helper()
		snapshot := read()
		name, _ := edit.fields(&snapshot)
		*name = value
		markErr := errors.New("write was never intercepted")
		mark := sync.OnceFunc(func() { markErr = edit.mark(ctx, at) })
		write := ctx
		if monitored {
			write = context.WithValue(ctx, beforeMetadataWrite{}, mark)
		} else {
			// Memory serializes the whole write under its lock.
			mark()
		}
		err := apply(write, snapshot)
		if markErr != nil {
			t.Fatalf("%s: concurrent MarkUsed did not succeed: %v", value, markErr)
		}
		if err != nil {
			t.Fatalf("%s: update failed: %v", value, err)
		}
		check(value, at)
	}
	race("$edited", initial.Add(time.Minute), edit.update)
	committedAt := initial.Add(2 * time.Minute)
	race("$committed", committedAt, func(write context.Context, snapshot T) error {
		// A transactional read before the write can make Mongo abort the
		// snapshot. Only inject the use once across attempts.
		return credentialtx.Retry(write, credentialtx.DefaultTimeout, func(attempt context.Context) error {
			return runner.Run(attempt, func(tx context.Context) error { return edit.update(tx, snapshot) })
		})
	})

	snapshot = read()
	name, _ = edit.fields(&snapshot)
	*name = "rolled back"
	abort := errors.New("abort edit")
	err := runner.Run(ctx, func(tx context.Context) error {
		if err := edit.update(tx, snapshot); err != nil {
			return err
		}
		return abort
	})
	if !errors.Is(err, abort) {
		t.Fatal("could not stage and abort metadata edit")
	}
	check("$committed", committedAt)
}
