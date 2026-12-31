package runner

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/acptest"
	"github.com/iterion-cloud/iterion/pkg/backend/acp"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/store"
)

const maskingBot = `schema text_out:
  text: string

schema redacted_out:
  redacted: string

schema answer:
  go: bool

prompt text:
  Continue?

tool seed:
  command: ` + "`" + `printf '{"text":"write to someone@example.org"}'` + "`" + `
  output: text_out

tool mask:
  command: "privacy_filter"
  output: redacted_out

human gate:
  interaction: human
  instructions: text
  output: answer

tool restore:
  command: "privacy_unfilter"
  output: text_out

tool show:
  command: "echo {{input.text}} > $WITNESS_OUT/restored"

workflow wf:
  worktree: none
  entry: seed
  seed -> mask with {
    text: "{{outputs.seed.text}}"
  }
  mask -> gate
  gate -> restore with {
    text: "{{outputs.mask.redacted}}"
  }
  restore -> show with {
    text: "{{outputs.restore.text}}"
  }
  show -> done
`

// TestStateOfARunLastsAsLongAsTheRun masks a value, pauses, and restores it in
// a second delivery on the same pod: the vault waited there. Nothing of the
// run is left once it is over.
func TestStateOfARunLastsAsLongAsTheRun(t *testing.T) {
	ctx := store.WithLeaseIdentity(store.WithIdentity(t.Context(), "team-a", "owner"), "team-a", "")
	w := newWorkspaceRunner(t)
	out := t.TempDir()
	t.Setenv("WITNESS_OUT", out)
	r := &Runner{cfg: Config{Store: w.store, WorkDir: w.base, SandboxOverride: "none", Logger: iterlog.Nop()}}
	msg := &queue.RunMessage{RunID: "run-a", TenantID: "team-a", OwnerID: "owner", WorkflowName: "wf", IRCompiled: marshalBot(t, maskingBot)}
	preparedRunnerFixture(t, ctx, r, msg.RunID)
	if err := r.executeRun(ctx, msg, nil, nil); !errors.Is(err, runtime.ErrRunPaused) {
		t.Fatalf("the run does not wait at its gate: %v", err)
	}
	state := filepath.Join(w.base, "state", msg.RunID)
	if vaults, err := filepath.Glob(filepath.Join(state, "runs", "*", "pii_vault.json")); err != nil || len(vaults) != 1 {
		t.Errorf("a paused run keeps the vaults %v (%v)", vaults, err)
	}
	run, err := w.store.LoadRun(ctx, msg.RunID)
	if err != nil {
		t.Fatal(err)
	}
	msg.WorkflowHash, msg.Resume = run.WorkflowHash, &queue.ResumeSpec{Answers: map[string]any{"go": true}}
	if err := r.executeRun(ctx, msg, nil, nil); err != nil {
		t.Fatal(err)
	}
	if restored, _ := os.ReadFile(filepath.Join(out, "restored")); !strings.Contains(string(restored), "someone@example.org") {
		t.Errorf("after the pause the run restores %q", restored)
	}
	if left, err := os.ReadDir(filepath.Join(w.base, "state")); err != nil || len(left) != 0 {
		t.Errorf("a finished run leaves %v (%v)", left, err)
	}
}

