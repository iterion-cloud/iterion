package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/backend/permission"
	"github.com/iterion-cloud/iterion/pkg/sandbox"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// The runner's own refusals in an Exact run (ADR-181 P9b): a runner that
// read the exact task frame and then refused the task before running it
// announces the contract it read on that refusal
// (delegate.IOResult.ValueFormat), so the launcher reports the refusal and
// its exit status as a legacy run does. A runner that read no exact task
// frame — an image that predates the frame, a refusal before the task
// arrived, a frame naming another version — announces nothing, which the
// launcher of an Exact run refuses as the image's missing capability.

// Every refusal the runner makes after it read the task announces the
// contract it read the task under, and a refusal before any task announces
// nothing. The table drives each post-task refusal site a test can reach
// (the launcher markers, the rebuilt policy, the tool placement) and
// pre-task refusals (decode, version and marker shapes), each with the task
// read legacy and exact. A legacy refusal is the bare error a refusal has
// always been.
func TestClawRunnerRefusalAnnouncesTheContractOfTheTaskItRead(t *testing.T) {
	envelope := func(build func() (delegate.Envelope, error)) []delegate.Envelope {
		t.Helper()
		env, err := build()
		if err != nil {
			t.Fatal(err)
		}
		return []delegate.Envelope{env}
	}
	policy := func(cfg permission.PolicyConfig) []delegate.Envelope {
		return envelope(func() (delegate.Envelope, error) { return delegate.NewPermissionPolicyEnvelope(cfg) })
	}
	const vendorModel = "test/test-model"
	for _, row := range []struct {
		name     string
		preTask  []delegate.Envelope
		task     delegate.IOTask
		cause    string
		readTask bool
	}{
		{
			name:  "a gateway task without the gateway marker",
			task:  delegate.IOTask{NodeID: "n", Model: "openai_compatible/team/m"},
			cause: "without the gateway capability marker", readTask: true,
		},
		{
			name:  "a codemode state task without its marker",
			task:  delegate.IOTask{NodeID: "n", Model: vendorModel, Codemode: true, CodemodeState: true},
			cause: "codemode state v1 capability marker and task disagree", readTask: true,
		},
		{
			name: "a workspace trust the task contradicts",
			preTask: envelope(func() (delegate.Envelope, error) {
				return delegate.NewWorkspaceTrustEnvelope(store.RunTrustFork)
			}),
			task:  delegate.IOTask{NodeID: "n", Model: vendorModel},
			cause: "workspace trust mismatch", readTask: true,
		},
		{
			name:    "a permission policy the runner cannot rebuild",
			preTask: policy(permission.PolicyConfig{Mode: "no-such-mode"}),
			task:    delegate.IOTask{NodeID: "n", Model: vendorModel},
			cause:   "rebuild permission policy", readTask: true,
		},
		{
			name:    "an ask policy without the approval channel",
			preTask: policy(permission.PolicyConfig{Mode: "deny", Ask: []string{"WebFetch(*)"}}),
			task:    delegate.IOTask{NodeID: "n", Model: vendorModel},
			cause:   "did not announce the approval channel", readTask: true,
		},
		{
			name:  "a tool the runner cannot place",
			task:  delegate.IOTask{NodeID: "n", Model: vendorModel, ToolDefs: []delegate.IOToolDef{{Name: "lsp"}}},
			cause: "cannot be executed by a sandboxed runner", readTask: true,
		},
		{
			name:    "a permission policy envelope that does not decode",
			preTask: []delegate.Envelope{{Type: delegate.EnvelopePermissionPolicy, Data: json.RawMessage(`"not-an-object"`)}},
			task:    delegate.IOTask{NodeID: "n", Model: vendorModel},
			cause:   "decode permission_policy envelope",
		},
		{
			name:    "a workspace trust envelope that does not decode",
			preTask: []delegate.Envelope{{Type: delegate.EnvelopeWorkspaceTrust, Data: json.RawMessage(`"not-an-object"`)}},
			task:    delegate.IOTask{NodeID: "n", Model: vendorModel},
			cause:   "decode workspace_trust envelope",
		},
		{
			name:    "an approval channel envelope that does not decode",
			preTask: []delegate.Envelope{{Type: delegate.EnvelopeApprovalChannel, Data: json.RawMessage(`"not-an-object"`)}},
			task:    delegate.IOTask{NodeID: "n", Model: vendorModel},
			cause:   "decode approval_channel envelope",
		},
		{
			name:    "an invalid codemode state capability marker",
			preTask: []delegate.Envelope{{Type: delegate.EnvelopeCodemodeStateV1, ID: "x"}},
			task:    delegate.IOTask{NodeID: "n", Model: vendorModel},
			cause:   "invalid codemode state v1 capability marker",
		},
		{
			name:    "an unexpected envelope before the task",
			preTask: []delegate.Envelope{{Type: "no-such-envelope"}},
			task:    delegate.IOTask{NodeID: "n", Model: vendorModel},
			cause:   "unexpected envelope",
		},
		{
			name:    "an approval channel of another version",
			preTask: []delegate.Envelope{{Type: delegate.EnvelopeApprovalChannel, Data: json.RawMessage(`{"version":99}`)}},
			task:    delegate.IOTask{NodeID: "n", Model: vendorModel},
			cause:   "approval channel version 99",
		},
	} {
		for _, values := range []delegate.ValueContract{{}, delegate.ExactValueContract()} {
			t.Run(row.name+"/"+values.String(), func(t *testing.T) {
				task := row.task
				task.Values = values
				res := driveClawRunner(t, row.preTask, task)
				if !strings.Contains(res.Error, row.cause) {
					t.Fatalf("the runner answered %q, want its refusal naming %q", res.Error, row.cause)
				}
				if got, want := res.AnnouncesExactValues(), row.readTask && values.Exact(); got != want {
					t.Fatalf("the refusal announces the exact contract: %t, want %t (value_format %d)", got, want, res.ValueFormat)
				}
				if !res.AnnouncesExactValues() {
					if bare := (delegate.IOResult{Error: res.Error}); !reflect.DeepEqual(res, bare) {
						t.Errorf("the refusal reads %+v, want the bare error %+v", res, bare)
					}
				}
			})
		}
	}
}

