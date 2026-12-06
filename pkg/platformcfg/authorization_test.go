package platformcfg

import (
	"context"
	"github.com/SocialGouv/iterion/pkg/authz"
	"github.com/SocialGouv/iterion/pkg/internal/mongotest"
	"github.com/google/uuid"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"os"
	"testing"
	"time"
)

func TestAuthorizationSettingsCASAndIsolation(t *testing.T) {
	ctx := context.Background()
	st := NewMemoryStore[authz.Settings]()
	rec := authz.Settings{Overrides: map[string][]authz.Action{"member": {authz.KeyRead}}}
	ok, err := st.PutIfUnchanged(ctx, rec, time.Time{})
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	rec.Overrides["member"][0] = authz.KeyUse
	got, _ := st.Get(ctx)
	if got.Overrides["member"][0] != authz.KeyRead || got.UpdatedAt.IsZero() {
		t.Fatal("write alias or missing revision")
	}
	stamp := got.UpdatedAt
	got.Overrides["member"][0] = authz.KeyUse
	again, _ := st.Get(ctx)
	if again.Overrides["member"][0] != authz.KeyRead {
		t.Fatal("read alias")
	}
	if ok, _ := st.PutIfUnchanged(ctx, *got, time.Time{}); ok {
		t.Fatal("stale create replaced settings")
	}
	if ok, err := st.PutIfUnchanged(ctx, *got, stamp); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if ok, _ := st.PutIfUnchanged(ctx, rec, stamp); ok {
		t.Fatal("stale editor overwrote settings")
	}
}

func TestMongoAuthorizationSettings(t *testing.T) {
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("Mongo URI not set")
	}
	ctx, cancel := mongotest.Ctx(t)
	defer cancel()
	client, err := mongo.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatal(err)
	}
	db := client.Database("iterion_authz_" + uuid.NewString())
	t.Cleanup(func() {
		ctx, cancel := mongotest.TeardownCtx()
		defer cancel()
		_ = db.Drop(ctx)
		_ = client.Disconnect(ctx)
	})
	st := NewMongoAuthorization(db)
	rec := authz.Settings{Overrides: map[string][]authz.Action{"member": {}}}
	ok, err := st.PutIfUnchanged(ctx, rec, time.Time{})
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	got, err := st.Get(ctx)
	if err != nil || got == nil || got.UpdatedAt.IsZero() {
		t.Fatal(got, err)
	}
	policy, err := got.Apply(authz.KeyPolicy())
	if err != nil {
		t.Fatal(err)
	}
	if policy.Decide(authz.Principal{UserID: "u", TenantID: "t", Role: "member", Member: true}, authz.KeyUse, authz.Resource{ID: "k", TenantID: "t"}).Allowed {
		t.Fatal("empty role override lost on Mongo roundtrip")
	}
	if ok, _ := st.PutIfUnchanged(ctx, rec, time.Time{}); ok {
		t.Fatal("first write race won twice")
	}
	stamp := got.UpdatedAt

	if ok, err := st.PutIfUnchanged(ctx, rec, stamp); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if ok, _ := st.PutIfUnchanged(ctx, rec, stamp); ok {
		t.Fatal("stale Mongo editor won")
	}
}
