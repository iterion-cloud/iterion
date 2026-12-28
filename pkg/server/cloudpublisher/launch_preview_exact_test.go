//go:build iterion_exact

package cloudpublisher

import (
	"slices"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/runview"
)

func TestLaunchPreviewReadsTheBirthContract(t *testing.T) {
	f, s := exactCappedFixture(t, 1)
	p := exactPublisher(f, s)
	wf := varsGatewayWorkflow(false)
	node := wf.Nodes["gw"].(*ir.AgentNode)
	node.Model = "openai_compatible/team/test"
	node.Fallbacks = []ir.Fallback{{Name: "glm_rescue", Provider: "zai", When: "vars.route.suffix > 9007199254740992"}}
	wf.Vars = map[string]*ir.Var{"route": {Name: "route", Type: ir.VarJSON}}
	vars := map[string]string{"route": `{"suffix":9007199254740993}`}
	for _, trust := range [][]string{nil, {"route"}} {
		spec := runview.CredentialPreviewSpec{Launch: runview.LaunchSpec{Vars: vars, TrustedVarNames: trust}}
		preview := mustLaunchPreviewProgram(t, p, spec, wf)
		live := model.RouteViewForLaunchUnder(t.Context(), ir.ExactValueContract(), wf, model.ModelOverrides{}, nil, vars, trust)
		if _, ok := live.DecidedVars()["route"]; ok != (len(trust) > 0) {
			t.Fatal("provenance")
		}
		if pins := derivePinnedProviders(live); !slices.Contains(pins, "zai") || !slices.Equal(pins, preview.pinned) {
			t.Errorf("trust=%v live=%v preview=%v", trust, pins, preview.pinned)
		}
	}
}
