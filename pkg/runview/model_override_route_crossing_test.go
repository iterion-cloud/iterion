package runview

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/llmroute"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/sandbox"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// A route-scoped cell's `backend:` re-pins an authored `fallbacks:` route,
// so it meets the refusals the compiler gives the same route written in the
// `.bot` (C176, C135, C173): at launch on the folded list, at the write screen as
// a warning.

const routeCrossingTail = `
prompt p:
  hi

workflow w:
  entry: x
  x -> done
`

// routeCrossingSnapshot is a routing block as a launch stores it:
// validated by the write surfaces' validator, resolved at one level.
func routeCrossingSnapshot(t *testing.T, cells ...llmroute.Override) *store.RunLLMRoutePolicy {
	t.Helper()
	block := llmroute.Policy{Overrides: cells}
	if err := llmroute.Validate(block); err != nil {
		t.Fatalf("the write gate refused the cells: %v", err)
	}
	pol, src := llmroute.Resolve(llmroute.Layer{Source: llmroute.SourceWebhook, Policy: block})
	out := &store.RunLLMRoutePolicy{Sources: src}
	for _, o := range pol.Overrides {
		out.Overrides = append(out.Overrides, store.RunLLMRouteOverride{Selector: o.Selector, Backend: o.Backend, Model: o.Model, Provider: o.Provider, Effort: o.Effort})
	}
	return out
}

// compileRouteCrossingBot compiles src the way a launch compiles it and
// returns the workflow, its path and the compile error.
func compileRouteCrossingBot(t *testing.T, src string) (*ir.Workflow, string, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "main.bot")
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	wf, _, _, err := compileForLaunch(path, src, "", "", "", AnalysisTrust)
	return wf, path, err
}

// routeCrossingCase is one guard, isolated: inherits is the `.bot` whose
// route `cheap` inherits the node's backend, authored the same `.bot` with
// the route's crossing backend written in it (the compiler's oracle), and
// the cell re-pins the inheriting route onto that backend.
type routeCrossingCase struct {
	name     string
	inherits string
	authored string
	cell     llmroute.Override
	diag     string // the compiler's code on the authored twin
	reason   string // the fragment the compiler's reason and the screen's share
}

func routeCrossingCases() []routeCrossingCase {
	return []routeCrossingCase{
		{
			name: "ungated",
			inherits: "agent x:\n  backend: \"claude_code\"\n  model: \"claude-opus-5\"\n  system: p\n  permission: deny\n  tools: [read_file]\n" +
				"  fallbacks:\n    cheap:\n      model: \"claude-sonnet-5\"\n" + routeCrossingTail,
			authored: "agent x:\n  backend: \"claude_code\"\n  model: \"claude-opus-5\"\n  system: p\n  permission: deny\n  tools: [read_file]\n" +
				"  fallbacks:\n    cheap:\n      backend: \"codex\"\n      model: \"gpt-5.4\"\n" + routeCrossingTail,
			cell:   llmroute.Override{Selector: "tb/x#cheap", Backend: "codex", Model: "gpt-5.4"},
			diag:   "[C176]",
			reason: "UNGATED",
		},
		{
			name: "tools inversion",
			inherits: "agent x:\n  backend: \"claw\"\n  model: \"anthropic/claude-opus-5\"\n  system: p\n  tools: [read_file]\n" +
				"  fallbacks:\n    cheap:\n      model: \"anthropic/claude-sonnet-5\"\n" + routeCrossingTail,
			authored: "agent x:\n  backend: \"claw\"\n  model: \"anthropic/claude-opus-5\"\n  system: p\n  tools: [read_file]\n" +
				"  fallbacks:\n    cheap:\n      backend: \"claude_code\"\n      model: \"claude-sonnet-5\"\n" + routeCrossingTail,
			cell:   llmroute.Override{Selector: "tb/x#cheap", Backend: "claude_code", Model: "claude-sonnet-5"},
			diag:   "[C176]",
			reason: "routes a claw node to a CLI backend",
		},
		{
			name: "session continuity",
			inherits: "agent x:\n  backend: \"claude_code\"\n  model: \"claude-opus-5\"\n  system: p\n  tools: [read_file]\n  session: persist\n" +
				"  fallbacks:\n    cheap:\n      model: \"claude-sonnet-5\"\n" + routeCrossingTail,
			authored: "agent x:\n  backend: \"claude_code\"\n  model: \"claude-opus-5\"\n  system: p\n  tools: [read_file]\n  session: persist\n" +
				"  fallbacks:\n    cheap:\n      backend: \"claw\"\n      model: \"anthropic/claude-sonnet-5\"\n" + routeCrossingTail,
			cell:   llmroute.Override{Selector: "tb/x#cheap", Backend: "claw", Model: "anthropic/claude-sonnet-5"},
			diag:   "[C176]",
			reason: "session continuity has no cross-backend meaning",
		},
		{
			name: "unresolvable tools",
			inherits: "agent x:\n  backend: \"claude_code\"\n  model: \"claude-opus-5\"\n  system: p\n  tools: [read_file, run_command]\n" +
				"  fallbacks:\n    cheap:\n      model: \"claude-sonnet-5\"\n" + routeCrossingTail,
			authored: "agent x:\n  backend: \"claude_code\"\n  model: \"claude-opus-5\"\n  system: p\n  tools: [read_file, run_command]\n" +
				"  fallbacks:\n    cheap:\n      backend: \"claw\"\n      model: \"anthropic/claude-sonnet-5\"\n" + routeCrossingTail,
			cell:   llmroute.Override{Selector: "tb/x#cheap", Backend: "claw", Model: "anthropic/claude-sonnet-5"},
			diag:   "[C135]",
			reason: `"run_command"`,
		},
		{
			name:     "backend without route model",
			inherits: providerRouteBot,
			authored: strings.Replace(providerRouteBot, "provider:", "backend: \"claw\"\n      provider:", 1),
			cell:     llmroute.Override{Selector: "tb/x#cheap", Backend: "claw"},
			diag:     "[C173]",
			reason:   "without its own model",
		},
	}
}

