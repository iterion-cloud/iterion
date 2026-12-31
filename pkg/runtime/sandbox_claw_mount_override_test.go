package runtime

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/sandbox"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// claudeCodeWorkflow is the shape the override matters for: every node
// declares a CLI backend, so the raw IR says "no claw here".
func claudeCodeWorkflow() *ir.Workflow {
	return &ir.Workflow{Nodes: map[string]ir.Node{
		"implement": &ir.AgentNode{
			BaseNode:  ir.BaseNode{ID: "implement"},
			LLMFields: ir.LLMFields{Backend: "claude_code"},
		},
		"verdict": &ir.JudgeNode{
			BaseNode:  ir.BaseNode{ID: "verdict"},
			LLMFields: ir.LLMFields{Backend: "claude_code"},
		},
	}}
}

// executorWithOverrides builds the REAL executor the run would dispatch
// through, so the test exercises the same EffectiveBackendName chain
// production does instead of a hand-rolled stand-in.
func executorWithOverrides(wf *ir.Workflow, o model.ModelOverrides) effectiveBackendResolver {
	return model.NewClawExecutor(model.NewRegistry(), wf, model.WithModelOverrides(o))
}

// `--backend '*=claw'` is applied at dispatch and never folded into the
// IR, so a mount decision taken on the raw node backend leaves a
// claw-routed run with no in-container iterion binary — every node then
// dies on `exec: /usr/local/bin/iterion: no such file or directory`.
func TestContainsClawNode_HonoursTheLaunchBackendOverride(t *testing.T) {
	wf := claudeCodeWorkflow()
	if containsClawNode(wf, nil) {
		t.Fatal("without an override this workflow reaches no claw node")
	}

	var o model.ModelOverrides
	o.SetBackend("*", "claw")
	if !containsClawNode(wf, executorWithOverrides(wf, o)) {
		t.Fatal("under --backend '*=claw' every node runs on claw: the iterion binary MUST be mounted, or the first node dies with `exec: /usr/local/bin/iterion: no such file or directory`")
	}
}

// A selector narrower than "*" is honoured the same way: one claw node is
// enough to need the binary.
func TestContainsClawNode_HonoursAPerNodeBackendOverride(t *testing.T) {
	wf := claudeCodeWorkflow()
	var o model.ModelOverrides
	o.SetBackend("verdict", "claw")
	if !containsClawNode(wf, executorWithOverrides(wf, o)) {
		t.Fatal("a single overridden node is enough: it runs through the in-container claw runner like any other claw node")
	}
}

