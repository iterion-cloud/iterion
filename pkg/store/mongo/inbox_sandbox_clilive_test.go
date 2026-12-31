//go:build clilive

package mongo

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/acptest"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/backend/tool"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/internal/mongotest"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/sandbox/kubernetes"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// The public engine runs one node's real runner in a real container that
// cannot reach the store: the operator's message reaches the model through
// the launcher alone, and is settled there.
//
// ITERION_SANDBOX_INBOX_RUNNER names a static iterion build,
// ITERION_SANDBOX_INBOX_OLD_RUNNER one that predates the relay, and
// ITERION_SANDBOX_INBOX_IMAGE a local image that has bash.
func TestSandboxInboxDocker(t *testing.T) {
	runner, image := os.Getenv("ITERION_SANDBOX_INBOX_RUNNER"), os.Getenv("ITERION_SANDBOX_INBOX_IMAGE")
	if runner == "" || image == "" {
		t.Skip("supply a static iterion build and a local image that has bash")
	}
	for _, bank := range []string{"filesystem", "mongo"} {
		t.Run(bank, func(t *testing.T) {
			for _, mode := range []string{"answer", "cancel", "old-runner"} {
				t.Run(mode, func(t *testing.T) {
					binary := runner
					if mode == "old-runner" {
						if binary = os.Getenv("ITERION_SANDBOX_INBOX_OLD_RUNNER"); binary == "" {
							t.Skip("supply a static iterion build that predates the relay")
						}
					}
					t.Setenv("ITERION_BIN", binary)
					s, probe := placedInboxBank(t, bank)
					testPlacedInbox(t, s, probe, image, mode)
				})
			}
		})
	}
}

// TestSandboxInboxKubernetes is the same witness through the Kubernetes
// driver's native exec, from a launcher pod: scripts/test-inbox-kind.sh owns
// the disposable cluster, the images that carry the runner, and the network
// policy between a run's pod and the store.
func TestSandboxInboxKubernetes(t *testing.T) {
	image := os.Getenv("ITERION_SANDBOX_INBOX_KIND_IMAGE")
	if image == "" {
		t.Skip("requires the disposable kind fixture")
	}
	if _, namespace, err := kubernetes.Detect(); err != nil || namespace != "inbox-witness" {
		t.Fatalf("requires a launcher pod in the inbox-witness namespace: %q %v", namespace, err)
	}
	for _, bank := range []string{"filesystem", "mongo"} {
		t.Run(bank, func(t *testing.T) {
			for _, mode := range []string{"answer", "cancel", "old-runner"} {
				t.Run(mode, func(t *testing.T) {
					placed := image
					if mode == "old-runner" {
						if placed = os.Getenv("ITERION_SANDBOX_INBOX_KIND_OLD_IMAGE"); placed == "" {
							t.Skip("supply a static iterion build that predates the relay")
						}
					}
					s, probe := placedInboxBank(t, bank)
					testPlacedInbox(t, s, probe, placed, mode)
				})
			}
		})
	}
}

// placedInboxBank opens a store, and returns the shell test that succeeds
// where that store can be reached.
func placedInboxBank(t *testing.T, bank string) (store.RunStore, string) {
	t.Helper()
	root := t.TempDir()
	files, err := store.New(root)
	if err != nil {
		t.Fatal(err)
	}
	if bank == "filesystem" {
		return files, "test -e " + root
	}
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("isolated Mongo fixture required")
	}
	at, err := url.Parse(uri)
	if err != nil || at.Port() == "" {
		t.Fatal("the Mongo fixture needs one explicit host and port")
	}
	s, err := New(t.Context(), Config{URI: uri, Database: "inbox_placed_" + bsonNonce(t), Blob: newInMemoryBlob(), LockProvider: serviceFixtureLocks{runs: files}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := mongotest.TeardownCtx()
		defer cancel()
		_ = s.db.Drop(ctx)
		_ = s.Close(ctx)
	})
	return s, fmt.Sprintf("timeout 5 bash -c ': </dev/tcp/%s/%s'", at.Hostname(), at.Port())
}