const providerRouteBot = `agent x:
  backend: "claude_code"
  model: "claude-opus-5"
  system: p
  tools: [read_file]
  fallbacks:
    cheap:
      provider: "zai"
` + routeCrossingTail

func TestRouteCellNeedsItsOwnModel(t *testing.T) {
	wf, _, err := compileRouteCrossingBot(t, providerRouteBot)
	if err != nil {
		t.Fatal(err)
	}
	cell := llmroute.Override{Selector: "tb/x#cheap", Backend: "claw", Model: "anthropic/claude-sonnet-5"}
	spec := &LaunchSpec{BotID: "tb", LLMRoutePolicy: routeCrossingSnapshot(t, cell)}
	if _, err := foldAndScreen(wf, spec, ""); err != nil {
		t.Fatalf("the cell supplies its own model: %v", err)
	}
	if err := ValidateModelOverridePermissions(wf, toModelOverrides(spec.ModelOverrides), ""); err != nil {
		t.Fatalf("dispatch refused a complete route: %v", err)
	}
	o := backendOverride("x#cheap", "claw")
	if err := ValidateModelOverridePermissions(wf, o, ""); err == nil || !strings.Contains(err.Error(), "pin model") {
		t.Fatalf("backend-only launch row: %v, want the remedy", err)
	}
}

func TestRouteCellNeedsResolvedModelAtDispatch(t *testing.T) {
	t.Setenv("EMPTY_ROUTE_MODEL", "")
	src := strings.Replace(providerRouteBot, `provider: "zai"`, `model: "${EMPTY_ROUTE_MODEL}"`, 1)
	wf, _, err := compileRouteCrossingBot(t, src)
	if err != nil {
		t.Fatal(err)
	}
	spec := &LaunchSpec{BotID: "tb", LLMRoutePolicy: routeCrossingSnapshot(t, llmroute.Override{Selector: "tb/x#cheap", Backend: "claw"})}
	if _, err := foldAndScreen(wf, spec, ""); err != nil {
		t.Fatalf("the publisher cannot decide the runner's dial: %v", err)
	}
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ex := preparedExecutorFixture(t, ExecutorSpec{
		Workflow: wf, RunID: "dial", Store: st, WorkDir: t.TempDir(), Logger: iterlog.Nop(),
		ModelOverrides: toModelOverrides(spec.ModelOverrides),
	})
	if _, err := BuildExecutor(ex); err == nil || !strings.Contains(err.Error(), "pin model") || !strings.Contains(err.Error(), "x#cheap") {
		t.Fatalf("runner must refuse an empty model on x#cheap, got %v", err)
	}
	t.Setenv("EMPTY_ROUTE_MODEL", "anthropic/claude-sonnet-5")
	if _, err := BuildExecutor(ex); err != nil {
		t.Fatalf("runner has a model: %v", err)
	}
}

