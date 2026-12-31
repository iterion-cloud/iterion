package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/acptest"
	"github.com/iterion-cloud/iterion/pkg/backend/acp"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/errtrack"
	"github.com/iterion-cloud/iterion/pkg/sandbox"
	"github.com/iterion-cloud/iterion/pkg/store"
)

const (
	acpRunnerHelperEnv = "ITERION_TEST_ACP_RUNNER"
	acpRunnerLostExit  = 41
	acpToolDetail      = "launcher-private-diagnostic-fixture"
)

// The envelope writer emits a whole line per Write. Exit synchronously after
// publishing the local read, before the loop can ask for its next decision.
// Killing from a launcher hook instead would race that second request.
type exitAfterACPTool struct{}

func (exitAfterACPTool) Write(p []byte) (int, error) {
	n, err := os.Stdout.Write(p)
	var env delegate.Envelope
	var event delegate.EventData
	if err == nil && json.Unmarshal(p, &env) == nil && env.Type == delegate.EnvelopeEvent &&
		json.Unmarshal(env.Data, &event) == nil && event.Type == "tool_called" {
		os.Exit(acpRunnerLostExit)
	}
	return n, err
}

// Observe the launcher-to-runner stream before the proxy decodes it. Keep
// only enough of the preceding chunk to detect a split fixture, and leave
// a presence marker without ever recording the frame or the diagnostic.
type acpDetailProbe struct{ tail []byte }

func (p *acpDetailProbe) Write(b []byte) (int, error) {
	data := append(p.tail, b...)
	if bytes.Contains(data, []byte(acpToolDetail)) {
		if err := os.WriteFile("detail-seen", nil, 0o600); err != nil {
			return 0, err
		}
	}
	p.tail = data[max(0, len(data)-len(acpToolDetail)+1):]
	return len(b), nil
}

