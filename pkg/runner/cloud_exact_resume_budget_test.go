//go:build iterion_exact

package runner

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/server/cloudpublisher"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

// TestACloudResumeThatAsksNoDurationExecutesOnItsBirths is ADR-181 D3 on a
// resume of a cloud-born Exact run: its launch asked an env-read
// max_duration, which the launcher expanded at the birth and the runner pod
// expands looser. A resume that asks no max_duration replays the launch's
// ask, which the real publisher marks (SubmitResume,
// queue.ResumeSpec.DurationReplayed), and the real runner executes it on the
// birth's value, as the launch's own delivery does; a resume that asks its
// own env-read max_duration expands it on the pod. A run born legacy (a
// store whose birth policy is not exact) expands either on the pod. Each
// case runs on the filesystem store and on Mongo, where an Exact resume is
// judged at its pickup.
func TestACloudResumeThatAsksNoDurationExecutesOnItsBirths(t *testing.T) {
	const launchVar, resumeVar = "S4411_TEST_LAUNCH_MAX_DURATION", "S4411_TEST_RESUME_MAX_DURATION"
	launchAsk := "${" + launchVar + ":-30m}"
	cases := []struct {
		name   string
		legacy bool
		ask    *ir.BudgetOverrides
		// replayed is the marker the publisher sets on the wire.
		replayed bool
		want     string
	}{
		{name: "a resume that asks nothing", replayed: true, want: "30m"},
		{name: "a resume that asks another cap", ask: &ir.BudgetOverrides{MaxTokens: 400000}, replayed: true, want: "30m"},
		{name: "a resume that asks its own env-read duration", ask: &ir.BudgetOverrides{MaxDuration: "${" + resumeVar + ":-10m}"}, want: "2h"},
		{name: "a legacy run's resume that asks nothing", legacy: true, replayed: true, want: "4h"},
	}
	for backend, open := range exactStampStores(t) {
		for _, tc := range cases {
			t.Run(backend+"/"+tc.name, func(t *testing.T) {
				storetest.RequireIncarnation(t)
				t.Setenv("ITERION_SANDBOX_DEFAULT", "none")
				t.Setenv(launchVar, "")
				t.Setenv(resumeVar, "")
				st := open(t)
				if tc.legacy {
					legacyBirths(t, st)
				}
				// A Mongo Exact run's resume claim refuses a checkpoint whose
				// interaction it consumed (#4186): there the witness is the
				// pickup's decision, not the execution.
				execute := backend != "mongo" || tc.legacy
				resumeOnTheRunner(t, st, execute, launchAsk, tc.ask, tc.legacy, tc.replayed, map[string]string{launchVar: "4h", resumeVar: "2h"}, tc.want)
			})
		}
	}
}