func TestPinnedFallbackGateBeforeDispatch(t *testing.T) {
	t.Setenv("EMPTY_ROUTE_MODEL", "")
	t.Setenv("ROUTE_ENABLED", "false")
	for _, tc := range []struct {
		gate, input string
		active      bool
	}{
		{"false", "true", false}, {"true", "false", true},
		{"vars.enabled", "${ROUTE_ENABLED}", false}, {"vars.enabled", "true", true},
	} {
		wf := gatedOverrideWorkflow("ask", "")
		wf.Vars = map[string]*ir.Var{"enabled": {Name: "enabled", Type: ir.VarBool}}
		n := wf.Nodes["work"].(*ir.AgentNode)
		n.Tools = []string{"read_file"}
		n.Backend = "claude_code"
		n.Fallbacks = []ir.Fallback{{Name: "cheap", When: tc.gate, Model: "${EMPTY_ROUTE_MODEL}"}}
		o := backendOverride("work#cheap", "claw")
		view := model.RouteViewForDispatch(wf, o, nil, map[string]string{"enabled": tc.input})
		err := validateOverrideView(view, "")
		warnings := overrideSandboxWarnings(view, "", nil)
		if (err != nil) != tc.active || (err != nil && !strings.Contains(err.Error(), "pin model")) || (len(warnings) > 0) != tc.active {
			t.Errorf("gate %q input %q: active=%v, refusal %v, warnings %v", tc.gate, tc.input, tc.active, err, warnings)
		}
	}
}

func TestSandboxOverrideWarnings(t *testing.T) {
	for _, tc := range []struct {
		name, site, backend, permission, want string
	}{
		{"node", "x", "claw", "ask", "launcher-placed tools"},
		{"route", "x#cheap", "claw", "ask", "launcher-placed tools"},
		{"external hook", "x#cheap", "grok", "deny", "host-side CLI hook"},
		{"external hook on primary", "x", "grok", "deny", "host-side CLI hook"},
		{"deny alone", "x#cheap", "claw", "deny", ""},
		{"off", "x", "claw", "off", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wf, _, err := compileRouteCrossingBot(t, strings.Replace(providerRouteBot, `provider: "zai"`, `model: "anthropic/claude-sonnet-5"`, 1))
			if err != nil {
				t.Fatal(err)
			}
			wf.Permission = "ask"
			pol := routeCrossingSnapshot(t, llmroute.Override{Selector: "tb/" + tc.site, Backend: tc.backend})
			screen := func(want string) {
				t.Helper()
				warnings, err := foldAndScreen(wf, &LaunchSpec{BotID: "tb", LLMRoutePolicy: pol, Permission: tc.permission}, "")
				if err != nil {
					t.Fatal(err)
				}
				got := strings.Join(warnings, "\n")
				if want == "" {
					if strings.Contains(got, "C136") {
						t.Errorf("unexpected sandbox warning: %s", got)
					}
					return
				}
				if strings.Count(got, "C136") != 1 || !strings.Contains(got, `"`+tc.site+`"`) || !strings.Contains(got, want) {
					t.Errorf("got %q, want one C136 naming %s and %q", got, tc.site, want)
				}
			}
			screen(tc.want)
			wf.Sandbox = &ir.SandboxSpec{Mode: "none"}
			screen("")
		})
	}
}

