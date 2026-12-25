package mongo

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/acptest"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/backend/tool"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/dsl/parser/parsertest"
	"github.com/iterion-cloud/iterion/pkg/errtrack"
	"github.com/iterion-cloud/iterion/pkg/internal/mongotest"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// P12/Q10: an operator answer queued for the node while the runner's link to
// the run store fails at the end-of-turn drain is either delivered before the
// node's result or left queued under a failed run that names it — never
// orphaned behind a published result. The filesystem legs inject the fault at the
// store seam (each failing call in turn); the Mongo legs cut a TCP proxy in
// front of the replica set, so the driver meets a real partition.
func TestACPInboxDeliveryUnderStoreFaults(t *testing.T) {
	ctx := store.WithIdentity(t.Context(), "acp-tenant", "operator")
	fsBench := func(t *testing.T, fault inboxSeamFault) inboxBench {
		root := t.TempDir()
		open := func() store.RunStore {
			s, err := store.New(root)
			if err != nil {
				t.Fatal(err)
			}
			return s
		}
		seam := &inboxSeam{RunStore: open(), fault: fault}
		return inboxBench{engine: open(), inbox: seam, operator: open(), cut: seam.arm, heal: seam.heal, failures: seam.tripped.Load}
	}
	for _, tc := range []struct {
		name     string
		fault    inboxSeamFault
		outlasts bool
	}{
		{"filesystem/load-fails-once", seamLoadFailsOnce, false},
		{"filesystem/delivery-write-lost-once", seamDeliveryLostOnce, false},
		{"filesystem/delivery-write-landed-then-failed", seamDeliveryLandedOnce, false},
		{"filesystem/load-fails-past-the-window", seamLoadFailsUntilHealed, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testInboxUnderFault(t, ctx, fsBench(t, tc.fault), tc.outlasts)
		})
	}
	t.Run("mongo/partition-cuts-the-delivery-write", func(t *testing.T) {
		testInboxUnderFault(t, ctx, mongoPartitionBench(t, true), false)
	})
	t.Run("mongo/partition-outlasts-the-window", func(t *testing.T) {
		testInboxUnderFault(t, ctx, mongoPartitionBench(t, false), true)
	})
}

// inboxBench is one witness's wiring: the engine runs on its own handle, the
// claw inbox binder reads through the handle the fault cuts, and the
// operator queues through a third. cut starts the fault; heal ends it.
type inboxBench struct {
	engine, inbox, operator store.RunStore
	cut, heal               func()
	// failures counts the store errors the fault handed to the drain.
	failures func() int32
}

const inboxAnswer = "answer-from-operator"

