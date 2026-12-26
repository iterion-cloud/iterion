package mongo

import (
	"context"
	"errors"
	"io"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/iterion-cloud/iterion/internal/acptest"
	"github.com/iterion-cloud/iterion/pkg/backend/acp"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/dsl/parser/parsertest"
	"github.com/iterion-cloud/iterion/pkg/internal/mongotest"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// Q05, cloud store half: the scenario of pkg/runner's
// TestQ05ACPCanaryAbsentFromEveryPersistedProjection on a Mongo run store
// and its blob store. Every document of every collection, in canonical
// extended JSON and as raw BSON, and every blob value are scanned.
func TestQ05ACPCanaryAbsentFromMongoProjections(t *testing.T) {
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("isolated Mongo fixture required")
	}
	for _, fail := range []bool{false, true} {
		name := "success"
		if fail {
			name = "failure"
		}
		t.Run(name, func(t *testing.T) { checkQ05Mongo(t, uri, fail) })
	}
}

func checkQ05Mongo(t *testing.T, uri string, fail bool) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TMPDIR", t.TempDir())
	const tenant, owner, runID = "team-q05", "owner-q05", "run-q05"
	q := acptest.NewQ05(t, fail)
	q.CheckSearch(t)
	ctx := store.WithIdentity(t.Context(), tenant, owner)
	locks, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	blobs := newInMemoryBlob()
	s, err := New(ctx, Config{URI: uri, Database: "q05_" + bsonNonce(t), Blob: blobs, Logger: iterlog.Nop(),
		LockProvider: serviceFixtureLocks{runs: locks}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, stop := mongotest.TeardownCtx()
		defer stop()
		_ = s.db.Drop(cleanup)
		_ = s.Close(cleanup)
	})
	res := ir.Compile(parsertest.Parse("q05.bot", acptest.Q05Bot).File)
	if res.HasErrors() || res.Workflow == nil {
		t.Fatal(res.Diagnostics)
	}
	wf := res.Workflow
	ws := t.TempDir()
	// deliver runs one delivery: the credentials the runner opens from the
	// run's sealed bundle, a run log written through the store, and the
	// executor every plane builds.
	deliver := func(resume bool) error {
		t.Helper()
		inv, err := store.PrepareRunInvocation(ctx, s, store.ExistingRunInvocation{ID: runID})
		if errors.Is(err, store.ErrRunNotFound) {
			inv, err = store.PrepareRunInvocation(ctx, s, store.NewLegacyRunInvocation{Spec: store.RunCreateSpec{ID: runID, WorkflowName: wf.Name}})
		}
		if err != nil {
			t.Fatal(err)
		}
		runCtx := secrets.WithCredentials(inv.Context, secrets.Credentials{Generic: map[string]string{"db": q.Canary}})
		logs := store.AsRunLogStore(s)
		if logs == nil {
			t.Fatal("scenario broken: the Mongo store keeps no run log")
		}
		seed, err := logs.RunLogSize(ctx, runID)
		if err != nil {
			t.Fatal(err)
		}
		logger := iterlog.New(iterlog.LevelDebug, io.Discard).WithOwnRedactor().WithWriter(&q05RunLog{ctx: ctx, logs: logs, runID: runID, offset: seed})
		exec, err := runview.BuildExecutor(runview.ExecutorSpec{
			Ctx: runCtx, Workflow: wf, Store: s, Runs: s, RunID: runID, Logger: logger,
			StoreDir: t.TempDir(), WorkDir: ws, SandboxProbeWorkDir: ws,
			// The engine below runs with sandbox "none" and the bot is the
			// witness's own: both questions are decided, not omitted.
			BotID: wf.Name, SandboxOverride: "none", SandboxTiersKnown: true,
			ACPProviders: []acp.TurnProvider{*q.Provider()},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = exec.Close() }()
		engine := runtime.New(wf, s, exec, runtime.WithWorkDir(ws), runtime.WithSandboxOverride("none"), runtime.WithLogger(logger))
		if resume {
			return engine.Resume(runCtx, runID, map[string]any{delegate.AskUserQuestionKey: acptest.Q05Answer})
		}
		return engine.Run(runCtx, runID, nil)
	}

	if err := deliver(false); !errors.Is(err, runtime.ErrRunPaused) {
		t.Fatalf("scenario broken: want a pause on the question, got %v", err)
	}
	paused, err := s.LoadRun(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	if paused.Status != store.RunStatusPausedWaitingHuman || paused.Checkpoint == nil || len(paused.Checkpoint.BackendConversation) == 0 {
		t.Fatalf("scenario broken: paused run status %s without its conversation", paused.Status)
	}
	scanQ05Mongo(t, q, s, blobs, "at the pause").Require(t, "runs", "runs backend_conversation", "events", "interactions", "run log", "turns", "blob tools")
	if err := deliver(true); err != nil {
		t.Fatalf("resume: %v", err)
	}
	done, err := s.LoadRun(ctx, runID)
	if err != nil || done.Status != store.RunStatusFinished {
		t.Fatalf("scenario broken: the run did not finish: %v", err)
	}
	scanQ05Mongo(t, q, s, blobs, "at the end").Require(t, "runs", "events", "interactions", "run log", "turns", "blob tools", "blob artifacts", "blob sessions")
	q.CheckWorkspace(t, ws)
	q.CheckPeerRequests(t)
	q.CheckQuotes(t, ctx, s, runID)
	events, err := s.LoadEvents(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	q.CheckToolErrors(t, events)
	runLog, err := store.AsRunLogStore(s).ReadRunLogRange(ctx, runID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	q.CheckRunLog(t, runLog)
}

// q05Collections names the collections holding the same projection under
// the legacy and the run-data-v1 layouts.
var q05Collections = map[string]string{
	colEvents: "events", colIncarnationEvents: "events",
	colRunLogs: "run log", colIncarnationLogs: "run log",
	colRunTurns: "turns",
}

// scanQ05Mongo reads every document of every collection of the test
// database and every blob, and returns the projection kinds it read.
func scanQ05Mongo(t *testing.T, q *acptest.Q05, s *Store, blobs *inMemoryBlob, when string) acptest.Q05Coverage {
	t.Helper()
	ctx := t.Context()
	seen := acptest.Q05Coverage{}
	names, err := s.db.ListCollectionNames(ctx, bson.D{})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(names)
	for _, name := range names {
		kind := name
		if k, ok := q05Collections[name]; ok {
			kind = k
		}
		cur, err := s.db.Collection(name).Find(ctx, bson.D{})
		if err != nil {
			t.Fatal(err)
		}
		for cur.Next(ctx) {
			ext, err := bson.MarshalExtJSON(cur.Current, true, false)
			if err != nil {
				t.Fatal(err)
			}
			seen[kind]++
			if name == colRuns && strings.Contains(string(ext), `"backend_conversation"`) {
				seen["runs backend_conversation"]++
			}
			for form, body := range map[string][]byte{"extended JSON": ext, "BSON": cur.Current} {
				if found := q.Leak(body); found != "" {
					t.Errorf("%s: a document of %s carries the canary in %s (%s)", when, name, form, found)
				}
			}
		}
		if err := cur.Err(); err != nil {
			t.Fatal(err)
		}
		_ = cur.Close(ctx)
	}
	for key, body := range blobs.data {
		prefix, _, _ := strings.Cut(key, "/")
		seen["blob "+prefix]++
		if found := q.Leak(body); found != "" {
			t.Errorf("%s: blob %s carries the canary (%s)", when, key, found)
		}
	}
	return seen
}

// q05RunLog appends each write to the store's run log, in order.
type q05RunLog struct {
	ctx    context.Context
	logs   store.RunLogStore
	runID  string
	mu     sync.Mutex
	offset int64
}

func (w *q05RunLog) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.logs.AppendRunLog(w.ctx, w.runID, w.offset, append([]byte(nil), p...)); err != nil {
		return 0, err
	}
	w.offset += int64(len(p))
	return len(p), nil
}
