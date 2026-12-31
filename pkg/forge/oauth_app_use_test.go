package forge

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/iterion-cloud/iterion/pkg/internal/mongotest"
)

// The OAuth app store's MarkUsed contract, held against both twins:
// last_used_at alone, and an Update built from an older read keeps it.
func TestOAuthAppStore_MarkUsedContract(t *testing.T) {
	t.Run("memory", func(t *testing.T) { oauthAppMarkUsedContract(t, NewMemoryOAuthAppStore()) })
	t.Run("mongo", func(t *testing.T) {
		uri := os.Getenv("ITERION_TEST_MONGO_URI")
		if uri == "" {
			t.Skip("ITERION_TEST_MONGO_URI not set; skipping Mongo oauth-app suite")
		}
		client, err := mongo.Connect(options.Client().ApplyURI(uri))
		if err != nil {
			t.Fatalf("mongo.Connect: %v", err)
		}
		nonce := make([]byte, 4)
		_, _ = rand.Read(nonce)
		db := client.Database("iterion_oauth_app_use_" + hex.EncodeToString(nonce))
		t.Cleanup(func() {
			drop, cancel := mongotest.TeardownCtx()
			defer cancel()
			_ = db.Drop(drop)
			_ = client.Disconnect(drop)
		})
		st := NewMongoOAuthAppStore(db)
		ctx, cancel := mongotest.Ctx(t)
		defer cancel()
		if err := st.EnsureSchema(ctx); err != nil {
			t.Fatalf("EnsureSchema: %v", err)
		}
		oauthAppMarkUsedContract(t, st)
	})
}

func oauthAppMarkUsedContract(t *testing.T, st OAuthAppStore) {
	t.Helper()
	ctx := context.Background()
	at := time.Date(2026, 12, 8, 14, 0, 0, 0, time.UTC)
	app := ForgeOAuthApp{ID: "app-mark", TenantID: "t1", Provider: ProviderGitLab, ForgeBaseURL: "https://gitlab.example.com", ClientID: "cid", SealedSecret: []byte("sealed")}
	if err := st.Create(ctx, app); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkUsed(ctx, "missing", at); !errors.Is(err, ErrOAuthAppNotFound) {
		t.Errorf("MarkUsed of a missing app = %v, want ErrOAuthAppNotFound", err)
	}
	if err := st.MarkUsed(ctx, app.ID, at); err != nil {
		t.Fatal(err)
	}
	got, err := st.Get(ctx, app.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.LastUsedAt == nil || !got.LastUsedAt.Equal(at) || got.ClientID != "cid" {
		t.Fatalf("after MarkUsed: last_used_at=%v client_id=%q", got.LastUsedAt, got.ClientID)
	}
	app.ClientID = "cid2"
	if err := st.Update(ctx, app); err != nil {
		t.Fatal(err)
	}
	if got, _ = st.Get(ctx, app.ID); got.LastUsedAt == nil || !got.LastUsedAt.Equal(at) || got.ClientID != "cid2" {
		t.Fatalf("an Update built from an older read: last_used_at=%v client_id=%q", got.LastUsedAt, got.ClientID)
	}
}
