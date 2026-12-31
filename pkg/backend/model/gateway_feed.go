package model

import (
	"cmp"
	"strings"

	"github.com/iterion-cloud/iterion/pkg/backend/modelroute"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
)

// RouteGatewayModelIDs collects the gateway wire ids a workflow's nodes
// can name — the coarse walk the price-feed fold's narrowing fallback
// reads (ADR-163). Coarse ON PURPOSE: it runs only when the folded table
// exceeds the channel's byte budget, and an id it misses there keeps its
// price when it has accepted efforts or a declared entry and the budget
// allows, and otherwise prices at the operator floor — the state every
// run had before the feed — while its accepted efforts still travel: the
// fold narrows prices first and keeps every id's efforts unless they
// alone exceed the budget (ADR-166). Primary chains, fallbacks, the
// human/interaction and recovery models ride along; a templated name
// stays as written and matches nothing (its id is not knowable at
// publish). The models are the ones the run sends: overrides is the run's
// folded list, so a node pin, a route-scoped pin and a supervisor pin
// name their gateway ids too — the declarations as written are read where
// nothing pins them.
func RouteGatewayModelIDs(wf *ir.Workflow, overrides ModelOverrides) []string {
	if wf == nil {
		return nil
	}
	seen := map[string]bool{}
	var ids []string
	add := func(specs ...string) {
		for _, spec := range specs {
			spec = strings.TrimSpace(spec)
			if spec == "" || seen[spec] {
				continue
			}
			seen[spec] = true
			if route := modelroute.Parse(spec); route.Gateway() {
				ids = append(ids, route.Wire)
			}
		}
	}
	view := RouteView{Workflow: wf}
	forEachOverriddenNode(view, func(site OverrideSite) {
		n, f := site.Node, site.Fields
		ov := overrides.ForNode(n.NodeID(), n.NodeKind())
		nodeModel := cmp.Or(ov.Model, f.Model)
		add(nodeModel)
		// A provider:model step can replace the baseline on the wire.
		for _, step := range parseProviderChain(cmp.Or(ov.Provider, f.Provider)) {
			add(step.Model)
		}
		if fb, hasFallbacks := n.(interface{ GetFallbacks() []ir.Fallback }); hasFallbacks {
			for i, route := range fb.GetFallbacks() {
				route = overrides.EffectiveFallback(n.NodeID(), i, route)
				// A fallback with no model of its own runs the node's.
				if strings.TrimSpace(route.Model) == "" {
					add(nodeModel)
					continue
				}
				add(route.Model)
			}
		}
	})
	// Human completions and rung 3 generate directly, without a node pin.
	for _, n := range wf.Nodes {
		if spec, human := humanLLMModelOf(n); human {
			add(spec)
		}
		if tool, ok := n.(*ir.ToolNode); ok && tool != nil && ir.ToolRecoverySelfRepairRung(tool) {
			add(recoverySpecOf(view, tool.Recovery.Model))
		}
	}
	for _, sup := range wf.Supervisors {
		add(overrides.EffectiveSupervisorModel(sup))
	}
	return ids
}
