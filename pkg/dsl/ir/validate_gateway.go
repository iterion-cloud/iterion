package ir

import (
	"fmt"
	"strings"

	"github.com/iterion-cloud/iterion/pkg/backend/modelroute"
)

// The OpenAI-compatible gateway diagnostics. An `openai_compatible/<id>`
// model is a claw-only route: the executor refuses the crossing per chain
// element at build time (GatewayCrossingRefusal,
// pkg/backend/model/gateway_routing.go). C186 is that rule's compile-time
// mirror for the routes whose text is decidable as written.
const (
	DiagGatewayCrossing DiagCode = "C186" // a literal `openai_compatible/…` model on a route whose backend or provider hint explicitly names a non-claw wire (warning)
)

// validateGatewayRoutes warns on a route the executor would refuse: a
// LITERAL `openai_compatible/…` model — the element's own text, a
// `{{vars.…}}` or `${VAR}` model expanding at dispatch and is nobody's
// route at compile time — beside an explicit non-claw backend, or beside a
// provider hint that names a vendor wire. It walks the same shapes the
// executor's chain does: an agent or judge node's primary route and each
// `fallbacks:` entry, and an `mode: llm` router. The runtime judgement is
// mirrored field by field (GatewayCrossingRefusal): the hint arm first — a
// gateway model borrows no vendor's wire — then the backend arm, where "",
// `claw` and `auto` all resolve to claw and stay silent.
//
// It is a WARNING, not the runtime's refusal: a bot that compiles today
// must keep compiling, and the executor already fails the element loud at
// dispatch (the route walks the chain like any unresolvable one) — C186
// only moves the sentence from the first run to `iterion validate`. An
// element a launch's routing cells compose is the launch's to judge, with
// the runtime's own rule (runview's gateway crossing check).
//
// Silent by construction, because nothing there names a backend: a human
// node's `interaction: llm` companion route and a supervisor's model are
// both resolved with NO backend at run time (override_fold resolveDirect),
// and a tool node's `recovery.model` runs on a backendless synthetic node —
// a gateway model on any of them has nothing to conflict with. A route
// whose backend is a reference the source does not answer (`${X}` with no
// default, a `{{vars.…}}` the launch may override) stays silent too: the
// launch environment decides it.
func (c *compiler) validateGatewayRoutes(w *Workflow) {
	for _, n := range w.Nodes {
		switch nn := n.(type) {
		case LLMNode:
			f := nn.GetLLMFields()
			c.checkGatewayRoute(nn.NodeID(), nn.NodeKind().String(), nil, f.Model,
				effectiveNodeBackend(f.Backend, w.DefaultBackend), f.Provider)
			for _, fb := range nn.GetFallbacks() {
				be, decided := routeGatewayBackend(fb.Backend, f.Backend, w.DefaultBackend)
				if !decided {
					continue
				}
				c.checkGatewayRoute(nn.NodeID(), nn.NodeKind().String(), &fb, fb.Model, be, fb.Provider)
			}
		case *RouterNode:
			if nn.RouterMode != RouterLLM {
				continue
			}
			c.checkGatewayRoute(nn.NodeID(), "router", nil, nn.Model,
				effectiveNodeBackend(nn.Backend, w.DefaultBackend), nn.Provider)
		}
	}
}

// checkGatewayRoute emits C186 for one route element, in the order the
// runtime refuses it: a provider hint naming another wire first, then a
// backend that cannot serve a gateway route.
func (c *compiler) checkGatewayRoute(nodeID, kind string, fallback *Fallback, model, backend, provider string) {
	if !isLiteralGatewayModel(model) {
		return
	}
	where := fmt.Sprintf("%s %q", kind, nodeID)
	if fallback != nil {
		where += ", fallback route " + fallbackLabel(*fallback)
	}
	if hint, conflict := gatewayHintConflict(provider, fallback != nil); conflict {
		c.warnfAt(DiagGatewayCrossing, nodeID, "",
			"%s: model %q is served by an OpenAI-compatible gateway, but provider hint %q names another wire. Drop the hint and use the claw backend for this route",
			where, model, hint)
		return
	}
	if conflict := gatewayBackendConflict(backend); conflict != "" {
		c.warnfAt(DiagGatewayCrossing, nodeID, "",
			"%s: model %q is served by an OpenAI-compatible gateway, but %s — a backend that cannot serve one; gateway routes run on the claw backend (drop the explicit backend, or route the node to claw)",
			where, model, conflict)
	}
}

// isLiteralGatewayModel reports whether model, as written, names a
// gateway route. A value carrying a reference resolves at dispatch and is
// no route at compile time — the same skip every routing-field validator
// applies (`${…}` and `{{…}}`).
func isLiteralGatewayModel(model string) bool {
	if model == "" || strings.Contains(model, "${") || strings.Contains(model, "{{") {
		return false
	}
	return modelroute.Parse(model).Gateway()
}

// gatewayHintConflict mirrors the hint arm of GatewayCrossingRefusal.
// Dispatch splits only the primary provider chain. A fallback
// supplies one whole hint, even when its spelling also triggers C359.
func gatewayHintConflict(provider string, fallback bool) (string, bool) {
	if provider == "" || strings.Contains(provider, "${") || strings.Contains(provider, "{{") {
		return "", false
	}
	hints := []string{provider}
	if !fallback {
		hints = splitProviderChain(provider)
		for i, step := range hints {
			hints[i], _, _ = SplitProviderStep(step)
		}
	}
	for _, hint := range hints {
		switch strings.ToLower(strings.TrimSpace(hint)) {
		case "", "auto", modelroute.OpenAICompatible:
			continue
		}
		return hint, true
	}
	return "", false
}

// gatewayBackendConflict mirrors the backend arm of GatewayCrossingRefusal:
// only "", `claw` and `auto` resolve to claw; any other NAMED backend
// cannot serve a gateway route. The return is the message's subject —
// "" when the backend stays silent (unnamed, claw-resolving, or a
// reference the source does not answer).
func gatewayBackendConflict(backend string) string {
	switch strings.ToLower(strings.TrimSpace(backend)) {
	case "", "claw", "auto":
		return ""
	}
	return fmt.Sprintf("backend is %q", backend)
}

// routeGatewayBackend is a fallback route's serving backend, read the way
// the chain reads it (executor_retry: the route's own backend when it
// names one, the node's route otherwise). A route backend that is a
// reference the source does not answer is undecided — the launch
// environment may name anything, so nothing is certain enough to warn on.
func routeGatewayBackend(routeBackend, nodeBackend, workflowDefault string) (backend string, decided bool) {
	if strings.TrimSpace(routeBackend) == "" {
		return effectiveNodeBackend(nodeBackend, workflowDefault), true
	}
	return sourceBackend.resolve(routeBackend)
}
