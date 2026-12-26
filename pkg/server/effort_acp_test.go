package server

import (
	"slices"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/backend/modelroute"
)

// TestEffortCapabilities_ACPRoutesAnswerTheProfileMatrix pins the effort
// picker of a qualified ACP route to the matrix the runtime coerces against
// (modelroute.Route.ACPEfforts, read by coerceEffortForRoute and the vendor
// input check), not to the claw registry entry of the bare wire id. The
// registry offers minimal for gpt-5.4 and hides none/xhigh, and names a
// default the ACP turn never sends: with no declared effort the host sends
// none, so the answer carries no default. Only claw runs ACP turns: the
// frozen claude_code backend (ADR-178) keeps the registry answer it gives
// the bare wire id.
func TestEffortCapabilities_ACPRoutesAnswerTheProfileMatrix(t *testing.T) {
	_, hs := newTestServer(t)

	for _, wire := range []string{modelroute.ACPClaudeModel, modelroute.ACPCodexModel} {
		spec := modelroute.ACP + "/" + wire
		want := modelroute.Parse(spec).ACPEfforts()
		if len(want) == 0 {
			t.Fatalf("%s: modelroute names no ACP efforts; the pinned pair is not qualified", spec)
		}
		got := getEffortCaps(t, hs.URL, "claw", spec)
		if !slices.Equal(got.Supported, want) {
			t.Errorf("claw %s: Supported=%v, want the route's ACP efforts %v", spec, got.Supported, want)
		}
		if got.Default != "" {
			t.Errorf("claw %s: Default=%q, want empty (an ACP turn with no declared effort sends none)", spec, got.Default)
		}
		if got.Source != "acp-profile" {
			t.Errorf("claw %s: Source=%q, want %q", spec, got.Source, "acp-profile")
		}

		cc, bare := getEffortCaps(t, hs.URL, "claude_code", spec), getEffortCaps(t, hs.URL, "claude_code", wire)
		if cc.Source != "claw-registry" || cc.Default != bare.Default || !slices.Equal(cc.Supported, bare.Supported) {
			t.Errorf("claude_code %s = %+v, want the registry answer of %s %+v", spec, cc, wire, bare)
		}
	}
}

// TestEffortCapabilities_NonACPRoutesKeepTheRegistry proves the ACP branch
// only catches qualified pairs: the same wire ids served directly or through
// a vendor prefix keep the claw registry answer, and an unqualified acp/
// spec falls through to the registry lookup too (the runtime refuses such a
// spec; this only pins that the ACP branch does not answer for it).
func TestEffortCapabilities_NonACPRoutesKeepTheRegistry(t *testing.T) {
	_, hs := newTestServer(t)

	cases := []struct {
		model     string
		required  []string
		forbidden []string
		def       string
	}{
		{"gpt-5.4", []string{"minimal", "low", "medium", "high"}, []string{"ultracode"}, "medium"},
		{"openai/gpt-5.4", []string{"minimal", "low", "medium", "high"}, []string{"ultracode"}, "medium"},
		{"claude-sonnet-4-6", []string{"low", "medium", "high", "max"}, []string{"ultracode"}, "high"},
		{"anthropic/claude-sonnet-4-6", []string{"low", "medium", "high", "max"}, []string{"ultracode"}, "high"},
	}
	for _, tc := range cases {
		got := getEffortCaps(t, hs.URL, "claw", tc.model)
		if got.Source != "claw-registry" {
			t.Errorf("%s: Source=%q, want %q", tc.model, got.Source, "claw-registry")
		}
		if got.Default != tc.def {
			t.Errorf("%s: Default=%q, want %q", tc.model, got.Default, tc.def)
		}
		assertEffortLevels(t, got.Supported, tc.required, tc.forbidden)
	}

	unqualified := getEffortCaps(t, hs.URL, "claw", modelroute.ACP+"/test-model")
	if unqualified.Source != "claw-registry" {
		t.Errorf("acp/test-model: Source=%q, want %q (an unqualified pair has no ACP matrix)", unqualified.Source, "claw-registry")
	}
}