func testInboxUnderFault(t *testing.T, ctx context.Context, b inboxBench, outlasts bool) {
	const runID = "acp-inbox"
	if outlasts {
		t.Setenv(model.InboxFinalDrainWindowEnv, "1s")
	}
	workspace := t.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, "brief"), []byte("observed"), 0o600); err != nil {
		t.Fatal(err)
	}
	var queued atomic.Bool
	var requests atomic.Int32
	var final atomic.Value // transcript of the request that answered "settled"
	var cutAt atomic.Value // when the fault started
	decide := func(req api.CreateMessageRequest) string {
		requests.Add(1)
		raw, err := json.Marshal(req.Messages)
		if err != nil {
			t.Error(err)
			return `{"text":"invalid"}`
		}
		transcript := string(raw)
		switch {
		case !strings.Contains(transcript, `"tool_result"`):
			return `{"calls":[{"name":"read_file","arguments":{"path":"brief"}}]}`
		case strings.Contains(transcript, inboxAnswer):
			final.Store(transcript)
			return `{"text":"settled"}`
		case !queued.Swap(true):
			cutAt.Store(time.Now())
			// The answer lands while the model composes its final text,
			// then the runner's store link fails before the end-of-turn
			// drain reads it.
			if err := b.operator.AppendQueuedMessage(ctx, runID, store.QueuedUserMessage{
				ID: "msg-answer", RunID: runID, Text: inboxAnswer, QueuedAt: time.Now().UTC(), NodeID: "ask",
			}); err != nil {
				t.Error(err)
			}
			b.cut()
			return `{"text":"provisional"}`
		default:
			t.Error("a final answer was requested twice without the queued operator answer")
			return `{"text":"provisional"}`
		}
	}
	run := func(resume bool, inbox store.RunStore) error {
		t.Helper()
		return runInboxEngine(t, ctx, runID, workspace, b.engine, inbox, decide, resume)
	}
	answer := func() store.QueuedUserMessage {
		t.Helper()
		rows, err := b.operator.ListQueuedMessages(ctx, runID)
		if err != nil || len(rows) != 1 || rows[0].ID != "msg-answer" {
			t.Fatalf("want the one queued answer, got %+v: %v", rows, err)
		}
		return rows[0]
	}
	settled := func(wantRequests int32) {
		t.Helper()
		r, err := b.operator.LoadRun(ctx, runID)
		if err != nil || r.Status != store.RunStatusFinished {
			t.Fatalf("the run did not finish: %+v %v", r, err)
		}
		out, err := b.operator.LoadLatestArtifact(ctx, runID, "ask")
		if err != nil || out.Data["text"] != "settled" {
			t.Fatalf("the node result was published without the operator answer: %+v %v", out, err)
		}
		transcript, _ := final.Load().(string)
		if strings.Count(transcript, inboxAnswer) != 1 {
			t.Fatalf("the settling request carries the answer %d times, want once", strings.Count(transcript, inboxAnswer))
		}
		if got := answer().Status; got != store.QueuedMessageStatusConsumed {
			t.Fatalf("answer row is %s, want consumed", got)
		}
		if got := requests.Load(); got != wantRequests {
			t.Fatalf("%d model requests, want %d", got, wantRequests)
		}
	}

	err := run(false, b.inbox)
	b.heal()
	if n := b.failures(); n < 1 {
		t.Fatalf("the fault handed the drain %d store errors: the witness never exercised a failing drain", n)
	}
	if !outlasts {
		if err != nil {
			t.Fatalf("a fault the drain outlives must not fail the run: %v", err)
		}
		// The tool call, the provisional answer, the turn the answer reopened.
		settled(3)
		return
	}
	// The window bounds the turn: the node ends within it plus a slack for
	// what no attempt deadline bounds (a Mongo commit in flight: about
	// 2 x serverSelectionTimeoutMS = 1 s here) and for the engine recording
	// the failure on a loaded CI runner.
	const holdSlack = 20 * time.Second
	if started, _ := cutAt.Load().(time.Time); started.IsZero() || time.Since(started) > time.Second+holdSlack {
		t.Fatalf("the turn held %v past the fault, want at most the 1s window + %v", time.Since(started), holdSlack)
	}
	var undrained *model.InboxUndrainedError
	if !errors.As(err, &undrained) || !errtrack.IsAmbiguousEffect(err) {
		t.Fatalf("want the turn to end on an undrained inbox declared undecided, got %v", err)
	}
	// The model reservation is still open when the turn ends, so the engine
	// records the undecided effect (engine_exec.go, modelEffectPending): the
	// node's result is not published and the answer stays queued.
	failed, lerr := b.operator.LoadRun(ctx, runID)
	if lerr != nil || failed.Status != store.RunStatusFailedResumable || failed.FailureCode != store.FailureAmbiguousEffect {
		t.Fatalf("the run must end on the undecided turn, got status %q code %q: %v", failed.Status, failed.FailureCode, lerr)
	}
	if out, aerr := b.operator.LoadLatestArtifact(ctx, runID, "ask"); aerr == nil {
		t.Fatalf("the node result was published while the answer stayed queued: %+v", out.Data)
	}
	if got := answer().Status; got != store.QueuedMessageStatusQueued {
		t.Fatalf("answer row is %s, want queued", got)
	}
	// A resume refuses to replay the open model reservation, and the
	// refusal leaves the answer queued: the limit P12 records.
	requests.Store(0)
	if err := run(true, b.engine); !errtrack.IsAmbiguousEffect(err) || requests.Load() != 0 {
		t.Fatalf("a resume must refuse the undecided turn before any model request, got %v after %d requests", err, requests.Load())
	}
	if got := answer().Status; got != store.QueuedMessageStatusQueued {
		t.Fatalf("answer row is %s after the refused resume, want queued", got)
	}
}

