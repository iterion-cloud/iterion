//go:build iterion_exact

package runview

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/gittest"
	"github.com/iterion-cloud/iterion/pkg/internal/appinfo"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/blob"
	mongostore "github.com/iterion-cloud/iterion/pkg/store/mongo"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

// The tests of this file hold the process-wide exact-births grant: none calls
// t.Parallel (storetest.GrantExactBirths).

// forkStores opens the stores of one fork scenario: each call returns a fresh,
// empty store and the context its runs are read and written under.
type forkStores func(t *testing.T) (store.RunStore, context.Context)

// filesystemForkStores opens filesystem stores.
func filesystemForkStores(t *testing.T) (store.RunStore, context.Context) {
	st, err := store.New(t.TempDir(), store.WithLogger(iterlog.Nop()))
	if err != nil {
		t.Fatal(err)
	}
	return st, context.Background()
}

// mongoForkStores opens native Mongo stores, each its own database, under the
// fixture parent's tenant; ITERION_TEST_MONGO_URI names the replica set.
func mongoForkStores(t *testing.T) (store.RunStore, context.Context) {
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		storetest.MissingInfrastructure(t, "ITERION_TEST_MONGO_URI")
	}
	ctx := store.WithIdentity(t.Context(), "team-a", "owner-a")
	s, err := mongostore.New(ctx, mongostore.Config{URI: uri, Database: fmt.Sprintf("fork_exact_%d", time.Now().UnixNano()), Blob: &forkArtifactBlob{data: map[string][]byte{}}, RunFilesScratchDir: filepath.Join(t.TempDir(), "scratch")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		c, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = s.DB().Drop(c)
		_ = s.Close(c)
	})
	return s, ctx
}

// forkArtifactBlob is a blob client that keeps the artifacts it is given, by
// run, node and version, in every format and incarnation scope (the run IDs
// keep two runs apart), so a fork's copy reads its parent's back. Its other
// objects are snapshotExactBlob's.
type forkArtifactBlob struct {
	snapshotExactBlob
	mu   sync.Mutex
	data map[string][]byte
}

func forkArtifactKey(runID, nodeID string, version int) string {
	return fmt.Sprintf("%s/%s/%d", runID, nodeID, version)
}

func (b *forkArtifactBlob) PutArtifact(_ context.Context, runID, nodeID string, version int, body []byte) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.data[forkArtifactKey(runID, nodeID, version)] = slices.Clone(body)
	return nil
}

func (b *forkArtifactBlob) GetArtifact(_ context.Context, runID, nodeID string, version int) ([]byte, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	body, ok := b.data[forkArtifactKey(runID, nodeID, version)]
	if !ok {
		return nil, blob.ErrArtifactNotFound
	}
	return slices.Clone(body), nil
}

func (b *forkArtifactBlob) ListArtifactVersions(_ context.Context, runID, nodeID string) ([]int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var versions []int
	for key := range b.data {
		var version int
		if rest, ok := strings.CutPrefix(key, runID+"/"+nodeID+"/"); ok {
			if _, err := fmt.Sscan(rest, &version); err == nil {
				versions = append(versions, version)
			}
		}
	}
	slices.Sort(versions)
	return versions, nil
}

func (b *forkArtifactBlob) DeleteRunArtifacts(_ context.Context, runID string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	for key := range b.data {
		if strings.HasPrefix(key, runID+"/") {
			delete(b.data, key)
		}
	}
	return nil
}

func (b *forkArtifactBlob) DeleteRun(ctx context.Context, runID string) error {
	return b.DeleteRunArtifacts(ctx, runID)
}

func (b *forkArtifactBlob) PutArtifactForFormat(ctx context.Context, _ int, runID, nodeID string, version int, body []byte) error {
	return b.PutArtifact(ctx, runID, nodeID, version, body)
}

func (b *forkArtifactBlob) GetArtifactForFormat(ctx context.Context, _ int, runID, nodeID string, version int) ([]byte, error) {
	return b.GetArtifact(ctx, runID, nodeID, version)
}

func (b *forkArtifactBlob) ListArtifactVersionsForFormat(ctx context.Context, _ int, runID, nodeID string) ([]int, error) {
	return b.ListArtifactVersions(ctx, runID, nodeID)
}

