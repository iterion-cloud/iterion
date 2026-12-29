package mongo

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/internal/mongotest"
	"github.com/iterion-cloud/iterion/pkg/sandbox"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// The runner drains one page, settles the message when it got one, and
// reports what it read. With a "stopped" file it settles only once the
// launcher stopped its generation, as a node cancelled after its carrying call
// does. It takes its mode and its result as files: an empty argument and the
// ones after it do not reach the sh of a Windows host as they were given.
const relayRunner = `printf '%s\n' '{"type":"runner_capabilities","data":["inbox_relay_v1"]}'
IFS= read -r task
case "$task" in *inbox_relay_v1*) ;; *) echo "the launcher offers no inbox" >&2; exit 9;; esac
printf '%s\n' '{"type":"inbox_drain","id":"inbox-drain-1","data":{}}'
IFS= read -r page || exit 8
printf '%s\n' "$page" > "$1/page.tmp"; mv "$1/page.tmp" "$1/page"
if [ -e "$1/stopped" ]; then
  IFS= read -r stop
  case "$stop" in *cancel_generation*) ;; *) exit 7;; esac
fi
case "$page" in *'"final":true'*)
  printf '%s\n' '{"type":"inbox_ack","id":"inbox-ack-2","data":{"ids":["shared"]}}'
  IFS= read -r ack || exit 6
  printf '%s\n' "$ack" > "$1/ack";;
esac
cat "$1/result"
`

type relaySandbox struct{ dir string }

func (relaySandbox) Driver() string { return "relay-runner-double" }
func (s relaySandbox) Command(ctx context.Context, argv []string, _ sandbox.ExecOpts) *exec.Cmd {
	if n := len(argv); n < 2 || argv[n-2] != "iterion" || argv[n-1] != "__claw-runner" {
		return &exec.Cmd{Err: errors.New("only the runner starts in this double")}
	}
	return exec.CommandContext(ctx, "sh", "-c", relayRunner, "sh", s.dir) // #nosec G204 -- a constant script
}
func (relaySandbox) Exec(context.Context, []string, sandbox.ExecOpts) (sandbox.ExecResult, error) {
	return sandbox.ExecResult{}, nil
}
func (relaySandbox) Cleanup(context.Context) error { return nil }

// relayBank is one run read through a store handle per launcher.
type relayBank struct {
	t      *testing.T
	ctx    context.Context
	stores [2]store.RunStore

	mu     sync.Mutex
	events map[store.EventType]int // published, by either launcher
}

const relayRun = "relay-owner"