// runInboxEngine runs (or resumes) the one-node claw workflow on engineStore,
// with the claw inbox bound through inbox and the scripted peer decide.
func runInboxEngine(t *testing.T, ctx context.Context, runID, workspace string, engineStore, inbox store.RunStore, decide func(api.CreateMessageRequest) string, resume bool) error {
	t.Helper()
	return runInboxEngineOn(t, ctx, inboxBotSource, runID, workspace, engineStore, inbox, decide, resume)
}

// runInboxEngineOn is runInboxEngine on the workflow src.
func runInboxEngineOn(t *testing.T, ctx context.Context, src, runID, workspace string, engineStore, inbox store.RunStore, decide func(api.CreateMessageRequest) string, resume bool) error {
	t.Helper()
	wf := inboxWorkflowFrom(t, src)
	tr := tool.NewRegistry()
	if err := tool.RegisterClawBuiltins(tr, workspace); err != nil {
		t.Fatal(err)
	}
	if err := tool.RegisterClawTodo(tr); err != nil {
		t.Fatal(err)
	}
	client := acptest.Provider(t, decide)
	reg := model.NewRegistry()
	reg.Register("acp", func(string) (api.APIClient, error) { return client, nil })
	rp := model.RetryPolicy{MaxAttempts: 1, MaxAttemptsTransient: 1, BackoffBase: time.Millisecond}
	br := delegate.NewRegistry()
	br.Register(delegate.BackendClaw, model.NewClawBackend(reg, model.EventHooks{}, rp, model.WithInbox(&model.StoreInboxBinder{Store: inbox})))
	exec := model.NewClawExecutor(reg, wf, model.WithBackendRegistry(br), model.WithToolRegistry(tr),
		model.WithWorkDir(workspace), model.WithLogger(iterlog.Nop()), model.WithRetryPolicy(rp))
	defer func() { _ = exec.Close() }()
	engine := runtime.New(wf, engineStore, exec, runtime.WithWorkDir(workspace), runtime.WithLogger(iterlog.Nop()), runtime.WithSandboxOverride("none"))
	if resume {
		return engine.Resume(ctx, runID, nil)
	}
	return engine.Run(ctx, runID, nil)
}

// stopAtDrain is the runner's inbox handle. Once armed (the model has just
// produced its final text), the next inbox call runs stop and then answers
// as a network client on an ended context does: ctx.Err().
type stopAtDrain struct {
	store.RunStore
	armed atomic.Bool
	stop  func()
	calls atomic.Int32
}

func (s *stopAtDrain) gate(ctx context.Context) error {
	if s.armed.Swap(false) {
		s.calls.Add(1)
		s.stop()
		// The stop reaches ctx through its parents' propagation, which may
		// run on another goroutine: wait for it, as a client blocked on the
		// ended context does.
		<-ctx.Done()
	}
	return ctx.Err()
}

func (s *stopAtDrain) LoadPendingQueuedMessages(ctx context.Context, runID string) ([]store.QueuedUserMessage, error) {
	if err := s.gate(ctx); err != nil {
		return nil, err
	}
	return s.RunStore.LoadPendingQueuedMessages(ctx, runID)
}

// expiresOnDemand is a context whose deadline passes when expire is called:
// its Err is then context.DeadlineExceeded, as a run deadline's would be.
type expiresOnDemand struct {
	context.Context
	once sync.Once
	done chan struct{}
}