func (b *forkArtifactBlob) DeleteRunArtifactsForFormat(ctx context.Context, _ int, runID string) error {
	return b.DeleteRunArtifacts(ctx, runID)
}

func (b *forkArtifactBlob) RunObjectsForFormat(int) (blob.RunObjects, error) { return b, nil }

func (b *forkArtifactBlob) RunObjectsForScope(store.IncarnationDataScope) (blob.RunObjects, error) {
	return b, nil
}

func (b *forkArtifactBlob) ArtifactsForScope(store.IncarnationDataScope) (blob.ArtifactObjects, error) {
	return b, nil
}

// birthExactForkParent births on st, whose policy births Exact, the fixture
// parent Exact × Incarnation from its launch preimage, stating what facts
// states, then parks it cancelled on forkParentCheckpoint and writes its
// payload (writeForkParentPayload, or its claw turn alone without
// artifacts), each through its granular writer under the birth's binding.
func birthExactForkParent(t *testing.T, ctx context.Context, st store.RunStore, facts func(*store.Run), artifacts bool) *store.Run {
	t.Helper()
	launch := store.Run{ID: forkParentID, WorkflowName: "wf", Inputs: forkParentInputs()}
	facts(&launch)
	preimage, err := store.FreezeRunLaunch(ctx, &launch)
	if err != nil {
		t.Fatal(err)
	}
	parent, err := store.PrepareRunInvocation(ctx, st, store.LaunchBirthInvocation{Preimage: preimage})
	if err != nil {
		t.Fatal(err)
	}
	if format, protocol := store.ExactBirths.Binding(); store.ValueFormat(parent.Run.FormatVersion) != format || parent.Run.DataProtocol != protocol {
		t.Fatalf("fixture: the parent is born format %d × protocol %d, want Exact × Incarnation", parent.Run.FormatVersion, parent.Run.DataProtocol)
	}
	// Parked before its checkpoint is saved, as the fork parks its child
	// (parkExactForkChild): a transition strips the pause pointer off the
	// checkpoint it finds, which on Mongo leaves an Exact record undecodable.
	if parked, err := st.UpdateRunStatusIf(parent.Context, forkParentID, store.RunStatusCancelled, "", []store.RunStatus{parent.Run.Status}); err != nil || !parked {
		t.Fatalf("fixture: park the parent: %v, %v", parked, err)
	}
	if err := st.SaveCheckpoint(parent.Context, forkParentID, forkParentCheckpoint()); err != nil {
		t.Fatal(err)
	}
	if artifacts {
		writeForkParentPayload(t, parent.Context, st)
	} else if err := store.AsTurnStore(st).WriteTurn(parent.Context, &store.TurnCheckpoint{RunID: forkParentID, NodeID: "step2", TurnIndex: 3, Backend: "claw"}); err != nil {
		t.Fatal(err)
	}
	return parent.Run
}

// forkChildOf forks the fixture parent on st, at its claw turn of step2, and
// reads the child back through the read door.
func forkChildOf(t *testing.T, ctx context.Context, st store.RunStore) (*store.Run, context.Context) {
	t.Helper()
	svc, err := NewService(t.TempDir(), WithStore(st), WithLogger(iterlog.Nop()))
	if err != nil {
		t.Fatal(err)
	}
	res, err := svc.Fork(ctx, ForkSpec{RunID: forkParentID, NodeID: "step2", TurnIndex: 3})
	if err != nil {
		t.Fatalf("Fork: %v", err)
	}
	childCtx, child, err := store.ObserveRun(ctx, st, res.NewRunID)
	if err != nil {
		t.Fatalf("observe the child: %v", err)
	}
	return child, childCtx
}

