package runview

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/iterion-cloud/iterion/internal/enginefixture"
	"github.com/iterion-cloud/iterion/pkg/backend/acp"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/retrypolicy"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/runtime/recovery"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// A run fork's replay the claw backend refuses stays refused. The refusal is
// the resume spec's, not the route's, and it spends the pinned conversation:
// anything that executes the node again — the engine's in-run recovery
// retry, a fallback route, a resume — runs it from its prompt and redoes the
// parent's work before the fork point. So the child ends failed_resumable
// under RESUME_INVALID, which no recipe retries and no automatic resume
// re-drives, and the fallback chain does not walk. Each
// case drives a refusal kind: the conversation the fork
// pins does not replay as is (a final turn that answered with text), the
// node holds the `command` tool, or the node's session is `persist`, whose
// task is refused at its build.

// acpForkRefusalKind is a fork that the child's backend refuses to replay.
type acpForkRefusalKind struct {
	name, tools, session string
	turn                 int
	refusal              string
	// remedy is what the operator is told, true of this refusal: whether
	// another turn of the node can be forked.
	remedy string
}

var acpForkRefusalKinds = []acpForkRefusalKind{
	{"the pinned conversation does not replay", "write_file, read_file", "", 2, "does not replay as is", "fork the parent again at another turn of the node"},
	{"the node holds the command tool", "write_file, read_file, command", "", 0, "cannot carry the workspace command narrowing", "`command` tool, at any of its turns: fork the parent at another node"},
	{"the node's session persists", "write_file, read_file", "persist", 0, "a persisted session resumes only on one", "`session: persist` node resumes only on a pending call, which a run fork's conversation never holds, at any of its turns"},
}

// acpForkRefusalFixture runs the one-node claw workflow through ACP peers,
// under the node's `session:` when one is named: with fallback, the node
// declares a route to acp/test-model-b; with
// dispatch, the engine carries the recovery recipes Studio's service, the
// cloud runner and `iterion run` wire (`iterion resume` wires none). The
// providers execute is handed serve the run, the first one the node's own
// model.
func acpForkRefusalFixture(t *testing.T, tools, session string, fallback, dispatch bool) (runs *store.FilesystemRunStore, root string, execute func(runID string, resume bool, peers ...acp.TurnProvider) error) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TMPDIR", t.TempDir())
	route := ""
	if session != "" {
		route = `
  session: ` + session
	}
	if fallback {
		route += `
  fallbacks:
    again:
      model: "acp/test-model-b"`
	}
	wf := enginefixture.CompileBotText(t, `agent work:
  backend: claw
  model: "acp/test-model"
  tools: [`+tools+`]
  tool_max_steps: 6
  user: "Write the notes."`+route+`

workflow w:
  worktree: none
  sandbox: none
  entry: work
  budget:
    max_tokens: 10000
  work -> done
`)
	root = t.TempDir()
	runs, err := store.New(root)
	if err != nil {
		t.Fatal(err)
	}
	ws := t.TempDir()
	execute = func(runID string, resume bool, peers ...acp.TurnProvider) error {
		t.Helper()
		spec := preparedExecutorFixture(t, ExecutorSpec{
			RunID: runID, Workflow: wf, Store: runs, StoreDir: root, WorkDir: ws,
			ACPProviders: peers, Logger: iterlog.Nop(), BotID: "acp-fork",
			SandboxOverride: "none", SandboxTiersKnown: true,
		})
		exec, err := BuildExecutor(spec)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = exec.Close() }()
		opts := []runtime.EngineOption{runtime.WithWorkDir(ws), runtime.WithSandboxOverride("none"), runtime.WithLogger(iterlog.Nop())}
		if dispatch {
			opts = append(opts, runtime.WithRecoveryDispatch(recovery.Dispatch(recovery.DefaultRecipes())))
		}
		eng := runtime.New(wf, runs, exec, opts...)
		if resume {
			return eng.Resume(spec.Ctx, runID, nil)
		}
		return eng.Run(spec.Ctx, runID, nil)
	}
	return runs, root, execute
}

