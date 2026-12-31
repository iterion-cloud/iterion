package runview

import (
	"context"
	"fmt"
	"slices"

	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/llmroute"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// The composed-pair check (#2637). The per-entry write gate
// (llmroute.validateOverride) judges each override entry alone, but the
// launch resolves per FIELD: a backend pinned by one entry and a provider
// pinned by another compose into a pair the per-entry check never saw —
// a pin certified at write time the harness ignores at dispatch. The
// check runs on the composed per-node override at the ONE launch fold,
// with the same three refusals naming the two entries (and their levels)
// that produced the pair.

// composedPairFinding is one LLM node — or one of its `fallbacks:` routes —
// whose composed (backend, provider) pair the gate refuses.
type composedPairFinding struct {
	kind ir.NodeKind
	id   string
	// route is the route's site key (`node#name`) for a route's pair, ""
	// for the node's own.
	route string
	err   error
	// element marks a gateway crossing finding: an element dispatch
	// refuses, rather than a pair the gate refuses.
	element bool
	// undecided marks a finding a slot dial or an undecided var decides
	// at the runner: judged on the dial's default text, it warns at launch
	// and never refuses.
	undecided bool
}

// subject names the finding's site for a sentence.
func (f composedPairFinding) subject() string {
	if f.route != "" {
		return fmt.Sprintf("%s %q, fallbacks: route %q", f.kind, f.id, f.route)
	}
	return fmt.Sprintf("%s %q", f.kind, f.id)
}

// composedPairFindings walks the workflow's LLM nodes over the sourced
// fold and returns every node — and every authored route — whose composed
// pair is refused, then every element the gateway crossing check refuses
// (gatewayCrossingFindings). Node order is sorted: the same launch must
// read the same refusal, whichever map iteration found it first. wf is the
// workflow as the run dispatches it (withRunDefaultBackend); runBackend
// names the run-level backend that replaced its default, "" for none; bot
// is the launch's bot and spec carries the vars for conditional routes
// and the resolved policy, whose provider allowlist
// dispatch drops by — so an allowlist alone, no entry folded, still has the
// elements it makes dispatch build judged.
func composedPairFindings(wf *ir.Workflow, folded []sourcedOverrideEntry, runBackend string, bot llmroute.BotIdentity, spec *LaunchSpec) []composedPairFinding {
	if spec == nil {
		spec = &LaunchSpec{}
	}
	allowlist := launchGatewayAllowlist(spec.LLMRoutePolicy)
	if wf == nil || (len(folded) == 0 && allowlist.set == nil) {
		return nil
	}
	overrides := toModelOverrides(plainModelOverrideEntries(folded))
	view := model.RouteViewForLaunch(wf, overrides, nil, spec.Vars, spec.TrustedVarNames)
	return composedPairFindingsForView(compositionView{RouteView: view}, folded, runBackend, bot, allowlist)
}

// ScreenCLIOverrides judges a CLI launch or resume as the executor reads it.
// MergeOver preserves flag precedence even over more specific recorded rows.
// The flat list is for diagnostics only: folding it back would lose those ranks.
func ScreenCLIOverrides(ctx context.Context, runID string, wf *ir.Workflow, botID string, vars map[string]any, flags model.ModelOverrides, recorded []store.RunModelOverride) ([]string, error) {
	if wf == nil || (flags.Empty() && len(recorded) == 0) {
		return nil, nil
	}
	values, err := ir.RunValueContract(ctx, runID)
	if err != nil {
		return nil, err
	}
	overrides := flags.MergeOver(ModelOverridesFromRun(recorded))
	view := model.RouteViewForDispatchUnder(ctx, values, wf, overrides, nil, vars)
	var sources []sourcedOverrideEntry
	for _, row := range ModelOverrideEntriesFromRun(recorded) {
		sources = append(sources, sourcedOverrideEntry{ModelOverrideEntry: row, origin: "the run's recorded override row"})
	}
	for _, row := range flags.Rows() {
		sources = append(sources, sourcedOverrideEntry{
			ModelOverrideEntry: ModelOverrideEntry{Selector: row.Selector, Backend: row.Backend, Provider: row.Provider, Model: row.Model, Effort: row.Effort},
			origin:             originFlag,
		})
	}
	return screenComposedPairs(composedPairFindingsForView(compositionView{RouteView: view, finalInputs: true}, sources, "", llmroute.BotIdentity{ID: botID}, gatewayAllowlist{}))
}

// A finding a slot dial decides at the runner warns; the first decided
// one refuses, on every launch surface.
func screenComposedPairs(findings []composedPairFinding) ([]string, error) {
	var warnings []string
	for _, f := range findings {
		if f.undecided {
			warnings = append(warnings, "the launch's override cells "+f.sentence())
			continue
		}
		return nil, fmt.Errorf("runview: model overrides for %s: %w", f.subject(), f.err)
	}
	return warnings, nil
}

// The server fold precedes presets and topology injection. The CLI has
// already applied both, or is replaying a run's inputs.
type compositionView struct {
	model.RouteView
	finalInputs bool
}

func composedPairFindingsForView(view compositionView, folded []sourcedOverrideEntry, runBackend string, bot llmroute.BotIdentity, allowlist gatewayAllowlist) []composedPairFinding {
	// Keep recovery.model templates as written, like authored node fields.
	// gatewaySite.judge alone resolves vars so input values stay out of errors.
	sites := model.OverrideSites(model.RouteView{Workflow: view.Workflow})
	overrides := view.Overrides
	vars := view.DecidedVars()
	var findings []composedPairFinding
	for _, site := range sites {
		node := site.Node
		id := node.NodeID()
		res, src := overrides.ForNodeFieldSources(id, node.NodeKind())
		if res.Backend != "" && res.Provider != "" {
			err := llmroute.ValidateComposedPair(
				res.Backend,
				foldedEntryOrigin(folded, src.Backend, res.Backend, llmroute.OverrideFieldBackend),
				res.Provider,
				foldedEntryOrigin(folded, src.Provider, res.Provider, llmroute.OverrideFieldProvider),
			)
			if err != nil {
				findings = append(findings, composedPairFinding{kind: node.NodeKind(), id: id, err: err})
			}
		}
		// Presets and topology can still enable any authored pair in the
		// server fold. Only a final input set can exempt an inactive pair.
		var routes []authoredRoute
		if view.finalInputs {
			routes = view.activeRoutes(node, vars)
		} else {
			routes = authoredRoutes(node, overrides)
		}
		findings = append(findings, routePairFindings(node, routes, res.Backend, src.Backend, folded)...)
	}
	return append(findings, gatewayCrossingFindings(view, sites, folded, runBackend, bot, allowlist)...)
}

// authoredRoute is one of a node's authored `fallbacks:` routes as a
// launch reads it: its site key (its position when the author named it
// none), the author's fields, the
// fields the route-scoped cells pin (ForRoute) and the route those pins
// make (EffectiveFallback) — the reading dispatch's chain builds from.
type authoredRoute struct {
	site      string
	authored  ir.Fallback
	pin       model.NodeModelOverride
	effective ir.Fallback
}

// authoredRoutes lists a node's authored `fallbacks:` routes — a launch
// stage or a policy rung is pinned where it is written, never by a route
// cell — in declaration order.
func authoredRoutes(node ir.Node, overrides model.ModelOverrides) []authoredRoute {
	gf, ok := node.(interface{ GetFallbacks() []ir.Fallback })
	if !ok {
		return nil
	}
	var out []authoredRoute
	for i, fb := range gf.GetFallbacks() {
		if fb.RunStageSet || fb.Policy {
			continue
		}
		out = append(out, authoredRoute{
			site:      routeSiteKey(node.NodeID(), i, fb.Name),
			authored:  fb,
			pin:       overrides.ForRoute(node.NodeID(), i, fb.Name),
			effective: overrides.EffectiveFallback(node.NodeID(), i, fb),
		})
	}
	return out
}

// activeRoutes excludes routes the current reading will not dispatch.
func (v compositionView) activeRoutes(node ir.Node, vars map[string]any) []authoredRoute {
	routes := authoredRoutes(node, v.Overrides)
	return slices.DeleteFunc(routes, func(r authoredRoute) bool {
		return r.authored.Action == ir.FallbackActionSkip || !model.FallbackWhenActive(vars, v.Values, node.NodeID(), r.effective, nil)
	})
}

// routePairFindings is the composed-pair check on a node's authored
// `fallbacks:` routes: a route-scoped cell's provider beside the backend
// the route runs on when an override decided it — the route cell's own,
// else, for a route that names no backend of its own, the node's
// overridden backend (nodeBackend, written by nodeBackendSrc's rule).
func routePairFindings(node ir.Node, routes []authoredRoute, nodeBackend string, nodeBackendSrc model.FieldSource, folded []sourcedOverrideEntry) []composedPairFinding {
	var out []composedPairFinding
	for _, r := range routes {
		if r.pin.Provider == "" {
			continue
		}
		site := model.FieldSource{Selector: r.site}
		backend, backendSrc := r.pin.Backend, site
		if backend == "" && r.authored.Backend == "" {
			backend, backendSrc = nodeBackend, nodeBackendSrc
		}
		if backend == "" {
			continue
		}
		err := llmroute.ValidateComposedPair(
			backend,
			foldedEntryOrigin(folded, backendSrc, backend, llmroute.OverrideFieldBackend),
			r.pin.Provider,
			foldedEntryOrigin(folded, site, r.pin.Provider, llmroute.OverrideFieldProvider),
		)
		if err != nil {
			out = append(out, composedPairFinding{kind: node.NodeKind(), id: node.NodeID(), route: r.site, err: err})
		}
	}
	return out
}

// routeSiteKey is a route's site key — the selector a route-scoped cell
// names it by: `node#name`, its index when the author named none.
func routeSiteKey(nodeID string, index int, name string) string {
	if name != "" {
		return nodeID + llmroute.SelectorRouteSeparator + name
	}
	return fmt.Sprintf("%s%s%d", nodeID, llmroute.SelectorRouteSeparator, index)
}

// foldedEntryOrigin names the record a won field came from (the field
// named by its llmroute.OverrideField* name): the LAST folded entry
// matching (selector, value) — the later rule wins a tie, so the last
// match is the rule ForNode picked — as the operator finds it to edit
// (sourcedOverrideEntry.describe). The shape fallback is unreachable
// through the fold; it names no level rather than inventing one.
func foldedEntryOrigin(folded []sourcedOverrideEntry, src model.FieldSource, value, field string) string {
	of := overrideEntryField(field)
	for i := len(folded) - 1; i >= 0; i-- {
		e := folded[i]
		if src.Selector == e.Selector && *of(&e.ModelOverrideEntry) == value {
			return e.describe(field)
		}
	}
	return "an override entry"
}

// composedPairWarnings renders the findings as the write-surface screen's
// WARNING lines (C1xx posture): the launch refusal stays the gate.
func composedPairWarnings(wf *ir.Workflow, folded []sourcedOverrideEntry, bot llmroute.BotIdentity, pol *store.RunLLMRoutePolicy) []string {
	findings := composedPairFindings(wf, folded, "", bot, &LaunchSpec{LLMRoutePolicy: pol})
	if len(findings) == 0 {
		return nil
	}
	out := make([]string, 0, len(findings))
	for _, f := range findings {
		out = append(out, "the routing block "+f.sentence())
	}
	return out
}

// sentence renders a finding after "the routing block" (the write screen)
// or "the launch's override cells" (a launch's undecided warning).
func (f composedPairFinding) sentence() string {
	switch {
	case f.undecided:
		return fmt.Sprintf("composes %s onto an element dispatch refuses unless the runner resolves its fields differently: %v", f.subject(), f.err)
	case f.element:
		return fmt.Sprintf("composes %s onto an element dispatch refuses: %v", f.subject(), f.err)
	}
	return fmt.Sprintf("composes %s onto a pair the launch gate refuses: %v", f.subject(), f.err)
}
