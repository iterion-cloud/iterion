package runtime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/iterion-cloud/iterion/internal/envtrust"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/sandbox"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// The cloud sandbox requirement: in cloud mode a run that resolves no
// container sandbox — whatever its trust, its node kinds, its sandbox
// source — is refused before any node runs; a local run is unchanged.

// cloudMarkerWorkflow is a two-node program: a tool node whose command
// leaves a marker file on the host it runs on, then done. sb is the
// workflow's own sandbox block (nil = none declared).
func cloudMarkerWorkflow(marker string, sb *ir.SandboxSpec) *ir.Workflow {
	return &ir.Workflow{
		Name:  "cloud_marker",
		Entry: "touch",
		Nodes: map[string]ir.Node{
			"touch": &ir.ToolNode{BaseNode: ir.BaseNode{ID: "touch"}, Command: "touch '" + marker + "'"},
			"done":  &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}},
		},
		Edges:   []*ir.Edge{{From: "touch", To: "done"}},
		Schemas: map[string]*ir.Schema{}, Prompts: map[string]*ir.Prompt{},
		Vars: map[string]*ir.Var{}, Loops: map[string]*ir.Loop{},
		Sandbox: sb,
	}
}

// realToolEngine runs wf on the PRODUCTION tool executor: the tool node's
// command is a real process, so "nothing ran" is read on the filesystem.
func realToolEngine(t *testing.T, wf *ir.Workflow, s store.RunStore, opts ...EngineOption) *Engine {
	t.Helper()
	work := t.TempDir()
	exec := model.NewClawExecutor(model.NewRegistry(), wf, model.WithWorkDir(work))
	t.Cleanup(func() { _ = exec.Close() })
	return New(wf, s, exec, append([]EngineOption{WithLogger(iterlog.Nop()), WithWorkDir(work)}, opts...)...)
}

func mustNotExist(t *testing.T, path, what string) {
	t.Helper()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("%s: the tool node's marker exists (stat err=%v) — code ran on the host of a refused cloud run", what, err)
	}
}

func assertCloudRefusal(t *testing.T, s store.RunStore, runID string, err error) {
	t.Helper()
	var rtErr *RuntimeError
	if !errors.As(err, &rtErr) || rtErr.Code != store.FailureLaunchFailed {
		t.Fatalf("run = %v, want the typed launch refusal", err)
	}
	if !errors.Is(err, ErrCloudRunWithoutSandbox) {
		t.Fatalf("run = %v, want ErrCloudRunWithoutSandbox in the chain", err)
	}
	if !strings.Contains(rtErr.Hint, "runner.sandbox.enabled") || !strings.Contains(rtErr.Hint, CloudSandboxRequiredEnvVar) {
		t.Errorf("hint %q does not name the remedy (runner.sandbox.enabled) and the hatch", rtErr.Hint)
	}
	got, lerr := s.LoadRun(context.Background(), runID)
	if lerr != nil {
		t.Fatal(lerr)
	}
	if got.Admission == nil || got.Admission.Decision != "denied" || got.Admission.Code != "cloud_without_sandbox" {
		t.Fatalf("admission = %+v, want a durable cloud_without_sandbox denial", got.Admission)
	}
}

// TestCloudRunWithoutSandboxIsRefusedBeforeAnyNode covers every way a cloud
// run resolves no container: the chart's override, the global default, the
// bot's own `sandbox: none`, an auto sandbox no driver serves, and each
// trust the guard must not read. The tool node's command never runs.
func TestCloudRunWithoutSandboxIsRefusedBeforeAnyNode(t *testing.T) {
	t.Setenv("ITERION_MODE", "local") // pin the factory's preference order
	cases := []struct {
		name     string
		sb       *ir.SandboxSpec
		override string
		global   string
		trust    store.RunTrust
	}{
		{name: "override none (chart runner.sandbox.enabled=false)", sb: &ir.SandboxSpec{Mode: "auto"}, override: "none"},
		{name: "global default none, no workflow block", global: "none"},
		{name: "no sandbox configuration at all"},
		{name: "workflow sandbox none (per bot)", sb: &ir.SandboxSpec{Mode: "none"}, global: "auto"},
		{name: "auto with no usable driver", sb: &ir.SandboxSpec{Mode: "auto"}},
		{name: "trust zero value (trusted)", override: "none", trust: store.RunTrustDefault},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			s := tmpStore(t)
			run, err := s.CreateRun(ctx, "cloud-refused", "cloud_marker", nil)
			if err != nil {
				t.Fatal(err)
			}
			run.Trust = tc.trust
			if err := s.SaveRun(ctx, run); err != nil {
				t.Fatal(err)
			}
			marker := filepath.Join(t.TempDir(), "ran")
			eng := realToolEngine(t, cloudMarkerWorkflow(marker, tc.sb), s,
				WithCloudExecution(true),
				WithSandboxOverride(tc.override),
				WithSandboxDefault(tc.global),
				WithSandboxDrivers(driverlessHostRegistry()))
			runErr := eng.Run(ctx, run.ID, nil)
			assertCloudRefusal(t, s, run.ID, runErr)
			mustNotExist(t, marker, tc.name)
			if got := mustLoadRun(t, s, run.ID); got.Status != store.RunStatusFailed {
				t.Fatalf("status = %s, want failed", got.Status)
			}
		})
	}
}