func (e *expiresOnDemand) expire()               { e.once.Do(func() { close(e.done) }) }
func (e *expiresOnDemand) Done() <-chan struct{} { return e.done }
func (e *expiresOnDemand) Err() error {
	select {
	case <-e.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

// A stop of the node during its end-of-turn drain (an operator cancel, a
// runner drain's interrupt, the run's deadline) is recorded as that stop,
// as it is at any other point of the node — not as the undecided turn an
// unreadable inbox ends.
func TestACPInboxDrainStopIsRecordedAsTheStop(t *testing.T) {
	for _, tc := range []struct {
		mode       string
		wantStatus store.RunStatus
		wantCode   store.FailureCode
	}{
		{"cancel", store.RunStatusCancelled, store.FailureCancelled},
		{"interrupt", store.RunStatusFailedResumable, store.FailureInterrupted},
		{"deadline", store.RunStatusFailedResumable, store.FailureTimeout},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			t.Parallel()
			const runID = "acp-inbox-stop"
			root := t.TempDir()
			open := func() store.RunStore {
				s, err := store.New(root)
				if err != nil {
					t.Fatal(err)
				}
				return s
			}
			base := store.WithIdentity(t.Context(), "acp-tenant", "operator")
			// The run's deadline expires exactly when the drain is reached,
			// however long the turn took to get there.
			expiry := &expiresOnDemand{Context: base, done: make(chan struct{})}
			runCtx, cancel := context.WithCancelCause(expiry)
			defer cancel(nil)
			inbox := &stopAtDrain{RunStore: open()}
			switch tc.mode {
			case "cancel":
				inbox.stop = func() { cancel(nil) }
			case "interrupt":
				inbox.stop = func() { cancel(runtime.ErrRunInterrupted) }
			case "deadline":
				inbox.stop = expiry.expire
			}
			workspace := t.TempDir()
			if err := os.WriteFile(filepath.Join(workspace, "brief"), []byte("observed"), 0o600); err != nil {
				t.Fatal(err)
			}
			decide := func(req api.CreateMessageRequest) string {
				raw, _ := json.Marshal(req.Messages)
				if !strings.Contains(string(raw), `"tool_result"`) {
					return `{"calls":[{"name":"read_file","arguments":{"path":"brief"}}]}`
				}
				inbox.armed.Store(true)
				return `{"text":"final"}`
			}
			err := runInboxEngine(t, runCtx, runID, workspace, open(), inbox, decide, false)
			if inbox.calls.Load() != 1 {
				t.Fatalf("the stop reached the end-of-turn drain %d times, want once", inbox.calls.Load())
			}
			if err == nil || errtrack.IsAmbiguousEffect(err) {
				t.Fatalf("want the stop's error, not an undecided turn: %v", err)
			}
			r, lerr := open().LoadRun(base, runID)
			if lerr != nil || r.Status != tc.wantStatus || r.FailureCode != tc.wantCode {
				t.Fatalf("a %s during the drain is recorded %q/%q (err %v), want %q/%q", tc.mode, r.Status, r.FailureCode, lerr, tc.wantStatus, tc.wantCode)
			}
		})
	}
}

