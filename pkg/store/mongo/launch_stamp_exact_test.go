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

	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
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

// TestMongoExactLaunchContextHoldsThroughItsFirstExecution: on the Mongo
// store, an Exact run born from a launch stating its execution context
// unnormalized (no version, no policy) runs to its end, and no launch
// sub-field of its context moves after the birth: the first execution
// reconciles the workspace and normalizes the context it saves, which the
// birth froze normalized already.
func TestMongoExactLaunchContextHoldsThroughItsFirstExecution(t *testing.T) {
	base, ctx := stampExactMongo(t)
	storetest.GrantExactBirths(t)
	s := &stampCountingStore{Store: base}
	storetest.SetExactBirthsLedger(t, base, store.ExactBirthsApplied)
	storetest.SetExactBirthsLedger(t, s, store.ExactBirthsApplied)
	inputs := map[string]any{"target": "main"}
	stated := &store.ExecutionContext{RunStore: store.ContextRef{ID: "runs", Kind: "mongo"}, LaunchSurface: "test"}
	bound, born := bornMongoLaunch(t, ctx, s, stampLaunchOptions(t, "off"), store.Run{ID: "mongo-context", Inputs: inputs, ExecutionContext: stated})
	if born.FormatVersion != int(store.ExactValueFormat) || born.DataProtocol != store.IncarnationRunData {
		t.Fatalf("fixture: run born format %d × protocol %d, want Exact × Incarnation", born.FormatVersion, born.DataProtocol)
	}
	if err := runtime.New(stampLaunchWorkflow(), s, &queuedMongoExecutor{}, stampLaunchOptions(t, "off")...).Run(bound, "mongo-context", inputs); err != nil {
		t.Fatalf("Run of an Exact run born with a launch-stated context: %v", err)
	}
	// Read raw, as TestMongoExactStartStampSavesNothing reads a finished
	// Exact run.
	var done struct {
		Status           store.RunStatus         `bson:"status"`
		ExecutionContext *store.ExecutionContext `bson:"execution_context"`
	}
	if err := base.runs.FindOne(ctx, bson.M{"_id": "mongo-context"}).Decode(&done); err != nil {
		t.Fatal(err)
	}
	if done.Status != store.RunStatusFinished || done.ExecutionContext == nil || done.ExecutionContext.Workspace.Mode == "" {
		t.Fatalf("fixture: the run reads status %s context %+v, want finished with its workspace reconciled", done.Status, done.ExecutionContext)
	}
	diffs, err := store.RunFieldDifferences(ctx, &store.Run{ID: "mongo-context", ExecutionContext: born.ExecutionContext}, &store.Run{ID: "mongo-context", ExecutionContext: done.ExecutionContext})
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range diffs {
		if d.Launch {
			t.Errorf("launch field %s moved after the birth: born context %+v, after the first execution %+v", d.Field, born.ExecutionContext, done.ExecutionContext)
		}
	}
}

// exactMongoStore is stampExactMongo's store under the exact-births grant,
// counted (stampCountingStore), with the ledger applied on both handles the
// birth policy is read through.
func exactMongoStore(t *testing.T) (*Store, *stampCountingStore, context.Context) {
	t.Helper()
	base, ctx := stampExactMongo(t)
	storetest.GrantExactBirths(t)
	s := &stampCountingStore{Store: base}
	storetest.SetExactBirthsLedger(t, base, store.ExactBirthsApplied)
	storetest.SetExactBirthsLedger(t, s, store.ExactBirthsApplied)
	return base, s, ctx
}

// tokensWorkflow is stampLaunchWorkflow capped at tokens.
func tokensWorkflow(tokens int) func() *ir.Workflow {
	return func() *ir.Workflow {
		wf := stampLaunchWorkflow()
		wf.Budget.MaxTokens = tokens
		return wf
	}
}

// bornMongoLaunchOf is bornMongoLaunch for the workflow wf builds.
func bornMongoLaunchOf(t *testing.T, ctx context.Context, s store.RunStore, wf func() *ir.Workflow, opts []runtime.EngineOption, launch store.Run) (context.Context, *store.Run) {
	t.Helper()
	p, err := runtime.New(wf(), s, &queuedMongoExecutor{}, opts...).LaunchPreimage(ctx, launch)
	if err != nil {
		t.Fatalf("LaunchPreimage: %v", err)
	}
	if _, err := store.PersistLaunchBirth(ctx, s, p); err != nil {
		t.Fatalf("PersistLaunchBirth: %v", err)
	}
	bound, born, err := store.ObserveRun(ctx, s, launch.ID)
	if err != nil {
		t.Fatalf("ObserveRun: %v", err)
	}
	return bound, born
}