// recordingExecutor fails the test on any node execution: whatever the
// node's driver (claw agent, claude_code agent, tool command, tool script),
// a refused cloud run must never reach the executor.
type recordingExecutor struct {
	*stubExecutor
	mu    sync.Mutex
	calls []string
}

func (r *recordingExecutor) Execute(ctx context.Context, node ir.Node, input map[string]any) (map[string]any, error) {
	r.mu.Lock()
	r.calls = append(r.calls, node.NodeID())
	r.mu.Unlock()
	return r.stubExecutor.Execute(ctx, node, input)
}

// TestCloudRunWithoutSandboxReachesNoDriver is the per-driver row: an agent
// on claw, an agent on the claude_code bridge, a tool `script:` node and a
// judge — none is handed to the executor.
func TestCloudRunWithoutSandboxReachesNoDriver(t *testing.T) {
	t.Setenv("ITERION_MODE", "local")
	nodes := map[string]ir.Node{
		"claw":        &ir.AgentNode{BaseNode: ir.BaseNode{ID: "claw"}, LLMFields: ir.LLMFields{Backend: "claw"}},
		"claude_code": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "claude_code"}, LLMFields: ir.LLMFields{Backend: "claude_code"}},
		"script":      &ir.ToolNode{BaseNode: ir.BaseNode{ID: "script"}, Script: "true", Language: "sh"},
		"judge":       &ir.JudgeNode{BaseNode: ir.BaseNode{ID: "judge"}},
	}
	for id, node := range nodes {
		t.Run(id, func(t *testing.T) {
			ctx := context.Background()
			s := tmpStore(t)
			run, err := s.CreateRun(ctx, "cloud-driver", "cloud_driver", nil)
			if err != nil {
				t.Fatal(err)
			}
			wf := &ir.Workflow{
				Name: "cloud_driver", Entry: id,
				Nodes:   map[string]ir.Node{id: node, "done": &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}}},
				Edges:   []*ir.Edge{{From: id, To: "done"}},
				Schemas: map[string]*ir.Schema{}, Prompts: map[string]*ir.Prompt{},
				Vars: map[string]*ir.Var{}, Loops: map[string]*ir.Loop{},
			}
			rec := &recordingExecutor{stubExecutor: newStubExecutor()}
			eng := New(wf, s, rec, WithLogger(iterlog.Nop()), WithWorkDir(t.TempDir()),
				WithCloudExecution(true), WithSandboxOverride("none"), WithSandboxDrivers(driverlessHostRegistry()))
			assertCloudRefusal(t, s, run.ID, eng.Run(ctx, run.ID, nil))
			if len(rec.calls) != 0 {
				t.Fatalf("executor reached for %v — a refused cloud run handed a node to its driver", rec.calls)
			}
		})
	}
}

// TestCloudResumeWithoutSandboxIsRefused: the resume boundary is judged too,
// and the run keeps its resumable status.
func TestCloudResumeWithoutSandboxIsRefused(t *testing.T) {
	t.Setenv("ITERION_MODE", "local")
	ctx := context.Background()
	s := tmpStore(t)
	run, err := s.CreateRun(ctx, "cloud-resume", "cloud_marker", nil)
	if err != nil {
		t.Fatal(err)
	}
	run.Status = store.RunStatusFailedResumable
	if err := s.SaveRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "ran")
	eng := realToolEngine(t, cloudMarkerWorkflow(marker, nil), s,
		WithCloudExecution(true), WithSandboxOverride("none"), WithSandboxDrivers(driverlessHostRegistry()))
	err = eng.Resume(ctx, run.ID, nil)
	if !errors.Is(err, ErrCloudRunWithoutSandbox) {
		t.Fatalf("resume = %v, want the cloud sandbox refusal", err)
	}
	mustNotExist(t, marker, "resume")
	got := mustLoadRun(t, s, run.ID)
	if got.Admission == nil || got.Admission.Code != "cloud_without_sandbox" {
		t.Fatalf("admission = %+v, want the resume refused at admission (cloud_without_sandbox), before any claim", got.Admission)
	}
	if got.Status != store.RunStatusFailedResumable {
		t.Fatalf("status = %s, want failed_resumable — a refused resume leaves the run as it was", got.Status)
	}
}

