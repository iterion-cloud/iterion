package runview

import (
	"context"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/llmroute"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// chainHeadBot is a claw node on a literal vendor model; the cases write
// its backend and its own provider chain.
const chainHeadBot = `
agent work:
  backend: "claw"
  model: "anthropic/claude-opus-5"
  system: p
  tools: [read_file]

prompt p:
  Do the work.

workflow gwhint:
  entry: work
  work -> done
`

// The launch judges the provider steps dispatch builds: a backend that does
// not walk a hint-only chain (claw, and an unnamed backend the runner
// decides) sends the head alone (collapseHintOnlyChain), so a step behind
// it is never built and refuses nothing; claude_code walks the chain, so
// every step is built and judged.
func TestLaunchJudgesTheProviderStepsDispatchBuilds(t *testing.T) {
	withBackend := func(b string) string {
		return strings.Replace(chainHeadBot, `backend: "claw"`, `backend: "`+b+`"`, 1)
	}
	for _, tc := range []struct {
		name   string
		src    string
		cell   store.RunLLMRouteOverride
		refuse []string // nil: admitted, and the write screen stays silent
	}{
		{"claw: a vendor step behind the gateway head is never built", chainHeadBot,
			store.RunLLMRouteOverride{Selector: "work", Provider: "openai_compatible,anthropic", Model: gatewayTestModel}, nil},
		{"claw: the bot's own chain, the gateway model from a cell", strings.Replace(chainHeadBot, "  system: p\n", "  provider: \"openai_compatible,anthropic\"\n  system: p\n", 1),
			store.RunLLMRouteOverride{Selector: "work", Model: gatewayTestModel}, nil},
		{"unnamed backend: the runner's claw sends the head alone", strings.Replace(chainHeadBot, "  backend: \"claw\"\n", "", 1),
			store.RunLLMRouteOverride{Selector: "work", Provider: "openai_compatible,anthropic", Model: gatewayTestModel}, nil},
		{"dialed backend: the head is the step every expansion builds", withBackend("${G_BACKEND:-claw}"),
			store.RunLLMRouteOverride{Selector: "work", Provider: "openai_compatible,anthropic", Model: gatewayTestModel}, nil},
		{"claw: the head is still judged", chainHeadBot,
			store.RunLLMRouteOverride{Selector: "work", Provider: "anthropic,openai_compatible", Model: gatewayTestModel}, []string{`"anthropic"`, "names another wire"}},
		{"claude_code walks the chain: its tail is judged", withBackend("claude_code"),
			store.RunLLMRouteOverride{Selector: "work", Provider: "anthropic,openai_compatible"}, []string{`"openai_compatible"`, "not a gateway route"}},
		{"a cell's claude_code over the bot's claw walks the chain", chainHeadBot,
			store.RunLLMRouteOverride{Selector: "work", Backend: "claude_code", Provider: "anthropic,openai_compatible"}, []string{`"openai_compatible"`, "not a gateway route"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cells := []store.RunLLMRouteOverride{tc.cell}
			pub, err := launchGatewayBot(t, "gwhint", tc.src, cells, nil)
			warnings := strings.Join(screenGatewayBot(t, tc.src, cells), "\n")
			if tc.refuse == nil {
				requireAdmitted(t, pub, err)
				if strings.Contains(warnings, "dispatch refuses") {
					t.Errorf("write screen warns on a step dispatch never builds: %q", warnings)
				}
				return
			}
			requireRefusal(t, pub, err, tc.refuse...)
		})
	}
}

// A gateway model a cell pins beside a vendor hint the bot wrote names two
// wires; the refusal names what the cell can write — the gateway hint, and
// the claw backend where the element's backend cannot serve a gateway
// route — and the cell written that way launches.
func TestLaunchRefusalNamesTheCellsRemedyForABotHintBesideACellGatewayModel(t *testing.T) {
	route := "  fallbacks:\n    glm:\n      model: \"glm-5.3\"\n      provider: \"zai\"\n"
	clawBot := strings.Replace(chainHeadBot, "  tools: [read_file]\n", "  tools: [read_file]\n"+route, 1)
	for _, tc := range []struct {
		name, src, remedy string
		fixed             store.RunLLMRouteOverride
	}{
		{"a claw route", clawBot, `pin "provider": "openai_compatible" in the cell`,
			store.RunLLMRouteOverride{Selector: "gwhint/work#glm", Provider: "openai_compatible", Model: gatewayTestModel}},
		{"a route on a claude_code node", gatewayHintBot, `pin "provider": "openai_compatible" and "backend": "claw" in the cell`,
			store.RunLLMRouteOverride{Selector: "gwhint/work#glm", Backend: "claw", Provider: "openai_compatible", Model: gatewayTestModel}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pub, err := launchGatewayBot(t, "gwhint", tc.src, []store.RunLLMRouteOverride{{Selector: "gwhint/work#glm", Model: gatewayTestModel}}, nil)
			requireRefusal(t, pub, err, `"work#glm"`, "names another wire", `provider "zai" from the route's own provider field`, tc.remedy)
			pub, err = launchGatewayBot(t, "gwhint", tc.src, []store.RunLLMRouteOverride{tc.fixed}, nil)
			requireAdmitted(t, pub, err)
		})
	}
	// The gateway hint the bot wrote beside a cell's vendor model: the hint
	// is already the gateway's, dispatch's own remedy (a gateway model)
	// stands, and no hint is named.
	t.Run("the bot's gateway hint beside a cell's vendor model", func(t *testing.T) {
		src := strings.NewReplacer("  system: p\n", "  provider: \"openai_compatible\"\n  system: p\n", `model: "anthropic/claude-opus-5"`, `model: "`+gatewayTestModel+`"`).Replace(chainHeadBot)
		pub, err := launchGatewayBot(t, "gwhint", src, []store.RunLLMRouteOverride{{Selector: "gwhint/work", Model: "anthropic/claude-sonnet-5"}}, nil)
		requireRefusal(t, pub, err, "is not a gateway route", "use openai_compatible/<gateway model id>")
		if err != nil && strings.Contains(err.Error(), `pin "provider"`) {
			t.Errorf("error = %q names a hint remedy beside the gateway hint itself", err)
		}
	})
}

