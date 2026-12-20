package mongo

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/acptest"
	"github.com/iterion-cloud/iterion/internal/enginefixture"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/backend/tool"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/internal/mongotest"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/queue"
	natsqueue "github.com/iterion-cloud/iterion/pkg/queue/nats"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/store"
)

const acpCrashExit = 41

// Pass only the coordinates of the parent's disposable fixture on stdin.
// The launcher has its own home, work directory and store connections.
type acpCrashFixture struct {
	Dir, Cut, Tenant                  string
	MongoURI, NATSURI, Database, Pool string
	KVBucket, RolloutKVBucket         string
	TTL                               time.Duration
}

func (f acpCrashFixture) id() string { return "acp-crash-" + f.Cut }

// A real launcher exit skips every deferred cleanup, including Unlock,
// settlement of the current node and the engine's interruption handlers.
func TestACPCrashLauncherProcess(t *testing.T) {
	if os.Getenv("ITERION_TEST_ACP_CRASH_CHILD") != "1" {
		return
	}
	var f acpCrashFixture
	if err := json.NewDecoder(os.Stdin).Decode(&f); err != nil {
		t.Fatal("invalid launcher fixture")
	}
	ctx := store.WithIdentity(t.Context(), f.Tenant, "operator")
	var runs store.RunStore
	exit := func() { os.Exit(acpCrashExit) }
	if f.Database == "" {
		s, err := store.New(f.Dir)
		if err != nil {
			t.Fatal(err)
		}
		lock, err := s.LockRun(ctx, f.id())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = lock.Unlock() }()
		runs = s
	} else {
		ctx = store.WithLeaseIdentity(ctx, f.Tenant, f.Pool)
		conn, err := natsqueue.Connect(ctx, natsqueue.Config{
			URL: f.NATSURI, Pool: f.Pool, KVBucket: f.KVBucket, RolloutKVBucket: f.RolloutKVBucket,
			LockTTL: f.TTL, Logger: iterlog.Nop(),
		})
		if err != nil {
			t.Fatal("connect to the test broker")
		}
		defer conn.Close()
		s, err := New(ctx, Config{
			URI: f.MongoURI, Database: f.Database, Blob: newInMemoryBlob(),
			LockProvider: natsqueue.NewLockProvider(conn, "acp-crashing-owner"), Logger: iterlog.Nop(),
		})
		if err != nil {
			t.Fatal("open launcher store")
		}
		runs = s
		// Stop on the last successful heartbeat, without voluntarily
		// disconnecting or deleting the lease.
		ctx, exit = acpRunnerLease(t, ctx, f.id(), s, s, &acpOwnerLoss{ttl: f.TTL, disconnect: exit}, false)
	}
	err := f.engine(t, runs, false, func(stage string) {
		if stage == f.Cut && !t.Failed() {
			exit()
		}
	}).Run(ctx, f.id(), nil)
	t.Fatalf("launcher returned before the crash point: %T", err)
}

func TestACPCrashBeforeCheckpoint(t *testing.T) {
	t.Run("filesystem", func(t *testing.T) {
		f := acpCrashFixture{Dir: t.TempDir(), Tenant: "acp-tenant"}
		runs, err := store.New(f.Dir)
		if err != nil {
			t.Fatal(err)
		}
		f.check(t, store.WithIdentity(t.Context(), f.Tenant, "operator"), runs)
	})
	t.Run("mongo-jetstream", func(t *testing.T) {
		ctx, cancel := mongotest.Ctx(t)
		defer cancel()
		runs, _, cfg, admitted := subbotLeaseMongoNATS(t, ctx, newInMemoryBlob())
		identity, ok := store.LeaseIdentityFromContext(admitted)
		if !ok {
			t.Fatal("missing lease identity")
		}
		f := acpCrashFixture{
			Dir: t.TempDir(), Tenant: identity.TenantID, Pool: identity.Pool,
			MongoURI: os.Getenv("ITERION_TEST_MONGO_URI"), Database: runs.db.Name(), NATSURI: cfg.URL,
			KVBucket: cfg.KVBucket, RolloutKVBucket: cfg.RolloutKVBucket, TTL: cfg.LockTTL,
		}
		f.check(t, store.WithOwner(admitted, "operator"), runs)
	})
}