// TestLocalRunWithoutSandboxStillExecutes is the witness: the same program,
// the same override, local mode — the command runs and the run finishes.
func TestLocalRunWithoutSandboxStillExecutes(t *testing.T) {
	t.Setenv("ITERION_MODE", "local")
	ctx := context.Background()
	s := tmpStore(t)
	run, err := s.CreateRun(ctx, "local-runs", "cloud_marker", nil)
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "ran")
	eng := realToolEngine(t, cloudMarkerWorkflow(marker, nil), s,
		WithCloudExecution(false), WithSandboxOverride("none"), WithSandboxDrivers(driverlessHostRegistry()))
	if err := eng.Run(ctx, run.ID, nil); err != nil {
		t.Fatalf("a local unsandboxed run was refused: %v", err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("the local run's tool node did not run: %v", err)
	}
	if got := mustLoadRun(t, s, run.ID); got.Status != store.RunStatusFinished {
		t.Fatalf("status = %s, want finished", got.Status)
	}
}

// TestCloudRunWithSandboxIsAdmitted is the cloud witness: a run whose
// sandbox starts on a real (fixture) driver executes.
func TestCloudRunWithSandboxIsAdmitted(t *testing.T) {
	t.Setenv("ITERION_MODE", "local")
	ctx := context.Background()
	s := tmpStore(t)
	run, err := s.CreateRun(ctx, "cloud-sandboxed", "scratch_bank", nil)
	if err != nil {
		t.Fatal(err)
	}
	exec := newStubExecutor()
	ran := false
	exec.on("measure", func(map[string]any) (map[string]any, error) { ran = true; return map[string]any{}, nil })
	wf := scratchWorkflow()
	wf.Nodes = map[string]ir.Node{"measure": wf.Nodes["measure"], "done": wf.Nodes["done"]}
	wf.Edges = []*ir.Edge{{From: "measure", To: "done"}}
	d := &podDriver{root: t.TempDir()}
	eng := New(wf, s, exec, WithLogger(iterlog.Nop()), WithWorkDir(t.TempDir()), WithCloudExecution(true),
		WithSandboxDrivers(map[string]sandbox.DriverConstructor{"docker": func() (sandbox.Driver, error) { return d, nil }}))
	if err := eng.Run(ctx, run.ID, nil); err != nil {
		t.Fatalf("a sandboxed cloud run was refused: %v", err)
	}
	if !ran {
		t.Fatal("the sandboxed cloud run's node did not execute")
	}
}

// TestCloudSandboxStartRefusesWhatDidNotStart isolates the use-time guard:
// admission is not asked (startSandbox is driven directly), the workflow
// resolves no sandbox, and the start itself refuses in cloud mode.
func TestCloudSandboxStartRefusesWhatDidNotStart(t *testing.T) {
	t.Setenv("ITERION_MODE", "local")
	s := tmpStore(t)
	if _, err := s.CreateRun(context.Background(), "start-only", "cloud_marker", nil); err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	marker := filepath.Join(t.TempDir(), "ran")
	e := New(cloudMarkerWorkflow(marker, &ir.SandboxSpec{Mode: "none"}), s, newStubExecutor(),
		WithLogger(iterlog.Nop()), WithWorkDir(work), WithCloudExecution(true), WithSandboxDrivers(driverlessHostRegistry()))
	cleanup, err := e.startSandbox(context.Background(), "start-only", work, "", nil)
	if cleanup != nil {
		defer cleanup()
	}
	if !errors.Is(err, ErrCloudRunWithoutSandbox) {
		t.Fatalf("startSandbox = %v, want the cloud sandbox refusal of what did not start", err)
	}
	if e.sandboxSettled {
		t.Fatal("the engine settled on no sandbox — the refusal must come before the run is pinned to the host")
	}
}