// A stored cell the write gate refuses for a gateway step on a model that
// is not a gateway route folds at launch (llmroute.ValidateStored) and is
// judged per node on the elements dispatch builds: a claw chain sends its
// head alone, so the dead tail refuses nothing; claude_code walks the chain
// and builds the tail, which every dispatch refuses — refused, naming the
// cell; a bot with no such node is not refused for it.
func TestLaunchJudgesAStoredDeadGatewayStepPerNode(t *testing.T) {
	cells := []store.RunLLMRouteOverride{{Selector: "work", Provider: "zai,openai_compatible:scaleway/deepseek-v4.1-flash"}}
	pub, err := launchGatewayBot(t, "gwhint", chainHeadBot, cells, nil)
	requireAdmitted(t, pub, err)
	claudeCode := strings.Replace(chainHeadBot, `backend: "claw"`, `backend: "claude_code"`, 1)
	pub, err = launchGatewayBot(t, "gwhint", claudeCode, cells, nil)
	requireRefusal(t, pub, err, `agent "work"`, `model "scaleway/deepseek-v4.1-flash" is not a gateway route`, `the routing policy's override cell "work"`)
	pub, err = launchGatewayBot(t, "gwhint", strings.NewReplacer("agent work:", "agent draft:", "entry: work", "entry: draft", "work -> done", "draft -> done").Replace(chainHeadBot), cells, nil)
	requireAdmitted(t, pub, err)
}

// launchGatewayBotUnderProviders is launchGatewayBot under a policy that
// also sets the run's provider allowlist.
func launchGatewayBotUnderProviders(t *testing.T, src string, cells []store.RunLLMRouteOverride, providers []string) (*stubLaunchPublisher, error) {
	t.Helper()
	pub := &stubLaunchPublisher{}
	svc, err := NewService(t.TempDir(), WithLogger(iterlog.Nop()), WithLaunchPublisher(pub))
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	pol := &store.RunLLMRoutePolicy{Overrides: cells, Providers: providers, Sources: map[string]string{llmroute.FieldProviders: "team"}}
	_, launchErr := svc.Launch(context.Background(), LaunchSpec{FilePath: "gwhint.bot", Source: src, BotID: "gwhint", LLMRoutePolicy: pol})
	return pub, launchErr
}