func (f acpCrashFixture) check(t *testing.T, base context.Context, runs store.RunStore) {
	for _, cut := range []string{"inference", "write", "receipt", "complete"} {
		t.Run(cut, func(t *testing.T) {
			ctx := base
			f.Cut = cut
			if cut == "complete" {
				if err := f.engine(t, runs, false, nil).Run(ctx, f.id(), nil); err != nil {
					t.Fatal(err)
				}
				doc := f.load(t, ctx, runs)
				if doc.Status != store.RunStatusFinished || len(doc.PendingModelEffects) != 0 {
					t.Fatal("a completed invocation retained its replay guard")
				}
				f.checkTrace(t, "pwp")
				return
			}
			f.crash(t, ctx)
			if f.Database != "" {
				if lock, err := runs.LockRun(ctx, f.id()); !errors.Is(err, natsqueue.ErrLockHeld) {
					if lock != nil {
						_ = lock.Unlock()
					}
					t.Fatalf("expected the crashed launcher's lease to remain live, got %v", err)
				}
				active, release := acpRunnerLease(t, ctx, f.id(), runs, nil, &acpOwnerLoss{ttl: f.TTL}, true)
				defer release()
				ctx = active
			} else {
				lock, err := runs.LockRun(ctx, f.id())
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = lock.Unlock() }()
			}
			doc := f.load(t, ctx, runs)
			if doc.Status != store.RunStatusRunning || len(doc.PendingModelEffects) == 0 ||
				(doc.Checkpoint != nil && doc.Checkpoint.Outputs["writer"] != nil) {
				t.Fatalf("expected a pending effect before the checkpoint, status=%s pending=%d", doc.Status, len(doc.PendingModelEffects))
			}
			// A receipt is accounting evidence, not a durable continuation.
			if cut == "receipt" {
				var tokens int
				for _, reservation := range doc.InitialUsageReservations {
					if reservation.Receipt != nil {
						tokens += reservation.Receipt.Usage.Tokens
					}
				}
				if tokens != 26 {
					t.Fatalf("expected both calls booked before the crash, got %d tokens", tokens)
				}
			}
			// Follow the same orphan transition as the runner under its
			// newly acquired lease. A live queue delivery must also stop.
			changed, err := runview.RecordOrphan(ctx, runs, doc, store.RunStatusFailedResumable, "launcher lost",
				store.RunOutcomeMeta{Code: store.FailureProcessOrphaned, Continuation: store.ContinuationRedeliveryPending})
			if err != nil || !changed {
				t.Fatalf("promote orphan: changed=%t err=%v", changed, err)
			}
			parked := f.load(t, ctx, runs)
			if parked.Status != store.RunStatusFailedResumable || parked.FailureCode != store.FailureAmbiguousEffect ||
				parked.ContinuationState != store.ContinuationFinal ||
				queue.Admit(&queue.RunMessage{RunID: f.id()}, parked).Drop != queue.DropPendingModelEffect {
				t.Fatal("orphaned model effect remained eligible for redelivery")
			}
			for _, force := range []bool{false, true} {
				err := f.engine(t, runs, force, nil).Resume(ctx, f.id(), nil)
				if !runtime.IsAmbiguousEffect(err) || len(f.load(t, ctx, runs).PendingModelEffects) == 0 {
					t.Fatalf("resume force=%t must refuse replay and retain the guard, got %v", force, err)
				}
			}
			f.checkTrace(t, map[string]string{"inference": "p", "write": "pw", "receipt": "pwp"}[cut])
		})
	}
}

