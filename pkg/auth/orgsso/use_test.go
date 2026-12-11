package orgsso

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

// The provider store's MarkUsed contract, held against both twins:
// last_used_at alone, and an Update built from an older read keeps it.
func TestStore_MarkUsedContract(t *testing.T) {
	t.Run("memory", func(t *testing.T) { markUsedContract(t, NewMemoryStore()) })
	t.Run("mongo", func(t *testing.T) {
		uri := os.Getenv("ITERION_TEST_MONGO_URI")
		if uri == "" {
			t.Skip("ITERION_TEST_MONGO_URI not set; skipping Mongo org-sso suite")
		}
		client, err := mongo.Connect(options.Client().ApplyURI(uri))
		if err != nil {
			t.Fatalf("mongo.Connect: %v", err)
		}
		nonce := make([]byte, 4)
		_, _ = rand.Read(nonce)
		db := client.Database("iterion_org_sso_use_" + hex.EncodeToString(nonce))
		t.Cleanup(func() {
			drop, cancel := mongotest.TeardownCtx()
			defer cancel()
			_ = db.Drop(drop)
			_ = client.Disconnect(drop)
		})
		markUsedContract(t, NewMongoStore(db))
	})
}

func markUsedContract(t *testing.T, st Store) {
	t.Helper()
	ctx := context.Background()
	at := time.Date(2026, 12, 8, 14, 0, 0, 0, time.UTC)
	p := OrgSSOProvider{ID: "sso-mark", TenantID: "t1", Kind: KindOIDC, IssuerURL: "https://idp.example.com", ClientID: "c"}
	if err := st.Create(ctx, p); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkUsed(ctx, "missing", at); !errors.Is(err, ErrNotFound) {
		t.Errorf("MarkUsed of a missing provider = %v, want ErrNotFound", err)
	}
	if err := st.MarkUsed(ctx, p.ID, at); err != nil {
		t.Fatal(err)
	}
	got, err := st.Get(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.LastUsedAt == nil || !got.LastUsedAt.Equal(at) || got.ClientID != "c" {
		t.Fatalf("after MarkUsed: last_used_at=%v client_id=%q", got.LastUsedAt, got.ClientID)
	}
	p.ClientID = "c2"
	if err := st.Update(ctx, p); err != nil {
		t.Fatal(err)
	}
	if got, _ = st.Get(ctx, p.ID); got.LastUsedAt == nil || !got.LastUsedAt.Equal(at) || got.ClientID != "c2" {
		t.Fatalf("an Update built from an older read: last_used_at=%v client_id=%q", got.LastUsedAt, got.ClientID)
	}
}