// A window override that is no duration is refused before the node's first
// model call: no request, no model reservation, an error naming the
// variable.
func TestACPInboxBadWindowRefusedBeforeTheModel(t *testing.T) {
	t.Setenv(model.InboxFinalDrainWindowEnv, "120")
	const runID = "acp-inbox-window"
	root := t.TempDir()
	open := func() store.RunStore {
		s, err := store.New(root)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	ctx := store.WithIdentity(t.Context(), "acp-tenant", "operator")
	workspace := t.TempDir()
	var requests atomic.Int32
	decide := func(api.CreateMessageRequest) string {
		requests.Add(1)
		return `{"calls":[{"name":"read_file","arguments":{"path":"brief"}}]}`
	}
	err := runInboxEngine(t, ctx, runID, workspace, open(), open(), decide, false)
	if err == nil || !strings.Contains(err.Error(), model.InboxFinalDrainWindowEnv) || !strings.Contains(err.Error(), `"120"`) {
		t.Fatalf("want a refusal naming %s=\"120\", got %v", model.InboxFinalDrainWindowEnv, err)
	}
	r, lerr := open().LoadRun(ctx, runID)
	if lerr != nil || requests.Load() != 0 || len(r.PendingModelEffects) != 0 || r.FailureCode == store.FailureAmbiguousEffect {
		t.Fatalf("the refusal came after the model: requests=%d pending effects=%d code=%q err=%v", requests.Load(), len(r.PendingModelEffects), r.FailureCode, lerr)
	}
}

// inboxBotSource is the one-node claw workflow most witnesses run.
const inboxBotSource = `agent ask:
  backend: claw
  model: "acp/test-model"
  user: "Read the brief."
  tools: [read_file]
  tool_max_steps: 5
  publish: verdict
workflow w:
  entry: ask
  worktree: none
  budget:
    max_tokens: 100000
  ask -> done
`

func inboxWorkflowFrom(t *testing.T, src string) *ir.Workflow {
	t.Helper()
	pr := parsertest.Parse("inbox.bot", src)
	if len(pr.Diagnostics) != 0 {
		t.Fatal(pr.Diagnostics)
	}
	cr := ir.Compile(pr.File)
	if cr.HasErrors() {
		t.Fatal(cr.Diagnostics)
	}
	return cr.Workflow
}

// inboxSeamFault names the store call an armed inboxSeam fails.
type inboxSeamFault int

const (
	// seamLoadFailsOnce fails the next inbox load.
	seamLoadFailsOnce inboxSeamFault = iota
	// seamLoadFailsUntilHealed fails every inbox load until heal.
	seamLoadFailsUntilHealed
	// seamDeliveryLostOnce fails the next queued→delivered write before it
	// reaches the store.
	seamDeliveryLostOnce
	// seamDeliveryLandedOnce applies the next queued→delivered write, then
	// reports a failure: the commit a client cannot confirm.
	seamDeliveryLandedOnce
)

// inboxSeam is the runner's store handle with one fault, armed by arm.
type inboxSeam struct {
	store.RunStore
	fault   inboxSeamFault
	mu      sync.Mutex
	armed   bool
	tripped atomic.Int32
}

var errSeam = errors.New("injected store failure")

func (s *inboxSeam) arm()  { s.mu.Lock(); s.armed = true; s.mu.Unlock() }
func (s *inboxSeam) heal() { s.mu.Lock(); s.armed = false; s.mu.Unlock() }

// trip reports whether the call matching fault fails now, disarming a
// one-shot fault.
func (s *inboxSeam) trip(fault inboxSeamFault) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.armed || s.fault != fault {
		return false
	}
	if fault != seamLoadFailsUntilHealed {
		s.armed = false
	}
	s.tripped.Add(1)
	return true
}

func (s *inboxSeam) LoadPendingQueuedMessages(ctx context.Context, runID string) ([]store.QueuedUserMessage, error) {
	if s.trip(seamLoadFailsOnce) || s.trip(seamLoadFailsUntilHealed) {
		return nil, errSeam
	}
	return s.RunStore.LoadPendingQueuedMessages(ctx, runID)
}

func (s *inboxSeam) UpdateQueuedMessageStatus(ctx context.Context, runID, msgID string, status store.QueuedMessageStatus, from ...store.QueuedMessageStatus) error {
	if status == store.QueuedMessageStatusDelivered {
		if s.trip(seamDeliveryLostOnce) {
			return errSeam
		}
		if s.trip(seamDeliveryLandedOnce) {
			if err := s.RunStore.UpdateQueuedMessageStatus(ctx, runID, msgID, status, from...); err != nil {
				return err
			}
			return errSeam
		}
	}
	return s.RunStore.UpdateQueuedMessageStatus(ctx, runID, msgID, status, from...)
}