// Dispatch drops the chain elements the run's provider allowlist forbids
// (dropForbidden) before it collapses a hint-only chain to its head: under
// [openai_compatible] a claw node sends the first allowed step, so a step
// behind a dropped head is built and judged, and a refused head the list
// drops is never built.
func TestLaunchJudgesTheStepsTheProviderAllowlistLeaves(t *testing.T) {
	allow := []string{"openai_compatible"}
	deadTail := []store.RunLLMRouteOverride{{Selector: "work", Provider: "zai,openai_compatible:scaleway/deepseek-v4.1-flash"}}
	pub, err := launchGatewayBotUnderProviders(t, chainHeadBot, deadTail, allow)
	requireRefusal(t, pub, err, `agent "work"`, `model "scaleway/deepseek-v4.1-flash" is not a gateway route`, `the routing policy's override cell "work"`, "the provider allowlist (team level) drops the steps ahead of it")
	pub, err = launchGatewayBotUnderProviders(t, chainHeadBot, deadTail, nil)
	requireAdmitted(t, pub, err)

	refusedHead := []store.RunLLMRouteOverride{{Selector: "work", Provider: "anthropic,openai_compatible", Model: gatewayTestModel}}
	pub, err = launchGatewayBotUnderProviders(t, chainHeadBot, refusedHead, allow)
	requireAdmitted(t, pub, err)
	pub, err = launchGatewayBotUnderProviders(t, chainHeadBot, refusedHead, nil)
	requireRefusal(t, pub, err, `"anthropic"`, "names another wire")

	// The bot's own chain: no cell writes a field, the allowlist alone
	// builds the dead tail the bot's claw never sends.
	botChain := strings.Replace(chainHeadBot, "  system: p\n", "  provider: \"anthropic,openai_compatible\"\n  system: p\n", 1)
	pub, err = launchGatewayBotUnderProviders(t, botChain, nil, allow)
	requireRefusal(t, pub, err, `agent "work"`, `model "anthropic/claude-opus-5" is not a gateway route`, `provider "openai_compatible" from the node's own provider field`, "the provider allowlist (team level) drops the steps ahead of it")
	pub, err = launchGatewayBotUnderProviders(t, botChain, nil, []string{"anthropic", "openai_compatible"})
	requireAdmitted(t, pub, err)
}

// A cell's backend that walks the provider chain the bot's own backend
// collapses builds the bot's steps behind the head: a refusal of such a
// step is the cell's, though the bot wrote its hint and model.
func TestLaunchRefusesTheBotsStepAnOverrideBackendBuilds(t *testing.T) {
	botChain := strings.Replace(chainHeadBot, "  system: p\n", "  provider: \"anthropic,openai_compatible\"\n  system: p\n", 1)
	pub, err := launchGatewayBot(t, "gwhint", botChain, []store.RunLLMRouteOverride{{Selector: "gwhint/work", Effort: "high"}}, nil)
	requireAdmitted(t, pub, err)
	cells := []store.RunLLMRouteOverride{{Selector: "gwhint/work", Backend: "claude_code"}}
	pub, err = launchGatewayBot(t, "gwhint", botChain, cells, nil)
	requireRefusal(t, pub, err, `agent "work"`, `model "anthropic/claude-opus-5" is not a gateway route`, `backend "claude_code" from the routing policy's override cell "gwhint/work"`, `which walks the provider chain the bot's own backend collapses to its head`)
	if warnings := strings.Join(screenGatewayBot(t, botChain, cells), "\n"); !strings.Contains(warnings, "dispatch refuses") || !strings.Contains(warnings, `backend "claude_code"`) {
		t.Errorf("write screen = %q, want the step the cell's backend builds warned", warnings)
	}
}

