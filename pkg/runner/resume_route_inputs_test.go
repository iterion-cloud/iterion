package runner

import (
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/usagecap"
)

func resumedLadderMessage() *queue.RunMessage {
	return &queue.RunMessage{RunID: "resume-routes", WorkflowName: "wf", Resume: &queue.ResumeSpec{},
		ContentBoundary: &store.RunContentBoundary{Kind: store.ContentBoundaryTeamGateway},
		Fallback:        queue.RunFallback{{Policy: true, Backend: "claw", Provider: "openai_key", On: []string{"usage_window"}}},
	}
}

// A resume publication carries no Vars. Check the real executor's mutated
// workflow and the run timeline, before dispatch can prune an incorrect stage.
func TestResumedLadderReadsStoredInputs(t *testing.T) {
	const gateway = "openai_compatible/team/test"
	const vendor = "anthropic/claude-opus-5"
	for _, tc := range []struct{ name, def, input, want string }{
		{"from gateway default", gateway, vendor, "openai/gpt-6-sol"},
		{"to gateway", vendor, gateway, ""},
		{"vendor model overrides vendor default", vendor, "openai/chosen", "openai/chosen"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, err := store.New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			r := &Runner{cfg: Config{Store: st, Logger: iterlog.Nop()}}
			msg := resumedLadderMessage()
			ctx := preparedRunnerFixture(t, t.Context(), r, msg.RunID)
			run, err := st.LoadRun(ctx, msg.RunID)
			if err != nil {
				t.Fatal(err)
			}
			run.Inputs = map[string]any{"m": tc.input}
			if err := st.SaveRun(ctx, run); err != nil {
				t.Fatal(err)
			}
			node := agentRoute("work", "claw", "", "{{vars.m}}")
			wf := chainWorkflow(node)
			wf.Vars = map[string]*ir.Var{"m": varString("m", tc.def)}
			exec, _, err := r.buildExecutor(ctx, msg, wf, t.TempDir(), iterlog.Nop(), nil, &runSecretGuard{})
			if err != nil {
				t.Fatal(err)
			}
			defer closeExecutor(exec)
			got := node.GetFallbacks()
			if tc.want == "" && len(got) != 0 || tc.want != "" && (len(got) != 1 || got[0].Model != tc.want || !got[0].Policy) {
				t.Errorf("stages = %+v, want crossing %q", got, tc.want)
			}
			events, err := st.LoadEvents(ctx, msg.RunID)
			if err != nil {
				t.Fatal(err)
			}
			refused := 0
			for _, e := range events {
				if e.Type == store.EventRunFallbackRefused {
					refused++
					reason, _ := e.Data["reason"].(string)
					if !strings.Contains(reason, "team_gateway") {
						t.Error("wrong refusal reason")
					}
				}
			}
			if tc.want == "" && refused != 1 || tc.want != "" && refused != 0 {
				t.Errorf("%d refusals for crossing %q", refused, tc.want)
			}
			if len(msg.Vars) != 0 {
				t.Error("route inputs leaked into the message")
			}
		})
	}
}

func TestResumedLadderEscapesOnTheSameInputsAsTheCap(t *testing.T) {
	blankAnthropicWireEnv(t)
	ctx := forfaitBesidePinnedKeys(t)
	hard := usagecap.NewMemStore()
	weekCapped(t, hard, platformKey("fp-forfait"), time.Now().UTC().Add(30*time.Hour))
	for _, tc := range []struct {
		name, def, input string
		park             bool
	}{
		{"launch opens the crossing", "openai_compatible/team/test", "claude-opus-5", false},
		{"launch closes the crossing", "claude-opus-5", "openai_compatible/team/test", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg := resumedLadderMessage()
			rs := &inputStore{run: &store.Run{ID: msg.RunID, Status: store.RunStatusFailedResumable, Inputs: map[string]any{"m": tc.input}}}
			r := capRunner(capTestPolicy(), hard, rs)
			wf := chainWorkflow(agentRoute("work", "claude_code", "", "{{vars.m}}"))
			wf.Vars = map[string]*ir.Var{"m": varString("m", tc.def)}
			err := r.usageCapPreflight(ctx, wf, msg, iterlog.Nop())
			if (err != nil) != tc.park {
				t.Errorf("parked = %v, want %v", err, tc.park)
			}
			if rs.load != 1 {
				t.Errorf("%d input reads, want 1", rs.load)
			}
			prepared := attemptRouteInputs(rs.run, msg)
			err = r.admitAttempt(ctx, wf, msg, prepared)
			if (err != nil) != tc.park || rs.load != 1 {
				t.Errorf("prepared admission: err = %v, input reads = %d, want parked=%v without another read", err, rs.load, tc.park)
			}
		})
	}
}

// The stored selection feeds the screen without becoming the executor's
// text seed. The engine installs its resolved variables later.
func TestResumedLadderKeepsTheSeedSeparate(t *testing.T) {
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r := &Runner{cfg: Config{Store: st, Logger: iterlog.Nop()}}
	msg := resumedLadderMessage()
	msg.Fallback = queue.RunFallback{{Backend: "claude_code", Model: "claude-opus-5"}}
	ctx := preparedRunnerFixture(t, t.Context(), r, msg.RunID)
	node := agentRoute("work", "{{vars.b}}", "", "claude-opus-5")
	wf := chainWorkflow(node)
	wf.Vars = map[string]*ir.Var{"b": varString("b", "claw")}
	inputs := attemptRouteInputs(&store.Run{Inputs: map[string]any{"b": "claude_code"}}, msg)
	exec, _, err := r.buildExecutor(ctx, msg, wf, t.TempDir(), iterlog.Nop(), nil, &runSecretGuard{}, inputs)
	if err != nil {
		t.Fatal(err)
	}
	defer closeExecutor(exec)
	if len(node.GetFallbacks()) != 1 {
		t.Error("the operator fallback must see the stored backend")
	}
	if got := exec.(interface{ EffectiveBackendName(ir.Node) string }).EffectiveBackendName(node); got == "claude_code" {
		t.Fatal("routing inputs replaced the executor's seed before the engine supplied its variables")
	}
}

func TestAttemptRouteInputs(t *testing.T) {
	msg := resumedLadderMessage()
	run := &store.Run{Inputs: map[string]any{"m": "stored"}}
	if got := attemptRouteInputs(run, msg)["m"]; got != "stored" {
		t.Error("published resume missed the run input")
	}
	msg.Vars = map[string]any{"m": "wire"}
	if got := attemptRouteInputs(run, msg)["m"]; got != "wire" {
		t.Error("redelivered launch lost its own variables")
	}
	msg.Resume = nil
	if got := attemptRouteInputs(run, msg)["m"]; got != "wire" {
		t.Error("fresh launch lost its own variables")
	}
	format, protocol := store.ExactBirths.Binding()
	run.FormatVersion = int(format)
	run.DataProtocol = protocol
	if got := attemptRouteInputs(run, msg)["m"]; got != "stored" {
		t.Error("exact run read the lossy wire value")
	}
	run.Inputs = nil
	if got := attemptRouteInputs(run, msg); got == nil || len(got) != 0 {
		t.Error("empty stored input must be an explicit empty reading")
	}
}
