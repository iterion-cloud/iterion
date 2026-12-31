package runview

import (
	"fmt"
	"strings"

	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
)

// The card lanes' launch shape (ADR-129 §7, #2665): a board card's vars
// are the delivery payload's own answer (ensureBoardCard copies the
// route's args var, the PR carry list and the bot's declared hand-offs —
// the comment body, the PR url), and no operator gesture follows the
// launch. A routing field a {{vars.*}} span leaves undecided there can
// never be certified later, and a gate may only certify the route the run
// will spend — so the field refuses the launch instead of running
// undecided. The direct lanes keep their shape: an operator's `${…}` dial
// belongs to the deployment, not to the text, and its own {{vars.*}}
// spans resolve or stay undecided under the per-reader pre-flights as
// before.

// refuseUndecidedRoutingFields refuses the first routing field — sorted
// by node, then field — whose launch vars reading cannot decide it, so
// the same launch reads the same refusal whichever map iteration ran
// first. Only a {{vars.*}} span the view cannot resolve stays written;
// an env dial is not this check's subject.
func refuseUndecidedRoutingFields(wf *ir.Workflow, spec *LaunchSpec) error {
	if wf == nil {
		return nil
	}
	// The walk judges the nodes' own routing fields; the run-level
	// fallback chain is a separate route set this shape does not judge.
	view := model.RouteViewForLaunch(wf, toModelOverrides(spec.ModelOverrides), nil, spec.Vars, spec.TrustedVarNames)
	for _, site := range model.OverrideSites(model.RouteView{Workflow: wf}) {
		node, fields := site.Node, site.Fields
		id := node.NodeID()
		// The field dispatch reads: an override pins it (a provider
		// override collapses the node's chain), so the node's own text —
		// whatever its template — decides nothing then, and the pin's is
		// what is judged.
		ov := view.Overrides.ForNode(id, node.NodeKind())
		for _, f := range []struct{ name, raw string }{
			{"backend", firstSet(ov.Backend, fields.Backend)},
			{"model", firstSet(ov.Model, fields.Model)},
			{"provider", firstSet(ov.Provider, fields.Provider)},
			{"effort", firstSet(ov.Effort, fields.ReasoningEffort)},
		} {
			if f.raw == "" {
				continue
			}
			if resolved := view.ResolvedRoutingField(f.raw); strings.Contains(resolved, "{{vars.") {
				return fmt.Errorf("runview: %s %q routes on %s %q, which this launch's vars cannot decide — a card's vars are the delivery payload's answer and no operator gesture follows; pin the field or drop the template", node.NodeKind(), id, f.name, f.raw)
			}
		}
	}
	return nil
}

// firstSet is the override's value when it pins one, else the node's own.
func firstSet(override, own string) string {
	if override != "" {
		return override
	}
	return own
}