// A vendor hint a route writes beside the gateway model it inherits from a
// node cell: the node cell already pins the gateway hint for the node, so
// the remedy names a cell on the route, and the cell written that way
// launches. A route that names a backend names its own model (C173), so a
// node cell takes part in no refusal of a route's own backend.
func TestLaunchRefusalNamesARouteCellForTheRoutesOwnHint(t *testing.T) {
	nodeCell := store.RunLLMRouteOverride{Selector: "gwhint/work", Backend: "claw", Provider: "openai_compatible", Model: gatewayTestModel}
	src := strings.Replace(chainHeadBot, "  tools: [read_file]\n", "  tools: [read_file]\n  fallbacks:\n    glm:\n      provider: \"zai\"\n", 1)
	pub, err := launchGatewayBot(t, "gwhint", src, []store.RunLLMRouteOverride{nodeCell}, nil)
	requireRefusal(t, pub, err, `"work#glm"`, `provider "zai" from the route's own provider field`, `the routing policy's override cell "gwhint/work"`,
		`pin "provider": "openai_compatible" in a cell on the route ("gwhint/work#glm")`)
	pub, err = launchGatewayBot(t, "gwhint", src, []store.RunLLMRouteOverride{nodeCell, {Selector: "gwhint/work#glm", Provider: "openai_compatible"}}, nil)
	requireAdmitted(t, pub, err)
}

// A step the bot's own reading builds stays the bot's: a backend the bot
// names that walks its chain builds its tail under no cell, so a cell that
// writes no field the refusing arm reads adds no launch refusal. A step
// the allowlist alone builds, beside no cell, is refused with dispatch's
// own remedy: no cell exists to pin one in.
func TestLaunchKeepsTheStepsTheBotsOwnReadingBuilds(t *testing.T) {
	walked := strings.NewReplacer(`backend: "claw"`, `backend: "claude_code"`, `model: "anthropic/claude-opus-5"`, `model: "claude-opus-5"`, "  system: p\n", "  provider: \"anthropic,openai_compatible\"\n  system: p\n").Replace(chainHeadBot)
	pub, err := launchGatewayBot(t, "gwhint", walked, []store.RunLLMRouteOverride{{Selector: "gwhint/work", Effort: "high"}}, nil)
	requireAdmitted(t, pub, err)

	gwChain := strings.NewReplacer(`model: "anthropic/claude-opus-5"`, `model: "`+gatewayTestModel+`"`, "  system: p\n", "  provider: \"openai_compatible,anthropic\"\n  system: p\n").Replace(chainHeadBot)
	pub, err = launchGatewayBotUnderProviders(t, gwChain, nil, []string{"anthropic"})
	requireRefusal(t, pub, err, `the route's provider hint "anthropic" names another wire`, "the provider allowlist (team level) drops the steps ahead of it")
	if err != nil && strings.Contains(err.Error(), `pin "provider"`) {
		t.Errorf("error = %q names a cell remedy where no cell takes part", err)
	}
}

func gatewayPreview(t *testing.T, src string, cells []store.RunLLMRouteOverride, allowed []string) (string, error) {
	t.Helper()
	svc, err := NewService(t.TempDir(), WithLogger(iterlog.Nop()), WithLaunchPublisher(&stubPolicyFoldPublisher{}))
	if err != nil {
		t.Fatal(err)
	}
	out, err := svc.PreviewCredentials(context.Background(), CredentialPreviewSpec{
		Launch:         LaunchSpec{FilePath: "gwhint.bot", Source: src, BotID: "gwhint"},
		LLMRoutePolicy: &store.RunLLMRoutePolicy{Overrides: cells, Providers: allowed},
	})
	return strings.Join(out.Warnings, "\n"), err
}