func TestClawRunnerACPHelperProcess(t *testing.T) {
	var stdin io.Reader = os.Stdin
	var stdout io.Writer = os.Stdout
	serve := serveClawRunner
	switch os.Getenv(acpRunnerHelperEnv) {
	case "legacy-inbox":
		serve = runClawRunner
	case "complete", "exhausted", "inbox", "cancel-call", "cancel-ack", "cancel-tool", "cancel-recorded", "refused-call":
	case "older":
		stdin = &withoutHostMemory{Reader: os.Stdin}
	case "ambiguous":
		stdin = io.TeeReader(os.Stdin, &acpDetailProbe{})
	case "lost":
		stdout = exitAfterACPTool{}
	default:
		t.Skip("helper process")
	}
	if err := serve(context.Background(), stdin, stdout, os.Stderr); err != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

// Only the process launch is simulated. The child has a separate workspace,
// no inherited provider environment, and the real __claw-runner stdio loop.
type acpRunnerSandbox struct {
	workspace, home, mode string
	launches              atomic.Int32
	providerEnv           atomic.Bool
}

func (*acpRunnerSandbox) Driver() string { return "acp-runner-double" }
func (s *acpRunnerSandbox) Command(ctx context.Context, argv []string, opts sandbox.ExecOpts) *exec.Cmd {
	if _, ok := opts.Env["OPENAI_API_KEY"]; ok {
		s.providerEnv.Store(true)
	}
	// The launcher also asks the sandbox to sweep its node session.
	// Only the runner command starts a process in this double.
	if n := len(argv); n < 2 || argv[n-2] != "iterion" || argv[n-1] != "__claw-runner" {
		return &exec.Cmd{Err: errors.New("unexpected sandbox command")}
	}
	s.launches.Add(1)
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestClawRunnerACPHelperProcess$") // #nosec G204 -- the test binary itself
	cmd.Dir = s.workspace
	cmd.Env = []string{acpRunnerHelperEnv + "=" + s.mode, "HOME=" + s.home, "TMPDIR=" + s.home, "PATH=" + os.Getenv("PATH")}
	return cmd
}
func (*acpRunnerSandbox) Exec(context.Context, []string, sandbox.ExecOpts) (sandbox.ExecResult, error) {
	return sandbox.ExecResult{}, nil
}
func (*acpRunnerSandbox) Cleanup(context.Context) error { return nil }

type acpCrossingCase struct {
	mode                                 string
	maxCalls                             int
	wantLaunches, wantPrompts, wantReads int
}

func TestClawRunnerACPCrossing(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv("OPENAI_API_KEY", "fixture-must-stay-on-launcher")
	for _, values := range []delegate.ValueContract{{}, delegate.ExactValueContract()} {
		t.Run(values.String()+"/ambiguous_launcher_tool", func(t *testing.T) {
			testAmbiguousACPLauncherTool(t, values)
		})
		for _, tc := range []acpCrossingCase{
			{mode: "complete", maxCalls: 3, wantLaunches: 1, wantPrompts: 2, wantReads: 1},
			{mode: "lost", maxCalls: 3, wantLaunches: 1, wantPrompts: 1, wantReads: 1},
			{mode: "disabled", maxCalls: 0},
			{mode: "exhausted", maxCalls: 1, wantLaunches: 1, wantPrompts: 1, wantReads: 1},
		} {
			t.Run(values.String()+"/"+tc.mode, func(t *testing.T) {
				testClawRunnerACPCrossing(t, values, tc)
			})
		}
	}
}

func testClawRunnerACPCrossing(t *testing.T, values delegate.ValueContract, tc acpCrossingCase) {
	const witness = "read-inside-the-runner"
	run := &acpRunnerSandbox{workspace: t.TempDir(), home: t.TempDir(), mode: tc.mode}
	if err := os.WriteFile(filepath.Join(run.workspace, "brief"), []byte(witness), 0o600); err != nil {
		t.Fatal(err)
	}
	var prompts, reads atomic.Int32
	provider := acptest.Provider(t, func(req api.CreateMessageRequest) string {
		if req.Model != "test-model" || len(req.Tools) != 1 || req.Tools[0].Name != "read_file" {
			t.Error("the launcher lost the pinned model or the runner's tool declaration")
		}
		switch prompts.Add(1) {
		case 1:
			return `{"calls":[{"name":"read_file","arguments":{"path":"brief"}}]}`
		case 2:
			if acpRunnerReadSeen(req.Messages, witness) {
				return `{"text":"done"}`
			}
			t.Error("second prompt lost the local tool call or its matching result")
		default:
			t.Error("unexpected extra inference")
		}
		return `{"text":"unexpected"}`
	})
	provider.RelayMaxCalls = tc.maxCalls
	reg := model.NewRegistry()
	reg.Register("acp", func(string) (api.APIClient, error) { return provider, nil })
	hooks := model.EventHooks{OnToolCall: func(_ string, info model.LLMToolCallInfo) {
		if info.ToolName != "read_file" || info.ToolUseID == "" || info.Error != nil || info.Output != witness {
			t.Error("expected a successful read of the runner's file")
		}
		reads.Add(1)
	}}
	backend := model.NewClawBackend(reg, hooks, model.RetryPolicy{MaxAttempts: 2, MaxAttemptsTransient: 2, BackoffBase: time.Millisecond})
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	result, err := backend.Execute(ctx, delegate.Task{
		NodeID: "judge", Model: "acp/test-model", UserPrompt: "Read the brief.", ToolMaxSteps: 6,
		Values: values, WorkDir: t.TempDir(), Sandbox: run,
		ToolDefs: []delegate.ToolDef{{
			Name: "read_file", Description: "Read a workspace file.",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`),
			Execute: func(context.Context, json.RawMessage) (string, error) {
				t.Error("read_file was executed on the launcher")
				return "", errors.New("launcher must not read the file")
			},
		}},
	})
	if run.providerEnv.Load() {
		t.Error("provider environment entry crossed into the runner ExecOpts")
	}
	if int(run.launches.Load()) != tc.wantLaunches || int(prompts.Load()) != tc.wantPrompts || int(reads.Load()) != tc.wantReads {
		t.Errorf("launches=%d prompts=%d reads=%d, want %d, %d, %d", run.launches.Load(), prompts.Load(), reads.Load(),
			tc.wantLaunches, tc.wantPrompts, tc.wantReads)
	}
	if result.Tokens != 13*tc.wantPrompts || result.UnreportedCalls != 0 {
		t.Errorf("tokens=%d unreported=%d, want %d, 0", result.Tokens, result.UnreportedCalls, 13*tc.wantPrompts)
	}
	if tc.wantPrompts > 0 && (result.Output["_tokens"] != result.Tokens || result.Output["_model"] != "acp/test-model") {
		t.Error("the projected bill does not match the launcher's receipt or model")
	}
	if tc.mode != "complete" && result.Output["text"] != nil {
		t.Error("the unsuccessful crossing published a final answer")
	}
	switch tc.mode {
	case "complete":
		if err != nil || result.Output["text"] != "done" || result.ToolTurns != 1 {
			t.Fatalf("expected completion after one tool turn, got turns=%d err=%v", result.ToolTurns, err)
		}
	case "lost":
		var exit *exec.ExitError
		if !errtrack.IsAmbiguousEffect(err) || !errors.As(err, &exit) || exit.ExitCode() != acpRunnerLostExit {
			t.Fatalf("want ambiguous effect after the runner's deliberate exit, got %v", err)
		}
	case "disabled", "exhausted":
		var unsupported *delegate.ErrCapabilityUnsupported
		if !errors.As(err, &unsupported) {
			t.Fatalf("want typed refusal for a %d-call host limit, got %v", tc.maxCalls, err)
		}
		if errtrack.IsAmbiguousEffect(err) != (tc.mode == "exhausted") {
			t.Error("only exhaustion after the read leaves an unacknowledged effect")
		}
	}
}

func acpRunnerReadSeen(messages []api.Message, witness string) bool {
	n := len(messages)
	if n < 2 || len(messages[n-2].Content) != 1 || len(messages[n-1].Content) != 1 {
		return false
	}
	call, result := messages[n-2].Content[0], messages[n-1].Content[0]
	return call.Type == "tool_use" && call.Name == "read_file" && call.ID != "" && call.Input["path"] == "brief" &&
		result.Type == "tool_result" && result.ToolUseID == call.ID && !result.IsError &&
		len(result.Content) == 1 && result.Content[0].Text == witness
}

// The writer has already acted when it loses confirmation. A model that
// receives this as an ordinary tool failure would request the write again.
func testAmbiguousACPLauncherTool(t *testing.T, values delegate.ValueContract) {
	const name = "mcp__fixture__write"
	run := &acpRunnerSandbox{workspace: t.TempDir(), home: t.TempDir(), mode: "ambiguous"}
	var prompts, writes atomic.Int32
	provider := acptest.Provider(t, func(req api.CreateMessageRequest) string {
		if len(req.Tools) != 1 || req.Tools[0].Name != name {
			t.Error("the launcher tool was not advertised")
		}
		if prompts.Add(1) <= 2 {
			return `{"calls":[{"name":"mcp__fixture__write","arguments":{}}]}`
		}
		return `{"text":"unexpected"}`
	})
	provider.RelayMaxCalls = 3
	reg := model.NewRegistry()
	reg.Register("acp", func(string) (api.APIClient, error) { return provider, nil })
	backend := model.NewClawBackend(reg, model.EventHooks{}, model.RetryPolicy{
		MaxAttempts: 2, MaxAttemptsTransient: 2, BackoffBase: time.Millisecond,
	})
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	result, err := backend.Execute(ctx, delegate.Task{
		NodeID: "writer", Model: "acp/test-model", UserPrompt: "Write once.", ToolMaxSteps: 6,
		Values: values, WorkDir: t.TempDir(), Sandbox: run,
		ToolDefs: []delegate.ToolDef{{
			Name: name, Description: "Write a fixture.", InputSchema: json.RawMessage(`{"type":"object"}`),
			Execute: func(context.Context, json.RawMessage) (string, error) {
				if writes.Add(1) == 1 {
					return "", errors.Join(errtrack.ErrAmbiguousEffect, errors.New(acpToolDetail))
				}
				return "repeated", nil
			},
		}},
	})
	if !errtrack.IsAmbiguousEffect(err) || result.Output["text"] != nil {
		t.Error("the uncertain launcher effect did not stop the runner")
	}
	if run.launches.Load() != 1 || prompts.Load() != 1 || writes.Load() != 1 || result.Tokens != 13 ||
		result.UnreportedCalls != 0 || result.Output["_tokens"] != 13 {
		t.Errorf("launches=%d prompts=%d writes=%d tokens=%d unreported=%d, want 1, 1, 1, 13, 0",
			run.launches.Load(), prompts.Load(), writes.Load(), result.Tokens, result.UnreportedCalls)
	}
	if _, statErr := os.Stat(filepath.Join(run.workspace, "detail-seen")); !errors.Is(statErr, os.ErrNotExist) {
		t.Error("launcher diagnostic crossed to the runner")
	}
	output, marshalErr := json.Marshal(result.Output)
	if marshalErr != nil || bytes.Contains(output, []byte(acpToolDetail)) || strings.Contains(result.Stderr, acpToolDetail) ||
		(err != nil && strings.Contains(err.Error(), acpToolDetail)) {
		t.Error("the crossing exposed the private tool diagnostic")
	}
}

func TestClawRunnerACPInboxCrossing(t *testing.T) {
	for _, mode := range []string{"inbox", "legacy-inbox", "cancel-call", "cancel-ack", "cancel-tool", "cancel-recorded", "refused-call"} {
		t.Run(mode, func(t *testing.T) { testACPInboxCrossing(t, mode) })
	}
}
func testACPInboxCrossing(t *testing.T, mode string) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	s, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r, err := s.CreateRun(ctx, "inbox", "wf", nil)
	if err != nil {
		t.Fatal(err)
	}
	binding, err := store.CaptureRunDataBinding(store.RunDataHeader{RunID: r.ID, Format: store.LegacyValueFormat, Protocol: r.DataProtocol, BirthID: r.BirthID})
	if err != nil {
		t.Fatal(err)
	}
	ctx, err = store.WithRunDataBinding(ctx, binding)
	if err != nil {
		t.Fatal(err)
	}
	_, cur, err := store.ObserveRun(ctx, s, r.ID)
	if err != nil {
		t.Fatal(err)
	}
	grant, ok, err := s.AcquireRunExecutionIf(ctx, r.ID, store.RunExecutionExpectation{Version: cur.CASVersion, Epoch: cur.ExecutionEpoch, Status: cur.Status}, store.ExecutionStart)
	if !ok || err != nil {
		t.Fatal(ok, err)
	}
	ctx = model.WithInboxIdentity(store.WithInboxOwner(ctx, grant), r.ID, "judge")
	run := &acpRunnerSandbox{workspace: t.TempDir(), home: t.TempDir(), mode: mode}
	started := filepath.Join(run.workspace, "started")
	// Another process records the cancel before the node hears of it.
	recorded := mode == "cancel-recorded"
	cancelsTool := mode == "cancel-tool" || recorded
	var calls atomic.Int32
	provider := acptest.Provider(t, func(req api.CreateMessageRequest) string {
		if calls.Add(1) == 1 {
			if err := s.AppendQueuedMessage(ctx, r.ID, store.QueuedUserMessage{ID: "operator", NodeID: "judge", Text: "operator-witness", QueuedAt: time.Now().UTC()}); err != nil {
				t.Error(err)
			}
			if cancelsTool || mode == "refused-call" {
				return `{"calls":[{"name":"bash","arguments":{"command":"true"}}]}`
			}
			return `{"text":"provisional"}`
		}

		data, err := json.Marshal(req.Messages)
		if err != nil || bytes.Count(data, []byte("operator-witness")) != 1 {
			t.Error("missing or duplicated inbox message", err)
		}
		if cancelsTool {
			return `{"calls":[{"name":"bash","arguments":{"command":": > ` + started + `; sleep 60"}}]}`
		}
		if mode == "refused-call" {
			// Its acknowledgement fails once, then the relay refuses a third call.
			return `{"calls":[{"name":"bash","arguments":{"command":"true"}}]}`
		}
		return `{"text":"settled"}`
	})
	if mode == "cancel-call" {
		open := provider.Open
		provider.Open = func(ctx context.Context, limits acp.Limits) (acp.TurnLaunch, error) {
			launch, err := open(ctx, limits)
			if calls.Load() == 1 && err == nil {
				launch.Release = cancel
			}
			return launch, err
		}
	}
	provider.RelayMaxCalls = 2
	reg := model.NewRegistry()
	reg.Register("acp", func(string) (api.APIClient, error) { return provider, nil })
	var warnings atomic.Int32
	binder := &model.StoreInboxBinder{Store: s, Publish: func(e store.Event) {
		if e.Type == store.EventInboxUnbound {
			warnings.Add(1)
		}
	}}
	if mode == "cancel-ack" {
		binder.Store = &cancelAckStore{s, cancel, ctx}
	}
	if mode == "refused-call" {
		binder.Store = &refusedAckStore{FilesystemRunStore: s}
	}
	wait := 5 * time.Second
	wantCalls, wantWarnings, wantStatus := int32(2), int32(0), store.QueuedMessageStatusConsumed
	if mode == "legacy-inbox" {
		wait = 25 * time.Millisecond
		wantCalls, wantWarnings, wantStatus = 1, 1, store.QueuedMessageStatusQueued
	}
	t.Setenv(model.InboxStartupWindowEnv, wait.String())
	backend := model.NewClawBackend(reg, model.EventHooks{}, model.RetryPolicy{}, model.WithInbox(binder))
	task := delegate.Task{NodeID: "judge", Model: "acp/test-model", UserPrompt: "Decide.", ToolMaxSteps: 6, WorkDir: run.workspace, Sandbox: run}
	var stopped atomic.Int64
	if cancelsTool || mode == "refused-call" {
		task.ToolDefs = []delegate.ToolDef{{
			Name: "bash", Description: "Run a command.",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"command":{"type":"string"}},"required":["command"]}`),
			Execute: func(context.Context, json.RawMessage) (string, error) {
				t.Error("bash was executed on the launcher")
				return "", errors.New("launcher must not run the command")
			},
		}}
	}
	if cancelsTool {
		// The stop finds the runner inside its own command.
		go func() {
			for ctx.Err() == nil {
				if _, err := os.Stat(started); err == nil {
					if recorded {
						changed, err := s.UpdateRunOutcome(ctx, r.ID, store.RunStatusCancelled, "cancelled by operator", store.RunOutcomeMeta{Code: store.FailureCancelled}, []store.RunStatus{store.RunStatusRunning})
						if err != nil || !changed {
							t.Errorf("record the cancel: %v %v", changed, err)
						}
					}
					stopped.Store(time.Now().UnixNano())
					cancel()
					return
				}
				time.Sleep(5 * time.Millisecond)
			}
		}()
	}
	result, err := backend.Execute(ctx, task)
	if strings.HasPrefix(mode, "cancel-") {
		if mode == "cancel-call" {
			wantStatus = store.QueuedMessageStatusDelivered
		}
		if err == nil || ctx.Err() == nil || calls.Load() != 2 {
			t.Fatalf("expected cancellation on carrying call or ack, calls=%d err=%v", calls.Load(), err)
		}
		if cancelsTool && errtrack.IsAmbiguousEffect(err) {
			t.Fatalf("the cancel reads as an undecided effect: %v", err)
		}
		if cancelsTool && (stopped.Load() == 0 || time.Since(time.Unix(0, stopped.Load())) > 9*time.Second) {
			t.Fatalf("the runner did not stop its command: %v", err)
		}
	} else if mode == "refused-call" {
		if err == nil || ctx.Err() != nil || calls.Load() != 2 {
			t.Fatalf("expected the relay to refuse the third call, calls=%d err=%v", calls.Load(), err)
		}
	} else if err != nil || calls.Load() != wantCalls || result.Tokens != 13*int(wantCalls) || warnings.Load() != wantWarnings {
		t.Fatalf("calls=%d tokens=%d warnings=%d err=%v", calls.Load(), result.Tokens, warnings.Load(), err)
	}
	rows, err := s.ListQueuedMessages(context.WithoutCancel(ctx), r.ID)
	if err != nil || len(rows) != 1 || rows[0].Status != wantStatus {
		t.Fatalf("inbox settlement: %v %v", rows, err)
	}
}

// refusedAckStore fails the first acknowledgement.
type refusedAckStore struct {
	*store.FilesystemRunStore
	refused atomic.Bool
}

func (s *refusedAckStore) UpdateQueuedMessageStatus(ctx context.Context, runID, id string, status store.QueuedMessageStatus, expected ...store.QueuedMessageStatus) error {
	if status == store.QueuedMessageStatusConsumed && !s.refused.Swap(true) {
		return errors.New("no reachable servers")
	}
	return s.FilesystemRunStore.UpdateQueuedMessageStatus(ctx, runID, id, status, expected...)
}

// Cancel after the carrying call, just as the launcher starts its write.
type cancelAckStore struct {
	*store.FilesystemRunStore
	stop       context.CancelFunc
	generation context.Context
}

func (s *cancelAckStore) UpdateQueuedMessageStatus(ctx context.Context, runID, id string, status store.QueuedMessageStatus, expected ...store.QueuedMessageStatus) error {
	if status == store.QueuedMessageStatusConsumed {
		s.stop()
		<-s.generation.Done()
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	return s.FilesystemRunStore.UpdateQueuedMessageStatus(ctx, runID, id, status, expected...)
}
