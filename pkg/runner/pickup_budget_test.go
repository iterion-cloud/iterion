package runner

import (
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// TestAPickupBudgetDecidesTheBirthsTemplateByItsDelivery is the max_duration
// a delivery of a run bound Exact × Incarnation executes on (pickupBudget):
// the birth's value for the templates its birth expanded, the workflow's own
// and a launch's ask, replayed by a resume that asks no duration included
// (ResumeSpec.DurationReplayed), and the pod's expansion for a resume's own
// ask, the launch's string asked again included, and for a replay over a
// birth that bound no duration (none, a template it recorded, or a zero or
// negative value the engine reads as no limit): that
// replay is an earlier resume's own ask. A launch's message, the runner
// admitting it as a resume included (ResumeSpec.FromLaunch), takes the
// birth's value whatever its birth bound. The delivery tells a launch
// from a resume (msg.Resume), never the run's record:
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
		{name: "a resume that asks no duration replays the launch's env-read ask the pod expands looser",
			declared: "2h", run: exact("10m", &store.RunBudgetOverrides{MaxDuration: launchAsk}),
			msg:    &queue.RunMessage{Resume: &queue.ResumeSpec{DurationReplayed: true}, Budget: &queue.BudgetOverrides{MaxDuration: launchAsk}},
			podEnv: map[string]string{launchVar: "3h"},
			want:   "10m"},
		{name: "a resume that asks no duration replays the launch's bare env-read ask the pod leaves unset",
			declared: "2h", run: exact("10m", &store.RunBudgetOverrides{MaxDuration: "$" + launchVar}),
			msg:    &queue.RunMessage{Resume: &queue.ResumeSpec{DurationReplayed: true}, Budget: &queue.BudgetOverrides{MaxDuration: "$" + launchVar}},
			podEnv: map[string]string{launchVar: ""},
			want:   "10m"},
		{name: "a resume that asks no duration replays an earlier resume's env-read ask over a birth that bound none",
			declared: "", run: exact("", &store.RunBudgetOverrides{MaxDuration: resumeAsk}),
			msg:  &queue.RunMessage{Resume: &queue.ResumeSpec{DurationReplayed: true}, Budget: &queue.BudgetOverrides{MaxDuration: resumeAsk}},
			want: "10m"},
		{name: "a resume that asks no duration replays an earlier resume's env-read ask over a birth of 0s, no limit to the engine",
			declared: "", run: exact("0s", &store.RunBudgetOverrides{MaxDuration: resumeAsk}),
			msg:  &queue.RunMessage{Resume: &queue.ResumeSpec{DurationReplayed: true}, Budget: &queue.BudgetOverrides{MaxDuration: resumeAsk}},
			want: "10m"},
		{name: "a resume that asks no duration replays an earlier resume's env-read ask over a birth of 0, no limit to the engine",
			declared: "", run: exact("0", &store.RunBudgetOverrides{MaxDuration: resumeAsk}),
			msg:  &queue.RunMessage{Resume: &queue.ResumeSpec{DurationReplayed: true}, Budget: &queue.BudgetOverrides{MaxDuration: resumeAsk}},
			want: "10m"},
		{name: "a resume that asks no duration replays an earlier resume's env-read ask over a birth of a negative, no limit to the engine",
			declared: "", run: exact("-1s", &store.RunBudgetOverrides{MaxDuration: resumeAsk}),
			msg:  &queue.RunMessage{Resume: &queue.ResumeSpec{DurationReplayed: true}, Budget: &queue.BudgetOverrides{MaxDuration: resumeAsk}},
			want: "10m"},
		{name: "a resume that asks no duration replays an earlier resume's env-read ask over a birth that recorded the workflow's unset template",
			declared: "$" + launchVar, run: exact("$"+launchVar, &store.RunBudgetOverrides{MaxDuration: resumeAsk}),
			msg:    &queue.RunMessage{Resume: &queue.ResumeSpec{DurationReplayed: true}, Budget: &queue.BudgetOverrides{MaxDuration: resumeAsk}},
			podEnv: map[string]string{launchVar: ""},
			want:   "10m"},
		{name: "a resume that asks the launch's env-read ask again expands it on the pod",
			declared: "2h", run: exact("10m", &store.RunBudgetOverrides{MaxDuration: launchAsk}),
			msg:    &queue.RunMessage{Resume: &queue.ResumeSpec{}, Budget: &queue.BudgetOverrides{MaxDuration: launchAsk}},
			podEnv: map[string]string{launchVar: "3h"},
			want:   "3h"},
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
		{name: "a launch's env-read ask keeps its birth's value over a birth that bound none",
			declared: "", run: exact("", &store.RunBudgetOverrides{MaxDuration: launchAsk}),
			msg:  &queue.RunMessage{Budget: &queue.BudgetOverrides{MaxDuration: launchAsk}},
			want: ""},
		{name: "a launch the runner admits as a resume keeps its birth's value over a birth that bound none",
			declared: "", run: exact("", &store.RunBudgetOverrides{MaxDuration: launchAsk}),
			msg:  &queue.RunMessage{Resume: &queue.ResumeSpec{FromLaunch: true}, Budget: &queue.BudgetOverrides{MaxDuration: launchAsk}},
			want: ""},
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
		{name: "a protocol-0 run's resume that asks no duration expands on its pod",
			declared: envDeclared, run: &store.Run{ID: "run-pickup-budget", FormatVersion: store.RunFormatVersion, BudgetOverrides: &store.RunBudgetOverrides{MaxDuration: launchAsk}},
			msg:    &queue.RunMessage{Resume: &queue.ResumeSpec{DurationReplayed: true}, Budget: &queue.BudgetOverrides{MaxDuration: launchAsk}},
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

// TestALaunchTheRunnerAdmitsAsAResumeExecutesOnItsBirthsDuration is the
// max_duration of a launch message the runner itself admits as a resume
// (dispositionForStatus on a run that executed since, redeliveredResume on
// an orphan's adoption): its ask is the launch's, which its birth expanded,
// so it executes on the birth's value as its first delivery did, and so does
// a resume message that replays it (ResumeSpec.DurationReplayed). A resume
// message redelivered keeps its own ask's expansion on this pod.
func TestALaunchTheRunnerAdmitsAsAResumeExecutesOnItsBirthsDuration(t *testing.T) {
	const askVar = "PICKUP_BUDGET_TEST_REDELIVERED_DURATION"
	format, protocol := store.ExactBirths.Binding()
	published := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	exact := func(status store.RunStatus, ask string) *store.Run {
		queuedAt := published
		return &store.Run{ID: "run-pickup-budget", FormatVersion: int(format), DataProtocol: protocol,
			Status: status, QueuedAt: &queuedAt,
			Attempts:        []store.RunAttempt{{StartedAt: published.Add(time.Second)}},
			BirthBudget:     &store.RunBudget{MaxDuration: "30m"},
			BudgetOverrides: &store.RunBudgetOverrides{MaxDuration: ask}}
	}
	message := func(resume *queue.ResumeSpec, ask string) *queue.RunMessage {
		return &queue.RunMessage{RunID: "run-pickup-budget", PublishedAtRFC: published.Add(time.Millisecond).Format(time.RFC3339Nano),
			Resume: resume, Budget: &queue.BudgetOverrides{MaxDuration: ask}}
	}
	redelivered := func(t *testing.T, run *store.Run, msg *queue.RunMessage) {
		t.Helper()
		if out := dispositionForStatus(msg, run); !out.proceed || msg.Resume == nil {
			t.Fatalf("admission of the redelivery = proceed %v, resume %+v; want a resume that proceeds — the premise of this case", out.proceed, msg.Resume)
		}
	}
	adopted := func(t *testing.T, _ *store.Run, msg *queue.RunMessage) {
		t.Helper()
		msg.Resume = redeliveredResume(msg.Resume, store.AttemptRecovered)
	}
	cases := []struct {
		name   string
		status store.RunStatus
		resume *queue.ResumeSpec
		admit  func(*testing.T, *store.Run, *queue.RunMessage)
		ask    string
		podEnv string
		want   string
	}{
		{name: "a redelivered launch's defaulted ask the pod expands looser",
			status: store.RunStatusFailedResumable, admit: redelivered,
			ask: "${" + askVar + ":-30m}", podEnv: "4h", want: "30m"},
		{name: "a redelivered launch's bare ask the pod leaves unset",
			status: store.RunStatusFailedResumable, admit: redelivered,
			ask: "$" + askVar, want: "30m"},
		{name: "an adopted launch's defaulted ask the pod expands looser",
			status: store.RunStatusRunning, admit: adopted,
			ask: "${" + askVar + ":-30m}", podEnv: "4h", want: "30m"},
		{name: "an adopted launch's bare ask the pod leaves unset",
			status: store.RunStatusRunning, admit: adopted,
			ask: "$" + askVar, want: "30m"},
		{name: "a redelivered resume's ask expands on the pod",
			status: store.RunStatusFailedResumable, resume: &queue.ResumeSpec{}, admit: redelivered,
			ask: "${" + askVar + ":-30m}", podEnv: "4h", want: "4h"},
		{name: "an adopted resume's ask expands on the pod",
			status: store.RunStatusRunning, resume: &queue.ResumeSpec{}, admit: adopted,
			ask: "${" + askVar + ":-30m}", podEnv: "4h", want: "4h"},
		{name: "a redelivered resume that replays the launch's ask keeps the birth",
			status: store.RunStatusFailedResumable, resume: &queue.ResumeSpec{DurationReplayed: true}, admit: redelivered,
			ask: "${" + askVar + ":-30m}", podEnv: "4h", want: "30m"},
		{name: "an adopted resume that replays the launch's ask keeps the birth",
			status: store.RunStatusRunning, resume: &queue.ResumeSpec{DurationReplayed: true}, admit: adopted,
			ask: "${" + askVar + ":-30m}", podEnv: "4h", want: "30m"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(askVar, tc.podEnv)
			run, msg := exact(tc.status, tc.ask), message(tc.resume, tc.ask)
			tc.admit(t, run, msg)
			wf := &ir.Workflow{Budget: &ir.Budget{MaxDuration: "2h"}}
			if err := pickupBudget(wf, run, msg, iterlog.Nop()); err != nil {
				t.Fatalf("pickupBudget: %v", err)
			}
			if got := ir.ExpandEnvWithDefault(wf.Budget.MaxDuration); got != tc.want {
				t.Fatalf("the delivery executes on max_duration %q (%q on this pod), want %q", wf.Budget.MaxDuration, got, tc.want)
			}
		})
	}
}
