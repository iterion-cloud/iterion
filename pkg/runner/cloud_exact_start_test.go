//go:build iterion_exact

package runner

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	goruntime "runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/bundle"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/internal/mongotest"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/server/cloudpublisher"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/blob"
	mongostore "github.com/iterion-cloud/iterion/pkg/store/mongo"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

// The tests of this file hold the process-wide exact-births grant: none calls
// t.Parallel (storetest.GrantExactBirths).

// stampWrites counts, by method, the run-document writes made under the
// engine's runResolveDoc, the frame of the post-birth stamp: a whole-document
// save, and the granular writer of the effective budget, the one write the
// start of an Exact run may make.
type stampWrites struct {
	mu    sync.Mutex
	stamp map[string]int
}

func (s *stampWrites) record(method string) {
	pcs := make([]uintptr, 128)
	frames := goruntime.CallersFrames(pcs[:goruntime.Callers(2, pcs)])
	for {
		f, more := frames.Next()
		if strings.HasSuffix(f.Function, ".(*Engine).runResolveDoc") {
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.stamp == nil {
				s.stamp = map[string]int{}
			}
			s.stamp[method]++
			return
		}
		if !more {
			return
		}
	}
}

func (s *stampWrites) fromStamp() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.stamp)
}

// stampWritesStore is a run store whose post-birth stamp writes are counted
// (stampWrites).
type stampWritesStore interface {
	store.RunStore
	fromStamp() map[string]int
}

// fsStampStore is a filesystem store counting its stamp writes. It embeds
// the concrete store, so the publisher, the runner and the engine see each
// capability the store has.
type fsStampStore struct {
	*store.FilesystemRunStore
	stampWrites
}

func (s *fsStampStore) SaveRun(ctx context.Context, r *store.Run) error {
	s.record("SaveRun")
	return s.FilesystemRunStore.SaveRun(ctx, r)
}

func (s *fsStampStore) SetRunBudgetSnapshot(ctx context.Context, id string, b *store.RunBudget) error {
	s.record("SetRunBudgetSnapshot")
	return s.FilesystemRunStore.SetRunBudgetSnapshot(ctx, id, b)
}

// mongoStampStore is fsStampStore's Mongo twin.
type mongoStampStore struct {
	*mongostore.Store
	stampWrites
}

func (s *mongoStampStore) SaveRun(ctx context.Context, r *store.Run) error {
	s.record("SaveRun")
	return s.Store.SaveRun(ctx, r)
}

func (s *mongoStampStore) SetRunBudgetSnapshot(ctx context.Context, id string, b *store.RunBudget) error {
	s.record("SetRunBudgetSnapshot")
	return s.Store.SetRunBudgetSnapshot(ctx, id, b)
}

// exactRunnerBlob is a blob client that holds nothing: a write is accepted
// and dropped, a read finds nothing. It has every capability a Mongo store
// needs to execute a run born Exact × Incarnation: artifact and run-object
// namespaces by value format and by incarnation scope. The runs of these
// tests read no object back.
type exactRunnerBlob struct{}

var errNoObject = errors.New("exactRunnerBlob: holds nothing")

