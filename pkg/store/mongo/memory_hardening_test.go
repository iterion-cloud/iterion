package mongo

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"strings"
	"sync"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/event"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/iterion-cloud/iterion/pkg/internal/mongotest"
	"github.com/iterion-cloud/iterion/pkg/knowledge"
)

// TestValidateCloudTenant locks in C1: the Mongo memory store is the cloud
// adapter, so every NON-global space must carry a TenantID. Runs on the host —
// the guard fires before any Mongo I/O. See the 2026-06-15 follow-up in
// docs/bot-runs/whole-improve-loop.md.
func TestValidateCloudTenant(t *testing.T) {
	cases := []struct {
		name    string
		ref     knowledge.SpaceRef
		wantErr bool
	}{
		{"org without tenant -> reject", knowledge.SpaceRef{Visibility: knowledge.VisibilityOrg, Name: "notes"}, true},
		{"org with tenant -> ok", knowledge.SpaceRef{Visibility: knowledge.VisibilityOrg, Name: "notes", TenantID: "acme"}, false},
		{"user without tenant -> reject", knowledge.SpaceRef{Visibility: knowledge.VisibilityUser, Name: "n", UserID: "u1"}, true},
		{"user with tenant -> ok", knowledge.SpaceRef{Visibility: knowledge.VisibilityUser, Name: "n", UserID: "u1", TenantID: "acme"}, false},
		{"project without tenant -> reject", knowledge.SpaceRef{Visibility: knowledge.VisibilityProject, Name: "n", ProjectID: "p1"}, true},
		{"global without tenant -> ok", knowledge.SpaceRef{Visibility: knowledge.VisibilityGlobal, Name: "catalogue"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateCloudTenant(tc.ref)
			if tc.wantErr && err == nil {
				t.Fatalf("validateCloudTenant(%+v) = nil, want a fail-close error", tc.ref)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("validateCloudTenant(%+v) = %v, want nil", tc.ref, err)
			}
		})
	}
	// An entry point fails closed too (Root validates before any Mongo I/O, so a
	// zero-value store is fine here).
	if _, err := (&MongoMemoryStore{}).Root(knowledge.SpaceRef{Visibility: knowledge.VisibilityOrg, Name: "x"}); err == nil {
		t.Fatal("Root with a tenant-less org ref: expected fail-close, got nil")
	}
}

// TestWriteDocumentConcurrent_Mongo locks in C2: WriteDocument is a
// compare-and-swap on `revision`, so concurrent writers to the same
// (space, path) serialize instead of collapsing into one revision (lost
// updates) with double-counted quota bumps (counter drift).
//
// Mongo-gated, like TestConformance_Mongo — skipped unless
// ITERION_TEST_MONGO_URI is set. A standalone mongod is enough (no replica
// set): the CAS uses only ReplaceOne+upsert and the unique _id, not
// transactions/change-streams. Run with:
//
//	ITERION_TEST_MONGO_URI='mongodb://localhost:27017' \
//	    devbox run -- go test ./pkg/store/mongo/ -run WriteDocumentConcurrent
func TestWriteDocumentConcurrent_Mongo(t *testing.T) {
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("ITERION_TEST_MONGO_URI not set; skipping Mongo concurrency test")
	}
	ctx, cancel := mongotest.Ctx(t)
	defer cancel()

	cli, err := mongo.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatalf("mongo connect: %v", err)
	}
	db := cli.Database("iterion_memtest_" + bsonNonce(t))
	t.Cleanup(func() {
		dctx, dcancel := mongotest.TeardownCtx()
		defer dcancel()
		_ = db.Drop(dctx)
		_ = cli.Disconnect(dctx)
	})

	s := NewMongoMemoryStore(db)
	if err := s.EnsureSchema(ctx); err != nil {
		t.Fatalf("EnsureSchema: %v", err)
	}

	ref := knowledge.SpaceRef{Visibility: knowledge.VisibilityOrg, Name: "concurrent", TenantID: "acme"}
	// Identical, fixed-size payload for every writer: the surviving revision's
	// size is then deterministic (no matter which writer wins), so the usage
	// assertion is exact. The first-write race (every writer reads prevRev=0 and
	// would bump +len) is what the old unconditional ReplaceOne double-counted.
	content := bytes.Repeat([]byte("x"), 256)
	const writers = 12

	var wg sync.WaitGroup
	errs := make([]error, writers)
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = s.WriteDocument(ctx, ref, knowledge.DocumentInput{
				Path:      "race.md",
				Content:   content,
				UpdatedBy: "w",
			})
		}(i)
	}
	wg.Wait()
	for i, e := range errs {
		if e != nil {
			t.Fatalf("writer %d: %v", i, e)
		}
	}

	// Every write must have landed as a distinct revision — no collapse.
	final, err := s.ReadDocument(ctx, ref, "race.md")
	if err != nil {
		t.Fatalf("ReadDocument: %v", err)
	}
	if final.Meta.Revision != int64(writers) {
		t.Errorf("final revision = %d, want %d (concurrent writes collapsed — lost updates)", final.Meta.Revision, writers)
	}
	// The space usage counter must equal exactly the surviving doc size — not an
	// inflated multiple of it from racing attempts that each bumped the counter.
	used, _, err := s.UsageBytes(ctx, ref)
	if err != nil {
		t.Fatalf("UsageBytes: %v", err)
	}
	if used != final.Meta.Size {
		t.Errorf("space usage = %d, want %d (final doc size) — quota counter drifted under concurrency", used, final.Meta.Size)
	}
}