// TestStateGoesWithARunThatIsOver keeps the state of a run that a resume or a
// rewind can continue, and of one the store does not answer for.
func TestStateGoesWithARunThatIsOver(t *testing.T) {
	ctx := t.Context()
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r := &Runner{cfg: Config{Store: st, WorkDir: t.TempDir(), Logger: iterlog.Nop()}}
	seed := func(id, parent string, status store.RunStatus, checkpoint bool) {
		t.Helper()
		run, err := st.CreateRun(ctx, id, "wf", nil)
		if err != nil {
			t.Fatal(err)
		}
		run.Status, run.ParentRunID = status, parent
		if checkpoint {
			run.Checkpoint = &store.Checkpoint{NodeID: "work"}
		}
		if err := st.SaveRun(ctx, run); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		status     store.RunStatus
		checkpoint bool
		stays      bool
	}{
		{store.RunStatusFinished, true, false},
		{store.RunStatusFailed, false, false},
		{store.RunStatusFailed, true, true}, // a rewind continues it
		{store.RunStatusFailedResumable, true, true},
		{store.RunStatusCancelled, false, true},
		{store.RunStatusPausedWaitingHuman, true, true},
		{store.RunStatusPausedOperator, true, true},
		{store.RunStatusQueued, true, true},
		{"", false, true},
	} {
		name := fmt.Sprintf("%s-%v", strings.ReplaceAll(string(tc.status), "_", "-"), tc.checkpoint)
		// Once on its own, and once as the subbot of a run that is over.
		for _, parent := range []string{"", "over-" + name} {
			id := "run-" + name
			if parent != "" {
				id = "subbot-" + name
				seed(parent, "", store.RunStatusFinished, false)
			}
			if tc.status != "" {
				seed(id, parent, tc.status, tc.checkpoint)
			}
			ends := cmp.Or(parent, id)
			for _, dir := range []string{r.runStateDir(id), r.runStateDir(ends)} {
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			// A delivery ends with its context cancelled.
			ended, end := context.WithCancel(ctx)
			end()
			r.removeRunState(ended, ends)
			if got := isDir(r.runStateDir(id)); got != tc.stays {
				t.Errorf("the state of %s %q (checkpoint %v) stays: %v, want %v", id, tc.status, tc.checkpoint, got, tc.stays)
			}
		}
	}
}

// TestStateNeedsAWorkDirectory keeps a runner without one from writing where its
// process happens to run.
func TestStateNeedsAWorkDirectory(t *testing.T) {
	if dir := (&Runner{}).runStateDir("run"); dir != "" {
		t.Errorf("the state goes to %q", dir)
	}
}

const planningBot = `agent work:
  backend: claw
  model: "acp/test-model"
  user: "Work."
  tools: [enter_plan_mode]

human gate:
  interaction: human
  instructions: text
  output: answer

schema answer:
  go: bool

prompt text:
  Continue?

workflow wf:
  worktree: none
  entry: work
  work -> gate
  gate -> done
`

// TestPlanModeOfARunIsItsOwn has two runs of two teams enter plan mode on one
// runner, the first one still paused: each finds it off.
func TestPlanModeOfARunIsItsOwn(t *testing.T) {
	w := newWorkspaceRunner(t)
	r := &Runner{cfg: Config{Store: w.store, WorkDir: w.base, SandboxOverride: "none", Logger: iterlog.Nop()}}
	for _, team := range []string{"team-a", "team-b"} {
		ctx := store.WithLeaseIdentity(store.WithIdentity(t.Context(), team, "owner"), team, "")
		var result string
		client := acptest.Provider(t, func(req api.CreateMessageRequest) string {
			if len(req.Messages) == 1 {
				return `{"calls":[{"name":"enter_plan_mode","arguments":{}}]}`
			}
			body, err := json.Marshal(req.Messages[len(req.Messages)-1].Content)
			if err != nil {
				t.Error(err)
			}
			result = string(body)
			return `{"text":"done"}`
		})
		r.cfg.ACPProvidersFor = func(string, string) ([]acp.TurnProvider, error) { return []acp.TurnProvider{*client}, nil }
		id := "run-" + team
		preparedRunnerFixture(t, ctx, r, id)
		if err := r.executeRun(ctx, &queue.RunMessage{RunID: id, TenantID: team, OwnerID: "owner", WorkflowName: "wf", IRCompiled: marshalBot(t, planningBot)}, nil, nil); !errors.Is(err, runtime.ErrRunPaused) {
			t.Fatalf("%s: %v", id, err)
		}
		if !strings.Contains(result, `\"changed\": true`) || !strings.Contains(result, filepath.Join(w.base, "state", id)) {
			t.Errorf("%s enters plan mode: %s", id, result)
		}
	}
}

// TestStateOfASubbotGoesWithIt runs a subbot in its parent's delivery: neither
// leaves a state behind.
func TestStateOfASubbotGoesWithIt(t *testing.T) {
	ctx := store.WithLeaseIdentity(store.WithIdentity(t.Context(), "team-a", "owner"), "team-a", "")
	w := newWorkspaceRunner(t)
	out, bots := t.TempDir(), t.TempDir()
	t.Setenv("WITNESS_OUT", out)
	parent := `subbot ask:
  source: "child.bot"

tool look:
  command: "ls ` + filepath.Join(w.base, "state") + ` | wc -l > $WITNESS_OUT/during"

workflow wf:
  worktree: none
  entry: ask
  ask -> look
  look -> done
`
	child := `tool work:
  command: "ls ` + filepath.Join(w.base, "state") + ` | wc -l > $WITNESS_OUT/child"

workflow child:
  worktree: none
  entry: work
  work -> done
`
	for file, body := range map[string]string{"main.bot": parent, "child.bot": child, "manifest.yaml": "name: parent\nversion: 1.0.0\n"} {
		writeSubbotFixture(t, filepath.Join(bots, "parent"), file, body)
	}
	r := &Runner{cfg: Config{Store: w.store, WorkDir: w.base, SandboxOverride: "none", Logger: iterlog.Nop(), BotsPaths: []string{bots}}}
	msg := &queue.RunMessage{RunID: "run-parent", TenantID: "team-a", OwnerID: "owner", WorkflowName: "wf", BotID: "parent", IRCompiled: marshalBot(t, parent)}
	preparedRunnerFixture(t, ctx, r, msg.RunID)
	if err := r.executeRun(ctx, msg, nil, nil); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"child": "2", "during": "1"} {
		if got, _ := os.ReadFile(filepath.Join(out, name)); strings.TrimSpace(string(got)) != want {
			t.Errorf("%s: %s states on the pod, want %s", name, got, want)
		}
	}
	if left, err := os.ReadDir(filepath.Join(w.base, "state")); err != nil || len(left) != 0 {
		t.Errorf("the runs leave %v (%v)", left, err)
	}
}