// mongoPartitionBench wires the engine and the operator to the replica set
// directly and the inbox binder through a partitionProxy. cutsWrite=true
// cuts the proxy for the end-of-turn drain's delivery write only and heals
// it once that write has returned its error: the drain itself meets the
// failure. cutsWrite=false cuts it when the model answers and keeps it until
// the run returns.
func mongoPartitionBench(t *testing.T, cutsWrite bool) inboxBench {
	t.Helper()
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("isolated Mongo fixture required")
	}
	u, err := url.Parse(uri)
	if err != nil || u.Host == "" || strings.Contains(u.Host, ",") {
		t.Fatalf("ITERION_TEST_MONGO_URI must name one host for the partition proxy: %v", err)
	}
	proxy := newPartitionProxy(t, u.Host)
	proxied := *u
	proxied.Host = proxy.addr()
	q := proxied.Query()
	q.Del("replicaSet")
	q.Set("directConnection", "true")
	q.Set("serverSelectionTimeoutMS", "500")
	q.Set("connectTimeoutMS", "500")
	q.Set("socketTimeoutMS", "2000")
	proxied.RawQuery = q.Encode()

	cfg := Config{URI: uri, Database: "d1_inbox_" + bsonNonce(t), Blob: newInMemoryBlob()}
	direct, err := New(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	operator, err := New(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	cfg.URI = proxied.String()
	runner, err := New(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	locks, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []*Store{direct, operator, runner} {
		s.lockProv = serviceFixtureLocks{runs: locks}
	}
	t.Cleanup(func() {
		ctx, c := mongotest.TeardownCtx()
		defer c()
		_ = direct.db.Drop(ctx)
		_ = runner.Close(ctx)
		_ = operator.Close(ctx)
		_ = direct.Close(ctx)
	})
	if cutsWrite {
		cut := &deliveryCut{RunStore: runner, proxy: proxy}
		return inboxBench{engine: direct, inbox: cut, operator: operator, cut: func() { cut.armed.Store(true) }, heal: proxy.heal, failures: cut.failed.Load}
	}
	counted := &failureCount{RunStore: runner}
	return inboxBench{engine: direct, inbox: counted, operator: operator, cut: proxy.cut, heal: proxy.heal, failures: counted.failed.Load}
}

// deliveryCut cuts the proxy for the next queued→delivered write once armed
// and heals it after the write returned: the store's error goes to the
// drain, and its retry meets a healed link. failed counts those errors.
type deliveryCut struct {
	store.RunStore
	proxy  *partitionProxy
	armed  atomic.Bool
	failed atomic.Int32
}

func (d *deliveryCut) UpdateQueuedMessageStatus(ctx context.Context, runID, msgID string, status store.QueuedMessageStatus, from ...store.QueuedMessageStatus) error {
	if status != store.QueuedMessageStatusDelivered || !d.armed.Swap(false) {
		return d.RunStore.UpdateQueuedMessageStatus(ctx, runID, msgID, status, from...)
	}
	d.proxy.cut()
	err := d.RunStore.UpdateQueuedMessageStatus(ctx, runID, msgID, status, from...)
	d.proxy.heal()
	if err != nil {
		d.failed.Add(1)
	}
	return err
}

// failureCount counts the inbox load errors the store hands the drain.
type failureCount struct {
	store.RunStore
	failed atomic.Int32
}

func (f *failureCount) LoadPendingQueuedMessages(ctx context.Context, runID string) ([]store.QueuedUserMessage, error) {
	rows, err := f.RunStore.LoadPendingQueuedMessages(ctx, runID)
	if err != nil {
		f.failed.Add(1)
	}
	return rows, err
}

// partitionProxy forwards TCP to one Mongo member. cut severs every live
// connection and refuses new ones until heal.
type partitionProxy struct {
	ln     net.Listener
	target string
	mu     sync.Mutex
	cond   *sync.Cond
	isCut  bool
	refuse int
	conns  map[net.Conn]struct{}
}

func newPartitionProxy(t *testing.T, target string) *partitionProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &partitionProxy{ln: ln, target: target, conns: map[net.Conn]struct{}{}}
	p.cond = sync.NewCond(&p.mu)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go p.serve(c)
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		<-done
		p.mu.Lock()
		p.isCut = false
		for c := range p.conns {
			_ = c.Close()
		}
		p.cond.Broadcast()
		p.mu.Unlock()
	})
	return p
}

func (p *partitionProxy) addr() string { return p.ln.Addr().String() }

func (p *partitionProxy) serve(client net.Conn) {
	p.mu.Lock()
	if p.isCut {
		p.refuse++
		p.cond.Broadcast()
		p.mu.Unlock()
		_ = client.Close()
		return
	}
	p.mu.Unlock()
	server, err := net.Dial("tcp", p.target)
	if err != nil {
		_ = client.Close()
		return
	}
	p.mu.Lock()
	if p.isCut {
		p.refuse++
		p.cond.Broadcast()
		p.mu.Unlock()
		_ = client.Close()
		_ = server.Close()
		return
	}
	p.conns[client], p.conns[server] = struct{}{}, struct{}{}
	p.mu.Unlock()
	var wg sync.WaitGroup
	pipe := func(dst, src net.Conn) {
		defer wg.Done()
		_, _ = io.Copy(dst, src)
		_ = dst.Close()
		_ = src.Close()
	}
	wg.Add(2)
	go pipe(server, client)
	go pipe(client, server)
	wg.Wait()
	p.mu.Lock()
	delete(p.conns, client)
	delete(p.conns, server)
	p.mu.Unlock()
}