// rawBudgets reads the effective and birth budgets of run id raw, as
// TestMongoExactStartStampSavesNothing reads a finished Exact run.
func rawBudgets(t *testing.T, ctx context.Context, base *Store, id string) (status store.RunStatus, budget, birth *store.RunBudget) {
	t.Helper()
	var doc struct {
		Status      store.RunStatus  `bson:"status"`
		Budget      *store.RunBudget `bson:"budget"`
		BirthBudget *store.RunBudget `bson:"birth_budget"`
	}
	if err := base.runs.FindOne(ctx, bson.M{"_id": id}).Decode(&doc); err != nil {
		t.Fatal(err)
	}
	return doc.Status, doc.Budget, doc.BirthBudget
}

// TestMongoExactRestartWritesItsOwnCapsWithinTheBirth is the Mongo twin of
// TestExactRestartWritesItsOwnCapsWithinTheBirth: an Exact run born with
// 900 tokens carries its birth budget in the document. Pod 1's start under a
// 500-token ceiling writes 500 (its one write, SetRunBudgetSnapshot, stands
// in for it here). A restart with the born options and no ceiling is
// started to its end and writes the caps it enforces, 900, through
// SetRunBudgetSnapshot alone; the birth budget never moves.
func TestMongoExactRestartWritesItsOwnCapsWithinTheBirth(t *testing.T) {
	base, s, ctx := exactMongoStore(t)
	inputs := map[string]any{"target": "main"}
	bound, born := bornMongoLaunchOf(t, ctx, s, tokensWorkflow(900), stampLaunchOptions(t, "off"), store.Run{ID: "mongo-restart", Inputs: inputs})
	if born.FormatVersion != int(store.ExactValueFormat) || born.DataProtocol != store.IncarnationRunData {
		t.Fatalf("fixture: run born format %d × protocol %d, want Exact × Incarnation", born.FormatVersion, born.DataProtocol)
	}
	if _, budget, birth := rawBudgets(t, ctx, base, "mongo-restart"); budget == nil || budget.MaxTokens != 900 || birth == nil || *birth != *budget {
		t.Fatalf("the born document reads budget %+v and birth budget %+v, want both at 900 tokens", budget, birth)
	}
	clamped := *born.Budget
	clamped.MaxTokens = 500
	if err := base.SetRunBudgetSnapshot(bound, "mongo-restart", &clamped); err != nil {
		t.Fatal(err)
	}
	restart, _, err := store.ObserveRun(ctx, s, "mongo-restart")
	if err != nil {
		t.Fatal(err)
	}
	if err := runtime.New(tokensWorkflow(900)(), s, &queuedMongoExecutor{}, stampLaunchOptions(t, "off")...).Run(restart, "mongo-restart", inputs); err != nil {
		t.Fatalf("restart with the born options after a clamped start: %v", err)
	}
	if got := s.fromStamp(); got["SetRunBudgetSnapshot"] != 1 || len(got) != 1 {
		t.Fatalf("the restart's stamp wrote %v, want one SetRunBudgetSnapshot and no save", got)
	}
	status, budget, birth := rawBudgets(t, ctx, base, "mongo-restart")
	if status != store.RunStatusFinished || budget == nil || budget.MaxTokens != 900 || birth == nil || *birth != *born.BirthBudget {
		t.Fatalf("the restarted run reads status %s budget %+v birth budget %+v, want finished at the restart's 900 tokens, the birth budget %+v unchanged", status, budget, birth, born.BirthBudget)
	}
}

// TestMongoExactFirstStartLooserThanItsBirthIsRefused is the Mongo twin of
// TestExactFirstStartLooserThanItsBirthIsRefused: an Exact run born queued
// with 500 tokens, first started by an engine asking 900, is refused on
// Budget.MaxTokens (Loosened), and nothing is written.
func TestMongoExactFirstStartLooserThanItsBirthIsRefused(t *testing.T) {
	_, s, ctx := exactMongoStore(t)
	inputs := map[string]any{"target": "main"}
	bound, born := bornMongoLaunchOf(t, ctx, s, tokensWorkflow(500), stampLaunchOptions(t, "off"), store.Run{ID: "mongo-looser", Status: store.RunStatusQueued, Inputs: inputs})
	err := runtime.New(tokensWorkflow(900)(), s, &queuedMongoExecutor{}, stampLaunchOptions(t, "off")...).Run(bound, "mongo-looser", inputs)
	var refusal *runtime.LaunchContradictionError
	if !errors.As(err, &refusal) || refusal.Field != "Budget.MaxTokens" || !refusal.Loosened {
		t.Fatalf("first start asking 900 tokens of a birth granting 500 = %v, want the refusal of the loosened Budget.MaxTokens", err)
	}
	if got := s.fromStamp(); len(got) != 0 {
		t.Fatalf("the refused start wrote %v, want nothing", got)
	}
	_, kept, err := store.ObserveRun(ctx, s, "mongo-looser")
	if err != nil {
		t.Fatal(err)
	}
	if kept.Status != store.RunStatusQueued || kept.CASVersion != born.CASVersion || kept.Budget == nil || kept.Budget.MaxTokens != 500 {
		t.Fatalf("the refused start left status %s version %d budget %+v, want queued at version %d with 500 tokens", kept.Status, kept.CASVersion, kept.Budget, born.CASVersion)
	}
}