// driveClawRunnerRawTask runs the real runner on one raw task envelope and
// returns the terminal result it writes.
func driveClawRunnerRawTask(t *testing.T, raw string) delegate.IOResult {
	t.Helper()
	stdinR, stdinW := io.Pipe()
	stdoutR, stdoutW := io.Pipe()
	var stderr bytes.Buffer
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = runClawRunner(context.Background(), stdinR, stdoutW, &stderr)
		_ = stdoutW.Close()
	}()
	go func() {
		_ = delegate.NewEnvelopeWriter(stdinW).Write(delegate.Envelope{Type: delegate.EnvelopeTask, Data: json.RawMessage(raw)})
		_ = stdinW.Close()
	}()
	env, err := delegate.NewEnvelopeReader(stdoutR).Read()
	if err != nil {
		t.Fatalf("the runner wrote no result for %s: %v (stderr %s)", raw, err, stderr.String())
	}
	var res delegate.IOResult
	if err := json.Unmarshal(env.Data, &res); err != nil {
		t.Fatalf("the runner's result %s does not decode: %v", env.Data, err)
	}
	<-done
	return res
}

// A task frame that names the exact version but is malformed still announces
// the exact contract on the refusal, so its cause and exit status reach the
// node as a legacy run reports them, never relabelled as an image lacking
// the capability. A frame naming another version, and a malformed legacy
// task object, announce nothing and stay the bare error.
func TestClawRunnerRefusalOfAMalformedTaskAnnouncesItsContract(t *testing.T) {
	for _, row := range []struct {
		name      string
		raw       string
		cause     string
		announces bool
	}{
		{
			name:      "an exact task frame whose body does not decode",
			raw:       `["iterion.exact-task/1",{"node_id":123}]`,
			cause:     "decode the exact task",
			announces: true,
		},
		{
			name:      "an exact task frame without its body",
			raw:       `["iterion.exact-task/1"]`,
			cause:     "a task frame is [version, task], got 1 elements",
			announces: true,
		},
		{
			name:      "an exact task frame with extra elements",
			raw:       `["iterion.exact-task/1",{"node_id":"n"},"extra"]`,
			cause:     "a task frame is [version, task], got 3 elements",
			announces: true,
		},
		{
			name:      "a task frame of another version",
			raw:       `["iterion.exact-task/2",{}]`,
			cause:     `task frame "iterion.exact-task/2" is not "iterion.exact-task/1"`,
			announces: false,
		},
		{
			name:      "a task frame whose version is not a string",
			raw:       `[1,{}]`,
			cause:     "a task frame is [version, task], got 2 elements",
			announces: false,
		},
		{
			name:      "a legacy task object whose body does not decode",
			raw:       `{"node_id":123}`,
			cause:     "cannot unmarshal number",
			announces: false,
		},
	} {
		t.Run(row.name, func(t *testing.T) {
			res := driveClawRunnerRawTask(t, row.raw)
			if !strings.Contains(res.Error, row.cause) {
				t.Fatalf("the runner answered %q, want its refusal naming %q", res.Error, row.cause)
			}
			if got := res.AnnouncesExactValues(); got != row.announces {
				t.Fatalf("the refusal announces the exact contract: %t, want %t (value_format %d)", got, row.announces, res.ValueFormat)
			}
			if !row.announces {
				if bare := (delegate.IOResult{Error: res.Error}); !reflect.DeepEqual(res, bare) {
					t.Errorf("the refusal reads %+v, want the bare error %+v", res, bare)
				}
			}
		})
	}
}