// TestStateOfSubbotsThatEndedElsewhere interrupts a run while the subbot of its
// subbot waits at a gate, has both end on another pod, and brings the run back:
// what they kept here goes with it.
func TestStateOfSubbotsThatEndedElsewhere(t *testing.T) {
	ctx := store.WithLeaseIdentity(store.WithIdentity(t.Context(), "team-a", "owner"), "team-a", "")
	w := newWorkspaceRunner(t)
	t.Setenv("WITNESS_OUT", t.TempDir())
	ask := func(bot string) string {
		return "subbot ask:\n  source: \"" + bot + "\"\n\nworkflow wf:\n  worktree: none\n  entry: ask\n  ask -> done\n"
	}
	bots := t.TempDir()
	files := map[string]string{"main.bot": ask("middle.bot"), "middle.bot": ask("leaf.bot"), "leaf.bot": maskingBot, "manifest.yaml": "name: parent\nversion: 1.0.0\n"}
	for file, body := range files {
		writeSubbotFixture(t, filepath.Join(bots, "parent"), file, body)
	}
	pod := func(base string) *Runner {
		return &Runner{cfg: Config{Store: w.store, WorkDir: base, SandboxOverride: "none", Logger: iterlog.Nop(), BotsPaths: []string{bots}}}
	}
	deliver := func(ctx context.Context, to *Runner, id, bot string, resume *queue.ResumeSpec) error {
		run, err := w.store.LoadRun(ctx, id)
		if err != nil {
			return err
		}
		return to.executeRun(ctx, &queue.RunMessage{RunID: id, TenantID: "team-a", OwnerID: "owner", WorkflowName: "wf", BotID: "parent",
			WorkflowHash: run.WorkflowHash, IRCompiled: marshalBot(t, files[bot]), Resume: resume}, nil, nil)
	}
	here, there := pod(w.base), pod(t.TempDir())
	preparedRunnerFixture(t, ctx, here, "run-root")
	first, stop := context.WithCancelCause(ctx)
	done := make(chan error, 1)
	go func() { done <- deliver(first, here, "run-root", "main.bot", nil) }()
	leaf := pausedChild(t, w.store, "", done)
	stop(runtime.ErrRunInterrupted)
	<-done
	if !isDir(here.runStateDir(leaf.ID)) || !isDir(here.runStateDir(leaf.ParentRunID)) {
		t.Fatal("premise: the waiting subbots keep no state here")
	}
	for _, step := range []struct {
		to      *Runner
		id, bot string
		resume  *queue.ResumeSpec
	}{
		{there, leaf.ID, "leaf.bot", &queue.ResumeSpec{Answers: map[string]any{"go": true}}},
		{there, leaf.ParentRunID, "middle.bot", &queue.ResumeSpec{Force: true}},
		{here, "run-root", "main.bot", &queue.ResumeSpec{Force: true}},
	} {
		if err := deliver(ctx, step.to, step.id, step.bot, step.resume); err != nil {
			t.Fatalf("%s: %v", step.bot, err)
		}
	}
	if left, err := os.ReadDir(filepath.Join(w.base, "state")); err != nil || len(left) != 0 {
		t.Errorf("the three runs are over and the pod keeps %v (%v)", left, err)
	}
}
