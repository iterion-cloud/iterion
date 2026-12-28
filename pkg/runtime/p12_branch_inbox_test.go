package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/acptest"
	"github.com/iterion-cloud/iterion/internal/enginefixture"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/backend/tool"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/store"
)

const p12BranchAllBot = `router fan:
  mode: fan_out_all
agent a:
  backend: claw
  model: "acp/test-model"
  user: "BRANCH-A"
  tool_max_steps: 3
agent b:
  backend: claw
  model: "acp/test-model"
  user: "BRANCH-B"
  tool_max_steps: 3
agent collect:
  backend: claw
  model: "acp/test-model"
  user: "COLLECT"
  await: wait_all
workflow w:
  entry: fan
  worktree: none
  sandbox: none
  budget:
    max_parallel_branches: 2
    max_tokens: 100000
  fan -> a
  fan -> b
  a -> collect
  b -> collect
  collect -> done
`

func p12BranchEngine(t *testing.T, s store.RunStore, src string, answer func(api.CreateMessageRequest) string) *Engine {
	return p12BranchEngineWithBackend(t, s, src, answer, nil)
}

func p12BranchEngineWithBackend(t *testing.T, s store.RunStore, src string, answer func(api.CreateMessageRequest) string, wrap func(delegate.Backend) delegate.Backend) *Engine {
	t.Helper()
	wf := enginefixture.CompileBotText(t, src)
	ws := t.TempDir()
	client := acptest.Provider(t, answer)
	reg := model.NewRegistry()
	reg.Register("acp", func(string) (api.APIClient, error) { return client, nil })
	backends := delegate.NewRegistry()
	var backend delegate.Backend = model.NewClawBackend(reg, model.EventHooks{}, model.RetryPolicy{MaxAttempts: 1}, model.WithInbox(&model.StoreInboxBinder{Store: s}))
	if wrap != nil {
		backend = wrap(backend)
	}
	backends.Register(delegate.BackendClaw, backend)
	tools := tool.NewRegistry()
	if err := tools.RegisterBuiltin("probe_step", "probe step", json.RawMessage(`{"type":"object"}`), func(context.Context, json.RawMessage) (string, error) { return "step complete", nil }); err != nil {
		t.Fatal(err)
	}
	if err := tool.RegisterClawTodo(tools); err != nil {
		t.Fatal(err)
	}
	exec := model.NewClawExecutor(reg, wf, model.WithBackendRegistry(backends), model.WithToolRegistry(tools), model.WithWorkDir(ws), model.WithLogger(iterlog.Nop()))
	t.Cleanup(func() { _ = exec.Close() })
	return New(wf, s, exec, WithWorkDir(ws), WithSandboxOverride("none"), WithLogger(iterlog.Nop()))
}

func p12RequestNode(req api.CreateMessageRequest) (string, string) {
	raw, err := json.Marshal(req.Messages)
	if err != nil {
		panic(err)
	}
	text := string(raw)
	for _, n := range []string{"a", "b", "handle", "collect"} {
		if strings.Contains(text, "BRANCH-"+strings.ToUpper(n)) || (n == "collect" && strings.Contains(text, "COLLECT")) || (n == "handle" && strings.Contains(text, "HANDLE")) {
			return n, text
		}
	}
	return "", text
}

func p12RowsAndEvents(t *testing.T, s store.RunStore, runID, msgID string) {
	t.Helper()
	rows, err := s.ListQueuedMessages(t.Context(), runID)
	if err != nil || len(rows) != 1 || rows[0].ID != msgID || rows[0].Status != store.QueuedMessageStatusConsumed {
		t.Fatalf("queued rows = %+v, err=%v; want one consumed %s", rows, err, msgID)
	}
	events, err := s.LoadEvents(t.Context(), runID)
	if err != nil {
		t.Fatal(err)
	}
	consumed := 0
	for _, event := range events {
		if event.Type == store.EventUserMessageConsumed && event.Data["id"] == msgID {
			consumed++
		}
	}
	if consumed != 1 {
		t.Fatalf("user_message_consumed events = %d, want 1", consumed)
	}
}

type p12OwnedInbox struct {
	store.RunStore
	t *testing.T
}

func (s *p12OwnedInbox) Unwrap() store.RunStore { return s.RunStore }

