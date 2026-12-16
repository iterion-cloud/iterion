package runner

import (
	"testing"

	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// TestAPickupBudgetDecidesTheBirthsTemplateByItsDelivery is the max_duration
// a delivery of a run bound Exact × Incarnation executes on (pickupBudget):
// the birth's value for the templates its birth expanded, the workflow's own
// and a launch's ask, and the pod's expansion for a resume's own ask. The
// delivery tells a launch from a resume (msg.Resume), never the run's record:
// a resume's publisher persists its merged ask (Run.BudgetOverrides) once its
// message is published, so the pickup reads the record before or after that
// write, and each resume case runs in both orderings.
func TestAPickupBudgetDecidesTheBirthsTemplateByItsDelivery(t *testing.T) {
	const launchVar, resumeVar = "PICKUP_BUDGET_TEST_LAUNCH_DURATION", "PICKUP_BUDGET_TEST_RESUME_DURATION"
	format, protocol := store.ExactBirths.Binding()
	exact := func(birth string, ask *store.RunBudgetOverrides) *store.Run {
		return &store.Run{ID: "run-pickup-budget", FormatVersion: int(format), DataProtocol: protocol, BirthBudget: &store.RunBudget{MaxDuration: birth}, BudgetOverrides: ask}
	}
	envDeclared := "${" + launchVar + ":-30m}"
	launchAsk := "${" + launchVar + ":-1h}"
	resumeAsk := "${" + resumeVar + ":-10m}"
	cases := []struct {
		name     string
		declared string
		run      *store.Run
		msg      *queue.RunMessage
		// podEnv is the runner pod's environment.
		podEnv map[string]string
		want   string
	}{
		{name: "a resume's env-read ask, the record read before the publisher persists it",
			declared: envDeclared, run: exact("30m", nil),
			msg:  &queue.RunMessage{Resume: &queue.ResumeSpec{}, Budget: &queue.BudgetOverrides{MaxDuration: resumeAsk}},
			want: "10m"},
		{name: "a resume's env-read ask, the record read after the publisher persists it",
			declared: envDeclared, run: exact("30m", &store.RunBudgetOverrides{MaxDuration: resumeAsk}),
			msg:  &queue.RunMessage{Resume: &queue.ResumeSpec{}, Budget: &queue.BudgetOverrides{MaxDuration: resumeAsk}},
			want: "10m"},
		{name: "a resume's env-read ask over a launch's, the record read before the publisher persists it",
			declared: "2h", run: exact("1h", &store.RunBudgetOverrides{MaxDuration: launchAsk}),
			msg:  &queue.RunMessage{Resume: &queue.ResumeSpec{}, Budget: &queue.BudgetOverrides{MaxDuration: resumeAsk}},
			want: "10m"},
		{name: "a resume's env-read ask over a launch's, the record read after the publisher persists it",
			declared: "2h", run: exact("1h", &store.RunBudgetOverrides{MaxDuration: resumeAsk}),
			msg:  &queue.RunMessage{Resume: &queue.ResumeSpec{}, Budget: &queue.BudgetOverrides{MaxDuration: resumeAsk}},
			want: "10m"},
		{name: "a resume that asks no duration keeps the workflow's birth value",
			declared: envDeclared, run: exact("30m", &store.RunBudgetOverrides{MaxTokens: 1000}),
			msg:    &queue.RunMessage{Resume: &queue.ResumeSpec{}, Budget: &queue.BudgetOverrides{MaxTokens: 1000}},
			podEnv: map[string]string{launchVar: "3h"},
			want:   "30m"},
		{name: "a launch's env-read ask the pod expands looser",
			declared: "2h", run: exact("10m", &store.RunBudgetOverrides{MaxDuration: launchAsk}),
			msg:    &queue.RunMessage{Budget: &queue.BudgetOverrides{MaxDuration: launchAsk}},
			podEnv: map[string]string{launchVar: "3h"},
			want:   "10m"},
		{name: "a launch's bare env-read ask the pod leaves unset",
			declared: "2h", run: exact("10m", &store.RunBudgetOverrides{MaxDuration: "$" + launchVar}),
			msg:    &queue.RunMessage{Budget: &queue.BudgetOverrides{MaxDuration: "$" + launchVar}},
			podEnv: map[string]string{launchVar: ""},
			want:   "10m"},
		{name: "the workflow's env-read duration the pod expands looser",
			declared: envDeclared, run: exact("30m", nil),
			msg:    &queue.RunMessage{},
			podEnv: map[string]string{launchVar: "3h"},
			want:   "30m"},
		{name: "a protocol-0 run expands on its pod",
			declared: envDeclared, run: &store.Run{ID: "run-pickup-budget", FormatVersion: store.RunFormatVersion},
			msg:    &queue.RunMessage{Budget: &queue.BudgetOverrides{MaxDuration: launchAsk}},
			podEnv: map[string]string{launchVar: "3h"},
			want:   "3h"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(launchVar, "")
			t.Setenv(resumeVar, "")
			for k, v := range tc.podEnv {
				t.Setenv(k, v)
			}
			wf := &ir.Workflow{Budget: &ir.Budget{MaxDuration: tc.declared}}
			if err := pickupBudget(wf, tc.run, tc.msg, iterlog.Nop()); err != nil {
				t.Fatalf("pickupBudget: %v", err)
			}
			if got := ir.ExpandEnvWithDefault(wf.Budget.MaxDuration); got != tc.want {
				t.Fatalf("the delivery executes on max_duration %q (%q on this pod), want %q", wf.Budget.MaxDuration, got, tc.want)
			}
		})
	}
}