// Only work#rescue is pinned to claw. Both decisions must follow dispatch
// at sandbox startup, before a primary failure can advance the chain.
func TestSandboxClawMountFollowsRouteOverride(t *testing.T) {
	t.Setenv("ITERION_MODE", "local")
	t.Setenv("ITERION_BIN", fakeIterionBinary(t))
	for _, tc := range []struct {
		name, authored, pin string
		enabled, launchOnly bool
		wantEvents          int
	}{
		{"enabled", "", "claw", true, false, 1},
		{"disabled", "", "claw", false, false, 0},
		{"enabled at launch", "", "claw", true, true, 1},
		{"disabled at launch", "", "claw", false, true, 0},
		{"keep authored claw", "claw", "claude_code", true, false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wf := agentWorkflow("work", "claude_code", "")
			n := wf.Nodes["work"].(*ir.AgentNode)
			n.Model = "anthropic/claude-opus-5"
			n.Tools = []string{"read_file"}
			n.Fallbacks = []ir.Fallback{{
				Name: "rescue", Backend: tc.authored, Model: "anthropic/claude-sonnet-4-6", When: "vars.enabled",
			}}
			var o model.ModelOverrides
			o.SetBackend("work#rescue", tc.pin)
			resolver := model.NewClawExecutor(model.NewRegistry(), wf, model.WithModelOverrides(o))
			vars := map[string]any{"enabled": tc.enabled}
			var routes model.RouteView
			if tc.launchOnly {
				// startSandbox precedes pushExecutorVars. The launch's
				// value can open or close a gate over the executor's seed.
				resolver.SetVars(map[string]any{"enabled": !tc.enabled})
				routes = resolver.CredentialRouteView(wf)
				routes.Vars = vars
			} else {
				resolver.SetVars(vars)
			}

			d := &specCapturingDriver{hostBinds: true}
			events := 0
			_, err := resolveAndStartSandbox(t.Context(), SandboxParams{
				Workflow:          wf,
				RunID:             "run-claw-override",
				WorkspacePath:     t.TempDir(),
				RepoRoot:          t.TempDir(),
				DefaultImage:      stockSandboxRef,
				HostStateOverride: "none",
				EffectiveBackend:  resolver,
				Routes:            routes,
				Drivers: map[string]sandbox.DriverConstructor{
					"docker": func() (sandbox.Driver, error) { return d, nil },
				},
				Logger: iterlog.Nop(),
				EmitEvent: func(event store.EventType, _ map[string]any) error {
					if event == store.EventSandboxClawRoutedViaRunner {
						events++
					}
					return nil
				},
			})
			if !errors.Is(err, errCanaryStop) {
				t.Fatalf("expected driver Prepare, got %v", err)
			}
			if got, want := hasIterionBinaryMount(d.captured.Mounts), tc.wantEvents == 1; got != want {
				t.Errorf("iterion binary mounted = %t, want %t", got, want)
			}
			if events != tc.wantEvents {
				t.Errorf("sandbox_claw_routed_via_runner events = %d, want %d", events, tc.wantEvents)
			}
		})
	}
}

// The symmetric case: nodes declare claw, the operator overrides them onto
// claude_code. The mount is KEPT — the resolver reads HOST credentials,
// which need not match what the container resolves, and a missing binary
// is a hard mid-run death while a spare read-only bind costs nothing.
func TestContainsClawNode_KeepsTheMountWhenTheOverrideLeavesClaw(t *testing.T) {
	wf := &ir.Workflow{Nodes: map[string]ir.Node{
		"implement": &ir.AgentNode{
			BaseNode:  ir.BaseNode{ID: "implement"},
			LLMFields: ir.LLMFields{Backend: "claw"},
		},
	}}
	var o model.ModelOverrides
	o.SetBackend("*", "claude_code")
	if !containsClawNode(wf, executorWithOverrides(wf, o)) {
		t.Fatal("a declared claw node keeps its mount under an override away from claw: the decision is a UNION, never a narrowing")
	}
}

// The composition that actually matters: the spec the driver receives must
// carry the bind.
func TestAddClawBinaryMount_MountsUnderTheLaunchBackendOverride(t *testing.T) {
	bin := fakeIterionBinary(t)
	t.Setenv("ITERION_BIN", bin)

	wf := claudeCodeWorkflow()
	var o model.ModelOverrides
	o.SetBackend("*", "claw")

	spec := &sandbox.Spec{}
	addClawBinaryMount(spec, containsClawNode(wf, executorWithOverrides(wf, o)), nil)

	if !hasIterionBinaryMount(spec.Mounts) {
		t.Fatalf("mounts = %v, want a bind at /usr/local/bin/iterion — the claw runner has no binary to exec inside the container", spec.Mounts)
	}
	// The mount target and the tool-node env value (ITERION_ENGINE_BIN) are
	// ONE constant: a container path that drifts between the mount and the
	// value handed to bot scripts sends a reader to a file nothing placed.
	for _, m := range spec.Mounts {
		if strings.Contains(m, "target="+sandbox.EngineBinaryContainerPath+",") {
			return
		}
	}
	t.Fatalf("no mount targets sandbox.EngineBinaryContainerPath (%s): the tool-node env value and the bind target have drifted", sandbox.EngineBinaryContainerPath)
}