func testPlacedInbox(t *testing.T, s store.RunStore, probe, image, mode string) {
	const runID, witness = "inbox-placed", "operator-witness"
	t.Setenv("HOME", t.TempDir())
	workspace := t.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, "brief"), []byte("observed"), 0o600); err != nil {
		t.Fatal(err)
	}
	wf := inboxWorkflowFrom(t, fmt.Sprintf(`agent ask:
  backend: claw
  model: "acp/test-model"
  user: "Read the brief."
  tools: [bash]
  tool_max_steps: 6
  publish: verdict
workflow w:
  entry: ask
  worktree: none
  sandbox:
    image: %q
    user: "%d:%d"
    host_state: none
    network:
      mode: open
  budget:
    max_tokens: 100000
  ask -> done
`, image, os.Getuid(), os.Getgid()))
	ctx, cancel := context.WithTimeout(store.WithIdentity(t.Context(), "acp-tenant", "operator"), 3*time.Minute)
	defer cancel()
	node, stop := context.WithCancel(ctx)
	defer stop()

	var requests, sightings atomic.Int32
	var stoppedAt atomic.Int64
	client := acptest.Provider(t, func(req api.CreateMessageRequest) string {
		raw, err := json.Marshal(req.Messages)
		if err != nil {
			t.Error(err)
		}
		if n := strings.Count(string(raw), witness); n > 1 {
			t.Errorf("%d copies of the message in one request", n)
		} else if n == 1 {
			sightings.Add(1)
		}
		bash := func(command string) string {
			raw, err := json.Marshal(map[string]any{"calls": []any{map[string]any{"name": "bash", "arguments": map[string]string{"command": command}}}})
			if err != nil {
				t.Error(err)
			}
			return string(raw)
		}
		switch requests.Add(1) {
		case 1:
			return bash("if " + probe + " 2>/dev/null; then at=open; else at=closed; fi; echo \"$(cat brief) store-$at\"")
		case 2:
			if !strings.Contains(string(raw), "observed store-closed") {
				t.Errorf("the runner must see its workspace and no store: %s", raw)
			}
			// The message lands while the model composes its final text.
			if err := s.AppendQueuedMessage(ctx, runID, store.QueuedUserMessage{ID: "msg", RunID: runID, NodeID: "ask", Text: witness, QueuedAt: time.Now().UTC()}); err != nil {
				t.Error(err)
			}
			return `{"text":"provisional"}`
		case 3:
			if mode == "cancel" {
				return bash("sleep 120")
			}
			return `{"text":"settled"}`
		}
		t.Error("unexpected request")
		return `{"text":"unexpected"}`
	})
	client.RelayMaxCalls = 6
	var hooks model.EventHooks
	if mode == "cancel" {
		// The second command is the one that sleeps.
		var commands atomic.Int32
		hooks.OnToolStarted = func(string, model.LLMToolStartedInfo) {
			if commands.Add(1) == 2 {
				stoppedAt.Store(time.Now().UnixNano())
				stop()
			}
		}
	}

	reg := model.NewRegistry()
	reg.Register("acp", func(string) (api.APIClient, error) { return client, nil })
	tr := tool.NewRegistry()
	if err := tool.RegisterClawBuiltins(tr, workspace); err != nil {
		t.Fatal(err)
	}
	if err := tool.RegisterClawTodo(tr); err != nil {
		t.Fatal(err)
	}
	logger := iterlog.New(iterlog.LevelInfo, io.Discard)
	rp := model.RetryPolicy{MaxAttempts: 1, MaxAttemptsTransient: 1, BackoffBase: time.Millisecond}
	br := delegate.NewRegistry()
	br.Register(delegate.BackendClaw, model.NewClawBackend(reg, hooks, rp, model.WithInbox(&model.StoreInboxBinder{Store: s})))
	exec := model.NewClawExecutor(reg, wf, model.WithBackendRegistry(br), model.WithToolRegistry(tr),
		model.WithWorkDir(workspace), model.WithLogger(logger), model.WithRetryPolicy(rp))
	defer func() { _ = exec.Close() }()
	runErr := runtime.New(wf, s, exec, runtime.WithWorkDir(workspace), runtime.WithLogger(logger)).Run(node, runID, nil)

	after := context.WithoutCancel(ctx)
	run, err := s.LoadRun(after, runID)
	if err != nil {
		t.Fatal(err)
	}
	events, err := s.LoadEvents(after, runID)
	if err != nil {
		t.Fatal(err)
	}
	count := map[store.EventType]int{}
	for _, e := range events {
		count[e.Type]++
	}
	rows, err := s.ListQueuedMessages(after, runID)
	if err != nil || len(rows) != 1 {
		t.Fatalf("run error %v; rows %+v %v; events %v", runErr, rows, err, count)
	}
	wantStatus, wantRow, wantRequests, wantSeen, wantUnbound := store.RunStatusFinished, store.QueuedMessageStatusConsumed, int32(3), int32(1), 0
	switch mode {
	case "cancel":
		wantStatus = store.RunStatusCancelled
		if took := time.Since(time.Unix(0, stoppedAt.Load())); stoppedAt.Load() == 0 || took > 45*time.Second {
			t.Errorf("the run ended %s after its cancel", took)
		}
	case "old-runner":
		wantRow, wantRequests, wantSeen, wantUnbound = store.QueuedMessageStatusQueued, 2, 0, 1
	}
	if count[store.EventSandboxStarted] == 0 {
		t.Errorf("the node ran outside a container: %v", count)
	}
	carried := int(wantSeen)
	if run.Status != wantStatus || (runErr != nil) != (mode == "cancel") || rows[0].Status != wantRow || requests.Load() != wantRequests || sightings.Load() != wantSeen ||
		count[store.EventUserMessageDelivered] != carried || count[store.EventUserMessageConsumed] != carried || count[store.EventInboxUnbound] != wantUnbound {
		t.Fatalf("run %s (%v), row %s, %d requests, %d sightings, events %v", run.Status, runErr, rows[0].Status, requests.Load(), sightings.Load(), count)
	}
}