// forkExactParentScenario is ADR-181 D4 on the fork (Exact P7b): on a store
// whose policy births Exact, the fork of an Exact parent births its child
// Exact × Incarnation through the birth port, the binding its parent's. The
// child is the record the same fork writes on a store that births legacy,
// field by field, but for its birth (binding, identity, instants) and the
// launch environment and version phase 0 stamps of its launcher, the forking
// process (store.FreezeRunLaunch); its retained artifacts are copied under its
// own binding. The fixture parent has a tenant: the child of a parent with
// none is TestExactForkOfATenantlessParentKeepsItsEmptyTenant's.
func forkExactParentScenario(t *testing.T, open forkStores) {
	storetest.RequireIncarnation(t)
	storetest.GrantExactBirths(t)
	for _, arm := range []string{"local", "repo"} {
		t.Run(arm, func(t *testing.T) {
			repoTargeted := arm == "repo"
			legacyStore, legacyCtx := open(t)
			seedLegacyForkParent(t, legacyCtx, legacyStore, repoTargeted, repoTargeted)
			legacy, _ := forkChildOf(t, legacyCtx, legacyStore)

			st, ctx := open(t)
			storetest.SetExactBirthsLedger(t, st, store.ExactBirthsApplied)
			parent := birthExactForkParent(t, ctx, st, func(r *store.Run) { stateForkParentFacts(r, repoTargeted, repoTargeted) }, true)
			child, childCtx := forkChildOf(t, ctx, st)

			format, protocol := store.ExactBirths.Binding()
			if store.ValueFormat(child.FormatVersion) != format || child.DataProtocol != protocol {
				t.Fatalf("the child is born format %d × protocol %d, want Exact × Incarnation, its parent's", child.FormatVersion, child.DataProtocol)
			}
			if child.BirthID == "" || child.BirthID == parent.BirthID || child.ParentRunID != forkParentID || child.ForkedFrom != forkParentID {
				t.Fatalf("the child reads birth %q (parent's %q), parent %q, forked from %q: want a birth of its own under the parent %s", child.BirthID, parent.BirthID, child.ParentRunID, child.ForkedFrom, forkParentID)
			}
			if child.Status != store.RunStatusCancelled || child.Checkpoint == nil || child.Checkpoint.NodeID != "step2" || len(child.Checkpoint.BackendConversation) == 0 {
				t.Fatalf("the child reads status %s, checkpoint %+v: want it parked cancelled at step2 with the claw conversation", child.Status, child.Checkpoint)
			}
			if !reflect.DeepEqual(child.LaunchEnv, store.CaptureLaunchEnv()) || child.IterionVersion != appinfo.FullVersion() {
				t.Fatalf("the child reads launch env %v and version %q, want the forking process's %v and %q", child.LaunchEnv, child.IterionVersion, store.CaptureLaunchEnv(), appinfo.FullVersion())
			}
			// The inputs and the checkpoint compare by their JSON text: a legacy
			// record reads a number back as a float64, an Exact one keeps its
			// class, and RunFieldDifferences tells the two classes apart.
			storetest.RequireSameRunRecord(t, legacy, child, "ID", "FormatVersion", "DataProtocol", "LaunchEnv", "IterionVersion", "Inputs", "Checkpoint")
			for _, pair := range []struct {
				field         string
				legacy, exact any
			}{{"inputs", legacy.Inputs, child.Inputs}, {"checkpoint", legacy.Checkpoint, child.Checkpoint}} {
				want, werr := json.Marshal(pair.legacy)
				got, gerr := json.Marshal(pair.exact)
				if werr != nil || gerr != nil || string(got) != string(want) {
					t.Fatalf("the child's %s read %s (%v), want the legacy fork's %s (%v)", pair.field, got, gerr, want, werr)
				}
			}
			for _, node := range []string{"source", "step1", "legacy"} {
				a, err := st.LoadArtifact(childCtx, child.ID, node, 0)
				if err != nil || a.RunID != child.ID {
					t.Fatalf("the child's copy of %s/0: %+v, %v", node, a, err)
				}
			}
		})
	}
}

// TestForkOfAnExactParentIsBornExact is forkExactParentScenario on the
// filesystem store.
func TestForkOfAnExactParentIsBornExact(t *testing.T) {
	forkExactParentScenario(t, filesystemForkStores)
}

// TestForkOfAnExactParentIsBornExact_Mongo is its native Mongo twin.
func TestForkOfAnExactParentIsBornExact_Mongo(t *testing.T) {
	forkExactParentScenario(t, mongoForkStores)
}