// The runner can replace the baseline with a permitted step model even
// when the default hint alone would leave the cell's model in place.
func TestTheAllowlistDropReadsNoDialedValue(t *testing.T) {
	dialed := strings.NewReplacer(`backend: "claw"`, `backend: "claude_code"`, `model: "anthropic/claude-opus-5"`, `model: "claude-opus-5"`, "  system: p\n", "  provider: \"${G_P:-anthropic}\"\n  system: p\n").Replace(chainHeadBot)
	allowed := []string{"anthropic"}
	cells := []store.RunLLMRouteOverride{{Selector: "work", Model: gatewayTestModel}}
	t.Setenv("G_P", "anthropic:claude-opus-5")
	wf, _, err := compileRouteCrossingBot(t, dialed)
	if err != nil {
		t.Fatal(err)
	}
	view := model.RouteView{AllowedProviders: allowed}
	view.Overrides.SetModel("work", gatewayTestModel)
	legs := model.Legs(view, wf.Nodes["work"])
	if len(legs) != 1 || legs[0].Provider != "anthropic" || legs[0].Model != "claude-opus-5" ||
		model.GatewayCrossingRefusal("claude_code", legs[0].Provider, legs[0].Model) != nil {
		t.Fatalf("dispatch must keep the permitted step and its own model, got %+v", legs)
	}
	pub, err := launchGatewayBotUnderProviders(t, dialed, cells, allowed)
	requireAdmitted(t, pub, err)
	warnings, err := gatewayPreview(t, dialed, cells, allowed)
	if err != nil || !strings.Contains(warnings, "${G_P:-anthropic}") || !strings.Contains(warnings, "names another wire") {
		t.Fatalf("preview = %q, %v, want a warning on the default despite the local expansion", warnings, err)
	}
	if got := strings.Join(screenGatewayBot(t, dialed, cells), "\n"); !strings.Contains(got, "read on the defaults") || !strings.Contains(got, `override cell "work"`) {
		t.Errorf("write screen = %q, want the default and the cell named", got)
	}

	t.Setenv("G_M", "")
	list := gatewayAllowlist{set: map[string]bool{"openai_compatible": true}}
	if list.drops(gatewayElement{model: gatewayField{value: "${G_M:-anthropic/claude-opus-5}"}}) {
		t.Error("a dialed model beside no hint dropped on the dial's expansion")
	}
	if !list.drops(gatewayElement{model: gatewayField{value: "anthropic/claude-opus-5"}}) {
		t.Error("a literal anthropic model beside no hint kept under [openai_compatible]")
	}
}

func TestGatewayProviderDialUsesTheAllowedDefaultSteps(t *testing.T) {
	cells := []store.RunLLMRouteOverride{{Selector: "work", Model: gatewayTestModel}}
	for _, tc := range []struct {
		name, backend, provider string
		allowed                 []string
		warn                    bool
	}{
		{"step replaces baseline", "claude_code", "${G_P:-anthropic:claude-opus-5}", nil, false},
		{"dropped head", "claw", "${G_P:-anthropic,openai_compatible}", []string{"openai_compatible"}, false},
		{"kept head", "claw", "${G_P:-anthropic,openai_compatible}", nil, true},
		{"bare variable", "claw", "$G_P", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("G_P", "")
			src := strings.NewReplacer(`backend: "claw"`, `backend: "`+tc.backend+`"`, "  system: p", "  provider: \""+tc.provider+"\"\n  system: p").Replace(chainHeadBot)
			pub, err := launchGatewayBotUnderProviders(t, src, cells, tc.allowed)
			requireAdmitted(t, pub, err)
			warnings, err := gatewayPreview(t, src, cells, tc.allowed)
			if err != nil || strings.Contains(warnings, "dispatch refuses") != tc.warn {
				t.Fatalf("preview = %q, %v, want crossing warning %v", warnings, err, tc.warn)
			}
		})
	}
}