func (exactRunnerBlob) PutArtifact(context.Context, string, string, int, []byte) error { return nil }
func (exactRunnerBlob) GetArtifact(context.Context, string, string, int) ([]byte, error) {
	return nil, blob.ErrArtifactNotFound
}
func (exactRunnerBlob) ListArtifactVersions(context.Context, string, string) ([]int, error) {
	return nil, nil
}
func (exactRunnerBlob) DeleteRun(context.Context, string) error { return nil }
func (exactRunnerBlob) Ping(context.Context) error              { return nil }
func (exactRunnerBlob) Close() error                            { return nil }
func (exactRunnerBlob) PutAttachment(context.Context, string, string, string, string, []byte) error {
	return nil
}
func (exactRunnerBlob) GetAttachment(context.Context, string, string, string) (io.ReadCloser, blob.AttachmentMeta, error) {
	return nil, blob.AttachmentMeta{}, blob.ErrArtifactNotFound
}
func (exactRunnerBlob) PresignAttachment(context.Context, string, string, string, time.Duration) (string, error) {
	return "", errNoObject
}
func (exactRunnerBlob) DeleteAttachment(context.Context, string, string, string) error { return nil }
func (exactRunnerBlob) DeleteRunAttachments(context.Context, string) error             { return nil }
func (exactRunnerBlob) PutToolBlob(context.Context, string, string, string, []byte) error {
	return nil
}
func (exactRunnerBlob) GetToolBlobRange(context.Context, string, string, string, int64, int64) ([]byte, int64, bool, error) {
	return nil, 0, false, blob.ErrArtifactNotFound
}
func (exactRunnerBlob) DeleteRunToolBlobs(context.Context, string) error { return nil }
func (exactRunnerBlob) PutRunFile(context.Context, string, string, string, io.Reader, int64) error {
	return nil
}
func (exactRunnerBlob) ListRunFiles(context.Context, string) ([]blob.RunFileObject, error) {
	return nil, nil
}
func (exactRunnerBlob) GetRunFile(context.Context, string, string) (io.ReadCloser, blob.RunFileObject, error) {
	return nil, blob.RunFileObject{}, blob.ErrArtifactNotFound
}
func (exactRunnerBlob) DeleteRunFiles(context.Context, string) error    { return nil }
func (exactRunnerBlob) PutIRBlob(context.Context, string, []byte) error { return nil }
func (exactRunnerBlob) GetIRBlob(context.Context, string) ([]byte, error) {
	return nil, blob.ErrArtifactNotFound
}
func (exactRunnerBlob) DeleteRunIR(context.Context, string) error     { return nil }
func (exactRunnerBlob) DeleteIRBlobKey(context.Context, string) error { return nil }
func (exactRunnerBlob) PutBackendSession(context.Context, string, string, []byte) error {
	return nil
}
func (exactRunnerBlob) GetBackendSession(context.Context, string, string) ([]byte, error) {
	return nil, blob.ErrArtifactNotFound
}
func (exactRunnerBlob) DeleteBackendSession(context.Context, string, string) error { return nil }
func (exactRunnerBlob) PutUpload(context.Context, string, string, string, io.ReadSeeker, int64) error {
	return nil
}
func (exactRunnerBlob) GetUpload(context.Context, string, string) (io.ReadCloser, blob.AttachmentMeta, error) {
	return nil, blob.AttachmentMeta{}, blob.ErrArtifactNotFound
}
func (exactRunnerBlob) DeleteUpload(context.Context, string) error             { return nil }
func (exactRunnerBlob) DeleteRunBackendSessions(context.Context, string) error { return nil }
func (b exactRunnerBlob) PutArtifactForFormat(c context.Context, _ int, r, n string, v int, d []byte) error {
	return b.PutArtifact(c, r, n, v, d)
}
func (b exactRunnerBlob) GetArtifactForFormat(c context.Context, _ int, r, n string, v int) ([]byte, error) {
	return b.GetArtifact(c, r, n, v)
}
func (b exactRunnerBlob) ListArtifactVersionsForFormat(c context.Context, _ int, r, n string) ([]int, error) {
	return b.ListArtifactVersions(c, r, n)
}
func (b exactRunnerBlob) DeleteRunArtifactsForFormat(c context.Context, _ int, r string) error {
	return b.DeleteRun(c, r)
}
func (b exactRunnerBlob) DeleteRunArtifacts(c context.Context, r string) error {
	return b.DeleteRun(c, r)
}
func (b exactRunnerBlob) RunObjectsForFormat(int) (blob.RunObjects, error) { return b, nil }
func (b exactRunnerBlob) RunObjectsForScope(store.IncarnationDataScope) (blob.RunObjects, error) {
	return b, nil
}
func (b exactRunnerBlob) ArtifactsForScope(store.IncarnationDataScope) (blob.ArtifactObjects, error) {
	return b, nil
}

var _ blob.Client = exactRunnerBlob{}