func (s *p12OwnedInbox) UpdateQueuedMessageStatus(ctx context.Context, id, mid string, status store.QueuedMessageStatus, from ...store.QueuedMessageStatus) error {
	if grant, ok := store.InboxOwner(ctx); !ok || grant.RunID != id || grant.Epoch == "" {
		s.t.Errorf("%s: missing execution grant for %s", status, id)
	}
	return s.RunStore.UpdateQueuedMessageStatus(ctx, id, mid, status, from...)
}

func TestP12BranchTargetedInboxDuringTurn(t *testing.T) {
	t.Parallel()
	const runID, msg = "p12-branch-targeted", "P12-TARGET-A"
	s, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	requests := map[string][]string{}
	messageReady := make(chan struct{})
	bFinished := make(chan struct{})
	answer := func(req api.CreateMessageRequest) string {
		node, raw := p12RequestNode(req)
		mu.Lock()
		requests[node] = append(requests[node], raw)
		call := len(requests[node])
		mu.Unlock()
		if node == "a" && call == 1 {
			if err := s.AppendQueuedMessage(t.Context(), runID, store.QueuedUserMessage{ID: "m1", Text: msg, NodeID: "a", QueuedAt: time.Now().UTC()}); err != nil {
				t.Error(err)
			}
			close(messageReady)
			select {
			case <-bFinished:
			case <-time.After(5 * time.Second):
				t.Error("sibling did not finish its drain")
			}
		}
		if node == "b" && call == 1 {
			select {
			case <-messageReady:
			case <-time.After(5 * time.Second):
				t.Error("targeted message was not queued")
			}
		}
		return `{"text":"done"}`
	}
	engine := p12BranchEngine(t, &p12OwnedInbox{RunStore: s, t: t}, p12BranchAllBot, answer)
	engine.onNodeFinished = func(_ context.Context, _, node string, _ map[string]any) {
		if node == "b" {
			close(bFinished)
		}
	}
	if err := engine.Run(t.Context(), runID, nil); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(requests["b"]) != 1 || strings.Contains(strings.Join(requests["b"], ""), msg) {
		t.Fatalf("sibling b requests = %v; want one without targeted message", requests["b"])
	}
	if len(requests["a"]) != 2 || !strings.Contains(requests["a"][1], msg) {
		t.Fatalf("branch a requests = %v; want message during its second call", requests["a"])
	}
	p12RowsAndEvents(t, s, runID, "m1")
}

type p12BarrierStore struct {
	store.RunStore
	arrived atomic.Int32
	both    chan struct{}
}

func (s *p12BarrierStore) Unwrap() store.RunStore { return s.RunStore }

func (s *p12BarrierStore) LoadPendingQueuedMessages(ctx context.Context, id string) ([]store.QueuedUserMessage, error) {
	rows, err := s.RunStore.LoadPendingQueuedMessages(ctx, id)
	if err != nil || len(rows) == 0 {
		return rows, err
	}
	if s.arrived.Add(1) == 2 {
		close(s.both)
	}
	select {
	case <-s.both:
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(3 * time.Second):
		return nil, errors.New("both branch drainers did not load the row")
	}
	return rows, nil
}

func TestP12ConcurrentRunScopedMessageHasOneDrainer(t *testing.T) {
	t.Parallel()
	const runID, msg = "p12-branch-run-scoped", "P12-RUN-SCOPED"
	base, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := &p12BarrierStore{RunStore: base, both: make(chan struct{})}
	var queued sync.Once
	var mu sync.Mutex
	requests := map[string][]string{}
	answer := func(req api.CreateMessageRequest) string {
		node, raw := p12RequestNode(req)
		mu.Lock()
		requests[node] = append(requests[node], raw)
		mu.Unlock()
		if node == "a" || node == "b" {
			queued.Do(func() {
				if err := s.AppendQueuedMessage(t.Context(), runID, store.QueuedUserMessage{ID: "m1", Text: msg, QueuedAt: time.Now().UTC()}); err != nil {
					t.Error(err)
				}
			})
		}
		return `{"text":"done"}`
	}
	if err := p12BranchEngine(t, s, p12BranchAllBot, answer).Run(t.Context(), runID, nil); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if s.arrived.Load() < 2 {
		t.Fatalf("barrier loaded row %d times, want both branch drainers", s.arrived.Load())
	}
	carriers := 0
	for _, node := range []string{"a", "b"} {
		if len(requests[node]) == 2 && strings.Contains(requests[node][1], msg) {
			carriers++
		} else if len(requests[node]) != 1 || strings.Contains(strings.Join(requests[node], ""), msg) {
			t.Fatalf("branch %s requests = %v; want one call or a single carrying second call", node, requests[node])
		}
	}
	if carriers != 1 {
		t.Fatalf("message reached %d nodes, want exactly one; requests=%v", carriers, requests)
	}
	p12RowsAndEvents(t, s, runID, "m1")
}