func (p *partitionProxy) cut() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.isCut = true
	for c := range p.conns {
		_ = c.Close()
	}
}

func (p *partitionProxy) heal() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.isCut = false
	p.cond.Broadcast()
}

// lastStepBotSource runs two tool steps at most; out names its output
// schema when the node is structured.
func lastStepBotSource(structured bool) string {
	schema, output := "", ""
	if structured {
		schema, output = "schema out:\n  verdict: string\n", "  output: out\n"
	}
	return schema + `agent ask:
  backend: claw
  model: "acp/test-model"
  user: "Read the brief."
  tools: [read_file]
  tool_max_steps: 2
` + output + `  publish: verdict
workflow w:
  entry: ask
  worktree: none
  budget:
    max_tokens: 100000
  ask -> done
`
}

// An answer that lands during a node's last model call stays queued, on a
// text node as on a structured one, and the result is published: no call
// of the loop is left to carry it, so no drain takes it off the queue
// (after a last tool step, a last final answer, or during the structured
// recovery pass). The P12 row states this limit.
func TestACPInboxAnswerDuringTheLastToolStep(t *testing.T) {
	for _, tc := range []struct {
		name       string
		structured bool
		// finalAt2 makes the second model call a final answer.
		finalAt2 bool
		// queueInRecovery queues the answer during the recovery pass.
		queueInRecovery bool
		wantRow         store.QueuedMessageStatus
		wantSeen        int32
	}{
		{"text/last-tool-step", false, false, false, store.QueuedMessageStatusQueued, 0},
		{"text/last-final-answer", false, true, false, store.QueuedMessageStatusQueued, 0},
		{"structured/last-tool-step", true, false, false, store.QueuedMessageStatusQueued, 0},
		{"structured/during-recovery", true, false, true, store.QueuedMessageStatusQueued, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const runID = "acp-last-step"
			root := t.TempDir()
			open := func() store.RunStore {
				s, err := store.New(root)
				if err != nil {
					t.Fatal(err)
				}
				return s
			}
			ctx := store.WithIdentity(t.Context(), "acp-tenant", "operator")
			workspace := t.TempDir()
			if err := os.WriteFile(filepath.Join(workspace, "brief"), []byte("observed"), 0o600); err != nil {
				t.Fatal(err)
			}
			operator := open()
			queue := func() {
				if err := operator.AppendQueuedMessage(ctx, runID, store.QueuedUserMessage{ID: "msg-answer", RunID: runID, Text: inboxAnswer, QueuedAt: time.Now().UTC(), NodeID: "ask"}); err != nil {
					t.Error(err)
				}
			}
			var requests, saw atomic.Int32
			decide := func(req api.CreateMessageRequest) string {
				raw, _ := json.Marshal(req.Messages)
				saw.Add(int32(strings.Count(string(raw), inboxAnswer)))
				if len(req.Tools) == 1 && req.Tools[0].Name == "structured_output" {
					if tc.queueInRecovery {
						queue()
					}
					return `{"calls":[{"name":"structured_output","arguments":{"verdict":"settled"}}]}`
				}
				if requests.Add(1) == 2 {
					if !tc.queueInRecovery {
						queue()
					}
					if tc.finalAt2 {
						return `{"text":"final"}`
					}
				}
				return `{"calls":[{"name":"read_file","arguments":{"path":"brief"}}]}`
			}
			if err := runInboxEngineOn(t, ctx, lastStepBotSource(tc.structured), runID, workspace, open(), open(), decide, false); err != nil {
				t.Fatalf("run: %v", err)
			}
			r, err := operator.LoadRun(ctx, runID)
			if err != nil || r.Status != store.RunStatusFinished {
				t.Fatalf("the run did not finish: %v", err)
			}
			rows, err := operator.ListQueuedMessages(ctx, runID)
			if err != nil || len(rows) != 1 {
				t.Fatalf("want the one answer row: %+v %v", rows, err)
			}
			if saw.Load() != tc.wantSeen || rows[0].Status != tc.wantRow {
				t.Fatalf("model requests carried the answer %d times, row %s: want %d, %s", saw.Load(), rows[0].Status, tc.wantSeen, tc.wantRow)
			}
		})
	}
}