// exactStampStores are the stores the cloud witness runs on, each whose
// birth policy is exact: the test grant and an applied exact-births ledger,
// set on both handles the policy is read through. The Mongo store needs
// ITERION_TEST_MONGO_URI, which this build requires.
func exactStampStores(t *testing.T) map[string]func(t *testing.T) stampWritesStore {
	t.Helper()
	return map[string]func(t *testing.T) stampWritesStore{
		"filesystem": func(t *testing.T) stampWritesStore {
			fs, err := store.New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			st := &fsStampStore{FilesystemRunStore: fs}
			storetest.GrantExactBirths(t)
			storetest.SetExactBirthsLedger(t, fs, store.ExactBirthsApplied)
			storetest.SetExactBirthsLedger(t, st, store.ExactBirthsApplied)
			return st
		},
		"mongo": func(t *testing.T) stampWritesStore {
			uri := os.Getenv("ITERION_TEST_MONGO_URI")
			if uri == "" {
				storetest.MissingInfrastructure(t, "ITERION_TEST_MONGO_URI")
			}
			ctx, cancel := mongotest.Ctx(t)
			t.Cleanup(cancel)
			dbName := "iterion_runner_cloud_exact_" + strings.ReplaceAll(time.Now().UTC().Format("20060102150405.000000000"), ".", "_")
			ms, err := mongostore.New(ctx, mongostore.Config{URI: uri, Database: dbName, Blob: exactRunnerBlob{}})
			if err != nil {
				t.Fatalf("mongostore.New: %v", err)
			}
			t.Cleanup(func() {
				dctx, dcancel := mongotest.TeardownCtx()
				defer dcancel()
				_ = ms.DB().Drop(dctx)
				_ = ms.Close(dctx)
			})
			st := &mongoStampStore{Store: ms}
			storetest.GrantExactBirths(t)
			storetest.SetExactBirthsLedger(t, ms, store.ExactBirthsApplied)
			storetest.SetExactBirthsLedger(t, st, store.ExactBirthsApplied)
			return st
		},
	}
}

// cloudExactCase is one cloud launch of TestACloudBornExactRunStartsOnTheRunner.
type cloudExactCase struct {
	name   string
	source string
	spec   func(t *testing.T, s *runview.LaunchSpec)
	// sandboxImage is the deployment's `sandbox: auto` fallback image the
	// publisher resolves.
	sandboxImage string
	// runner edits the runner pod's configuration, env its environment.
	runner func(*Config)
	env    map[string]string
	// podEnv is the runner pod's environment where it differs from the
	// launcher's: set once the run is born, before its pickup.
	podEnv map[string]string
	// delivery edits the queue message the runner picks up, once the run is
	// born: the shape a resume's message takes over the same birth.
	delivery func(*queue.RunMessage)
	// stamp is what the post-birth stamp writes, by method: nothing unless
	// set.
	stamp map[string]int
	// check reads the run as born and as it ends.
	check func(t *testing.T, born, after *store.Run)
}

// bundledLaunch makes s a launch of a bot whose bundle the launch froze as a
// snapshot, as the server's bot resolver does: the snapshot rides the launch
// (BotBundle) and the launch holds its materialization (BundleDir).
func bundledLaunch(t *testing.T, s *runview.LaunchSpec) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "probe")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"main.bot":      s.Source,
		"manifest.yaml": "name: probe\nversion: \"1.4.0\"\ndisplay_name: \"Probe\"\nschema_version: 1\n",
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	snap := &bundle.Snapshot{Root: "probe"}
	if err := snap.AddDir("probe", dir); err != nil {
		t.Fatal(err)
	}
	body, digest, err := snap.Encode()
	if err != nil {
		t.Fatal(err)
	}
	frozen, cleanup, err := snap.Materialize()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	s.BotBundle = &runview.BotBundleRef{TenantID: "team-1", Slug: "probe", Version: 1, Snapshot: body, SnapshotDigest: digest}
	s.BundleDir = frozen
}