// fakeIterionBinary writes an executable ELF-headed file
// locateHostIterionBinary can find through ITERION_BIN and
// CheckEngineBinaryMountable accepts, so the mount assertion does not
// depend on the host having iterion installed.
func fakeIterionBinary(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "iterion")
	if err := os.WriteFile(p, []byte("\x7fELF\x02\x01\x01\x00stub"), 0o755); err != nil {
		t.Fatalf("write fake iterion binary: %v", err)
	}
	return p
}

func hasIterionBinaryMount(mounts []string) bool {
	for _, m := range mounts {
		if strings.Contains(m, "target=/usr/local/bin/iterion") {
			return true
		}
	}
	return false
}

// A node left on `backend: auto` is read on the route DISPATCH resolves, which
// is what docs/sandbox.md says decides the bind and the
// `sandbox_claw_routed_via_runner` event: the workflow's `default_backend:`
// answers step 2 of model.ClawExecutor.resolveBackendName, so such a node under
// a CLI default reaches no claw node at all.
//
// Reading `auto` as claw on the FIELD instead would bind the HOST's iterion
// read-only over the path the runner image bakes the binary at
// (sandbox.EngineBinaryContainerPath, handed to every sandboxed tool node as
// ITERION_ENGINE_BIN) for a run that never routes to claw — a non-static host
// build then dies in-container with `exec: /usr/local/bin/iterion: no such file
// or directory` (docs/agents/workflow/dogfood.md), and the event would claim a
// routing no node of the run takes.
func TestContainsClawNode_ReadsAnAutoNodeOnTheRouteDispatchResolves(t *testing.T) {
	for _, tc := range []struct {
		dflt string
		want bool
		why  string
	}{
		{
			dflt: "claude_code",
			want: false,
			why:  "dispatch routes the node onto claude_code, which runs no claw runner inside the container",
		},
		{
			dflt: "codex",
			want: false,
			why:  "dispatch routes the node onto codex, which runs no claw runner inside the container",
		},
		{
			dflt: "claw",
			want: true,
			why:  "dispatch routes the node onto claw, which execs `iterion __claw-runner` inside the container and needs the binary",
		},
	} {
		t.Run("default_backend "+tc.dflt, func(t *testing.T) {
			wf := &ir.Workflow{DefaultBackend: tc.dflt, Nodes: map[string]ir.Node{
				"implement": &ir.AgentNode{
					BaseNode:  ir.BaseNode{ID: "implement"},
					LLMFields: ir.LLMFields{Backend: "auto"},
				},
			}}
			resolver := model.NewClawExecutor(model.NewRegistry(), wf)
			if got := resolver.EffectiveBackendName(wf.Nodes["implement"]); got != tc.dflt {
				t.Fatalf("dispatch resolves the node onto %q, want %q: the reading below would answer for a route no run takes", got, tc.dflt)
			}
			if got := containsClawNode(wf, resolver); got != tc.want {
				t.Errorf("containsClawNode = %v, want %v: %s", got, tc.want, tc.why)
			}
		})
	}
}