// TestExactForkOfATenantlessParentKeepsItsEmptyTenant: a fork never moves a
// run into the forker's tenant. Forked under an identity, a parent with no
// tenant and no owner gives its child its empty ones, on a store that births
// Exact as on one that births legacy: the Exact child's launch is frozen
// without the forker's identity (forkLaunchContext), which phase 0 would
// otherwise stamp into its empty tenant (store.FreezeRunLaunch). The two
// children compare field by field, tenant and owner included, as
// forkExactParentScenario compares the children of a parent with a tenant.
func TestExactForkOfATenantlessParentKeepsItsEmptyTenant(t *testing.T) {
	storetest.RequireIncarnation(t)
	storetest.GrantExactBirths(t)
	tenantless := func(r *store.Run) {
		stateForkParentFacts(r, false, false)
		r.TenantID, r.OwnerID = "", ""
	}
	forker := func(ctx context.Context) context.Context { return store.WithIdentity(ctx, "team-b", "owner-b") }

	legacyStore, legacyCtx := filesystemForkStores(t)
	if _, err := legacyStore.CreateRun(legacyCtx, forkParentID, "wf", forkParentInputs()); err != nil {
		t.Fatal(err)
	}
	parent, err := legacyStore.LoadRun(legacyCtx, forkParentID)
	if err != nil {
		t.Fatal(err)
	}
	tenantless(parent)
	parent.Status = store.RunStatusCancelled
	parent.Checkpoint = forkParentCheckpoint()
	if err := legacyStore.SaveRun(legacyCtx, parent); err != nil {
		t.Fatal(err)
	}
	writeForkParentPayload(t, legacyCtx, legacyStore)
	legacy, _ := forkChildOf(t, forker(legacyCtx), legacyStore)

	st, ctx := filesystemForkStores(t)
	storetest.SetExactBirthsLedger(t, st, store.ExactBirthsApplied)
	birthExactForkParent(t, ctx, st, tenantless, true)
	child, _ := forkChildOf(t, forker(ctx), st)

	if legacy.TenantID != "" || legacy.OwnerID != "" || child.TenantID != legacy.TenantID || child.OwnerID != legacy.OwnerID {
		t.Fatalf("children of a tenantless parent forked by team-b/owner-b: legacy %q/%q, Exact %q/%q; want both their parent's empty tenant and owner", legacy.TenantID, legacy.OwnerID, child.TenantID, child.OwnerID)
	}
	// The inputs and the checkpoint compare by their JSON text, as in
	// forkExactParentScenario.
	storetest.RequireSameRunRecord(t, legacy, child, "ID", "FormatVersion", "DataProtocol", "LaunchEnv", "IterionVersion", "Inputs", "Checkpoint")
	for _, pair := range []struct {
		field         string
		legacy, exact any
	}{{"inputs", legacy.Inputs, child.Inputs}, {"checkpoint", legacy.Checkpoint, child.Checkpoint}} {
		want, werr := json.Marshal(pair.legacy)
		got, gerr := json.Marshal(pair.exact)
		if werr != nil || gerr != nil || string(got) != string(want) {
			t.Fatalf("the child's %s read %s (%v), want the legacy fork's %s (%v)", pair.field, got, gerr, want, werr)
		}
	}
}

