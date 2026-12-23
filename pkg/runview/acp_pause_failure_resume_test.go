package runview

import (
	"errors"
	"testing"

	"github.com/iterion-cloud/iterion/internal/enginefixture"
	"github.com/iterion-cloud/iterion/pkg/backend/acp"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/permission"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/runtime/recovery"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// A claw pause that loses its interaction — cancelled, or parked
// failed_resumable after its resume claimed it — keeps its checkpoint, the
// conversation and the pending call with it. The resume that follows is a
// failure resume, which cannot answer the call: it does not hand claw the
// pause's conversation without that call, which claw refuses as a run fork's
// replay (RESUME_INVALID, parked for an operator, never resumed again by
// itself). The node runs again from its prompt and asks again, on the FIRST
// resume, under the recovery recipes Studio's service, the cloud runner and
// `iterion run` wire. Each case is a kind of claw pause: the native ask_user
// tool, a `permission: ask` approval, and ask_user on a `session: persist`
// node.

const acpPauseAskUser = `{"calls":[{"name":"ask_user","arguments":{"question":"go on?"}}]}`

// acpPauseAsker writes a.txt, asks the operator, then answers.
func acpPauseAsker(messages []api.Message) string {
	calls := acpForkCalls(messages)
	switch {
	case len(calls) == 0:
		return acpForkWriteA
	case calls[len(calls)-1] == "write_file":
		return acpPauseAskUser
	default:
		return `{"text":"done"}`
	}
}

// acpPauseApproved writes a.txt under an approval, then answers.
func acpPauseApproved(messages []api.Message) string {
	if len(acpForkCalls(messages)) == 0 {
		return acpForkWriteA
	}
	return `{"text":"done"}`
}

// acpPauseFixture runs the one-node claw workflow, with node's extra
// declarations, through ACP peers under the default recovery recipes.
func acpPauseFixture(t *testing.T, extra string) (*store.FilesystemRunStore, string, func(runID string, resume bool, answers map[string]any, peer acp.TurnProvider) error) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TMPDIR", t.TempDir())
	wf := enginefixture.CompileBotText(t, `agent work:
  backend: claw
  model: "acp/test-model"
`+extra+`  tools: [write_file, read_file]
  tool_max_steps: 6
  user: "Write the notes."

workflow w:
  worktree: none
  sandbox: none
  entry: work
  budget:
    max_tokens: 10000
  work -> done
`)
	root := t.TempDir()
	runs, err := store.New(root)
	if err != nil {
		t.Fatal(err)
	}
	ws := t.TempDir()
	execute := func(runID string, resume bool, answers map[string]any, peer acp.TurnProvider) error {
		t.Helper()
		spec := preparedExecutorFixture(t, ExecutorSpec{
			RunID: runID, Workflow: wf, Store: runs, StoreDir: root, WorkDir: ws,
			ACPProviders: []acp.TurnProvider{peer}, Logger: iterlog.Nop(), BotID: "acp-pause",
			SandboxOverride: "none", SandboxTiersKnown: true,
		})
		exec, err := BuildExecutor(spec)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = exec.Close() }()
		eng := runtime.New(wf, runs, exec, runtime.WithWorkDir(ws), runtime.WithSandboxOverride("none"), runtime.WithLogger(iterlog.Nop()),
			runtime.WithRecoveryDispatch(recovery.Dispatch(recovery.DefaultRecipes())))
		if resume {
			return eng.Resume(spec.Ctx, runID, answers)
		}
		return eng.Run(spec.Ctx, runID, nil)
	}
	return runs, root, execute
}

// acpPauseCancel cancels the paused run as Studio's Cancel does.
func acpPauseCancel(t *testing.T, runs *store.FilesystemRunStore, root, id string) {
	t.Helper()
	svc, err := NewService(root, WithLogger(iterlog.Nop()))
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := svc.CancelInactive(id); err != nil || !ok {
		t.Fatalf("cancel the paused run: ok=%t err=%v", ok, err)
	}
	if r, err := runs.LoadRun(t.Context(), id); err != nil || r.Status != store.RunStatusCancelled {
		t.Fatalf("the cancelled run: %v", err)
	}
}