func TestP12BranchContextInheritsRunDataBinding(t *testing.T) {
	t.Parallel()
	binding, err := store.CaptureRunDataBinding(store.RunDataHeader{RunID: "branch-bound", Format: store.LegacyValueFormat, BirthID: "birth"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, err := store.WithRunDataBinding(t.Context(), binding)
	if err != nil {
		t.Fatal(err)
	}
	branch, cancel := (&parallelExecutionState{}).branchContext(ctx)
	defer cancel()
	got, ok := store.RunDataBindingFrom(branch)
	if !ok || got != binding {
		t.Fatalf("branch binding = %v, present=%t, want inherited binding", got, ok)
	}
	if runID := model.RunIDFromContext(branch); runID != "" {
		t.Fatalf("branch session run ID = %q, want empty", runID)
	}
}

const p12BranchEachBot = `vars:
  items: json = "[1,2]"
router dispatch:
  mode: fan_out_each
  over: "{{vars.items}}"
  as: item
agent handle:
  backend: claw
  model: "acp/test-model"
  user: "HANDLE-{{outputs.dispatch.item}}"
  tool_max_steps: 3
agent collect:
  backend: claw
  model: "acp/test-model"
  user: "COLLECT"
  await: wait_all
workflow w:
  entry: dispatch
  worktree: none
  sandbox: none
  budget:
    max_parallel_branches: 2
    max_tokens: 100000
  dispatch -> handle
  handle -> collect
  collect -> done
`

func TestP12FanOutEachTargetedInboxHasOneDrainer(t *testing.T) {
	t.Parallel()
	const runID, msg = "p12-each-targeted", "P12-EACH-TARGET"
	base, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := &p12BarrierStore{RunStore: base, both: make(chan struct{})}
	var queued sync.Once
	var mu sync.Mutex
	var handleRequests []string
	answer := func(req api.CreateMessageRequest) string {
		node, raw := p12RequestNode(req)
		if node == "handle" {
			mu.Lock()
			handleRequests = append(handleRequests, raw)
			mu.Unlock()
			queued.Do(func() {
				if err := s.AppendQueuedMessage(t.Context(), runID, store.QueuedUserMessage{ID: "m1", Text: msg, NodeID: "handle", QueuedAt: time.Now().UTC()}); err != nil {
					t.Error(err)
				}
			})
		}
		return `{"text":"done"}`
	}
	if err := p12BranchEngine(t, s, p12BranchEachBot, answer).Run(t.Context(), runID, nil); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(handleRequests) < 2 || !strings.Contains(strings.Join(handleRequests, ""), "HANDLE-1") || !strings.Contains(strings.Join(handleRequests, ""), "HANDLE-2") {
		t.Fatalf("repeated instances did not expose both item prompts: %v", handleRequests)
	}
	if s.arrived.Load() < 2 {
		t.Fatalf("only %d repeated-node drainers loaded the row", s.arrived.Load())
	}
	carried := 0
	for _, raw := range handleRequests {
		if strings.Contains(raw, msg) {
			carried++
		}
	}
	if carried != 1 {
		t.Fatalf("targeted text appeared in %d handle requests, want one: %v", carried, handleRequests)
	}
	p12RowsAndEvents(t, s, runID, "m1")
}

type p12UnreadableStore struct {
	store.RunStore
	unreadable atomic.Bool
}

func (s *p12UnreadableStore) Unwrap() store.RunStore { return s.RunStore }

func (s *p12UnreadableStore) LoadPendingQueuedMessages(ctx context.Context, id string) ([]store.QueuedUserMessage, error) {
	if _, node, ok := model.InboxIdentityFrom(ctx); s.unreadable.Load() && ok && node == "a" {
		return nil, store.ErrQueuedMessagesUnreadable
	}
	return s.RunStore.LoadPendingQueuedMessages(ctx, id)
}

func TestP12BranchFinalDrainRefusesUnreadableStore(t *testing.T) {
	t.Parallel()
	const runID = "p12-branch-unreadable"
	base, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := &p12UnreadableStore{RunStore: base}
	var calls atomic.Int32
	answer := func(req api.CreateMessageRequest) string {
		node, _ := p12RequestNode(req)
		if node == "a" {
			calls.Add(1)
			s.unreadable.Store(true)
		}
		return `{"text":"provisional"}`
	}
	err = p12BranchEngine(t, s, p12BranchAllBot, answer).Run(t.Context(), runID, nil)
	if !IsAmbiguousEffect(err) {
		t.Fatalf("run error = %v, want AMBIGUOUS_EFFECT", err)
	}
	r, err := base.LoadRun(t.Context(), runID)
	if err != nil {
		t.Fatal(err)
	}
	if r.Status != store.RunStatusFailedResumable || r.FailureCode != "AMBIGUOUS_EFFECT" || calls.Load() != 1 {
		t.Fatalf("run status=%s code=%s a calls=%d, want failed_resumable AMBIGUOUS_EFFECT and one provisional call", r.Status, r.FailureCode, calls.Load())
	}
	events, err := base.LoadEvents(t.Context(), runID)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event.Type == store.EventNodeFinished && event.NodeID == "a" {
			if _, ok := event.Data["output"]; ok {
				t.Fatalf("branch provisional output was published: %+v", event.Data)
			}
			if _, ok := event.Data["error"]; !ok {
				t.Fatalf("failed branch event has no error: %+v", event.Data)
			}
		}
	}
}

type p12FailFirstHandleBackend struct {
	inner       delegate.Backend
	failed      atomic.Bool
	mu          sync.Mutex
	identities  []string
	firstFailed chan struct{}
}

func (b *p12FailFirstHandleBackend) Execute(ctx context.Context, task delegate.Task) (delegate.Result, error) {
	b.mu.Lock()
	b.identities = append(b.identities, task.UserPrompt+"/"+model.RunIDFromContext(ctx))
	b.mu.Unlock()
	if strings.Contains(task.UserPrompt, "HANDLE-2") {
		select {
		case <-b.firstFailed:
		case <-time.After(5 * time.Second):
			return delegate.Result{}, errors.New("first instance did not finish before sibling")
		}
	}
	result, err := b.inner.Execute(ctx, task)
	if err == nil && strings.Contains(task.UserPrompt, "HANDLE-1") && b.failed.CompareAndSwap(false, true) {
		close(b.firstFailed)
		return result, errors.New("first item fails after claw captures its transcript")
	}
	return result, err
}

func TestP12FanOutEachFailedSessionDoesNotReachSibling(t *testing.T) {
	t.Parallel()
	const runID, msg = "p12-each-session", "P12-EACH-FIRST-ONLY"
	s, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var requests []string
	var queued sync.Once
	answer := func(req api.CreateMessageRequest) string {
		_, raw := p12RequestNode(req)
		if strings.Contains(raw, "HANDLE-") {
			mu.Lock()
			requests = append(requests, raw)
			mu.Unlock()
			if strings.Contains(raw, "HANDLE-1") {
				queued.Do(func() {
					if err := s.AppendQueuedMessage(t.Context(), runID, store.QueuedUserMessage{ID: "m1", Text: msg, NodeID: "handle", QueuedAt: time.Now().UTC()}); err != nil {
						t.Error(err)
					}
				})
			}
		}
		return `{"text":"done"}`
	}
	var failing *p12FailFirstHandleBackend
	wrap := func(inner delegate.Backend) delegate.Backend {
		failing = &p12FailFirstHandleBackend{inner: inner, firstFailed: make(chan struct{})}
		return failing
	}
	src := strings.Replace(p12BranchEachBot, "await: wait_all", "await: best_effort", 1)
	runErr := p12BranchEngineWithBackend(t, s, src, answer, wrap).Run(t.Context(), runID, nil)
	if !IsAmbiguousEffect(runErr) {
		t.Fatalf("failed first invocation run outcome = %v, want AMBIGUOUS_EFFECT", runErr)
	}
	mu.Lock()
	defer mu.Unlock()
	if !failing.failed.Load() {
		t.Fatal("first instance did not fail after retaining its transcript")
	}
	var second string
	for _, raw := range requests {
		if strings.Contains(raw, "HANDLE-2") {
			second = raw
			break
		}
	}
	if second == "" {
		t.Fatalf("second instance did not run after first failure: %v", requests)
	}
	if strings.Contains(second, "HANDLE-1") || strings.Contains(second, msg) {
		t.Fatalf("failed instance transcript reached sibling request: %s", second)
	}
	failing.mu.Lock()
	for _, identity := range failing.identities {
		if strings.HasPrefix(identity, "HANDLE-") && strings.HasSuffix(identity, "/"+runID) {
			failing.mu.Unlock()
			t.Fatalf("branch enabled run-keyed session identity: %s", identity)
		}
	}
	failing.mu.Unlock()
	p12RowsAndEvents(t, s, runID, "m1")
}

type p12CountingInboxStore struct {
	store.RunStore
	loads atomic.Int32
}

func (s *p12CountingInboxStore) Unwrap() store.RunStore { return s.RunStore }
func (s *p12CountingInboxStore) LoadPendingQueuedMessages(ctx context.Context, id string) ([]store.QueuedUserMessage, error) {
	s.loads.Add(1)
	return s.RunStore.LoadPendingQueuedMessages(ctx, id)
}

func TestP12BranchDoesNotDrainAfterLastModelCall(t *testing.T) {
	t.Parallel()
	const runID = "p12-branch-last-call"
	base, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := &p12CountingInboxStore{RunStore: base}
	bFinished := make(chan struct{})
	var aCalls atomic.Int32
	var beforeLast, afterLast atomic.Int32
	answer := func(req api.CreateMessageRequest) string {
		node, raw := p12RequestNode(req)
		if node != "a" {
			return `{"text":"done"}`
		}
		switch aCalls.Add(1) {
		case 1:
			select {
			case <-bFinished:
			case <-time.After(5 * time.Second):
				t.Error("sibling did not finish before a's drain")
			}
			if err := s.AppendQueuedMessage(t.Context(), runID, store.QueuedUserMessage{ID: "first", Text: "FIRST-BRANCH-MESSAGE", NodeID: "a", QueuedAt: time.Now().UTC()}); err != nil {
				t.Error(err)
			}
			return `{"calls":[{"name":"probe_step","arguments":{}}]}`
		case 2:
			if !strings.Contains(raw, "FIRST-BRANCH-MESSAGE") {
				t.Error("second call did not carry first message")
			}
			beforeLast.Store(s.loads.Load())
			if err := s.AppendQueuedMessage(t.Context(), runID, store.QueuedUserMessage{ID: "late", Text: "LATE-BRANCH-MESSAGE", NodeID: "a", QueuedAt: time.Now().UTC()}); err != nil {
				t.Error(err)
			}
		}
		return `{"text":"done"}`
	}
	src := strings.Replace(p12BranchAllBot, "  tool_max_steps: 3", "  tools: [probe_step]\n  tool_max_steps: 2", 1)
	engine := p12BranchEngine(t, s, src, answer)
	engine.onNodeFinished = func(_ context.Context, _, node string, _ map[string]any) {
		if node == "b" {
			close(bFinished)
		}
		if node == "a" {
			afterLast.Store(s.loads.Load())
		}
	}
	if err := engine.Run(t.Context(), runID, nil); err != nil {
		t.Fatal(err)
	}
	if aCalls.Load() != 2 || beforeLast.Load() != afterLast.Load() {
		t.Fatalf("a calls=%d, inbox loads before/after last call=%d/%d; want 2 and no last-call drain", aCalls.Load(), beforeLast.Load(), afterLast.Load())
	}
	rows, err := base.ListQueuedMessages(t.Context(), runID)
	if err != nil || len(rows) != 2 || rows[0].Status != store.QueuedMessageStatusConsumed || rows[1].Status != store.QueuedMessageStatusQueued {
		t.Fatalf("message statuses = %+v, err=%v; want consumed then queued", rows, err)
	}
}