// refusalHelperEnv makes this test binary the runner of
// TestAnExactRunKeepsTheSandboxRunnersOwnRefusal.
const refusalHelperEnv = "CLAW_RUNNER_REFUSAL_HELPER"

// TestClawRunnerRefusalHelperProcess is the sandboxed runner of the crossing
// below: the real runClawRunner on this process's stdio, exiting as the
// iterion binary does on a command's error. Ahead of what the launcher sends
// it reads a workspace trust announcement the task contradicts — a launcher
// it disagrees with — so it reads the task and refuses it before running it.
// A no-op in a normal test run.
func TestClawRunnerRefusalHelperProcess(t *testing.T) {
	if os.Getenv(refusalHelperEnv) != "1" {
		t.Skip("helper process")
	}
	announce, err := delegate.NewWorkspaceTrustEnvelope(store.RunTrustFork)
	if err != nil {
		t.Fatal(err)
	}
	var ahead bytes.Buffer
	if err := delegate.NewEnvelopeWriter(&ahead).Write(announce); err != nil {
		t.Fatal(err)
	}
	if err := runClawRunner(context.Background(), io.MultiReader(&ahead, os.Stdin), os.Stdout, os.Stderr); err != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

// refusingRunnerSandbox is the sandbox double of the crossing: its runner is
// this test binary re-executed as TestClawRunnerRefusalHelperProcess.
type refusingRunnerSandbox struct{}

func (refusingRunnerSandbox) Driver() string { return "refusing-runner-double" }
func (refusingRunnerSandbox) Command(ctx context.Context, argv []string, _ sandbox.ExecOpts) *exec.Cmd {
	if n := len(argv); n < 2 || argv[n-2] != "iterion" || argv[n-1] != "__claw-runner" {
		return exec.CommandContext(ctx, "false")
	}
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestClawRunnerRefusalHelperProcess$") // #nosec G204 -- the test binary itself
	cmd.Env = append(os.Environ(), refusalHelperEnv+"=1")
	return cmd
}
func (refusingRunnerSandbox) Exec(context.Context, []string, sandbox.ExecOpts) (sandbox.ExecResult, error) {
	return sandbox.ExecResult{}, nil
}
func (refusingRunnerSandbox) Cleanup(context.Context) error { return nil }

// A sandboxed runner that read an Exact run's task and refused it before
// running it is reported as it refused: its cause and its exit status reach
// the node exactly as a legacy run reports them, never relabelled as an
// image that cannot carry the run's values. The crossing is the real
// launcher (model.ClawBackend) and the real runner (runClawRunner, this test
// binary re-executed).
func TestAnExactRunKeepsTheSandboxRunnersOwnRefusal(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TMPDIR", t.TempDir())
	reported := make(map[string]string, 2)
	for _, values := range []delegate.ValueContract{{}, delegate.ExactValueContract()} {
		t.Run(values.String(), func(t *testing.T) {
			b := model.NewClawBackend(model.NewRegistry(), model.EventHooks{}, model.RetryPolicy{MaxAttempts: 1})
			_, err := b.Execute(context.Background(), delegate.Task{
				NodeID: "n", Model: "test/test-model", UserPrompt: "go", WorkDir: t.TempDir(),
				Values:  values,
				Sandbox: refusingRunnerSandbox{},
			})
			var unsupported *delegate.ErrCapabilityUnsupported
			if errors.As(err, &unsupported) {
				t.Fatalf("the runner's own refusal was relabelled as the image's missing capability: %v", err)
			}
			if err == nil || !strings.Contains(err.Error(), "workspace trust mismatch") {
				t.Fatalf("the crossing answered %v, want the runner's own refusal", err)
			}
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 1 {
				t.Fatalf("the crossing's error %v does not carry the runner's exit status 1", err)
			}
			reported[values.String()] = err.Error()
		})
	}
	if reported["exact"] != reported["legacy"] {
		t.Errorf("an Exact run reports the refusal as %q, a legacy run as %q: want the same report", reported["exact"], reported["legacy"])
	}
}
