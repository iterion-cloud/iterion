package runner

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/internal/mongotest"
	mongostore "github.com/iterion-cloud/iterion/pkg/store/mongo"
)

// TestMemoryOfAnAgentIsItsTeamsMongo is TestMemoryOfAnAgentIsItsTeams over the
// store of a cloud deployment, for every visibility a node may declare.
func TestMemoryOfAnAgentIsItsTeamsMongo(t *testing.T) {
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("ITERION_TEST_MONGO_URI not set; skipping the memory of two teams on Mongo")
	}
	t.Setenv("ITERION_HOME", t.TempDir())
	ctx, cancel := mongotest.Ctx(t)
	defer cancel()
	st, err := mongostore.New(ctx, mongostore.Config{URI: uri, Blob: &attemptlessBlob{},
		Database: "iterion_runner_memory_" + strings.ReplaceAll(time.Now().UTC().Format("20060102150405.000000000"), ".", "_")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := mongotest.TeardownCtx()
		defer cancel()
		_ = st.DB().Drop(ctx)
		_ = st.Close(ctx)
	})
	memories := mongostore.NewMongoMemoryStore(st.DB())
	if err := memories.EnsureSchema(ctx); err != nil {
		t.Fatal(err)
	}
	teamsKeepTheirMemoryApart(t, ctx, st, memories, "", "bot", "project", "cross_project", "user", "org")
}

// attemptlessBlob drops the attempt snapshots a run uploads: nothing here
// reads them back.
type attemptlessBlob struct{ irRunnerBlob }

func (*attemptlessBlob) PutAttachment(context.Context, string, string, string, string, []byte) error {
	return nil
}
