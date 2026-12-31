package cli_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/clitest"
	"github.com/iterion-cloud/iterion/pkg/alert"
	"github.com/iterion-cloud/iterion/pkg/benchmark"
	"github.com/iterion-cloud/iterion/pkg/benchmark/asymptote"
	"github.com/iterion-cloud/iterion/pkg/benchmark/discovery"
	"github.com/iterion-cloud/iterion/pkg/cli"
	"github.com/iterion-cloud/iterion/pkg/operatormcp"
	"github.com/iterion-cloud/iterion/pkg/runops"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
	"github.com/iterion-cloud/iterion/pkg/trigger"
	"github.com/iterion-cloud/iterion/pkg/usernotify"
)

// The readers of Exact P5e's first group that write nothing to a read run
// observe its header without the run's write lock (store.LockFreeObservation).
// On the filesystem store the door's default observation takes that lock: it
// waits up to 10 s on a held or unwritable one and leaves its file under
// .run-write-locks, even for a run the store never held, where the bare reads
// these readers made took none.

// keptUserSink keeps the notifications the user dispatcher hands it.
type keptUserSink struct{ seen []usernotify.Notification }

func (s *keptUserSink) Name() string { return "capture" }

func (s *keptUserSink) Deliver(_ context.Context, n usernotify.Notification) error {
	s.seen = append(s.seen, n)
	return nil
}

// freshStore is an empty filesystem store, and its directory.
func freshStore(t *testing.T) (string, *store.FilesystemRunStore) {
	t.Helper()
	dir := t.TempDir()
	s, err := store.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	storetest.RequireNoRunWriteLocks(t, dir)
	return dir, s
}