// TestACloudBornExactRunStartsOnTheRunner is ADR-181 D3 across the cloud lane
// (Exact P8d): a run the real publisher births Exact × Incarnation
// (SubmitLaunch on a store whose birth policy is exact) is picked up by the
// real runner (resolveDeliveryPreconditions, then processOne's binding,
// bindPickedDelivery) and executed (executeHoldingLease) to its end, on its
// birth. The runner's execution binds the protocol-1 run before its first
// write, and the engine's post-birth stamp finds the birth equal: the
// publisher births through the projection the runner builds its engine with
// (runtime.QueuedLaunchPreimage), so the stamp writes nothing. A budgeted
// bot's birth carries its warning threshold and its birth budget; a pod's
// ceiling tightens a cap through the effective budget's granular writer
// alone; a sandboxed bot's birth carries the fallback image, and the pod's
// sandbox override is neither compared nor written; a contract and the
// frozen bundle's identity are carried as the runner's engine stamps them.
// Each case runs on the filesystem store and on Mongo.
func TestACloudBornExactRunStartsOnTheRunner(t *testing.T) {
	const plain = "workflow main:\n  entry: done\n"
	const budgeted = "workflow main:\n  entry: done\n  budget:\n    max_cost_usd: 10\n    max_tokens: 400000\n    warn_tokens: 300000\n    max_iterations: 100\n    max_duration: \"30m\"\n"
	const image = "registry.example/sandbox@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	budgetedBirth := func(t *testing.T, born *store.Run) {
		t.Helper()
		want := &store.RunBudget{MaxCostUSD: 10, MaxTokens: 400000, WarnTokens: 300000, MaxIterations: 50, MaxDuration: "30m"}
		if !reflect.DeepEqual(born.Budget, want) || !reflect.DeepEqual(born.BirthBudget, want) {
			t.Fatalf("born budget %+v, birth budget %+v, want both %+v: the workflow's budget under the launch's ask", born.Budget, born.BirthBudget, want)
		}
	}
	// envDuration reads its max_duration from the environment: the launcher
	// expands it at the birth, the runner pod's environment may expand it
	// otherwise.
	const envDurationVar = "P8D_TEST_MAX_DURATION"
	// resumeDurationVar is read by a resume's ask alone, unset everywhere.
	const resumeDurationVar = "P8D_TEST_RESUME_MAX_DURATION"
	const envDuration = "workflow main:\n  entry: done\n  budget:\n    max_duration: \"${" + envDurationVar + ":-30m}\"\n"
	// bareEnvDuration reads it in the bare form ir.ExpandEnvWithDefault
	// expands as the braced one; unsetEnvDuration with no default, which a
	// launcher that leaves it unset expands to no duration.
	const bareEnvDuration = "workflow main:\n  entry: done\n  budget:\n    max_duration: \"$" + envDurationVar + "\"\n"
	const unsetEnvDuration = "workflow main:\n  entry: done\n  budget:\n    max_duration: \"${" + envDurationVar + "}\"\n"
	bornDuration := func(t *testing.T, born, after *store.Run, want string) {
		t.Helper()
		if born.BirthBudget == nil || born.BirthBudget.MaxDuration != want || after.Budget == nil || after.Budget.MaxDuration != want {
			t.Fatalf("born birth budget %+v, budget after the start %+v, want both at the launcher's expansion %q: the run executes on its birth's duration", born.BirthBudget, after.Budget, want)
		}
	}
	cases := []cloudExactCase{
		{name: "plain", source: plain, check: func(t *testing.T, born, _ *store.Run) {
			if born.BirthBudget == nil || *born.BirthBudget != (store.RunBudget{}) {
				t.Fatalf("born birth budget %+v, want the empty budget of a birth that grants no cap", born.BirthBudget)
			}
		}},
		{name: "budgeted", source: budgeted,
			spec:  func(_ *testing.T, s *runview.LaunchSpec) { s.Budget = &ir.BudgetOverrides{MaxIterations: 50} },
			check: func(t *testing.T, born, _ *store.Run) { budgetedBirth(t, born) }},
		{name: "budgeted under a pod ceiling", source: budgeted,
			spec:  func(_ *testing.T, s *runview.LaunchSpec) { s.Budget = &ir.BudgetOverrides{MaxIterations: 50} },
			env:   map[string]string{"ITERION_CLOUD_MAX_TOKENS": "1000"},
			stamp: map[string]int{"SetRunBudgetSnapshot": 1},
			check: func(t *testing.T, born, after *store.Run) {
				budgetedBirth(t, born)
				if after.Budget == nil || after.Budget.MaxTokens != 1000 || !reflect.DeepEqual(after.BirthBudget, born.BirthBudget) {
					t.Fatalf("after the start the budget reads %+v, birth budget %+v, want the ceiling's 1000 tokens within the unchanged birth budget", after.Budget, after.BirthBudget)
				}
			}},
		{name: "an env-read duration the pod expands looser", source: envDuration,
			env: map[string]string{envDurationVar: "10m"}, podEnv: map[string]string{envDurationVar: "2h"},
			check: func(t *testing.T, born, after *store.Run) { bornDuration(t, born, after, "10m") }},
		{name: "an env-read duration the pod leaves to its default", source: envDuration,
			env: map[string]string{envDurationVar: "10m"}, podEnv: map[string]string{envDurationVar: ""},
			check: func(t *testing.T, born, after *store.Run) { bornDuration(t, born, after, "10m") }},
		{name: "an env-read duration the pod expands tighter", source: envDuration,
			podEnv: map[string]string{envDurationVar: "10m"},
			check:  func(t *testing.T, born, after *store.Run) { bornDuration(t, born, after, "30m") }},
		{name: "a bare env-read duration the pod expands looser", source: bareEnvDuration,
			env: map[string]string{envDurationVar: "10m"}, podEnv: map[string]string{envDurationVar: "2h"},
			check: func(t *testing.T, born, after *store.Run) { bornDuration(t, born, after, "10m") }},
		{name: "an env-read launch ask the pod expands looser", source: plain,
			spec: func(_ *testing.T, s *runview.LaunchSpec) {
				s.Budget = &ir.BudgetOverrides{MaxDuration: "${" + envDurationVar + ":-1h}"}
			},
			env: map[string]string{envDurationVar: "10m"}, podEnv: map[string]string{envDurationVar: "3h"},
			check: func(t *testing.T, born, after *store.Run) { bornDuration(t, born, after, "10m") }},
		{name: "an env-read launch ask over an env-read duration", source: envDuration,
			spec: func(_ *testing.T, s *runview.LaunchSpec) {
				s.Budget = &ir.BudgetOverrides{MaxDuration: "${" + envDurationVar + ":-1h}"}
			},
			env: map[string]string{envDurationVar: "10m"}, podEnv: map[string]string{envDurationVar: "3h"},
			check: func(t *testing.T, born, after *store.Run) { bornDuration(t, born, after, "10m") }},
		// A resume's message carries its own ask merged over the launch's
		// (runtime.MergeResumeBudgetAsk): an env-read duration the birth never
		// saw expands on the pod, a tightening the start writes, never the
		// birth's looser value.
		{name: "an env-read resume ask tighter than the birth", source: envDuration,
			delivery: func(m *queue.RunMessage) {
				m.Budget = &queue.BudgetOverrides{MaxDuration: "${" + resumeDurationVar + ":-10m}"}
			},
			stamp: map[string]int{"SetRunBudgetSnapshot": 1},
			check: func(t *testing.T, born, after *store.Run) {
				if born.BirthBudget == nil || born.BirthBudget.MaxDuration != "30m" || after.Budget == nil || after.Budget.MaxDuration != "10m" {
					t.Fatalf("born birth budget %+v, budget after the start %+v, want 30m born and the resume ask's 10m after", born.BirthBudget, after.Budget)
				}
			}},
		// A launcher that leaves a default-less read unset expands it to no
		// duration: the birth records the template, a cap it does not bound,
		// and the pod's expansion tightens it through the effective budget's
		// granular writer.
		{name: "an env-read duration the launcher leaves unset", source: unsetEnvDuration,
			env: map[string]string{envDurationVar: ""}, podEnv: map[string]string{envDurationVar: "2h"},
			stamp: map[string]int{"SetRunBudgetSnapshot": 1},
			check: func(t *testing.T, born, after *store.Run) {
				template := "${" + envDurationVar + "}"
				if born.BirthBudget == nil || born.BirthBudget.MaxDuration != template || after.Budget == nil || after.Budget.MaxDuration != "2h" || !reflect.DeepEqual(after.BirthBudget, born.BirthBudget) {
					t.Fatalf("born birth budget %+v, budget after the start %+v, birth budget after %+v, want the template %q born and the pod's 2h after, within the unchanged birth budget", born.BirthBudget, after.Budget, after.BirthBudget, template)
				}
			}},
		{name: "sandboxed", source: "workflow main:\n  sandbox: auto\n  entry: done\n", sandboxImage: image,
			runner: func(c *Config) { c.SandboxOverride = "none" },
			check: func(t *testing.T, born, after *store.Run) {
				if born.SandboxDefaultImage != image {
					t.Fatalf("born sandbox fallback image %q, want the publisher's %q", born.SandboxDefaultImage, image)
				}
				if born.SandboxOverride != "" || after.SandboxOverride != "" {
					t.Fatalf("sandbox override born %q, after the start %q: the pod's override is no launch fact", born.SandboxOverride, after.SandboxOverride)
				}
			}},
		{name: "contract", source: "contract probe:\n  version: 1\n  effects:\n    writes_nothing:\n      description: \"Writes nothing\"\n\nworkflow main:\n  contract: probe\n  entry: done\n",
			check: func(t *testing.T, born, _ *store.Run) {
				if len(born.PublicContract) == 0 {
					t.Fatal("the birth carries no public contract, the one its program keeps")
				}
			}},
		{name: "bundled", source: plain, spec: bundledLaunch,
			check: func(t *testing.T, born, _ *store.Run) {
				if born.BundleName != "probe" || born.BundleVersion != "1.4.0" || born.BundleDisplayName != "Probe" || born.BundlePath != "" {
					t.Fatalf("born bundle %q %q %q at %q, want the frozen bundle's identity, probe 1.4.0 Probe, and no host path", born.BundleName, born.BundleVersion, born.BundleDisplayName, born.BundlePath)
				}
			}},
	}
	for backend, open := range exactStampStores(t) {
		for _, tc := range cases {
			t.Run(backend+"/"+tc.name, func(t *testing.T) {
				storetest.RequireIncarnation(t)
				t.Setenv("ITERION_SANDBOX_DEFAULT", "none")
				for k, v := range tc.env {
					t.Setenv(k, v)
				}
				startsOnTheRunner(t, open(t), tc)
			})
		}
	}
}

