//go:build iterion_exact

package mongo

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/blob"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// The tests of this file hold the process-wide exact-births grant: none calls
// t.Parallel (storetest.GrantExactBirths).

// stampExactBlob serves an Exact run whole: exact-format artifacts and the
// incarnation's run objects, which the engine's sandbox start selects.
type stampExactBlob struct{ *valueFormatTestBlob }

func (b stampExactBlob) ArtifactsForScope(store.IncarnationDataScope) (blob.ArtifactObjects, error) {
	return scopeArtifactFixture{b.exact}, nil
}

func (b stampExactBlob) RunObjectsForScope(store.IncarnationDataScope) (blob.RunObjects, error) {
	return b.exact, nil
}

// stampExactMongo is a Mongo store on a private database whose blob serves
// Exact runs whole (stampExactBlob), and a context carrying a principal.
func stampExactMongo(t *testing.T) (*Store, context.Context) {
	t.Helper()
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		storetest.MissingInfrastructure(t, "ITERION_TEST_MONGO_URI")
	}
	ctx := store.WithIdentity(t.Context(), "stamp-tenant", "tester")
	s, err := New(ctx, Config{URI: uri, Database: "launch_stamp_" + bsonNonce(t), Blob: stampExactBlob{&valueFormatTestBlob{newInMemoryBlob(), newInMemoryBlob()}}, RunFilesScratchDir: filepath.Join(t.TempDir(), "runfiles")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = s.db.Drop(c)
		_ = s.Close(c)
	})
	return s, ctx
}

// TestMongoExactStartStampSavesNothing is ADR-181 D3's post-birth stamp on
// the Mongo store: a run born Exact by store.PersistLaunchBirth from an
// engine's launch preimage, then started by an engine with the same options
// on the same inputs, runs to its end, and its start stamp writes nothing:
// neither a whole-document save nor a granular write. An engine that
// re-states a launch override at the start of a queued birth is refused,
// naming it, with nothing written either: the run stays queued at its born
// version.
func TestMongoExactStartStampSavesNothing(t *testing.T) {
	base, ctx := stampExactMongo(t)
	storetest.GrantExactBirths(t)
	s := &stampCountingStore{Store: base}
	// Both handles the policy is read through: the store's creation
	// boundary (its own receiver) and the engine's start (the wrapper).
	storetest.SetExactBirthsLedger(t, base, store.ExactBirthsApplied)
	storetest.SetExactBirthsLedger(t, s, store.ExactBirthsApplied)
	inputs := func() map[string]any {
		return map[string]any{"big": json.Number("9007199254740993"), "count": 3, "target": "main"}
	}

	bound, born := bornMongoLaunch(t, ctx, s, stampLaunchOptions(t, "off"), store.Run{ID: "mongo-exact", Inputs: inputs()})
	if born.FormatVersion != int(store.ExactValueFormat) || born.DataProtocol != store.IncarnationRunData {
		t.Fatalf("fixture: run born format %d × protocol %d, want Exact × Incarnation", born.FormatVersion, born.DataProtocol)
	}
	if err := runtime.New(stampLaunchWorkflow(), s, &queuedMongoExecutor{}, stampLaunchOptions(t, "off")...).Run(bound, "mongo-exact", inputs()); err != nil {
		t.Fatalf("Run of a run born from the same options: %v", err)
	}
	if got := s.fromStamp(); len(got) != 0 {
		t.Fatalf("the start stamp of an Exact run wrote %v, want nothing", got)
	}
	// The row's status and birth, read raw: the record of a finished Exact
	// run does not decode back on this store yet (its checkpoint misses the
	// interaction_questions payload the exact codec requires).
	var done struct {
		Status  store.RunStatus `bson:"status"`
		BirthID string          `bson:"birth_id"`
	}
	if err := base.runs.FindOne(ctx, bson.M{"_id": "mongo-exact"}).Decode(&done); err != nil {
		t.Fatal(err)
	}
	if done.Status != store.RunStatusFinished || done.BirthID != born.BirthID {
		t.Fatalf("run status %s birth %q, want finished under birth %q", done.Status, done.BirthID, born.BirthID)
	}

	restated, queued := bornMongoLaunch(t, ctx, s, stampLaunchOptions(t, "off"), store.Run{ID: "mongo-restated", Status: store.RunStatusQueued, Inputs: inputs()})
	if queued.Status != store.RunStatusQueued {
		t.Fatalf("fixture: run born %s, want queued", queued.Status)
	}
	err := runtime.New(stampLaunchWorkflow(), s, &queuedMongoExecutor{}, stampLaunchOptions(t, "on")...).Run(restated, "mongo-restated", inputs())
	var refusal *runtime.LaunchContradictionError
	if !errors.As(err, &refusal) || refusal.Field != "CodemodeOverride" || !refusal.Launch {
		t.Fatalf("Run with a re-stated codemode = %v, want the stamp's refusal naming CodemodeOverride", err)
	}
	if got := s.fromStamp(); len(got) != 0 {
		t.Fatalf("the refused stamp wrote %v, want nothing", got)
	}
	_, kept, err := store.ObserveRun(ctx, s, "mongo-restated")
	if err != nil {
		t.Fatal(err)
	}
	if kept.CodemodeOverride != "off" || kept.Status != store.RunStatusQueued || kept.CASVersion != queued.CASVersion {
		t.Fatalf("the refused start left codemode %q status %s version %d, want the born override, queued at version %d", kept.CodemodeOverride, kept.Status, kept.CASVersion, queued.CASVersion)
	}
}