// TestCloudSandboxHatchLiftsTheRequirement: the operator's explicit hatch
// lets the unsandboxed cloud run execute.
func TestCloudSandboxHatchLiftsTheRequirement(t *testing.T) {
	t.Setenv("ITERION_MODE", "local")
	t.Setenv(CloudSandboxRequiredEnvVar, "off")
	ctx := context.Background()
	s := tmpStore(t)
	run, err := s.CreateRun(ctx, "cloud-hatch", "cloud_marker", nil)
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "ran")
	eng := realToolEngine(t, cloudMarkerWorkflow(marker, nil), s,
		WithCloudExecution(true), WithSandboxOverride("none"), WithSandboxDrivers(driverlessHostRegistry()))
	if err := eng.Run(ctx, run.ID, nil); err != nil {
		t.Fatalf("%s=off did not lift the requirement: %v", CloudSandboxRequiredEnvVar, err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("the hatched run's tool node did not run: %v", err)
	}
}

// TestCloudSandboxHatchPlantedByDotEnvIsIgnored: a `.env` cannot lift it.
func TestCloudSandboxHatchPlantedByDotEnvIsIgnored(t *testing.T) {
	t.Setenv("ITERION_MODE", "local")
	t.Setenv(CloudSandboxRequiredEnvVar, "off")
	envtrust.MarkPlantedForTest(t, CloudSandboxRequiredEnvVar)
	ctx := context.Background()
	s := tmpStore(t)
	run, err := s.CreateRun(ctx, "cloud-planted", "cloud_marker", nil)
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "ran")
	eng := realToolEngine(t, cloudMarkerWorkflow(marker, nil), s,
		WithCloudExecution(true), WithSandboxOverride("none"), WithSandboxDrivers(driverlessHostRegistry()))
	assertCloudRefusal(t, s, run.ID, eng.Run(ctx, run.ID, nil))
	mustNotExist(t, marker, "planted hatch")
}

// TestSetCloudExecutionReachesEnginesWithoutTheOption: the process-level
// mode the runner sets at boot reaches an engine built with no option —
// the shape of every claimed run, resume and sub-bot child. Sequential on
// purpose: it flips process state and restores it.
func TestSetCloudExecutionReachesEnginesWithoutTheOption(t *testing.T) {
	t.Setenv("ITERION_MODE", "local")
	SetCloudExecution(true)
	t.Cleanup(func() { SetCloudExecution(false) })
	ctx := context.Background()
	s := tmpStore(t)
	run, err := s.CreateRun(ctx, "cloud-process", "cloud_marker", nil)
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "ran")
	eng := realToolEngine(t, cloudMarkerWorkflow(marker, nil), s,
		WithSandboxOverride("none"), WithSandboxDrivers(driverlessHostRegistry()))
	assertCloudRefusal(t, s, run.ID, eng.Run(ctx, run.ID, nil))
	mustNotExist(t, marker, "process-level cloud mode")
}

func TestCheckCloudSandboxCapable(t *testing.T) {
	t.Setenv("ITERION_MODE", "local")
	working := map[string]sandbox.DriverConstructor{
		"docker": func() (sandbox.Driver, error) { return &podDriver{root: t.TempDir()}, nil },
	}
	t.Run("override none refuses", func(t *testing.T) {
		err := CheckCloudSandboxCapable("none", "auto", working, nil)
		if !errors.Is(err, ErrCloudRunWithoutSandbox) || !strings.Contains(err.Error(), "ITERION_SANDBOX_OVERRIDE=none") {
			t.Fatalf("err = %v, want the override refusal", err)
		}
	})
	t.Run("no usable driver refuses", func(t *testing.T) {
		err := CheckCloudSandboxCapable("", "auto", driverlessHostRegistry(), nil)
		if !errors.Is(err, ErrCloudRunWithoutSandbox) || !strings.Contains(err.Error(), "no container sandbox driver") {
			t.Fatalf("err = %v, want the driverless refusal", err)
		}
	})
	t.Run("working driver starts", func(t *testing.T) {
		if err := CheckCloudSandboxCapable("", "auto", working, nil); err != nil {
			t.Fatalf("a runner with a working driver was refused: %v", err)
		}
	})
	t.Run("default none warns", func(t *testing.T) {
		var warned []string
		err := CheckCloudSandboxCapable("", "none", working, func(f string, a ...any) { warned = append(warned, f) })
		if err != nil || len(warned) != 1 {
			t.Fatalf("err=%v warned=%v, want a start with one warning", err, warned)
		}
	})
	t.Run("hatch off starts", func(t *testing.T) {
		t.Setenv(CloudSandboxRequiredEnvVar, "off")
		if err := CheckCloudSandboxCapable("none", "auto", driverlessHostRegistry(), nil); err != nil {
			t.Fatalf("%s=off did not lift the boot check: %v", CloudSandboxRequiredEnvVar, err)
		}
	})
}