func TestWriteDocumentCreateOnly_Mongo(t *testing.T) {
	base, ctx := valueFormatMongo(t, false)
	s := NewMongoMemoryStore(base.db)
	if err := s.EnsureSchema(ctx); err != nil {
		t.Fatal(err)
	}
	ref := knowledge.SpaceRef{Visibility: knowledge.VisibilityOrg, Name: "notes", TenantID: "acme"}
	winner := knowledge.DocumentInput{Path: "race.md", Content: []byte("first"), CreateOnly: true}
	loser := knowledge.DocumentInput{Path: winner.Path, Content: []byte("imported copy"), CreateOnly: true}

	// After the importer reads an absent path, publish a competing document
	// through a second client. Force revision zero so an upsert matching the
	// revision seen for an absent document would overwrite it.
	var reads int
	var publishErr error
	monitored := valueMonitoredClient(t, base, &event.CommandMonitor{Succeeded: func(_ context.Context, e *event.CommandSucceededEvent) {
		if e.CommandName != "find" {
			return
		}
		reads++
		if reads != 1 {
			return
		}
		if _, publishErr = s.WriteDocument(ctx, ref, winner); publishErr == nil {
			_, publishErr = s.docs.UpdateOne(ctx, docFilter(ref.ID(), winner.Path), bson.M{"$set": bson.M{"revision": int64(0)}})
		}
	}})
	_, err := NewMongoMemoryStore(monitored.db).WriteDocument(ctx, ref, loser)
	if publishErr != nil || reads != 1 {
		t.Fatalf("competing write: %v, importer reads = %d, want one attempt", publishErr, reads)
	}
	if !errors.Is(err, fs.ErrExist) || !strings.Contains(err.Error(), winner.Path) {
		t.Fatalf("lost create race: %v, want path and fs.ErrExist", err)
	}

	// An already occupied name must be refused before charging quota, even
	// with no room to reserve the proposed document.
	want := int64(len(winner.Content))
	if err := s.SetTenantQuota(ctx, ref.TenantID, want); err != nil {
		t.Fatal(err)
	}
	if _, err := s.WriteDocument(ctx, ref, loser); !errors.Is(err, fs.ErrExist) || !strings.Contains(err.Error(), winner.Path) {
		t.Fatalf("occupied path: %v, want path and fs.ErrExist", err)
	}
	doc, err := s.ReadDocument(ctx, ref, winner.Path)
	if err != nil || doc.Meta.Revision != 0 || !bytes.Equal(doc.Content, winner.Content) {
		t.Fatalf("winner changed: revision = %d, content = %q, err = %v", doc.Meta.Revision, doc.Content, err)
	}
	if used, _, err := s.UsageBytes(ctx, ref); err != nil || used != want {
		t.Errorf("space usage = %d, want %d, err = %v", used, want, err)
	}
	if used, err := s.TenantUsedBytes(ctx, ref.TenantID); err != nil || used != want {
		t.Errorf("tenant usage = %d, want %d, err = %v", used, want, err)
	}
}
