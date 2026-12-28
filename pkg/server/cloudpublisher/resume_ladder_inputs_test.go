package cloudpublisher

import (
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/llmroute"
	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/store"
)

func mustLaunchPreviewProgram(t *testing.T, p *Publisher, spec runview.CredentialPreviewSpec, wf *ir.Workflow) previewProgram {
	t.Helper()
	prog, err := p.launchPreviewProgram(t.Context(), spec, wf)
	if err != nil {
		t.Fatal(err)
	}
	return prog
}

// SubmitResume has the run's native inputs. A subbot can have a structured
// input that the launch text alone cannot represent. The same gateway
// boundary and model mapping must hold as on the equivalent text launch.
func TestResumedLadderMatchesLaunch(t *testing.T) {
	const vendor = "anthropic/claude-opus-5"
	const gateway = "openai_compatible/team/test"
	for _, tc := range []struct{ name, def, input, want string }{
		{"vendor", gateway, vendor, "openai/gpt-6-sol"},
		{"gateway", vendor, gateway, ""},
	} {
		for _, resume := range []bool{false, true} {
			wf := varsGatewayWorkflow(true)
			node := wf.Nodes["gw"].(*ir.AgentNode)
			node.Model = "{{vars.route.model}}"
			wf.Vars = map[string]*ir.Var{"route": {Name: "route", Type: ir.VarJSON, HasDefault: true, Default: map[string]any{"model": tc.def}}}
			launch := map[string]string{"route": `{"model":"` + tc.input + `"}`}
			view := model.RouteViewForLaunch(wf, model.ModelOverrides{}, nil, launch, []string{"route"})
			if resume {
				stored := map[string]any{"route": map[string]any{"model": tc.input}}
				var err error
				view, err = resumeRouteView(t.Context(), &store.Run{Inputs: stored}, wf)
				if err != nil {
					t.Fatal(err)
				}
				launch = launchVarsAsStrings(stored)
			}
			_, _, door := doorWantsFor(ladderPolicy(), view, launch, func(_, slot string) bool { return slot != "openai_key" }, true)
			if door != (tc.want != "") {
				t.Errorf("%s resume=%v: requested a donor = %v, want %v", tc.name, resume, door, tc.want != "")
			}
			var refused []string
			composePolicyLadder(wf, view, ladderPolicy(), nil, launch, func(_, slot string) bool { return slot == "openai_key" }, true, func(s string) { refused = append(refused, s) })
			if tc.want == "" {
				if len(node.Fallbacks) != 0 || len(refused) != 1 || !strings.Contains(refused[0], llmroute.ReasonContentBoundary) {
					t.Errorf("%s resume=%v: expected a single boundary refusal", tc.name, resume)
				}
			} else if len(refused) != 0 || len(node.Fallbacks) != 1 || node.Fallbacks[0].Model != tc.want {
				t.Errorf("%s resume=%v: expected one crossing to %s", tc.name, resume, tc.want)
			}
		}
	}
}

func TestResumedLadderKeepsNumericModelSuffix(t *testing.T) {
	wf := varsGatewayWorkflow(true)
	node := wf.Nodes["gw"].(*ir.AgentNode)
	node.Model = "openai/model-{{vars.route.suffix}}"
	wf.Vars = map[string]*ir.Var{"route": {Name: "route", Type: ir.VarJSON}}
	const raw = `{"suffix":9007199254740993}`
	for _, tc := range []struct {
		format int
		values ir.ValueContract
		want   string
	}{
		{0, ir.ValueContract{}, "openai/model-9007199254740992"},
		{2, ir.ExactValueContract(), "openai/model-9007199254740993"},
	} {
		launch := model.RouteViewForLaunchUnder(t.Context(), tc.values, wf, model.ModelOverrides{}, nil, map[string]string{"route": raw}, []string{"route"})
		resume, err := resumeRouteView(t.Context(), &store.Run{FormatVersion: tc.format, Inputs: map[string]any{"route": raw}}, wf)
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range []model.RouteView{launch, resume} {
			got, ok, _ := ir.PolicyLadderFromView(v.Vars).StageModel("claw", "openai_key", node.Model, "", llmroute.ClassTable{}, true)
			if !ok || got != tc.want {
				t.Errorf("format %d: model %q, want %q", tc.format, got, tc.want)
			}
		}
	}
}