func TestGatewayHintWithNoNodeModel(t *testing.T) {
	src := strings.Replace(chainHeadBot, "  model: \"anthropic/claude-opus-5\"\n", "", 1)
	cells := []store.RunLLMRouteOverride{{Selector: "gwhint/work", Provider: "openai_compatible"}}
	pub, err := launchGatewayBot(t, "gwhint", src, cells, nil)
	requireRefusal(t, pub, err, `the routing policy's override cell "gwhint/work"`, "default model", "use openai_compatible/<gateway model id>")
	pub, err = launchGatewayBot(t, "gwhint", src, nil, []ModelOverrideEntry{{Selector: "work", Provider: "openai_compatible"}})
	requireRefusal(t, pub, err, `the launch's own override row "work"`, "default model")
	if _, err := gatewayPreview(t, src, cells, nil); err == nil || !strings.Contains(err.Error(), "default model") {
		t.Fatalf("preview must refuse the same crossing, got %v", err)
	}
	if warnings := screenGatewayBot(t, src, cells); !strings.Contains(strings.Join(warnings, "\n"), "default model") {
		t.Fatalf("write screen = %q, want a warning about the default model", warnings)
	}
	for _, provider := range []string{"anthropic", "openai_compatible:" + gatewayTestModel} {
		pub, err = launchGatewayBot(t, "gwhint", src, []store.RunLLMRouteOverride{{Selector: "work", Provider: provider}}, nil)
		requireAdmitted(t, pub, err)
	}
	dial := strings.Replace(src, "  system: p", "  model: \"${G_M}\"\n  system: p", 1)
	warnings, err := gatewayPreview(t, dial, cells, nil)
	if err != nil || !strings.Contains(warnings, "default model") || !strings.Contains(warnings, "${G_M}") {
		t.Fatalf("preview = %q, %v, want only a warning for the empty default", warnings, err)
	}
}

func TestGatewayDefaultDistinguishesTheLLMRouter(t *testing.T) {
	// A router can take a gateway model from ITERION_DEFAULT_SUPERVISOR_MODEL.
	router := &ir.RouterNode{RouterMode: ir.RouterLLM}
	router.ID = "work"
	judge := &ir.JudgeNode{}
	judge.ID = "work"
	for _, node := range []ir.Node{judge, router} {
		wf := &ir.Workflow{Nodes: map[string]ir.Node{"work": node}}
		pol := &store.RunLLMRoutePolicy{Overrides: []store.RunLLMRouteOverride{{Selector: "work", Provider: "openai_compatible"}}}
		folded := foldSourcedOverrides(nil, pol, llmroute.BotIdentity{})
		got := composedPairFindings(wf, folded, "", llmroute.BotIdentity{}, &LaunchSpec{LLMRoutePolicy: pol})
		if refused := len(got) > 0 && !got[0].undecided; refused != (node != router) {
			t.Errorf("%T without a model: findings = %+v, only the judge has a decided crossing", node, got)
		}
	}
}

// Dispatch installs a node's model override verbatim, even when the same
// spelling in the bot's own model field would expand on the runner.
func TestGatewayNodeModelOverrideIsLiteral(t *testing.T) {
	t.Setenv("G_MODEL", gatewayTestModel)
	for _, spec := range []string{"$G_MODEL", "${G_MODEL}"} {
		cells := []store.RunLLMRouteOverride{{Selector: "work", Model: spec}, {Selector: "*", Provider: "openai_compatible"}}
		view := model.RouteView{}
		view.Overrides.SetModel("work", spec)
		if got := model.Baseline(view, mustCompileFold(t, chainHeadBot).Nodes["work"]); got != spec {
			t.Fatalf("dispatch baseline = %q, want literal %q", got, spec)
		}
		pub, err := launchGatewayBot(t, "gwhint", chainHeadBot, cells, nil)
		requireRefusal(t, pub, err, spec, "not a gateway route")
	}
}

func TestGatewayRouteWithAnEmptyModelDialInheritsItsNodeModel(t *testing.T) {
	route := "  fallbacks:\n    rescue:\n      model: \"${G_RESCUE}\"\n"
	src := strings.Replace(chainHeadBot, "  tools: [read_file]\n", "  tools: [read_file]\n"+route, 1)
	cells := []store.RunLLMRouteOverride{{Selector: "gwhint/work#rescue", Provider: "openai_compatible"}}
	warnings, err := gatewayPreview(t, src, cells, nil)
	if err != nil || !strings.Contains(warnings, `model "anthropic/claude-opus-5" from the node`) || !strings.Contains(warnings, "G_RESCUE") {
		t.Fatalf("preview = %q, %v, want the inherited vendor model in the warning", warnings, err)
	}
	templated := "vars:\n  slot: string = \"anthropic/vendor-model\"\n" + strings.Replace(src, "anthropic/claude-opus-5", "{{vars.slot}}", 1)
	warnings, err = gatewayPreview(t, templated, cells, nil)
	if err != nil || !strings.Contains(warnings, "{{vars.slot}}") || !strings.Contains(warnings, "G_RESCUE") || strings.Contains(warnings, "vendor-model") {
		t.Fatalf("preview = %q, %v, want both references without the inherited value", warnings, err)
	}
	cells = append(cells, store.RunLLMRouteOverride{Selector: "work", Model: gatewayTestModel})
	warnings, err = gatewayPreview(t, src, cells, nil)
	if err != nil || strings.Contains(warnings, "dispatch refuses") {
		t.Fatalf("preview = %q, %v, want no crossing with the inherited gateway model", warnings, err)
	}
}