// The final engine reading can resolve a model a launcher could not:
// the whole JSON input stays late when one leaf uses PROJECT_DIR.
func TestPinnedFallbackAfterEngineVars(t *testing.T) {
	wf := agentWorkflow("work", "claude_code", "claude_code")
	wf.Vars = map[string]*ir.Var{"rescue": {Name: "rescue", Type: ir.VarJSON}}
	n := wf.Nodes["work"].(*ir.AgentNode)
	n.Fallbacks = []ir.Fallback{{Name: "cheap", Model: "{{vars.rescue.model}}", When: "vars.rescue.enabled"}}
	var o model.ModelOverrides
	o.SetBackend("work#cheap", "claw")
	ex := model.NewClawExecutor(model.NewRegistry(), wf, model.WithModelOverrides(o))
	e := New(wf, tmpStore(t), ex, WithLogger(iterlog.Nop()), WithWorkDir(t.TempDir()))
	e.containerWorkspace = "/workspace"
	for _, tc := range []struct {
		input  string
		refuse bool
	}{
		{`{"enabled":true,"model":"","dir":"${PROJECT_DIR}"}`, true},
		{`{"enabled":false,"model":"","dir":"${PROJECT_DIR}"}`, false},
		{`{"enabled":true,"model":"anthropic/claude-sonnet-5","dir":"${PROJECT_DIR}"}`, false},
	} {
		run := &store.Run{ID: "final", FormatVersion: int(store.LegacyValueFormat)}
		_, err := e.startRunState(boundFormat(t, run.ID, store.LegacyValueFormat), run, map[string]any{"rescue": tc.input})
		if (err != nil) != tc.refuse || (err != nil && !strings.Contains(err.Error(), "work#cheap")) {
			t.Errorf("want refusal=%t, got %v", tc.refuse, err)
		}
	}
}

func TestPinnedFallbackKeepsExecutorSeed(t *testing.T) {
	wf := agentWorkflow("work", "claude_code", "claude_code")
	wf.Vars = map[string]*ir.Var{
		"enabled": {Name: "enabled", Type: ir.VarBool},
		"name":    {Name: "name", Type: ir.VarString},
	}
	n := wf.Nodes["work"].(*ir.AgentNode)
	n.Fallbacks = []ir.Fallback{{Name: "cheap", When: "vars.enabled", Model: "{{vars.name}}"}}
	var o model.ModelOverrides
	o.SetBackend("work#cheap", "claw")
	ex := model.NewClawExecutor(model.NewRegistry(), wf, model.WithModelOverrides(o))
	ex.SetLaunchVars(map[string]any{"enabled": "true", "name": "anthropic/claude-sonnet-5"})
	e := New(wf, tmpStore(t), ex, WithLogger(iterlog.Nop()), WithWorkDir(t.TempDir()))
	run := &store.Run{ID: "final", FormatVersion: int(store.LegacyValueFormat)}
	_, err := e.startRunState(boundFormat(t, run.ID, store.LegacyValueFormat), run, map[string]any{"name": ""})
	if err == nil || !strings.Contains(err.Error(), "work#cheap") {
		t.Fatalf("the seed enables the fallback and the engine clears its model: %v", err)
	}
	if got := ex.CredentialRouteView(wf).Vars["name"]; got != "anthropic/claude-sonnet-5" {
		t.Fatal("refusal changed the executor seed")
	}
}

func TestRecoveryMountUsesRunDefault(t *testing.T) {
	for _, tc := range []struct {
		authored, run string
		want          bool
	}{
		{"claude_code", "claw", true}, {"claw", "claude_code", false},
		{"claude_code", "{{vars.b}}", true},
	} {
		wf := agentWorkflow("work", "claude_code", tc.authored)
		wf.Vars = map[string]*ir.Var{"b": {Name: "b", Type: ir.VarString, Default: "claude_code", HasDefault: true}}
		wf.Nodes["work"] = &ir.ToolNode{
			BaseNode: ir.BaseNode{ID: "work"}, Policy: ir.PolicyRecover,
			Recovery: &ir.RecoverySpec{MaxAgentAttempts: 1, AgentTools: []string{"read_file"}},
		}
		var o model.ModelOverrides
		o.SetModel("work__recover", "anthropic/claude-sonnet-5")
		ex := model.NewClawExecutor(model.NewRegistry(), wf, model.WithModelOverrides(o), model.WithDefaultBackend(tc.run))
		p := SandboxParams{Workflow: wf, EffectiveBackend: ex, Routes: ex.CredentialRouteView(wf),
			runnerRoutes: model.RouteViewForDispatch(wf, o, nil, map[string]string{"b": "claw"}),
		}
		if got := p.needsClawRunner(); got != tc.want {
			t.Errorf("recovery under run default %s: mount=%v, want %v", tc.run, got, tc.want)
		}
	}
}