// forkChild runs the parent to its end on the node's own model and forks it
// at the node's turn; it returns the child's run ID.
func forkChild(t *testing.T, root string, execute func(string, bool, ...acp.TurnProvider) error, parentID string, turn int, fallback bool) string {
	t.Helper()
	var parentPeer, parentPeerB acpForkPeer
	peers := []acp.TurnProvider{parentPeer.provider(t, "test-model", acpForkParent)}
	if fallback {
		peers = append(peers, parentPeerB.provider(t, "test-model-b", acpForkParent))
	}
	if err := execute(parentID, false, peers...); err != nil {
		t.Fatalf("parent run: %v", err)
	}
	if len(parentPeer.requests) != 3 || len(parentPeerB.requests) != 0 {
		t.Fatalf("parent decisions: %d on its model, %d on the fallback, want 3 and 0", len(parentPeer.requests), len(parentPeerB.requests))
	}
	svc, err := NewService(root, WithLogger(iterlog.Nop()))
	if err != nil {
		t.Fatal(err)
	}
	res, err := svc.Fork(t.Context(), ForkSpec{RunID: parentID, NodeID: "work", TurnIndex: turn})
	if err != nil {
		t.Fatalf("fork: %v", err)
	}
	return res.NewRunID
}

// checkRefusedChild asserts the refused child's record: failed_resumable
// under RESUME_INVALID with the refusal as its error, a code the shared
// retry policy parks for an operator, and no tool of its own run.
func checkRefusedChild(t *testing.T, runs store.RunStore, childID string, resumeErr error, kind acpForkRefusalKind) {
	t.Helper()
	var rerr *runtime.RuntimeError
	if !errors.As(resumeErr, &rerr) || rerr.Code != runtime.ErrCodeResumeInvalid || !strings.Contains(resumeErr.Error(), kind.refusal) {
		t.Errorf("child resume: err = %v, want RESUME_INVALID naming %q", resumeErr, kind.refusal)
	}
	child, err := runs.LoadRun(t.Context(), childID)
	if err != nil {
		t.Fatal(err)
	}
	if child.Status != store.RunStatusFailedResumable || child.FailureCode != store.FailureResumeInvalid || !strings.Contains(child.Error, kind.refusal) {
		t.Errorf("refused child: status=%s code=%q error=%q, want failed_resumable under RESUME_INVALID naming %q", child.Status, child.FailureCode, child.Error, kind.refusal)
	}
	if !retrypolicy.IsDeterministic(child.FailureCode) || retrypolicy.AutoResumable(child.FailureCode) {
		t.Errorf("refused child's code %q: deterministic=%t autoResumable=%t, want an operator's resume only", child.FailureCode, retrypolicy.IsDeterministic(child.FailureCode), retrypolicy.AutoResumable(child.FailureCode))
	}
	if got := acpForkToolsRun(t, t.Context(), runs, childID); len(got) != 0 {
		t.Errorf("the refused child ran tools %v, want none: the parent's work before the fork point was redone", got)
	}
	// The remedy rides every record the cloud runner and Studio read: the
	// run document's error and the run_failed event (the runner's
	// run_retry_skipped reads the same runtime.RemedyOf).
	if !strings.Contains(child.Error, store.RunErrorHintSeparator) || !strings.Contains(child.Error, kind.remedy) {
		t.Errorf("refused child's error %q carries no remedy naming %q", child.Error, kind.remedy)
	}
	hint := ""
	for _, e := range mustEvents(t, t.Context(), runs, childID) {
		if e.Type == store.EventRunFailed {
			hint, _ = e.Data["hint"].(string)
		}
	}
	if !strings.Contains(hint, kind.remedy) || !strings.Contains(hint, "iterion will not retry this by itself") {
		t.Errorf("run_failed hint = %q, want the remedy naming %q", hint, kind.remedy)
	}
}

// The refused child is classified RESUME_INVALID whether or not the engine
// carries recovery recipes, and under them the in-run retry an
// EXECUTION_FAILED buys does not run the node again from its prompt.
func TestACPRunForkRefusalIsDeterministic(t *testing.T) {
	for _, kind := range acpForkRefusalKinds {
		for _, dispatch := range []bool{false, true} {
			name := kind.name + "/without recovery recipes"
			if dispatch {
				name = kind.name + "/under the recovery recipes"
			}
			t.Run(name, func(t *testing.T) {
				runs, root, execute := acpForkRefusalFixture(t, kind.tools, kind.session, false, dispatch)
				childID := forkChild(t, root, execute, "acp-fork-refused", kind.turn, false)
				var childPeer acpForkPeer
				resumeErr := execute(childID, true, childPeer.provider(t, "test-model", acpForkReader))
				checkRefusedChild(t, runs, childID, resumeErr, kind)
				if len(childPeer.requests) != 0 || len(childPeer.methods) != 0 {
					t.Errorf("the refused child sent %d decisions, %d frames to the peer", len(childPeer.requests), len(childPeer.methods))
				}
			})
		}
	}
}

