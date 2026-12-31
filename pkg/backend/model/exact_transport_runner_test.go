package model

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/sandbox"
)

// The sandbox double of the exact-transport witnesses (ADR-181 P9b): no
// container, a sandbox whose runner is THIS test binary re-executed
// (TestMain answers exactRunnerDoubleCommand). The runner reads the task
// envelope the launcher wrote, as a runner of this tree does (an IOTask, so
// the exact task frame) or as a runner that predates the frame does (an
// IOTask type with no frame reader), runs the real claw backend in process
// on a scripted model, relays its observations through the real relay hooks
// (SandboxRelayHooks) and writes the real result envelope. Everything the
// launcher reads crosses the real wire: the task frame, the relayed events,
// the result and its announcement.

// exactRunnerDoubleCommand makes this test binary the double's runner:
// `<test binary> __exact-runner-double <mode> <dir>`.
const exactRunnerDoubleCommand = "__exact-runner-double"

// The double's runner modes.
const (
	// runnerOfThisTree reads the task envelope into a delegate.IOTask, as
	// cmd/iterion's runner does (unmarshalTaskEnvelope).
	runnerOfThisTree = "current"
	// runnerPredatingTheFrame reads it into an IOTask type that has no frame
	// reader: what a runner built before the exact task frame decodes into.
	runnerPredatingTheFrame = "predating"
)

// The files the double's runner writes under its dir.
const (
	// exactDoubleRan is written when the runner's backend resolves its model
	// client: the crossing reached a model call.
	exactDoubleRan = "ran"
	// exactDoubleProbeInput holds the raw input the in-container tool
	// received.
	exactDoubleProbeInput = "probe-input"
)

// The fixture (ADR-181 D8's parity proof): 2^53+1, the lexeme 1.10 and a
// nested tool input.
const (
	exactFixtureBig       = "9007199254740993"
	exactFixtureDec       = "1.10"
	exactFixtureToolInput = `{"query":{"n":9007199254740993,"d":1.10,"items":[9007199254740993]}}`
	exactFixtureAnswer    = `{"big":9007199254740993,"dec":1.10,"tool":{"input":{"n":9007199254740993,"d":1.10}}}`
	exactFixtureSchema    = `{"type":"object","properties":{"big":{"type":"integer"},"dec":{},"tool":{}},"required":["big","dec","tool"]}`
	exactProbeToolName    = "probe"
)

// exactFixtureTurns is the scripted model of the tool loop: it calls the
// probe with the nested tool input, then answers with the fixture.
func exactFixtureTurns() [][]api.StreamEvent {
	return [][]api.StreamEvent{
		toolUseEvents("tu_probe", exactProbeToolName, exactFixtureToolInput, 10, 5),
		textEvents(exactFixtureAnswer, 12, 7),
	}
}

// exactProbeTool records the raw input it is called with.
func exactProbeTool(path string) delegate.ToolDef {
	return delegate.ToolDef{
		Name:        exactProbeToolName,
		Description: "Records its input.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"query":{"type":"object"}}}`),
		Execute: func(_ context.Context, input json.RawMessage) (string, error) {
			if err := os.WriteFile(path, input, 0o600); err != nil {
				return "", err
			}
			return "probed", nil
		},
	}
}

// exactRunnerSandbox is the sandbox double: its runner is this test binary
// in the given mode, writing under dir.
type exactRunnerSandbox struct {
	mode, dir string
}

func (s *exactRunnerSandbox) Driver() string { return "exact-runner-double" }
func (s *exactRunnerSandbox) Command(ctx context.Context, argv []string, _ sandbox.ExecOpts) *exec.Cmd {
	return scriptedSpawn(ctx, argv, func() *exec.Cmd {
		return exec.CommandContext(ctx, os.Args[0], exactRunnerDoubleCommand, s.mode, s.dir) // #nosec G204 -- the test binary itself
	})
}
func (s *exactRunnerSandbox) Exec(context.Context, []string, sandbox.ExecOpts) (sandbox.ExecResult, error) {
	return sandbox.ExecResult{}, nil
}
func (s *exactRunnerSandbox) Cleanup(context.Context) error { return nil }

// runExactRunnerDouble is the double's runner, the part of cmd/iterion's
// runClawRunner a value crosses: the task envelope's decode, FromIOTask,
// the claw backend with the relay hooks, ToIOResult and the result envelope.
// The tools the launcher would proxy are replaced by one in-container tool,
// the probe; the model is scripted (exactFixtureTurns).
func runExactRunnerDouble(stdin io.Reader, stdout, stderr io.Writer, args []string) int {
	if len(args) != 2 {
		fmt.Fprintln(stderr, "exact runner double: want <mode> <dir>")
		return 2
	}
	mode, dir := args[0], args[1]
	reader := delegate.NewEnvelopeReader(stdin)
	writer := delegate.NewEnvelopeWriter(stdout)
	fatal := func(err error) int {
		if env, merr := delegate.NewResultEnvelope(delegate.IOResult{Error: err.Error()}); merr == nil {
			_ = writer.Write(env)
		}
		fmt.Fprintln(stderr, "exact runner double:", err)
		return 1
	}
	var taskEnv delegate.Envelope
	for {
		env, err := reader.Read()
		if err != nil {
			return fatal(fmt.Errorf("read pre-task envelope: %w", err))
		}
		if env.Type == delegate.EnvelopeTask {
			taskEnv = env
			break
		}
	}
	var ioTask delegate.IOTask
	switch mode {
	case runnerPredatingTheFrame:
		type predatingIOTask delegate.IOTask
		var old predatingIOTask
		if err := json.Unmarshal(taskEnv.Data, &old); err != nil {
			return fatal(fmt.Errorf("decode task envelope: %w", err))
		}
		ioTask = delegate.IOTask(old)
	case runnerOfThisTree:
		if err := json.Unmarshal(taskEnv.Data, &ioTask); err != nil {
			return fatal(fmt.Errorf("decode task envelope: %w", err))
		}
	default:
		return fatal(fmt.Errorf("unknown runner mode %q", mode))
	}
	task := delegate.FromIOTask(ioTask)
	task.Sandbox = nil
	task.HasTools = true
	task.ToolDefs = []delegate.ToolDef{exactProbeTool(filepath.Join(dir, exactDoubleProbeInput))}

	reg := NewRegistry()
	client := &scriptedClient{scripts: exactFixtureTurns()}
	reg.Register("test", func(string) (api.APIClient, error) {
		if err := os.WriteFile(filepath.Join(dir, exactDoubleRan), nil, 0o600); err != nil {
			return nil, err
		}
		return client, nil
	})
	hooks := SandboxRelayHooks(writer.Write, func(err error) { fmt.Fprintln(stderr, "exact runner double: relay:", err) })
	backend := NewClawBackend(reg, hooks, RetryPolicy{MaxAttempts: 1})
	result, err := backend.Execute(context.Background(), task)
	res := delegate.ToIOResult(result)
	if err != nil {
		res.Error = err.Error()
	}
	env, merr := delegate.NewResultEnvelope(res)
	if merr != nil {
		return fatal(merr)
	}
	if werr := writer.Write(env); werr != nil {
		fmt.Fprintln(stderr, "exact runner double: write result:", werr)
		return 1
	}
	if err != nil {
		fmt.Fprintln(stderr, "exact runner double:", err)
		return 1
	}
	return 0
}
