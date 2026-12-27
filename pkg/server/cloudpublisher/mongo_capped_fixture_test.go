package cloudpublisher

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/cloudsched"
	"github.com/iterion-cloud/iterion/pkg/internal/mongotest"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
	mongostore "github.com/iterion-cloud/iterion/pkg/store/mongo"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
	"github.com/iterion-cloud/iterion/pkg/usagecap"
)

// exactArtifactsBlob is a blob client that keeps artifact namespaces apart by
// value format (blob.ValueFormatArtifacts), the Mongo store's platform
// capability for an exact birth. A launch writes no artifact: every call
// refuses.
type exactArtifactsBlob struct{ nopBlobClient }

var errNoArtifactInALaunch = errors.New("a launch writes no artifact")

func (exactArtifactsBlob) PutArtifactForFormat(context.Context, int, string, string, int, []byte) error {
	return errNoArtifactInALaunch
}
func (exactArtifactsBlob) GetArtifactForFormat(context.Context, int, string, string, int) ([]byte, error) {
	return nil, errNoArtifactInALaunch
}
func (exactArtifactsBlob) ListArtifactVersionsForFormat(context.Context, int, string, string) ([]int, error) {
	return nil, errNoArtifactInALaunch
}
func (exactArtifactsBlob) DeleteRunArtifactsForFormat(context.Context, int, string) error {
	return errNoArtifactInALaunch
}

// mongoCappedFixture is a Mongo run store, the schedule guard over its
// database, and a team key capped at max alive runs. Its birth policy is the
// store's own: legacy, unless the test grants exact births
// (newExactMongoFixture).
type mongoCappedFixture struct {
	rst       *mongostore.Store
	sched     *cloudsched.MongoStore
	keys      *secrets.MemoryApiKeyStore
	sealer    secrets.Sealer
	caps      usagecap.Store
	published *publishedRuns
	ctx       context.Context
	keyID     string
}

func newMongoCappedFixture(t *testing.T, max int) *mongoCappedFixture {
	t.Helper()
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		storetest.MissingInfrastructure(t, "ITERION_TEST_MONGO_URI")
	}
	ctx, cancel := mongotest.Ctx(t)
	t.Cleanup(cancel)
	dbName := "iterion_capped_launch_" + strings.ReplaceAll(time.Now().UTC().Format("20060102150405.000000000"), ".", "_")
	rst, err := mongostore.New(ctx, mongostore.Config{URI: uri, Database: dbName, Blob: exactArtifactsBlob{}})
	if err != nil {
		t.Fatalf("mongostore.New: %v", err)
	}
	t.Cleanup(func() {
		dctx, dcancel := mongotest.TeardownCtx()
		defer dcancel()
		_ = rst.DB().Drop(dctx)
		_ = rst.Close(dctx)
	})
	if err := cloudsched.EnsureSchema(ctx, rst.DB()); err != nil {
		t.Fatal(err)
	}
	sealer, err := secrets.NewKeyRingSealer(map[string][]byte{"default": make([]byte, 32)}, "default")
	if err != nil {
		t.Fatal(err)
	}
	f := &mongoCappedFixture{
		rst: rst, sched: cloudsched.NewMongoStore(rst.DB()), keys: secrets.NewMemoryApiKeyStore(), sealer: sealer,
		caps: usagecap.NewMemStore(), published: &publishedRuns{}, ctx: store.WithIdentity(ctx, cappedTeam, "owner1"),
	}
	f.keyID = seedCappedKey(t, f.keys, sealer, cappedTeam, secrets.ProviderAnthropic, "sk-capped", cappedFP, cappedKeyName, max)
	return f
}

func (f *mongoCappedFixture) publisher() *Publisher {
	return cappedKeyPublisher(f.rst, f.keys, f.sealer, f.caps, f.published)
}

// seedLaterCappedKey is cappedFixture.seedLaterCappedKey on the Mongo
// fixture: an openai key on a cap of one beside the anthropic key.
func (f *mongoCappedFixture) seedLaterCappedKey(t *testing.T) {
	t.Helper()
	seedCappedKey(t, f.keys, f.sealer, cappedTeam, secrets.ProviderOpenAI, "sk-openai-capped", cappedFPLater, "openai-capped", 1)
}