// TestSmallReadersPlantNoLockFileForARunTheStoreNeverHeld: each reader of the
// group this package reaches asks the store about a run the store never held.
// Each leaves the store as it found it.
func TestSmallReadersPlantNoLockFileForARunTheStoreNeverHeld(t *testing.T) {
	caps := runops.NewCapabilities(runops.CapRunsRead)
	t.Run("iterion inspect", func(t *testing.T) {
		dir, s := freshStore(t)
		p, _ := clitest.NewTestPrinter(cli.OutputJSON)
		if err := cli.RunInspect(cli.InspectOptions{RunID: "never-born", StoreDir: dir}, p); !errors.Is(err, store.ErrRunNotFound) {
			t.Fatalf("inspect of a run the store never held = %v, want ErrRunNotFound", err)
		}
		storetest.RequireNoRunWriteLocks(t, s.Root())
	})
	t.Run("runops run_get", func(t *testing.T) {
		_, s := freshStore(t)
		if _, err := runops.Call(t.Context(), s, caps, "run_get", json.RawMessage(`{"run_id":"never-born"}`)); err == nil {
			t.Fatal("run_get of a run the store never held answered")
		}
		storetest.RequireNoRunWriteLocks(t, s.Root())
	})
	t.Run("benchmark CollectMetrics", func(t *testing.T) {
		_, s := freshStore(t)
		if _, err := benchmark.CollectMetrics(t.Context(), s, "never-born", "recipe", ""); !errors.Is(err, store.ErrRunNotFound) {
			t.Fatalf("CollectMetrics of a run the store never held = %v, want ErrRunNotFound", err)
		}
		storetest.RequireNoRunWriteLocks(t, s.Root())
	})
	t.Run("benchmark discovery ParseRun", func(t *testing.T) {
		_, s := freshStore(t)
		if _, err := discovery.ParseRun(t.Context(), s, "never-born"); !errors.Is(err, store.ErrRunNotFound) {
			t.Fatalf("discovery.ParseRun of a run the store never held = %v, want ErrRunNotFound", err)
		}
		storetest.RequireNoRunWriteLocks(t, s.Root())
	})
	t.Run("benchmark asymptote ParseRun", func(t *testing.T) {
		_, s := freshStore(t)
		if _, err := asymptote.ParseRun(t.Context(), s, "never-born", asymptote.ParseOptions{JudgeNodeID: "judge"}); !errors.Is(err, store.ErrRunNotFound) {
			t.Fatalf("asymptote.ParseRun of a run the store never held = %v, want ErrRunNotFound", err)
		}
		storetest.RequireNoRunWriteLocks(t, s.Root())
	})
	t.Run("alert OpsDispatcher Handle", func(t *testing.T) {
		_, s := freshStore(t)
		var got []alert.Alert
		d := &alert.OpsDispatcher{Runs: s, Sinks: []alert.Sink{alert.FuncSink(func(_ context.Context, a alert.Alert) { got = append(got, a) })}}
		ev := trigger.Event{Source: trigger.SourceRun, Kind: trigger.KindRunFailed, Subject: trigger.Subject{Type: "run", ID: "never-born"}}
		if err := d.Handle(t.Context(), ev); err != nil {
			t.Fatalf("Handle of the outcome of a run the store never held: %v", err)
		}
		if len(got) != 0 {
			t.Fatalf("the operator was told %+v about a run the store never held", got)
		}
		storetest.RequireNoRunWriteLocks(t, s.Root())
	})
	// The event carries no owner: the dispatcher reads the run to fill it.
	t.Run("usernotify Dispatcher Handle", func(t *testing.T) {
		_, s := freshStore(t)
		sink := &keptUserSink{}
		d := usernotify.NewDispatcher(s, nil, usernotify.NewMemSentStore(), "https://iterion.example", nil, sink)
		ev := trigger.Event{Source: trigger.SourceRun, Kind: trigger.KindRunFinished, Subject: trigger.Subject{Type: "run", ID: "never-born"}, Payload: map[string]any{"run_id": "never-born"}}
		if err := d.Handle(t.Context(), ev); err != nil {
			t.Fatalf("Handle of the outcome of a run the store never held: %v", err)
		}
		if len(sink.seen) != 0 {
			t.Fatalf("the sink was told %+v about a run the store never held", sink.seen)
		}
		storetest.RequireNoRunWriteLocks(t, s.Root())
	})
	t.Run("operatormcp local_run_get", func(t *testing.T) {
		dir, s := freshStore(t)
		server := &operatormcp.Server{StoreDir: dir, WorkDir: t.TempDir()}
		res, err := server.Call(t.Context(), "local_run_get", json.RawMessage(`{"run_id":"never-born"}`))
		if err != nil || !res.IsError {
			t.Fatalf("local_run_get of a run the store never held = %+v, %v, want a refusal", res, err)
		}
		storetest.RequireNoRunWriteLocks(t, s.Root())
	})
}

// TestInspectReadsAStoreItCannotWrite: `iterion inspect` answers about a run
// of a store this process cannot write to, at once. The bare read it replaced
// did; the door's default observation would wait 10 s on the lock file it
// cannot open.
func TestInspectReadsAStoreItCannotWrite(t *testing.T) {
	dir, s := freshStore(t)
	ctx := t.Context()
	if _, err := s.CreateRun(ctx, "run-ro", "wf", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateRunStatus(ctx, "run-ro", store.RunStatusFinished, ""); err != nil {
		t.Fatal(err)
	}
	storetest.MakeUnwritable(t, dir)

	p, out := clitest.NewTestPrinter(cli.OutputJSON)
	start := time.Now()
	if err := cli.RunInspect(cli.InspectOptions{RunID: "run-ro", StoreDir: dir}, p); err != nil {
		t.Fatalf("inspect of a run in a store this process cannot write to: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("inspect answered after %s: the record read waited on the run's write lock", elapsed)
	}
	var got struct {
		Run struct {
			ID string `json:"id"`
		} `json:"run"`
	}
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("decode the inspect output: %v\n%s", err, out.String())
	}
	if got.Run.ID != "run-ro" {
		t.Fatalf("inspect printed run %q, want run-ro: %s", got.Run.ID, out.String())
	}
}