// startsOnTheRunner launches tc through the real publisher on st, then picks
// it up and executes it through the real runner, and judges the run as born
// and as it ends.
func startsOnTheRunner(t *testing.T, st stampWritesStore, tc cloudExactCase) {
	t.Helper()
	ctx := store.WithIdentity(context.Background(), "team-1", "u1")
	var delivery queue.RunMessage
	cfg := cloudpublisher.Config{Store: st, Logger: iterlog.Nop()}
	if tc.sandboxImage != "" {
		cfg.SandboxImage = func(context.Context) string { return tc.sandboxImage }
	}
	publisher := cloudpublisher.NewForTesting(cfg, func(_ context.Context, msg *queue.RunMessage) error {
		if err := msg.Validate(); err != nil {
			return err
		}
		body, err := json.Marshal(msg)
		if err != nil {
			return err
		}
		return json.Unmarshal(body, &delivery)
	})
	wf, _ := transportWorkflow(t, tc.source)
	spec := runview.LaunchSpec{FilePath: "main.bot", Source: tc.source}
	if tc.spec != nil {
		tc.spec(t, &spec)
	}
	const id = "cloud-exact"
	if _, err := publisher.SubmitLaunch(ctx, id, spec, wf, &runview.CompiledSource{Hash: "hash"}); err != nil {
		t.Fatalf("launch: %v", err)
	}
	_, born, err := store.ObserveRun(ctx, st, id)
	if err != nil {
		t.Fatal(err)
	}
	format, protocol := store.ExactBirths.Binding()
	if store.ValueFormat(born.FormatVersion) != format || born.DataProtocol != protocol || born.Status != store.RunStatusQueued {
		t.Fatalf("fixture: run born %s, format %d × protocol %d, want queued Exact × Incarnation", born.Status, born.FormatVersion, born.DataProtocol)
	}
	for k, v := range tc.podEnv {
		t.Setenv(k, v)
	}
	if tc.delivery != nil {
		tc.delivery(&delivery)
	}

	rcfg := Config{Store: st, WorkDir: t.TempDir(), HeartbeatInterval: time.Minute, Logger: iterlog.Nop()}
	if tc.runner != nil {
		tc.runner(&rcfg)
	}
	r := &Runner{cfg: rcfg}
	pre := r.resolveDeliveryPreconditions(context.Background(), &delivery)
	if !pre.proceed {
		t.Fatalf("the pickup did not proceed: %+v", pre)
	}
	// processOne's context past its pickup: the message's identity
	// (startProcessSpan), then the delivery's binding.
	runCtx, err := bindPickedDelivery(store.WithIdentity(context.Background(), delivery.TenantID, delivery.OwnerID), pre)
	if err != nil {
		t.Fatalf("processOne's binding of the delivery: %v", err)
	}
	leaseCtx, cancel := context.WithCancelCause(runCtx)
	defer cancel(nil)
	if err := r.executeHoldingLease(leaseCtx, cancel, &delivery, pre.preRun, &countingLease{}, nopProgress{}, nil); err != nil {
		t.Fatalf("the runner's start of a cloud-born exact run: %v", err)
	}
	_, after, err := store.ObserveRun(ctx, st, id)
	if err != nil {
		t.Fatal(err)
	}
	if after.Status != store.RunStatusFinished || after.BirthID != born.BirthID {
		t.Fatalf("run reads %s (%s) on birth %q, want finished on its birth %q", after.Status, after.Error, after.BirthID, born.BirthID)
	}
	if after.RunnerVersion == "" {
		t.Fatal("the runner's build stamp did not land on the run it executed")
	}
	if got := st.fromStamp(); !maps.Equal(got, tc.stamp) {
		t.Fatalf("the post-birth stamp wrote %v, want %v: it found the birth unequal to the runner's engine", got, tc.stamp)
	}
	if tc.check != nil {
		tc.check(t, born, after)
	}
}