func newRelayBank(t *testing.T, ctx context.Context, a, b store.RunStore) *relayBank {
	t.Helper()
	r, err := store.CreateRunWithValueFormat(ctx, a, store.RunCreateSpec{ID: relayRun, WorkflowName: "wf", Format: store.LegacyValueFormat, Status: store.RunStatusRunning})
	if err != nil {
		t.Fatal(err)
	}
	if ctx, err = store.BindRunValueFormat(ctx, r); err != nil {
		t.Fatal(err)
	}
	if err := a.AppendQueuedMessage(ctx, relayRun, store.QueuedUserMessage{ID: "shared", Text: "operator-witness", QueuedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	return &relayBank{t: t, ctx: ctx, stores: [2]store.RunStore{a, b}, events: map[store.EventType]int{}}
}

// acquire makes launcher i the run's owner.
func (b *relayBank) acquire(i int) context.Context {
	b.t.Helper()
	ctx := context.WithoutCancel(b.ctx)
	_, cur, err := store.ObserveRun(ctx, b.stores[i], relayRun)
	if err != nil {
		b.t.Error(err)
		return ctx
	}
	grant, ok, err := store.AsObservedExecutionStore(b.stores[i]).AcquireRunExecutionIf(ctx, relayRun,
		store.RunExecutionExpectation{Version: cur.CASVersion, Epoch: cur.ExecutionEpoch, Status: cur.Status, QueuedAt: cur.QueuedAt}, store.ExecutionStart)
	if err != nil || !ok {
		b.t.Errorf("acquire: %v %v", ok, err)
	}
	return store.WithInboxOwner(b.ctx, grant)
}

// crossing is one node's sandboxed execution, and what its runner read.
type crossing struct {
	page, ack string
	err       error
}

func (b *relayBank) cross(ctx context.Context, s store.RunStore, node, mode string) crossing {
	b.t.Helper()
	dir := b.t.TempDir()
	res := delegate.IOResult{Output: map[string]any{"text": "ok"}}
	if mode == "stopped" {
		res = delegate.IOResult{Error: "context canceled"}
	}
	env, err := delegate.NewResultEnvelope(res)
	if err != nil {
		b.t.Error(err)
	}
	line, err := json.Marshal(env)
	if err != nil {
		b.t.Error(err)
	}
	files := map[string][]byte{"result": append(line, '\n')}
	if mode == "stopped" {
		files["stopped"] = nil
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			b.t.Error(err)
		}
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	if mode == "stopped" {
		go func() {
			for ctx.Err() == nil {
				if _, err := os.Stat(filepath.Join(dir, "page")); err == nil {
					cancel(errRelayNodeStopped)
				}
				time.Sleep(5 * time.Millisecond)
			}
		}()
	}
	binder := &model.StoreInboxBinder{Store: s, Publish: func(e store.Event) {
		b.mu.Lock()
		defer b.mu.Unlock()
		b.events[e.Type]++
	}}
	backend := model.NewClawBackend(model.NewRegistry(), model.EventHooks{}, model.RetryPolicy{}, model.WithInbox(binder))
	_, err = backend.Execute(model.WithInboxIdentity(ctx, relayRun, node), delegate.Task{
		NodeID: node, Model: "openai/gpt-5", UserPrompt: "Decide.", WorkDir: b.t.TempDir(), Sandbox: relaySandbox{dir},
	})
	read := func(name string) string {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			b.t.Error(err)
		}
		return string(data)
	}
	return crossing{read("page"), read("ack"), err}
}

var errRelayNodeStopped = errors.New("the operator stopped the node")

// settled counts the transitions three ways: the publications, the row and the
// history, both read through each launcher's handle.
func (b *relayBank) settled(status store.QueuedMessageStatus, delivered, consumed int) {
	b.t.Helper()
	for i, s := range b.stores {
		rows, err := s.ListQueuedMessages(b.ctx, relayRun)
		if err != nil || len(rows) != 1 || rows[0].Status != status {
			b.t.Errorf("store %d: rows %+v %v, want one %s", i, rows, err, status)
		}
		events, err := s.LoadEvents(b.ctx, relayRun)
		if err != nil {
			b.t.Error(err)
		}
		got := map[store.EventType]int{}
		for _, e := range events {
			got[e.Type]++
		}
		if got[store.EventUserMessageDelivered] != delivered || got[store.EventUserMessageConsumed] != consumed {
			b.t.Errorf("store %d: history %v, want %d delivered and %d consumed", i, got, delivered, consumed)
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.events[store.EventUserMessageDelivered] != delivered || b.events[store.EventUserMessageConsumed] != consumed || b.events[store.EventInboxUnbound] != 0 {
		b.t.Errorf("published %v, want %d delivered and %d consumed", b.events, delivered, consumed)
	}
}

// hookedInbox runs before ahead of each transition to status, and load after
// each read of the pending rows.
type hookedInbox struct {
	store.RunStore
	status store.QueuedMessageStatus
	before func()
	load   func()
}

func (s hookedInbox) Unwrap() store.RunStore { return s.RunStore }

func (s hookedInbox) UpdateQueuedMessageStatus(ctx context.Context, runID, id string, status store.QueuedMessageStatus, from ...store.QueuedMessageStatus) error {
	if s.before != nil && status == s.status {
		s.before()
	}
	return s.RunStore.UpdateQueuedMessageStatus(ctx, runID, id, status, from...)
}

func (s hookedInbox) LoadPendingQueuedMessages(ctx context.Context, runID string) ([]store.QueuedUserMessage, error) {
	rows, err := s.RunStore.LoadPendingQueuedMessages(ctx, runID)
	if s.load != nil {
		s.load()
	}
	return rows, err
}

func onEachInboxBank(t *testing.T, test func(*testing.T, *relayBank)) {
	ctx := store.WithIdentity(t.Context(), "acp-tenant", "operator")
	t.Run("filesystem", func(t *testing.T) {
		root := t.TempDir()
		var s [2]store.RunStore
		for i := range s {
			var err error
			if s[i], err = store.New(root); err != nil {
				t.Fatal(err)
			}
		}
		test(t, newRelayBank(t, ctx, s[0], s[1]))
	})
	t.Run("mongo", func(t *testing.T) {
		uri := os.Getenv("ITERION_TEST_MONGO_URI")
		if uri == "" {
			t.Skip("isolated Mongo fixture required")
		}
		locks, err := store.New(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		cfg := Config{URI: uri, Database: "inbox_relay_" + bsonNonce(t), Blob: newInMemoryBlob(), LockProvider: serviceFixtureLocks{runs: locks}}
		var s [2]*Store
		for i := range s {
			if s[i], err = New(t.Context(), cfg); err != nil {
				t.Fatal(err)
			}
		}
		t.Cleanup(func() {
			ctx, cancel := mongotest.TeardownCtx()
			defer cancel()
			_ = s[0].db.Drop(ctx)
			_ = s[1].Close(ctx)
			_ = s[0].Close(ctx)
		})
		test(t, newRelayBank(t, ctx, s[0], s[1]))
	})
}

// Two sandboxed nodes of one run read the same untargeted message before
// either marks it: one runner receives it, the other an empty inbox.
func TestSandboxInboxCompetingReaders(t *testing.T) {
	onEachInboxBank(t, func(t *testing.T, b *relayBank) {
		owner := b.acquire(0)
		var reads, done sync.WaitGroup
		reads.Add(2)
		both := make(chan struct{})
		go func() { reads.Wait(); close(both) }()
		var got [2]crossing
		for i, node := range []string{"a", "b"} {
			var once sync.Once
			s := hookedInbox{RunStore: b.stores[i], load: func() {
				once.Do(reads.Done)
				select {
				case <-both:
				case <-time.After(8 * time.Second):
					t.Error("the other node never read the inbox")
				}
			}}
			done.Go(func() { got[i] = b.cross(owner, s, node, "") })
		}
		done.Wait()
		sightings := 0
		for _, c := range got {
			if c.err != nil || !strings.Contains(c.page, `"complete":true`) {
				t.Errorf("crossing: page %q err %v", c.page, c.err)
			}
			sightings += strings.Count(c.page, "operator-witness")
		}
		if sightings != 1 {
			t.Errorf("%d runners read the message, want one", sightings)
		}
		b.settled(store.QueuedMessageStatusConsumed, 1, 1)
	})
}

// Another launcher takes the run over just before each write of the first
// one's inbox. The late write changes nothing and answers nothing, and what
// was still queued goes to the successor.
func TestSandboxInboxTakeover(t *testing.T) {
	for _, tc := range []struct {
		name, mode string
		at         store.QueuedMessageStatus
	}{
		{"during the drain", "", store.QueuedMessageStatusDelivered},
		{"during the acknowledgement", "", store.QueuedMessageStatusConsumed},
		{"during the detached settlement", "stopped", store.QueuedMessageStatusConsumed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			onEachInboxBank(t, func(t *testing.T, b *relayBank) {
				var successor context.Context
				taken := 0
				first := b.cross(b.acquire(0), hookedInbox{RunStore: b.stores[0], status: tc.at, before: func() {
					if taken++; taken == 1 {
						successor = b.acquire(1)
					}
				}}, "a", tc.mode)
				if taken != 1 || !errors.Is(first.err, store.ErrRunConflict) || first.ack != "" {
					t.Fatalf("the replaced launcher: %d writes, ack %q, err %v", taken, first.ack, first.err)
				}
				if tc.mode == "stopped" && !errors.Is(first.err, errRelayNodeStopped) {
					t.Errorf("the stop's cause is lost: %v", first.err)
				}
				next := b.cross(successor, b.stores[1], "a", "")
				if next.err != nil {
					t.Fatal(next.err)
				}
				if tc.at == store.QueuedMessageStatusDelivered {
					if first.page != "" || strings.Count(next.page, "operator-witness") != 1 {
						t.Errorf("pages %q then %q, want the message with the successor only", first.page, next.page)
					}
					b.settled(store.QueuedMessageStatusConsumed, 1, 1)
					return
				}
				// The first runner read it: it is not served twice, and stays
				// visibly unsettled.
				if strings.Count(first.page, "operator-witness") != 1 || strings.Contains(next.page, "operator-witness") {
					t.Errorf("pages %q then %q, want the message once", first.page, next.page)
				}
				b.settled(store.QueuedMessageStatusDelivered, 1, 0)
			})
		})
	}
}