// inboxBranchSource fans out to two claw nodes, then joins.
const inboxBranchSource = `router fan:
  mode: fan_out_all
agent a:
  backend: claw
  model: "acp/test-model"
  user: "Read the brief."
  tools: [read_file]
  tool_max_steps: 5
agent b:
  backend: claw
  model: "acp/test-model"
  user: "Read the brief."
  tools: [read_file]
  tool_max_steps: 5
agent collect:
  backend: claw
  model: "acp/test-model"
  user: "Report."
  await: wait_all
workflow w:
  entry: fan
  worktree: none
  budget:
    max_tokens: 100000
  fan -> a
  fan -> b
  a -> collect
  b -> collect
  collect -> done
`

// loadCount counts the inbox loads the node makes through it.
type loadCount struct {
	store.RunStore
	loads atomic.Int32
}

func (l *loadCount) LoadPendingQueuedMessages(ctx context.Context, runID string) ([]store.QueuedUserMessage, error) {
	l.loads.Add(1)
	return l.RunStore.LoadPendingQueuedMessages(ctx, runID)
}

// A claw node inside a fan-out branch does not read the operator inbox: the
// engine hands branches no run identity (engine_resolve.go execContext), so
// no inbox is bound there. An answer targeted at a branch node stays queued
// and the node finishes without it, while the join node on the trunk reads
// the inbox and leaves the row to its node; none of the drain guarantees
// apply in a branch. The P12 row states this limit.
func TestACPInboxBranchNodeDoesNotReadTheInbox(t *testing.T) {
	t.Parallel()
	const runID = "acp-inbox-branch"
	root := t.TempDir()
	open := func() store.RunStore {
		s, err := store.New(root)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	ctx := store.WithIdentity(t.Context(), "acp-tenant", "operator")
	operator := open()
	inbox := &loadCount{RunStore: open()}
	workspace := t.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, "brief"), []byte("observed"), 0o600); err != nil {
		t.Fatal(err)
	}
	var queued atomic.Bool
	var saw atomic.Int32
	decide := func(req api.CreateMessageRequest) string {
		if !queued.Swap(true) {
			if err := operator.AppendQueuedMessage(ctx, runID, store.QueuedUserMessage{ID: "msg-answer", RunID: runID, Text: inboxAnswer, QueuedAt: time.Now().UTC(), NodeID: "a"}); err != nil {
				t.Error(err)
			}
		}
		raw, _ := json.Marshal(req.Messages)
		if strings.Contains(string(raw), inboxAnswer) {
			saw.Add(1)
		}
		if len(req.Tools) == 0 || strings.Contains(string(raw), `"tool_result"`) {
			return `{"text":"final"}`
		}
		return `{"calls":[{"name":"read_file","arguments":{"path":"brief"}}]}`
	}
	if err := runInboxEngineOn(t, ctx, inboxBranchSource, runID, workspace, open(), inbox, decide, false); err != nil {
		t.Fatalf("run: %v", err)
	}
	rows, err := operator.ListQueuedMessages(ctx, runID)
	if err != nil || len(rows) != 1 {
		t.Fatalf("want the one answer row: %+v %v", rows, err)
	}
	// The join node (trunk) reads the inbox and leaves a's row alone.
	if inbox.loads.Load() == 0 || saw.Load() != 0 || rows[0].Status != store.QueuedMessageStatusQueued {
		t.Fatalf("inbox loads=%d, model saw the answer %d times, row %s: want the trunk's loads, 0, queued", inbox.loads.Load(), saw.Load(), rows[0].Status)
	}
}