func TestBuildExecutorSandboxOverrideWarnings(t *testing.T) {
	t.Setenv("ITERION_MODE", "local")
	for _, active := range []bool{false, true} {
		drivers := driverlessSandboxRegistry()
		if active {
			drivers["docker"] = func() (sandbox.Driver, error) { return stubSandboxDriver{name: "docker"}, nil }
		}
		st, err := store.New(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		wf := gatedOverrideWorkflow("deny", "")
		wf.Sandbox = &ir.SandboxSpec{Mode: "auto"}
		wf.Nodes["work"].(*ir.AgentNode).Fallbacks = []ir.Fallback{{Name: "cheap", Model: "anthropic/claude-sonnet-5"}}
		var logged bytes.Buffer
		spec := ExecutorSpec{
			Ctx: context.Background(), Store: st, RunID: "sandbox-override", Workflow: wf,
			WorkDir: t.TempDir(), SandboxDrivers: drivers,
			Logger:         iterlog.New(iterlog.LevelWarn, &logged),
			ModelOverrides: backendOverride("work#cheap", "claw"), PermissionAsk: []string{"Bash(git push:*)"},
		}
		if _, err := BuildExecutor(preparedExecutorFixture(t, spec)); err != nil {
			t.Fatal(err)
		}
		if got := logged.String(); strings.Contains(got, "C136") != active || (active && !strings.Contains(got, "work#cheap")) {
			t.Errorf("real driver=%t, want C136 for work#cheap only with a driver, got %q", active, got)
		}
	}
}

// Resume replays stored inputs after building the executor. The gate
// must read those inputs even when the workflow's default says otherwise.
func TestSandboxOverrideWarningsOnResume(t *testing.T) {
	t.Setenv("ITERION_MODE", "local")
	for _, enabled := range []bool{false, true} {
		st, err := store.New(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		wf := gatedOverrideWorkflow("ask", "")
		wf.Sandbox = &ir.SandboxSpec{Mode: "auto"}
		wf.Vars = map[string]*ir.Var{"enabled": {Name: "enabled", Type: ir.VarBool, HasDefault: true, Default: !enabled}}
		n := wf.Nodes["work"].(*ir.AgentNode)
		n.Backend, n.Tools = "claude_code", []string{"read_file"}
		n.Fallbacks = []ir.Fallback{{Name: "cheap", When: "vars.enabled", Model: "anthropic/claude-sonnet-5"}}
		run := &store.Run{ID: "resumed", WorkDir: t.TempDir(), Inputs: map[string]any{"enabled": enabled},
			ModelOverrides: []store.RunModelOverride{{Selector: "work#cheap", Backend: "claw"}}}
		var logged bytes.Buffer
		spec := (&Service{store: st}).resumeExecutorSpec(wf, run, iterlog.New(iterlog.LevelWarn, &logged), "")
		spec.SandboxDrivers = map[string]sandbox.DriverConstructor{
			"docker": func() (sandbox.Driver, error) { return stubSandboxDriver{name: "docker"}, nil },
		}
		if _, err := BuildExecutor(preparedExecutorFixture(t, spec)); err != nil {
			t.Fatal(err)
		}
		if got := logged.String(); strings.Contains(got, "C136") != enabled {
			t.Errorf("saved enabled=%t, want C136 only when active, got %q", enabled, got)
		}
	}
}

// TestValidateModelOverridePermissions_ARouteCellMeetsTheCompilersCrossingScreens
// runs one scenario per guard: the compiler refuses the authored twin with
// the reason, and the same crossing reached through a route cell is
// refused at launch and warned at the write screen with the same reason.
func TestValidateModelOverridePermissions_ARouteCellMeetsTheCompilersCrossingScreens(t *testing.T) {
	for _, tc := range routeCrossingCases() {
		t.Run(tc.name, func(t *testing.T) {
			_, _, aerr := compileRouteCrossingBot(t, tc.authored)
			if aerr == nil || !strings.Contains(aerr.Error(), tc.diag) || !strings.Contains(aerr.Error(), tc.reason) {
				t.Fatalf("authored twin: compile error = %v, want %s naming %q — the oracle is not the guard this case isolates", aerr, tc.diag, tc.reason)
			}
			wf, path, err := compileRouteCrossingBot(t, tc.inherits)
			if err != nil {
				t.Fatalf("the inheriting bot must compile: %v", err)
			}
			pol := routeCrossingSnapshot(t, tc.cell)
			_, ferr := foldAndScreen(wf, &LaunchSpec{FilePath: path, Source: tc.inherits, BotID: "tb", LLMRoutePolicy: pol}, "")
			if ferr == nil {
				t.Fatalf("the launch admitted a route cell the compiler refuses as %s (%s)", tc.diag, tc.reason)
			}
			for _, want := range []string{tc.reason, `"x#cheap"`} {
				if !strings.Contains(ferr.Error(), want) {
					t.Errorf("launch refusal = %q, want it to name %q", ferr, want)
				}
			}
			warnings, _, werr := ScreenPolicyOverrides(path, tc.inherits, "", "", llmroute.BotIdentity{ID: "tb"}, pol)
			if werr != nil {
				t.Fatalf("the write screen errored: %v", werr)
			}
			if joined := strings.Join(warnings, "\n"); !strings.Contains(joined, tc.reason) || !strings.Contains(joined, `"x#cheap"`) {
				t.Errorf("write screen warnings = %q, want the crossing named (%q on \"x#cheap\")", warnings, tc.reason)
			}
		})
	}
}

// TestValidateModelOverridePermissions_ALaunchRowRouteKeyIsScreened: a
// launch's own row on a route key reaches ForRoute as a policy cell does,
// and the screen BuildExecutor runs on every plane judges it.
func TestValidateModelOverridePermissions_ALaunchRowRouteKeyIsScreened(t *testing.T) {
	tc := routeCrossingCases()[0]
	wf, _, err := compileRouteCrossingBot(t, tc.inherits)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	rows := []ModelOverrideEntry{{Selector: "x#cheap", Backend: "codex", Model: "gpt-5.4"}}
	err = ValidateModelOverridePermissions(wf, toModelOverrides(rows), "")
	if err == nil || !strings.Contains(err.Error(), "UNGATED") || !strings.Contains(err.Error(), `"x#cheap"`) {
		t.Fatalf("launch row on a route key: got %v, want an UNGATED refusal naming \"x#cheap\"", err)
	}
}

// TestValidateModelOverridePermissions_ARouteNoCellRepinsIsNotJudged: the
// route screen judges the backend a route-scoped override pins. A gated
// node's route that inherits the node's backend, under a cell that pins
// only the node's model, crosses nothing and launches.
func TestValidateModelOverridePermissions_ARouteNoCellRepinsIsNotJudged(t *testing.T) {
	tc := routeCrossingCases()[0]
	wf, path, err := compileRouteCrossingBot(t, tc.inherits)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	pol := routeCrossingSnapshot(t, llmroute.Override{Selector: "tb/x", Model: "claude-sonnet-5"})
	if _, ferr := foldAndScreen(wf, &LaunchSpec{FilePath: path, Source: tc.inherits, BotID: "tb", LLMRoutePolicy: pol}, ""); ferr != nil {
		t.Fatalf("launch refused %v — no cell re-pins the route's backend", ferr)
	}
}

// A route cell's crossing on a node whose backend a dial decides: the
// launch (on the cloud lane the server, not the dispatching runner) judges
// the arms that read the node's backend on the dial's default and warns,
// the same text whatever its own environment says; the arms that never
// read the node's backend refuse; BuildExecutor's reading, the dispatching
// process's own, refuses on that process's environment.
func TestRouteCellCrossing_ADialedNodeBackendIsTheRunnersToDecide(t *testing.T) {
	const dial = "ITERION_ROUTEENV_WITNESS_B"
	cases := []struct {
		name, src string
		cells     []llmroute.Override
		// decided: refused at launch whatever the dial says.
		decided bool
		reason  string
		// clawServes: the dispatch reading passes when the dial says claw.
		clawServes bool
		// movesWithTheNode: the arm reads the node's backend, so a cell
		// moving the node with the route clears it.
		movesWithTheNode bool
	}{
		{
			name: "tools inversion on the node's own dial",
			src: "agent x:\n  backend: \"${" + dial + ":-claude_code}\"\n  model: \"claude-opus-5\"\n  system: p\n" +
				"  fallbacks:\n    cheap:\n      model: \"claude-sonnet-5\"\n" + routeCrossingTail,
			cells:      []llmroute.Override{{Selector: "tb/x#cheap", Backend: "claw", Model: "anthropic/claude-sonnet-5"}},
			reason:     "crosses the claw⇄CLI boundary",
			clawServes: true,
		},
		{
			name: "tools inversion on a dialed default_backend",
			src: "agent x:\n  model: \"claude-opus-5\"\n  system: p\n" +
				"  fallbacks:\n    cheap:\n      model: \"claude-sonnet-5\"\n" +
				"\nprompt p:\n  hi\n\nworkflow w:\n  entry: x\n  default_backend: \"${" + dial + ":-claude_code}\"\n  x -> done\n",
			cells:      []llmroute.Override{{Selector: "tb/x#cheap", Backend: "claw", Model: "anthropic/claude-sonnet-5"}},
			reason:     "crosses the claw⇄CLI boundary",
			clawServes: true,
		},
		{
			name: "session continuity on the node's own dial",
			src: "agent x:\n  backend: \"${" + dial + ":-claude_code}\"\n  model: \"claude-opus-5\"\n  system: p\n  tools: [read_file]\n  session: persist\n" +
				"  fallbacks:\n    cheap:\n      model: \"claude-sonnet-5\"\n" + routeCrossingTail,
			cells:      []llmroute.Override{{Selector: "tb/x#cheap", Backend: "claw", Model: "anthropic/claude-sonnet-5"}},
			reason:     "session continuity has no cross-backend meaning",
			clawServes: true,
		},
		{
			name: "ungated route on a dialed node stays decided",
			src: "agent x:\n  backend: \"${" + dial + ":-claude_code}\"\n  model: \"claude-opus-5\"\n  system: p\n  permission: deny\n  tools: [read_file]\n" +
				"  fallbacks:\n    cheap:\n      model: \"claude-sonnet-5\"\n" + routeCrossingTail,
			cells:   []llmroute.Override{{Selector: "tb/x#cheap", Backend: "codex", Model: "gpt-5.4"}},
			decided: true,
			reason:  "UNGATED",
		},
		{
			name: "unresolvable tools on a dialed node stays decided",
			src: "agent x:\n  backend: \"${" + dial + ":-claude_code}\"\n  model: \"claude-opus-5\"\n  system: p\n  tools: [read_file, run_command]\n" +
				"  fallbacks:\n    cheap:\n      model: \"claude-sonnet-5\"\n" + routeCrossingTail,
			cells:   []llmroute.Override{{Selector: "tb/x#cheap", Backend: "claw", Model: "anthropic/claude-sonnet-5"}},
			decided: true,
			reason:  `"run_command"`,
		},
		{
			name: "a node cell's backend decides the dialed node",
			src: "agent x:\n  backend: \"${" + dial + ":-claw}\"\n  model: \"anthropic/claude-opus-5\"\n  system: p\n" +
				"  fallbacks:\n    cheap:\n      model: \"anthropic/claude-sonnet-5\"\n" + routeCrossingTail,
			cells: []llmroute.Override{
				{Selector: "tb/x", Backend: "claude_code", Model: "claude-opus-5"},
				{Selector: "tb/x#cheap", Backend: "claw", Model: "anthropic/claude-sonnet-5"},
			},
			decided:          true,
			reason:           "crosses the claw⇄CLI boundary",
			movesWithTheNode: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pol := routeCrossingSnapshot(t, tc.cells...)
			var launch []string
			for _, env := range []string{"", "claw"} {
				t.Setenv(dial, env)
				if env == "" {
					os.Unsetenv(dial)
				}
				wf, path, err := compileRouteCrossingBot(t, tc.src)
				if err != nil {
					t.Fatalf("the bot must compile: %v", err)
				}
				spec := &LaunchSpec{FilePath: path, Source: tc.src, BotID: "tb", LLMRoutePolicy: pol}
				warnings, ferr := foldAndScreen(wf, spec, "")
				if tc.decided {
					if ferr == nil || !strings.Contains(ferr.Error(), tc.reason) {
						t.Fatalf("launch env %s=%q: err = %v, want a refusal naming %q — this arm does not read the dial", dial, env, ferr, tc.reason)
					}
					if tc.movesWithTheNode && !strings.Contains(ferr.Error(), "move the node with the route") {
						t.Fatalf("launch refusal %q, want the remedy a routing cell can write", ferr)
					}
					continue
				}
				if ferr != nil {
					t.Fatalf("launch env %s=%q: refused %v — the launching process's environment decided a crossing the runner's decides", dial, env, ferr)
				}
				var got []string
				for _, w := range warnings {
					if strings.Contains(w, tc.reason) && strings.Contains(w, `"x#cheap"`) {
						got = append(got, w)
					}
				}
				if len(got) == 0 {
					t.Fatalf("launch env %s=%q: warnings %q, want the crossing read on the dial's default", dial, env, warnings)
				}
				if joined := strings.Join(got, "\n"); !strings.Contains(joined, dial) || !strings.Contains(joined, "move the node with the route") {
					t.Fatalf("launch warning %q, want the dial named and the remedy a routing cell can write", joined)
				}
				launch = append(launch, strings.Join(got, "\n"))
				// The dispatching process's reading refuses on ITS env.
				derr := ValidateModelOverridePermissions(wf, toModelOverrides(spec.ModelOverrides), "")
				if env == "" && (derr == nil || !strings.Contains(derr.Error(), tc.reason)) {
					t.Fatalf("dispatch reading, %s unset: %v, want the refusal %q", dial, derr, tc.reason)
				}
				if env == "claw" && tc.clawServes && derr != nil {
					t.Fatalf("dispatch reading, %s=claw: %v, want no crossing", dial, derr)
				}
			}
			if !tc.decided && launch[0] != launch[1] {
				t.Fatalf("the launch verdict moved with the launching process's environment:\n%s\nvs\n%s", launch[0], launch[1])
			}
		})
	}
}