// resumeOnTheRunner births a run through the real publisher on st, its
// launch asking max_duration launchAsk, pauses it on its human gate, then
// resumes it through the real publisher with the gate's answer and ask, and
// picks the resume up through the real runner in the pod's environment
// podEnv. It judges the run's binding, the max_duration the pickup applies
// and the wire's marker, then, when execute is set, executes the resume and
// judges the max_duration it executed on.
func resumeOnTheRunner(t *testing.T, st stampWritesStore, execute bool, launchAsk string, ask *ir.BudgetOverrides, legacy, replayed bool, podEnv map[string]string, want string) {
	t.Helper()
	const source = "schema answer:\n  go: bool\n\nprompt ask:\n  Continue?\n\nhuman gate:\n  interaction: human\n  instructions: ask\n  output: answer\n\nworkflow main:\n  worktree: none\n  sandbox: none\n  entry: gate\n  gate -> done\n"
	const id = "cloud-exact-resume"
	ctx := store.WithIdentity(context.Background(), "team-1", "u1")
	var delivery queue.RunMessage
	publisher := cloudpublisher.NewForTesting(cloudpublisher.Config{Store: st, Logger: iterlog.Nop()}, func(_ context.Context, msg *queue.RunMessage) error {
		if err := msg.Validate(); err != nil {
			return err
		}
		body, err := json.Marshal(msg)
		if err != nil {
			return err
		}
		delivery = queue.RunMessage{}
		return json.Unmarshal(body, &delivery)
	})
	wf, _ := transportWorkflow(t, source)
	launch := runview.LaunchSpec{FilePath: "main.bot", Source: source, Budget: &ir.BudgetOverrides{MaxDuration: launchAsk}}
	if _, err := publisher.SubmitLaunch(ctx, id, launch, wf, &runview.CompiledSource{Hash: "hash"}); err != nil {
		t.Fatalf("launch: %v", err)
	}
	bctx, born, err := store.ObserveRun(ctx, st, id)
	if err != nil {
		t.Fatal(err)
	}
	if bornExactRun(born) == legacy {
		t.Fatalf("fixture: run born format %d × protocol %d, want exact %v", born.FormatVersion, born.DataProtocol, !legacy)
	}
	if !legacy && (born.BirthBudget == nil || born.BirthBudget.MaxDuration != "30m") {
		t.Fatalf("fixture: birth budget %+v, want the launcher's expansion 30m", born.BirthBudget)
	}
	// The run waits on its gate, as its engine pauses it: the interaction
	// and the checkpoint that points at it.
	gate := id + "_gate"
	questions := map[string]any{"go": "Continue?"}
	if err := st.WriteInteraction(bctx, &store.Interaction{ID: gate, RunID: id, NodeID: "gate", RequestedAt: time.Now().UTC(), Questions: questions}); err != nil {
		t.Fatalf("fixture: interaction: %v", err)
	}
	if err := st.PauseRun(bctx, id, &store.Checkpoint{NodeID: "gate", InteractionID: gate, InteractionQuestions: questions}); err != nil {
		t.Fatalf("fixture: pause the run: %v", err)
	}

	for k, v := range podEnv {
		t.Setenv(k, v)
	}
	if err := publisher.SubmitResume(ctx, runview.ResumeSpec{RunID: id, FilePath: "main.bot", Source: source, Answers: map[string]any{"go": true}, Budget: ask}, wf, &runview.CompiledSource{Hash: "hash"}); err != nil {
		t.Fatalf("resume: %v", err)
	}

	r := &Runner{cfg: Config{Store: st, WorkDir: t.TempDir(), HeartbeatInterval: time.Minute, Logger: iterlog.Nop()}}
	pre := r.resolveDeliveryPreconditions(context.Background(), &delivery)
	if !pre.proceed {
		t.Fatalf("the pickup did not proceed: %+v", pre)
	}
	picked, _ := transportWorkflow(t, source)
	if err := pickupBudget(picked, pre.preRun, &delivery, iterlog.Nop()); err != nil {
		t.Fatalf("the pickup's budget: %v", err)
	}
	if picked.Budget == nil {
		t.Fatalf("the pickup applies no budget, want max_duration %s", want)
	}
	if got := ir.ExpandEnvWithDefault(picked.Budget.MaxDuration); got != want {
		t.Fatalf("the pickup applies max_duration %q (%q on this pod), want %s", picked.Budget.MaxDuration, got, want)
	}
	if delivery.Resume == nil || delivery.Resume.DurationReplayed != replayed {
		t.Fatalf("the resume's wire spec %+v, want duration_replayed %v", delivery.Resume, replayed)
	}
	if !execute {
		return
	}
	runCtx, err := bindPickedDelivery(store.WithIdentity(context.Background(), delivery.TenantID, delivery.OwnerID), pre)
	if err != nil {
		t.Fatalf("processOne's binding of the delivery: %v", err)
	}
	leaseCtx, cancel := context.WithCancelCause(runCtx)
	defer cancel(nil)
	if err := r.executeHoldingLease(leaseCtx, cancel, &delivery, pre.preRun, &countingLease{}, nopProgress{}, nil); err != nil {
		t.Fatalf("the runner's resume: %v", err)
	}
	_, after, err := store.ObserveRun(ctx, st, id)
	if err != nil {
		t.Fatal(err)
	}
	if after.Status != store.RunStatusFinished || after.BirthID != born.BirthID {
		t.Fatalf("run reads %s (%s) on birth %q, want finished on its birth %q", after.Status, after.Error, after.BirthID, born.BirthID)
	}
	if after.Budget == nil || after.Budget.MaxDuration != want {
		t.Fatalf("the resume executed on budget %+v, want max_duration %s", after.Budget, want)
	}
}

// legacyBirths makes st birth legacy runs: its exact-births ledger reads
// absent on both handles the birth policy is read through.
func legacyBirths(t *testing.T, st stampWritesStore) {
	t.Helper()
	storetest.SetExactBirthsLedger(t, st, store.ExactBirthsAbsent)
	switch inner := st.(type) {
	case *fsStampStore:
		storetest.SetExactBirthsLedger(t, inner.FilesystemRunStore, store.ExactBirthsAbsent)
	case *mongoStampStore:
		storetest.SetExactBirthsLedger(t, inner.Store, store.ExactBirthsAbsent)
	default:
		t.Fatalf("fixture: store %T has no inner handle to set", st)
	}
}