// acpPauseOrphan claims the pause for a resume (paused → running), then
// parks the run failed_resumable without a checkpoint of its own, as a
// drained runner's orphan sweep does when the resuming process dies.
func acpPauseOrphan(t *testing.T, runs *store.FilesystemRunStore, _, id string) {
	t.Helper()
	ctx := t.Context()
	if ok, err := runs.UpdateRunStatusIf(ctx, id, store.RunStatusRunning, "", []store.RunStatus{store.RunStatusPausedWaitingHuman}); err != nil || !ok {
		t.Fatalf("claim the pause: ok=%t err=%v", ok, err)
	}
	if _, err := runs.UpdateRunOutcome(ctx, id, store.RunStatusFailedResumable, "runner drained", store.RunOutcomeMeta{Code: store.FailureInterrupted}, nil); err != nil {
		t.Fatal(err)
	}
}

func TestACPPauseThatLostItsInteractionAsksAgainOnTheFirstResume(t *testing.T) {
	for _, tc := range []struct {
		name   string
		extra  string
		decide func([]api.Message) string
		park   func(*testing.T, *store.FilesystemRunStore, string, string)
		answer func(interaction string) map[string]any
	}{
		{"ask_user, cancelled", "  interaction: human\n", acpPauseAsker, acpPauseCancel,
			func(string) map[string]any { return map[string]any{delegate.AskUserQuestionKey: "yes"} }},
		{"a permission: ask approval, cancelled", "  permission: ask\n", acpPauseApproved, acpPauseCancel,
			func(id string) map[string]any {
				return map[string]any{delegate.AskUserQuestionKey: "allow", permission.ApprovalInteractionKey: id}
			}},
		{"ask_user, orphaned by its resume", "  interaction: human\n", acpPauseAsker, acpPauseOrphan,
			func(string) map[string]any { return map[string]any{delegate.AskUserQuestionKey: "yes"} }},
		{"ask_user on a session: persist node, cancelled", "  interaction: human\n  session: persist\n", acpPauseAsker, acpPauseCancel,
			func(string) map[string]any { return map[string]any{delegate.AskUserQuestionKey: "yes"} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runs, root, execute := acpPauseFixture(t, tc.extra)
			const id = "acp-pause-lost"
			var first acpForkPeer
			if err := execute(id, false, nil, first.provider(t, "test-model", tc.decide)); !errors.Is(err, runtime.ErrRunPaused) {
				t.Fatalf("run: %v, want a pause", err)
			}
			paused, err := runs.LoadRun(t.Context(), id)
			if err != nil {
				t.Fatal(err)
			}
			if paused.Checkpoint == nil || len(paused.Checkpoint.BackendConversation) == 0 || paused.Checkpoint.BackendPendingToolUseID == "" {
				t.Fatalf("fixture: the pause checkpoint holds no conversation and pending call: %+v", paused.Checkpoint)
			}
			tc.park(t, runs, root, id)
			parked, err := runs.LoadRun(t.Context(), id)
			if err != nil {
				t.Fatal(err)
			}
			if parked.Checkpoint == nil || parked.Checkpoint.InteractionID != "" || parked.Checkpoint.BackendPendingToolUseID == "" {
				t.Fatalf("fixture: the parked run should keep the pause's conversation and lose its interaction: %+v", parked.Checkpoint)
			}

			var again acpForkPeer
			err = execute(id, true, nil, again.provider(t, "test-model", tc.decide))
			r, lerr := runs.LoadRun(t.Context(), id)
			if lerr != nil {
				t.Fatal(lerr)
			}
			if !errors.Is(err, runtime.ErrRunPaused) || r.Status != store.RunStatusPausedWaitingHuman || r.FailureCode != "" {
				t.Fatalf("first resume: err=%v status=%s code=%q error=%q, want the node to ask again", err, r.Status, r.FailureCode, r.Error)
			}
			if r.Checkpoint == nil || r.Checkpoint.InteractionID == "" || r.Checkpoint.BackendPendingToolUseID == "" {
				t.Fatalf("the re-asked pause holds no interaction and pending call: %+v", r.Checkpoint)
			}
			if len(again.requests) == 0 {
				t.Fatalf("the first resume asked again without a decision of the node")
			}

			// The new pause is a real one: its answer finishes the run.
			var answered acpForkPeer
			if err := execute(id, true, tc.answer(r.Checkpoint.InteractionID), answered.provider(t, "test-model", tc.decide)); err != nil {
				t.Fatalf("answer the re-asked pause: %v", err)
			}
			if done, err := runs.LoadRun(t.Context(), id); err != nil || done.Status != store.RunStatusFinished {
				t.Fatalf("after the answer: status=%v err=%v", done.Status, err)
			}
		})
	}
}