// The refusal spends the pin: the refused child's failure checkpoint keeps no
// fork conversation, so an operator's resume runs the node from its prompt
// and redoes the parent's work before the fork point, the way out the
// remedy names, instead of meeting the same refusal again.
func TestACPRunForkRefusalLeavesTheOperatorsResumeFromThePrompt(t *testing.T) {
	for _, kind := range acpForkRefusalKinds {
		t.Run(kind.name, func(t *testing.T) {
			runs, root, execute := acpForkRefusalFixture(t, kind.tools, kind.session, false, true)
			childID := forkChild(t, root, execute, "acp-fork-refused-by-hand", kind.turn, false)
			var firstPeer acpForkPeer
			checkRefusedChild(t, runs, childID, execute(childID, true, firstPeer.provider(t, "test-model", acpForkReader)), kind)
			refused, err := runs.LoadRun(t.Context(), childID)
			if err != nil {
				t.Fatal(err)
			}
			if refused.Checkpoint == nil || refused.Checkpoint.NodeID != "work" {
				t.Fatalf("the refused child's failure checkpoint = %+v, want work's", refused.Checkpoint)
			}
			if n := len(refused.Checkpoint.BackendConversation); n != 0 {
				t.Errorf("the refused child's failure checkpoint keeps the refused conversation (%d bytes)", n)
			}
			var secondPeer acpForkPeer
			if err := execute(childID, true, secondPeer.provider(t, "test-model", acpForkReader)); err != nil {
				t.Fatalf("the operator's resume: %v", err)
			}
			resumed, err := runs.LoadRun(t.Context(), childID)
			if err != nil {
				t.Fatal(err)
			}
			if resumed.Status != store.RunStatusFinished {
				t.Errorf("the operator's resume: status=%s code=%q, want finished from the prompt", resumed.Status, resumed.FailureCode)
			}
			if tools := acpForkToolsRun(t, t.Context(), runs, childID); !slices.Equal(tools, []string{"write_file", "read_file"}) {
				t.Errorf("the operator's resume ran tools %v, want the node from its prompt: write_file then read_file", tools)
			}
		})
	}
}

// On a node whose fallback names another model, the refusal does not walk
// the chain: the fallback route would be handed no pinned conversation and
// run the node from its prompt, redoing the parent's write before the fork
// point.
func TestACPRunForkRefusalDoesNotWalkTheFallbackChain(t *testing.T) {
	for _, kind := range acpForkRefusalKinds {
		t.Run(kind.name, func(t *testing.T) {
			runs, root, execute := acpForkRefusalFixture(t, kind.tools, kind.session, true, true)
			childID := forkChild(t, root, execute, "acp-fork-refused-fallback", kind.turn, true)
			var childPeer, childPeerB acpForkPeer
			resumeErr := execute(childID, true, childPeer.provider(t, "test-model", acpForkReader), childPeerB.provider(t, "test-model-b", acpForkReader))
			checkRefusedChild(t, runs, childID, resumeErr, kind)
			if len(childPeer.requests) != 0 || len(childPeerB.requests) != 0 {
				t.Errorf("the refused child sent %d decisions to its model and %d to the fallback, want none", len(childPeer.requests), len(childPeerB.requests))
			}
			for _, e := range mustEvents(t, t.Context(), runs, childID) {
				if e.Type == store.EventModelFallback {
					t.Errorf("the refused child walked its fallback chain: %v", e.Data)
				}
			}
		})
	}
}

