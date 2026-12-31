package runview

import (
	"errors"
	"fmt"
	"strings"

	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/llmroute"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// The gateway crossing check. Dispatch judges every chain element it
// builds — backend, provider hint and model as resolved — with
// model.GatewayCrossingRefusal and refuses a crossing whatever the run
// funds: a gateway route off claw, a vendor hint beside a gateway model, the
// gateway hint beside a model that is not a gateway route. The per-entry
// write gate sees one cell; the launch composes the cells with each other
// and with the bot. This check rebuilds, per LLM node and per authored
// `fallbacks:` route, the elements dispatch builds from the folded
// overrides, and judges them with that same function:
//
//   - decided (every field it reads is a literal): refused at launch,
//     warned at the write screen;
//   - a field a slot dial or an undecided var decides at the runner: judged
//     on the dial's default text and warned, at launch and at write — the
//     pod's environment may serve it;
//   - a crossing no override field takes part in is the bot's own (C186 at
//     compile, the build refusal at dispatch): this check adds nothing —
//     unless this launch builds an element the bot's own reading never does
//     (an override backend that walks the chain the bot's backend collapses,
//     or the run's provider allowlist dropping the steps ahead of it): the
//     launch is then what builds it, and it refuses as for an override field.

// gatewayField is one field of a composed element and who wrote it.
type gatewayField struct {
	value string
	// origin names the folded entry that wrote the value
	// (foldedEntryOrigin); "" when the bot did.
	origin string
	// botSource says where the bot wrote it, for a value no entry wrote.
	botSource string
	// routePin marks a value a route-scoped entry (`<node>#<route>`) wrote.
	routePin bool
	// Dispatch applies a node's model override verbatim after expansion.
	literal bool
}

func (f gatewayField) fromOverride() bool { return f.origin != "" }
func (f gatewayField) undecided() bool    { return !f.literal && undecidedText(f.value) }

func (f gatewayField) describe(name string) string {
	from := f.origin
	if from == "" {
		from = f.botSource
	}
	return fmt.Sprintf("%s %q from %s", name, f.value, from)
}

// undecidedText recognizes the same environment references as dispatch
// (including $NAME), without consulting the launch process's environment.
func undecidedText(v string) bool {
	if strings.Contains(v, "{{") {
		return true
	}
	found := false
	ir.ExpandWithDefault(v, func(string) string {
		found = true
		return ""
	})
	return found
}

// gatewayElement is one chain element as dispatch builds it.
type gatewayElement struct {
	backend, hint, model gatewayField
	// routeCell is the selector a cell names the element's route by
	// (`<bot>/<node>#<route>`); "" on a node's own element.
	routeCell string
	// builtBy names what makes dispatch build an element the bot's own
	// reading never builds; "" when the bot's reading builds it.
	builtBy string
}

// gatewayAllowlist is the run's provider allowlist as dispatch's drop reads
// it (model.AllowlistDrops), and the level that set it.
type gatewayAllowlist struct {
	set   map[string]bool
	level string
}

// launchGatewayAllowlist is the allowlist a launch under pol dispatches
// with (ExecutorSpec.LLMProviders and the runner read pol's list).
func launchGatewayAllowlist(pol *store.RunLLMRoutePolicy) gatewayAllowlist {
	set := model.AllowedProviderSet(pol.ProviderAllowlist())
	if set == nil {
		return gatewayAllowlist{}
	}
	return gatewayAllowlist{set: set, level: pol.Sources[llmroute.FieldProviders]}
}

// drops reports whether dispatch drops el under the list. A model a dial
// decides beside no hint keeps the element: the runner's expansion names
// the provider the drop reads. A chain's fixed prefix and its expanded
// defaults are filtered under the same list.
func (a gatewayAllowlist) drops(el gatewayElement) bool {
	if a.set == nil || (el.hint.value == "" && el.model.undecided()) {
		return false
	}
	return model.AllowlistDrops(a.set, el.hint.value, el.model.value)
}

// promoted names the list as what makes dispatch send a step behind the
// bot's head.
func (a gatewayAllowlist) promoted() string {
	level := a.level
	if level == "" {
		level = "unknown"
	}
	return fmt.Sprintf("the provider allowlist (%s level) drops the steps ahead of it", level)
}

// gatewaySite is one call site's composed fields before dispatch splits
// them into elements: a node's primary splits its provider chain into steps
// (parseProviderChain) and sends them all on a backend that walks the chain,
// the head alone on any other (collapseHintOnlyChain); a route carries one
// hint.
type gatewaySite struct {
	modelDefault string
	route        string
	// routeCell is the selector a cell names the route by; "" on a node's
	// own site.
	routeCell string
	// chain marks the node's primary, whose provider is a chain of
	// `hint[:model]` steps; a route's provider is one hint.
	chain                   bool
	backend, provider, base gatewayField
	// A route whose model expands to empty inherits its node's model.
	nodeModel gatewayField
	// The runner can supply an LLM router's own default model.
	router bool
	// botBackend is the backend the node's elements inherit under no
	// override: whether the bot's own reading collapses its chain.
	botBackend gatewayField
	allowlist  gatewayAllowlist
}

// elements builds the site's elements from its field values, in
// dispatch's order: the steps, the allowlist's drop (dropForbidden), then
// the collapse of a hint-only chain (collapseHintOnlyChain).
func (s gatewaySite) elements() []gatewayElement {
	if !s.chain {
		el := gatewayElement{backend: s.backend, hint: normalizedHint(s.provider), model: s.base, routeCell: s.routeCell}
		if s.allowlist.drops(el) {
			return nil
		}
		return []gatewayElement{el}
	}
	var steps []gatewayElement
	for _, token := range strings.Split(s.provider.value, ",") {
		token = strings.TrimSpace(token)
		if token == "" {
			continue
		}
		hint, stepModel, _ := ir.SplitProviderStep(token)
		el := gatewayElement{backend: s.backend, hint: normalizedHint(gatewayField{value: hint, origin: s.provider.origin, botSource: s.provider.botSource}), model: s.base}
		if stepModel != "" {
			el.model = gatewayField{value: stepModel, origin: s.provider.origin, botSource: "a step of " + s.provider.botSource}
		}
		steps = append(steps, el)
	}
	if len(steps) == 0 {
		steps = append(steps, gatewayElement{backend: s.backend, hint: gatewayField{origin: s.provider.origin, botSource: s.provider.botSource}, model: s.base})
	}
	// The bot's own reading sends its head alone when its backend does not
	// walk the chain; a backend a dial decides may walk it.
	botCollapses := !undecidedText(s.botBackend.value) && !model.WalksProviderChain(s.botBackend.value)
	var out []gatewayElement
	for i, el := range steps {
		if s.allowlist.drops(el) {
			continue
		}
		if i > 0 && botCollapses {
			switch {
			case model.WalksProviderChain(s.backend.value):
				el.builtBy = s.backend.describe("backend") + ", which walks the provider chain the bot's own backend collapses to its head"
			case len(out) == 0:
				el.builtBy = s.allowlist.promoted()
			}
		}
		out = append(out, el)
	}
	// A backend that does not walk a hint-only chain sends its head alone
	// (collapseHintOnlyChain): the steps behind it are never built. An
	// unnamed backend reads "" here and collapses too — the runner picks
	// claw for a chain that needs the gateway, and the head is the one step
	// every backend builds.
	if len(out) > 1 && !model.WalksProviderChain(s.backend.value) {
		out = out[:1]
	}
	return out
}

// normalizedHint is a hint in the form dispatch sends it: lower-case, an
// explicit `auto` deferring to the process.
func normalizedHint(f gatewayField) gatewayField {
	f.value = strings.ToLower(strings.TrimSpace(f.value))
	if f.value == "auto" {
		f.value = ""
	}
	return f
}

// decidedRefusal keeps only crossings independent of runner choices.
// A provider chain can expand to hint:model steps that replace the base
// model. Even a single route hint can change which routes the list keeps.
func (s gatewaySite) decidedRefusal() error {
	if s.provider.undecided() {
		switch {
		case s.chain:
			// Only complete steps before the first expansion are fixed.
			// A comma inside a dial's default is not a step boundary here.
			prefix := s.provider.value[:strings.IndexAny(s.provider.value, "${")]
			end := strings.LastIndexByte(prefix, ',')
			if end < 0 || strings.TrimSpace(strings.ReplaceAll(prefix[:end], ",", "")) == "" {
				return nil
			}
			s.provider.value = prefix[:end]
		case s.allowlist.set != nil:
			return nil
		default:
			// An unfiltered fallback carries one hint and cannot replace its
			// model. A backend refusal independent of the hint still holds.
			s.provider.value = ""
		}
	}
	if s.backend.undecided() {
		s.backend.value = ""
	}
	for _, el := range s.elements() {
		if el.model.undecided() {
			if err := refusedWhateverTheModel(el); err != nil {
				return err
			}
			continue
		}
		if err := s.refusal(el); err != nil {
			return err
		}
	}
	return nil
}

func (s gatewaySite) refusal(el gatewayElement) error {
	if el.model.value == "" {
		// Unlike agents and judges, routers can receive a gateway model
		// from ITERION_DEFAULT_SUPERVISOR_MODEL (model.routerModelFallback).
		if s.router {
			return nil
		}
		// Claw's detector never suggests a gateway ID. The empty spec has
		// the same gateway verdict, without inventing a model or reading
		// the launch host's providers.
		el.model.botSource = "the node's default model"
	}
	return causedRefusal(el)
}

// judge returns the first decided refusal, otherwise a warning on the
// runner dials' defaults, with the provenance of the fields involved.
func (s gatewaySite) judge(view compositionView) (undecided bool, err error) {
	if err := s.decidedRefusal(); err != nil {
		return false, err
	}
	if !s.backend.undecided() && !s.provider.undecided() && !s.base.undecided() {
		return false, nil
	}
	// Resolve templates separately from environment defaults. Even with
	// an undecided backend, a CLI provider can make a model impossible.
	resolved := s
	usedVars := resolved.expandFields(view.ResolvedRoutingField)
	if resolved.base.value == "" {
		resolved.base.value = s.modelDefault
	}
	// Dispatch errors quote resolved values. Diagnostics for these inputs
	// may name only the authored references and the selectors that pinned them.
	inputConflict := func(inherited bool) error {
		refs := s.dialTexts()
		if inherited && s.nodeModel.undecided() {
			refs += fmt.Sprintf(", inherited model %q", s.nodeModel.value)
		}
		for _, field := range []gatewayField{s.backend, s.provider, s.base, s.nodeModel} {
			if field.fromOverride() {
				refs += ", " + field.origin
			}
		}
		return fmt.Errorf("incompatible routing fields under the current vars (%s). Check the backend, provider and model together", refs)
	}
	if usedVars && view.finalInputs {
		inherited := !resolved.chain && resolved.base.value == ""
		if inherited {
			resolved.base = resolved.nodeModel
		}
		if resolved.decidedRefusal() != nil {
			return false, inputConflict(inherited)
		}
	}
	// Defaults on the runner's environment and the server's view before
	// preset and topology injection can support only a warning.
	dial := resolved
	dial.expandFields(func(raw string) string {
		return ir.ExpandWithDefault(raw, func(string) string { return "" })
	})
	if dial.base.value == "" {
		dial.base.value = s.modelDefault
	}
	if dial.provider.undecided() {
		return false, nil // unresolved template, no chain to split yet
	}
	inherited := !dial.chain && dial.base.value == ""
	if inherited {
		dial.base = dial.nodeModel
	}
	for _, el := range dial.elements() {
		if el.model.undecided() || el.backend.undecided() || el.hint.undecided() {
			continue
		}
		if err := dial.refusal(el); err != nil {
			if usedVars {
				return true, inputConflict(inherited)
			}
			refs := s.dialTexts()
			if inherited && s.nodeModel.undecided() {
				refs += fmt.Sprintf(", inherited model %q", s.nodeModel.value)
			}
			return true, fmt.Errorf("%w — read on the defaults of the dials the runner expands (%s)", err, refs)
		}
	}
	return false, nil
}

// expandFields keeps node model overrides literal through both passes.
func (s *gatewaySite) expandFields(expand func(string) string) bool {
	changed := false
	for _, f := range []*gatewayField{&s.backend, &s.provider, &s.base, &s.botBackend, &s.nodeModel} {
		if f.undecided() {
			value := strings.TrimSpace(expand(f.value))
			changed = changed || value != f.value
			f.value = value
		}
	}
	return changed
}

// gatewayModelProbe and otherModelProbe stand for every value a model
// dial may expand to, in the two classes GatewayCrossingRefusal tells
// apart: a gateway route, and any other model.
const (
	gatewayModelProbe = llmroute.ProviderOpenAICompatible + "/<gateway model id>"
	otherModelProbe   = "<a model that is not a gateway route>"
)

// refusedWhateverTheModel judges an element whose model a dial decides at
// the runner: dispatch refuses it whatever the dial expands to when it
// refuses a gateway route and any other model alike, each refusal caused
// by a field an override wrote (causedRefusal). The refusal names both.
func refusedWhateverTheModel(el gatewayElement) error {
	gateway, other := el, el
	gateway.model.value, other.model.value = gatewayModelProbe, otherModelProbe
	gatewayErr := causedRefusal(gateway)
	if gatewayErr == nil {
		return nil
	}
	otherErr := causedRefusal(other)
	if otherErr == nil {
		return nil
	}
	return fmt.Errorf("dispatch refuses this element whatever %s expands to — a gateway route: %v; any other model: %v", el.model.describe("model"), gatewayErr, otherErr)
}

// dialTexts names the site's fields a dial decides, as written.
func (s gatewaySite) dialTexts() string {
	var out []string
	for _, f := range []struct {
		name string
		f    gatewayField
	}{{"backend", s.backend}, {"provider", s.provider}, {"model", s.base}} {
		if f.f.undecided() {
			out = append(out, fmt.Sprintf("%s %q", f.name, f.f.value))
		}
	}
	return strings.Join(out, ", ")
}

// causedRefusal is dispatch's refusal of el when an override field takes
// part in it — the arm that refused read a field an override entry wrote —
// or when this launch builds an element the bot's own reading never does
// (el.builtBy). The refusal carries the provenance of every field the arm
// read, what built the element, and the remedy a cell can write where
// dispatch's own names a field the bot wrote: the claw backend for the
// backend arm, the gateway hint for a vendor hint beside a cell's gateway
// model — on a route's own hint, in a cell on that route unless a route
// cell wrote the model.
func causedRefusal(el gatewayElement) error {
	err := model.GatewayCrossingRefusal(el.backend.value, el.hint.value, el.model.value)
	if err == nil {
		return nil
	}
	var gce *model.GatewayCrossingError
	if !errors.As(err, &gce) {
		return err
	}
	var read []gatewayField
	var names []string
	for _, f := range []struct {
		on    bool
		name  string
		field gatewayField
	}{{gce.Backend, "backend", el.backend}, {gce.Hint, "provider", el.hint}, {gce.Model, "model", el.model}} {
		if f.on {
			read = append(read, f.field)
			names = append(names, f.field.describe(f.name))
		}
	}
	cellCaused := false
	for _, f := range read {
		cellCaused = cellCaused || f.fromOverride()
	}
	if !cellCaused && el.builtBy == "" {
		return nil
	}
	if el.builtBy != "" {
		names = append(names, el.builtBy)
	}
	msg := fmt.Sprintf("%v (%s)", err, strings.Join(names, "; "))
	if !cellCaused {
		return errors.New(msg)
	}
	switch {
	case gce.Backend && !el.backend.fromOverride():
		msg += ` — pin "backend": "claw" in the cell, the backend that serves gateway routes`
	case gce.Hint && !el.hint.fromOverride() && llmroute.IsGatewayModel(el.model.value):
		// A vendor hint the bot wrote beside a gateway model a cell wrote:
		// a cell cannot drop a field, it pins the hint a gateway model
		// pairs with — and claw where the element's backend cannot serve
		// the gateway. A route's own hint is pinned by a cell on the route:
		// a node cell's hint never reaches a route.
		where := "in the cell"
		if el.routeCell != "" && !el.model.routePin {
			where = fmt.Sprintf("in a cell on the route (%q)", el.routeCell)
		}
		if model.GatewayCrossingRefusal(el.backend.value, llmroute.ProviderOpenAICompatible, el.model.value) == nil {
			msg += ` — pin "provider": "openai_compatible" ` + where + `, the hint a gateway model pairs with`
		} else {
			msg += ` — pin "provider": "openai_compatible" and "backend": "claw" ` + where + `, the hint a gateway model pairs with and the backend that serves it`
		}
	}
	return errors.New(msg)
}

// gatewayCrossingFindings judges every element the folded overrides
// compose, per node (its provider chain's steps) and per authored route,
// under the run's provider allowlist; bot names the launch's bot for the
// route cell a remedy names.
func gatewayCrossingFindings(view compositionView, nodes []model.OverrideSite, folded []sourcedOverrideEntry, runBackend string, bot llmroute.BotIdentity, allowlist gatewayAllowlist) []composedPairFinding {
	wf, overrides := view.Workflow, view.Overrides
	vars := view.DecidedVars()
	var out []composedPairFinding
	for _, n := range nodes {
		node, fields := n.Node, n.Fields
		id := node.NodeID()
		res, src := overrides.ForNodeFieldSources(id, node.NodeKind())
		origin := func(fs model.FieldSource, value, field string) string {
			if value == "" {
				return ""
			}
			return foldedEntryOrigin(folded, fs, value, field)
		}
		backend := nodeGatewayBackend(wf, fields, runBackend, res.Backend, origin(src.Backend, res.Backend, llmroute.OverrideFieldBackend))
		provider := gatewayField{value: fields.Provider, botSource: "the node's own provider field"}
		if res.Provider != "" {
			provider = gatewayField{value: res.Provider, origin: origin(src.Provider, res.Provider, llmroute.OverrideFieldProvider)}
		}
		base := gatewayField{value: strings.TrimSpace(fields.Model), botSource: "the node's own model field"}
		if res.Model != "" {
			base = gatewayField{value: res.Model, origin: origin(src.Model, res.Model, llmroute.OverrideFieldModel), literal: true}
		}
		botBackend := nodeGatewayBackend(wf, fields, runBackend, "", "")
		_, router := node.(*ir.RouterNode)
		sites := []gatewaySite{{chain: true, modelDefault: n.ModelDefault, backend: backend, provider: provider, base: base, router: router, botBackend: botBackend, allowlist: allowlist}}
		for _, r := range view.activeRoutes(node, vars) {
			// The route as the run pins it (EffectiveFallback); a field the
			// route names neither way is its node's.
			site := model.FieldSource{Selector: r.site}
			routeField := func(value, pinned, field string) gatewayField {
				f := gatewayField{value: value, botSource: "the route's own " + field + " field"}
				if pinned != "" {
					f.origin = origin(site, pinned, field)
					f.routePin = true
				}
				return f
			}
			rs := gatewaySite{route: r.site, routeCell: routeCellSelector(bot, r.site), backend: backend, base: base, router: router, allowlist: allowlist}
			if r.effective.Backend != "" {
				rs.backend = routeField(r.effective.Backend, r.pin.Backend, llmroute.OverrideFieldBackend)
			}
			rs.provider = routeField(r.effective.Provider, r.pin.Provider, llmroute.OverrideFieldProvider)
			if r.effective.Model != "" {
				rs.base = routeField(r.effective.Model, r.pin.Model, llmroute.OverrideFieldModel)
				rs.nodeModel = base
			}
			sites = append(sites, rs)
		}
		for _, s := range sites {
			if undecided, err := s.judge(view); err != nil {
				out = append(out, composedPairFinding{kind: node.NodeKind(), id: id, route: s.route, err: err, element: true, undecided: undecided})
			}
		}
	}
	return out
}

// routeCellSelector is the selector a cell of bot names a route site by:
// the bot's id, else its manifest name, else `*` — the spelling that
// reaches a launch naming no bot.
func routeCellSelector(bot llmroute.BotIdentity, site string) string {
	name := bot.ID
	if name == "" {
		name = bot.Name
	}
	if name == "" {
		name = "*"
	}
	return name + llmroute.SelectorBotSeparator + site
}

// nodeGatewayBackend is the backend a node's elements inherit, in
// dispatch's precedence: the override, else the node's own `backend:`, else
// the run's default — the launch's run-level backend when one replaces the
// workflow's (runBackend), else the workflow's `default_backend:` — a field
// that falls through ("", `auto`) passing to the next. "" when none names
// one: the runner's environment or its detection decides, and detection
// picks claw for a chain that needs the gateway.
func nodeGatewayBackend(wf *ir.Workflow, fields *ir.LLMFields, runBackend, override, overrideOrigin string) gatewayField {
	if override != "" {
		return gatewayField{value: override, origin: overrideOrigin}
	}
	runDefault := gatewayField{value: wf.DefaultBackend, botSource: "the workflow's default_backend field"}
	if strings.TrimSpace(runBackend) != "" {
		runDefault = gatewayField{value: runBackend, botSource: "the launch's run-level backend"}
	}
	for _, f := range []gatewayField{
		{value: fields.Backend, botSource: "the node's own backend field"},
		runDefault,
	} {
		f.value = strings.TrimSpace(f.value)
		if !ir.BackendFallsThrough(f.value) {
			return f
		}
	}
	return gatewayField{}
}