// The sandbox is planned before pushExecutorVars and before PROJECT_DIR
// names the container workspace. Use the real start path up to Prepare.
func TestSandboxClawMountBeforeExecutorVars(t *testing.T) {
	t.Setenv("ITERION_MODE", "local")
	t.Setenv("ITERION_BIN", fakeIterionBinary(t))
	for _, tc := range []struct {
		name   string
		format store.ValueFormat
		want   int
	}{
		{"exact", store.ExactValueFormat, 1},
		{"legacy", store.LegacyValueFormat, 0},
		{"constant false", store.LegacyValueFormat, 0},
		{"project", store.LegacyValueFormat, 1},
		{"recovery", store.LegacyValueFormat, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wf := agentWorkflow("work", "claude_code", "claude_code")
			n := wf.Nodes["work"].(*ir.AgentNode)
			n.Model = "anthropic/claude-opus-5"
			n.Tools = []string{"read_file"}
			wf.Vars = map[string]*ir.Var{"n": {Name: "n", Type: ir.VarJSON}}
			inputs := map[string]any{"n": "9007199254740993"}
			var o model.ModelOverrides
			if tc.name == "recovery" {
				wf.Nodes["work"] = &ir.ToolNode{
					BaseNode: ir.BaseNode{ID: "work"}, Policy: ir.PolicyRecover,
					Recovery: &ir.RecoverySpec{MaxAgentAttempts: 1, AgentTools: []string{"read_file"}, Model: n.Model},
				}
				o.SetBackend("work__recover", "claw")
			} else {
				gate := "vars.n > 9007199254740992"
				if tc.name == "constant false" {
					gate = "false"
				}
				if tc.name == "project" {
					wf.Sandbox = &ir.SandboxSpec{Mode: "inline", Image: stockSandboxRef, WorkspaceFolder: "/workspace"}
					wf.Vars = map[string]*ir.Var{"dir": {Name: "dir", Type: ir.VarString, Default: "file:${PROJECT_DIR}", HasDefault: true}}
					inputs = nil
					gate = `vars.dir == "file:/workspace"`
				}
				n.Fallbacks = []ir.Fallback{{Name: "rescue", Model: "anthropic/claude-sonnet-4-6", When: gate}}
				o.SetBackend("work#rescue", "claw")
			}
			const id = "run-claw-plan"
			ctx := boundFormat(t, id, tc.format)
			s := tmpStore(t)
			if _, err := store.CreateRunWithValueFormat(ctx, s, store.RunCreateSpec{ID: id, WorkflowName: wf.Name, Inputs: inputs, Format: tc.format}); err != nil {
				t.Fatal(err)
			}
			d := &specCapturingDriver{hostBinds: true}
			ex := model.NewClawExecutor(model.NewRegistry(), wf, model.WithModelOverrides(o))
			e := New(wf, s, ex, WithLogger(iterlog.Nop()), WithWorkDir(t.TempDir()),
				WithSandboxHostStateOverride("none"), WithSandboxDefaultImage(stockSandboxRef),
				WithSandboxDrivers(map[string]sandbox.DriverConstructor{"docker": func() (sandbox.Driver, error) { return d, nil }}))
			cleanup, err := e.startSandbox(ctx, id, e.workDir, "", inputs)
			defer cleanup()
			if !errors.Is(err, errCanaryStop) {
				t.Fatalf("expected driver Prepare, got %v", err)
			}
			events, err := s.LoadEvents(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			got := 0
			for _, event := range events {
				if event.Type == store.EventSandboxClawRoutedViaRunner {
					got++
				}
			}
			if mounted := hasIterionBinaryMount(d.captured.Mounts); mounted != (tc.want == 1) || got != tc.want {
				t.Errorf("mounted = %v, events = %d, want %v and %d", mounted, got, tc.want == 1, tc.want)
			}
		})
	}
}