// The chain stops on the refusal alone: a fork child whose replay is
// accepted and whose own route then fails an ordinary way still falls
// through to its fallback, which serves the node. The fallback is handed no
// pinned conversation: it runs the node from its prompt alone and redoes the
// parent's write before the fork point. That is a known residual of an
// ordinary failure of a fork child (docs/acp-turns.md, P14), pinned here as
// it stands.
func TestACPRunForkOrdinaryFailureStillWalksTheFallbackChain(t *testing.T) {
	runs, root, execute := acpForkRefusalFixture(t, "write_file, read_file", "", true, true)
	childID := forkChild(t, root, execute, "acp-fork-ordinary-fallback", 0, true)
	var down, childPeerB acpForkPeer
	var opened atomic.Int32
	failing := down.provider(t, "test-model", acpForkReader)
	failing.Open = func(context.Context, acp.Limits) (acp.TurnLaunch, error) {
		opened.Add(1)
		return acp.TurnLaunch{}, errors.New("the peer is down")
	}
	if err := execute(childID, true, failing, childPeerB.provider(t, "test-model-b", acpForkReader)); err != nil {
		t.Errorf("child resume: %v", err)
	}
	child, err := runs.LoadRun(t.Context(), childID)
	if err != nil {
		t.Fatal(err)
	}
	if opened.Load() == 0 {
		t.Fatalf("the child's own route was never tried")
	}
	if child.Status != store.RunStatusFinished || len(childPeerB.requests) == 0 {
		t.Errorf("child: status=%s code=%q error=%q, %d decisions on the fallback; want the fallback to serve it", child.Status, child.FailureCode, child.Error, len(childPeerB.requests))
	}
	walked := false
	for _, e := range mustEvents(t, t.Context(), runs, childID) {
		walked = walked || e.Type == store.EventModelFallback
	}
	if !walked {
		t.Errorf("an ordinary failure of the child's route did not walk its fallback chain")
	}
	if len(childPeerB.requests) > 0 {
		first := childPeerB.requests[0].Messages
		if len(first) != 1 || first[0].Role != "user" || len(acpForkCalls(first)) != 0 {
			t.Errorf("the fallback's first decision was handed %d messages (calls %v), want the prompt alone: the fork's pin does not reach a fallback route", len(first), acpForkCalls(first))
		}
	}
	if tools := acpForkToolsRun(t, t.Context(), runs, childID); len(tools) == 0 || tools[0] != "write_file" {
		t.Errorf("the child's tools = %v, want the fallback to redo the parent's write before the fork point first", tools)
	}
}

// A transient outage consumes the first in-memory injection, but the failed
// node still owns the fork conversation as its durable restart point.
func TestACPRunForkChildPeerDownThenFailureResumeReplaysConversation(t *testing.T) {
	runs, root, execute := acpForkRefusalFixture(t, "write_file, read_file", "", false, true)
	childID := forkChild(t, root, execute, "acp-fork-peer-down", 0, false)
	forked, err := runs.LoadRun(t.Context(), childID)
	if err != nil {
		t.Fatal(err)
	}
	if forked.Checkpoint == nil || len(forked.Checkpoint.BackendConversation) == 0 {
		t.Fatal("fork checkpoint has no conversation")
	}
	var down acpForkPeer
	failing := down.provider(t, "test-model", acpForkReader)
	failing.Open = func(context.Context, acp.Limits) (acp.TurnLaunch, error) {
		return acp.TurnLaunch{}, errors.New("the peer is down")
	}
	if err := execute(childID, true, failing); err == nil {
		t.Fatal("first resume unexpectedly succeeded with the peer down")
	}
	failed, err := runs.LoadRun(t.Context(), childID)
	if err != nil {
		t.Fatal(err)
	}
	if failed.Status != store.RunStatusFailedResumable || failed.FailureCode != store.FailureExecutionFailed {
		t.Fatalf("first resume: status=%s code=%q, want failed_resumable / EXECUTION_FAILED", failed.Status, failed.FailureCode)
	}
	if failed.Checkpoint == nil || failed.Checkpoint.NodeID != "work" || len(failed.Checkpoint.BackendConversation) == 0 {
		t.Fatal("failure checkpoint lost work's fork conversation")
	}
	if !sameCompactJSON(failed.Checkpoint.BackendConversation, forked.Checkpoint.BackendConversation) {
		t.Errorf("failure checkpoint changed the fork's conversation")
	}
	if len(down.requests) != 0 {
		t.Errorf("down peer received %d decisions, want none", len(down.requests))
	}

	var resumed acpForkPeer
	if err := execute(childID, true, resumed.provider(t, "test-model", acpForkReader)); err != nil {
		t.Fatalf("second resume: %v", err)
	}
	if len(resumed.requests) == 0 {
		t.Fatal("second resume sent no decisions")
	}
	first := resumed.requests[0].Messages
	if len(first) != 3 || !slices.Equal(acpForkCalls(first), []string{"write_file"}) {
		t.Errorf("second resume decision 0: %d messages, calls=%v; want the fork's three messages and write_file", len(first), acpForkCalls(first))
	}
	finished, err := runs.LoadRun(t.Context(), childID)
	if err != nil {
		t.Fatal(err)
	}
	if finished.Status != store.RunStatusFinished {
		t.Errorf("second resume status = %s, want finished", finished.Status)
	}
	if tools := acpForkToolsRun(t, t.Context(), runs, childID); !slices.Equal(tools, []string{"read_file"}) {
		t.Errorf("child tools = %v, want only read_file", tools)
	}
}