// forkLegacyParentRefusalScenario is ADR-181 D5b on the fork: on a store whose
// policy births Exact, the fork of a legacy run is the named typed refusal
// ErrForkOfLegacyRun, which tells the operator to relaunch, before any
// effect: no child document, no copied artifact, the parent untouched.
func forkLegacyParentRefusalScenario(t *testing.T, open forkStores, unchanged func(t *testing.T, st store.RunStore, ctx context.Context) func(*testing.T)) {
	storetest.RequireIncarnation(t)
	storetest.GrantExactBirths(t)
	st, ctx := open(t)
	// Unpinned: the refusal of a pinned parent on a non-cloning arm
	// (exactForkRefusal) is TestForkOfAPinnedExactParentOnANonCloningArmIsRefused's.
	seedLegacyForkParent(t, ctx, st, false, false)
	storetest.SetExactBirthsLedger(t, st, store.ExactBirthsApplied)
	svc, err := NewService(t.TempDir(), WithStore(st), WithLogger(iterlog.Nop()))
	if err != nil {
		t.Fatal(err)
	}
	check := unchanged(t, st, ctx)
	res, err := svc.Fork(ctx, ForkSpec{RunID: forkParentID, NodeID: "step2", TurnIndex: 3})
	// The fork returns the refusal bare, never under its "load parent run"
	// wrap, and with the relaunch phrase the HTTP handler's witness (pkg/server
	// TestForkOfALegacyRunAnswersConflictWithTheRelaunch) asserts on its 409.
	const relaunch = "relaunch its workflow instead of forking it"
	if !errors.Is(err, ErrForkOfLegacyRun) || !errors.Is(err, store.ErrBirthRefused) || !strings.HasPrefix(err.Error(), ErrForkOfLegacyRun.Error()) || !strings.Contains(err.Error(), relaunch) {
		t.Fatalf("Fork of a legacy parent on a store that births Exact = %+v, %v; want ErrForkOfLegacyRun, unwrapped, a birth refusal that says to %s", res, err, relaunch)
	}
	check(t)
}

// TestForkOfALegacyParentOnAnExactStoreIsRefused is
// forkLegacyParentRefusalScenario on the filesystem store: no file of the
// store is created or changed.
func TestForkOfALegacyParentOnAnExactStoreIsRefused(t *testing.T) {
	forkLegacyParentRefusalScenario(t, filesystemForkStores, func(t *testing.T, st store.RunStore, _ context.Context) func(*testing.T) {
		before := snapshotStoreFiles(t, st.Root())
		return func(t *testing.T) {
			if writes := normalizeForkWrites(t, st.Root(), "\x00", before, snapshotStoreFiles(t, st.Root())); writes != "" {
				t.Fatalf("the refused fork wrote to the store:\n%s", writes)
			}
		}
	})
}

// TestForkOfALegacyParentOnAnExactStoreIsRefused_Mongo is its native Mongo
// twin: the store still holds the parent alone, with no child and no
// artifact beside its own.
func TestForkOfALegacyParentOnAnExactStoreIsRefused_Mongo(t *testing.T) {
	forkLegacyParentRefusalScenario(t, mongoForkStores, func(t *testing.T, st store.RunStore, ctx context.Context) func(*testing.T) {
		return func(t *testing.T) {
			ids, err := st.ListRuns(ctx)
			if err != nil || !slices.Equal(ids, []string{forkParentID}) {
				t.Fatalf("the store lists %v, %v after the refused fork; want the parent alone", ids, err)
			}
			children, err := st.ListChildRuns(ctx, forkParentID)
			if err != nil || len(children) != 0 {
				t.Fatalf("the parent's children after the refused fork: %v, %v; want none", children, err)
			}
		}
	})
}

// TestForkOfAPinnedExactParentOnANonCloningArmIsRefused: an Exact child takes
// its parent's commit pin, push allowance and forge provider from the store
// at its birth (store.ChildTrustFromParent), and the fork carries them onto
// the re-cloning arm only. A pinned Exact parent whose fork re-executes
// without a clone is refused before any effect, never born with a pin no
// clone certifies: the typed refusal ErrForkWithoutClone, returned bare, with
// the relaunch the HTTP handler's witness (pkg/server
// TestForkOfAPinnedRunOnANonCloningArmAnswersConflictWithTheRelaunch)
// asserts on its 409.
func TestForkOfAPinnedExactParentOnANonCloningArmIsRefused(t *testing.T) {
	storetest.RequireIncarnation(t)
	storetest.GrantExactBirths(t)
	st, ctx := filesystemForkStores(t)
	storetest.SetExactBirthsLedger(t, st, store.ExactBirthsApplied)
	birthExactForkParent(t, ctx, st, func(r *store.Run) { stateForkParentFacts(r, false, true) }, true)
	svc, err := NewService(t.TempDir(), WithStore(st), WithLogger(iterlog.Nop()))
	if err != nil {
		t.Fatal(err)
	}
	before := snapshotStoreFiles(t, st.Root())
	res, err := svc.Fork(ctx, ForkSpec{RunID: forkParentID, NodeID: "step2", TurnIndex: 3})
	const relaunch = "relaunch it instead of forking it"
	if !errors.Is(err, ErrForkWithoutClone) || !strings.HasPrefix(err.Error(), ErrForkWithoutClone.Error()) || !strings.Contains(err.Error(), "without cloning its repository") || !strings.Contains(err.Error(), relaunch) {
		t.Fatalf("Fork of a pinned Exact parent on its local arm = %+v, %v; want ErrForkWithoutClone, unwrapped, the refusal of a pin no clone certifies that says to %s", res, err, relaunch)
	}
	if writes := normalizeForkWrites(t, st.Root(), "\x00", before, snapshotStoreFiles(t, st.Root())); writes != "" {
		t.Fatalf("the refused fork wrote to the store:\n%s", writes)
	}
}