func (f acpCrashFixture) crash(t *testing.T, ctx context.Context) {
	t.Helper()
	payload, err := json.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestACPCrashLauncherProcess$") // #nosec G204 -- re-execute this test binary
	cmd.Dir = home
	cmd.Env = []string{"HOME=" + home, "TMPDIR=" + home, "ITERION_TEST_ACP_CRASH_CHILD=1"}
	cmd.Stdin = bytes.NewReader(payload)
	var exit *exec.ExitError
	if err := cmd.Run(); !errors.As(err, &exit) || exit.ExitCode() != acpCrashExit {
		t.Fatalf("launcher missed crash point %s: %v", f.Cut, err)
	}
}

func (f acpCrashFixture) load(t *testing.T, ctx context.Context, runs store.RunStore) *store.Run {
	t.Helper()
	doc, err := runs.LoadRun(ctx, f.id())
	if err != nil {
		t.Fatal(err)
	}
	return doc
}

// p marks an inference, w the external effect. The trace survives the
// launcher, outside both the workflow store and either runner's workspace.
func (f acpCrashFixture) checkTrace(t *testing.T, want string) {
	t.Helper()
	trace, err := os.ReadFile(filepath.Join(f.Dir, f.id()+".trace"))
	if err != nil || string(trace) != want {
		t.Fatalf("expected %q in the effect trace, got %d bytes: %v", want, len(trace), err)
	}
}

func (f acpCrashFixture) engine(t *testing.T, runs store.RunStore, force bool, stop func(string)) *runtime.Engine {
	t.Helper()
	wf := enginefixture.CompileBotText(t, `agent writer:
  backend: claw
  model: "acp/test-model"
  tools: [write_file]
  tool_max_steps: 3
  user: "Write once."
workflow w:
  entry: writer
  worktree: none
  writer -> done
`)
	record := func(mark string) {
		file, err := os.OpenFile(filepath.Join(f.Dir, f.id()+".trace"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Error(err)
			return
		}
		_, err = file.WriteString(mark)
		if err = errors.Join(err, file.Close()); err != nil {
			t.Error(err)
		}
	}
	var calls atomic.Int32
	p := acptest.Provider(t, func(api.CreateMessageRequest) string {
		record("p")
		if calls.Add(1) == 1 {
			if stop != nil {
				stop("inference")
			}
			return `{"calls":[{"name":"write_file","arguments":{}}]}`
		}
		return `{"text":"done"}`
	})
	tr := tool.NewRegistry()
	if err := tr.RegisterBuiltin("write_file", "Write one byte", json.RawMessage(`{"type":"object"}`),
		func(context.Context, json.RawMessage) (string, error) {
			record("w")
			if stop != nil {
				stop("write")
			}
			return "written", nil
		}); err != nil {
		t.Fatal(err)
	}
	if err := tool.RegisterClawTodo(tr); err != nil {
		t.Fatal(err)
	}
	reg := model.NewRegistry()
	reg.Register("acp", func(string) (api.APIClient, error) { return p, nil })
	rp := model.RetryPolicy{MaxAttempts: 1, MaxAttemptsTransient: 1}
	br := delegate.NewRegistry()
	br.Register(delegate.BackendClaw, model.NewClawBackend(reg, model.EventHooks{}, rp))
	work := t.TempDir()
	executor := model.NewClawExecutor(reg, wf, model.WithToolRegistry(tr), model.WithBackendRegistry(br),
		model.WithWorkDir(work), model.WithLogger(iterlog.Nop()), model.WithRetryPolicy(rp))
	t.Cleanup(func() { _ = executor.Close() })
	return runtime.New(wf, runs, executor, runtime.WithLogger(iterlog.Nop()), runtime.WithWorkDir(work),
		runtime.WithSandboxOverride("none"), runtime.WithRunnerPool(f.Pool), runtime.WithForceResume(force),
		runtime.WithResumeCause(store.AttemptRecovered), runtime.WithOnNodeFinished(func(_ context.Context, _, nodeID string, _ map[string]any) {
			if stop != nil && nodeID == "writer" {
				stop("receipt")
			}
		}))
}