func TestGatewayDefaultOnAConditionalFallback(t *testing.T) {
	src := strings.Replace(chainHeadBot, "  model: \"anthropic/claude-opus-5\"\n", "", 1)
	src = "vars:\n  enabled: string = \"no\"\n" + strings.Replace(src, "  tools: [read_file]\n", `  tools: [read_file]
  fallbacks:
    rescue:
      provider: "anthropic"
      when: "vars.enabled == 'yes'"
`, 1)
	pol := &store.RunLLMRoutePolicy{Overrides: []store.RunLLMRouteOverride{{Selector: "gwhint/work#rescue", Provider: "openai_compatible"}}}
	pub, err := launchGatewayBot(t, "gwhint", src, pol.Overrides, nil)
	requireAdmitted(t, pub, err)
	spec := &LaunchSpec{BotID: "gwhint", LLMRoutePolicy: pol, Vars: map[string]string{"enabled": "yes"}, TrustedVarNames: []string{"enabled"}}
	if _, err := foldAndScreen(mustCompileFold(t, src), spec, ""); err == nil || !strings.Contains(err.Error(), "work#rescue") {
		t.Fatalf("enabled fallback must be checked, got %v", err)
	}
}

func TestGatewayLiteralHeadBeforeADial(t *testing.T) {
	cells := []store.RunLLMRouteOverride{{Selector: "work", Model: gatewayTestModel}}
	for _, provider := range []string{"anthropic,$G_P", "anthropic,${G_P:-zai}"} {
		pub, err := launchGatewayBot(t, "gwhint", chainHeadBot, cells, []ModelOverrideEntry{{Selector: "work", Provider: provider}})
		requireRefusal(t, pub, err, "anthropic", "names another wire")
	}
}

func TestGatewayWarningsReadRoutingVarDefaults(t *testing.T) {
	for _, tc := range []struct {
		field, value string
		cell         store.RunLLMRouteOverride
		warn         bool
	}{
		{"provider", "anthropic", store.RunLLMRouteOverride{Selector: "work", Model: gatewayTestModel}, true},
		{"provider", "anthropic:claude-opus-5", store.RunLLMRouteOverride{Selector: "work", Model: gatewayTestModel}, false},
		{"model", "anthropic/vendor-model", store.RunLLMRouteOverride{Selector: "work", Provider: "openai_compatible"}, true},
		{"model", gatewayTestModel, store.RunLLMRouteOverride{Selector: "work", Provider: "openai_compatible"}, false},
	} {
		t.Run(tc.field+"="+tc.value, func(t *testing.T) {
			src := strings.Replace(chainHeadBot, "  system: p", "  provider: \"{{vars.slot}}\"\n  system: p", 1)
			if tc.field == "model" {
				src = strings.Replace(chainHeadBot, "anthropic/claude-opus-5", "{{vars.slot}}", 1)
			}
			src = "vars:\n  slot: string = \"" + tc.value + "\"\n" + src
			cells := []store.RunLLMRouteOverride{tc.cell}
			pub, err := launchGatewayBot(t, "gwhint", src, cells, nil)
			requireAdmitted(t, pub, err)
			warnings, err := gatewayPreview(t, src, cells, nil)
			if err != nil || strings.Contains(warnings, "dispatch refuses") != tc.warn {
				t.Fatalf("preview = %q, %v, want crossing warning %v", warnings, err, tc.warn)
			}
			if tc.warn && (!strings.Contains(warnings, "{{vars.slot}}") || strings.Contains(warnings, tc.value)) {
				t.Errorf("warning must name the reference without its expansion, got %q", warnings)
			}
		})
	}
}