// TestForkOfAnExactParentOntoAWorktreeIsBornWithItsCheckout is the worktree
// arm of forkExactParentScenario: the Exact child is born with the checkout
// it is given, a worktree of its parent's repository under the store, which
// the fork adds once the child is born.
func TestForkOfAnExactParentOntoAWorktreeIsBornWithItsCheckout(t *testing.T) {
	storetest.RequireIncarnation(t)
	storetest.GrantExactBirths(t)
	repo := t.TempDir()
	base := gittest.InitRepo(t, repo)
	st, ctx := filesystemForkStores(t)
	storetest.SetExactBirthsLedger(t, st, store.ExactBirthsApplied)
	birthExactForkParent(t, ctx, st, func(r *store.Run) {
		stateForkParentFacts(r, false, false)
		r.Worktree, r.RepoRoot, r.BaseCommit = true, repo, base
	}, true)
	child, _ := forkChildOf(t, ctx, st)
	t.Cleanup(func() { _, _ = gittest.Try(repo, "worktree", "remove", "--force", child.WorkDir) })
	format, protocol := store.ExactBirths.Binding()
	if store.ValueFormat(child.FormatVersion) != format || child.DataProtocol != protocol {
		t.Fatalf("the child is born format %d × protocol %d, want Exact × Incarnation", child.FormatVersion, child.DataProtocol)
	}
	want, err := filepath.Abs(filepath.Join(st.Root(), "worktrees", child.ID))
	if err != nil {
		t.Fatal(err)
	}
	if !child.Worktree || child.WorkDir != want || child.RepoRoot != repo || child.BaseCommit != base {
		t.Fatalf("the child reads worktree %v at %q of %q from %q, want its worktree at %q of the parent's %q from %q", child.Worktree, child.WorkDir, child.RepoRoot, child.BaseCommit, want, repo, base)
	}
	if _, err := os.Stat(filepath.Join(child.WorkDir, "README.md")); err != nil {
		t.Fatalf("the child's checkout: %v", err)
	}
}

// TestExactForkFailureRetiresItsChild: a fork that fails after the Exact
// child is born (here its parent's retained revision is gone, which the copy
// refuses) retires the child under its birth binding, so the store lists the
// parent alone and the caller receives no child.
func TestExactForkFailureRetiresItsChild(t *testing.T) {
	storetest.RequireIncarnation(t)
	storetest.GrantExactBirths(t)
	st, ctx := filesystemForkStores(t)
	storetest.SetExactBirthsLedger(t, st, store.ExactBirthsApplied)
	birthExactForkParent(t, ctx, st, func(r *store.Run) { stateForkParentFacts(r, false, false) }, false)
	svc, err := NewService(t.TempDir(), WithStore(st), WithLogger(iterlog.Nop()))
	if err != nil {
		t.Fatal(err)
	}
	res, err := svc.Fork(ctx, ForkSpec{RunID: forkParentID, NodeID: "step2", TurnIndex: 3})
	if err == nil || !strings.Contains(err.Error(), "copy retained artifacts") {
		t.Fatalf("Fork without the parent's retained revision = %+v, %v; want the copy's refusal", res, err)
	}
	ids, err := st.ListRuns(ctx)
	if err != nil || !slices.Equal(ids, []string{forkParentID}) {
		t.Fatalf("the store lists %v, %v after the failed fork; want the parent alone", ids, err)
	}
}
