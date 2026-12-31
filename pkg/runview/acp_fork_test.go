package runview

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/iterion-cloud/iterion/internal/acptest"
	"github.com/iterion-cloud/iterion/internal/enginefixture"
	"github.com/iterion-cloud/iterion/pkg/backend/acp"
	"github.com/iterion-cloud/iterion/pkg/backend/cost"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// P14 and the fork case of Q08 on the ACP route. A run whose claw node
// decides through an in-memory ACP peer is forked at its first tool round by
// Service.Fork, and the child is resumed by the engine with an executor built
// by BuildExecutor, as a runner does. Every decision opens a fresh ACP session
// whose prompt carries the whole claw conversation, so the handoff is claw's
// run fork: the child's first decision must reach the peer with exactly the
// parent's conversation up to the fork point, under the tool choice the
// parent decided with there, re-execute none of the parent's tools, and bill
// only its own calls. The priced model gives a known cost, the unpriced one a
// cost that stays unknown rather than zero.
func TestACPRunForkHandsOffFullConversation(t *testing.T) {
	for _, tc := range []struct {
		name, model string
		priced      bool
	}{
		{"priced", "claude-sonnet-4-6", true},
		{"unpriced", "test-model", false},
	} {
		t.Run(tc.name, func(t *testing.T) { witnessACPRunFork(t, tc.model, tc.priced) })
	}
}

// TestACPRunForkNativeMongo is TestACPRunForkHandsOffFullConversation over the
// store of a cloud deployment, under a team; CI's mongo-conformance job supplies
// the URI.
func TestACPRunForkNativeMongo(t *testing.T) {
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("ITERION_TEST_MONGO_URI not set")
	}
	const model = "claude-sonnet-4-6"
	ctx := store.WithIdentity(t.Context(), "team-a", "owner")
	runs, root := snapshotMongoStore(t, uri, ctx), t.TempDir()
	witnessACPRunForkOn(t, ctx, runs, root, acpForkRunner(t, ctx, runs, root, model, "write_file, read_file"), model, true, WithStore(runs))
}

const (
	acpForkWriteA = `{"calls":[{"name":"write_file","arguments":{"path":"a.txt","content":"alpha"}}]}`
	acpForkWriteB = `{"calls":[{"name":"write_file","arguments":{"path":"b.txt","content":"beta"}}]}`
	acpForkReadA  = `{"calls":[{"name":"read_file","arguments":{"path":"a.txt"}}]}`
)

// The scripted models read the conversation they are sent, never a call
// counter, so a child that lost the parent's history starts the parent's
// work again and writes a.txt a second time.

// acpForkCalls names the tool calls of messages, in order.
func acpForkCalls(messages []api.Message) []string {
	var calls []string
	for _, m := range messages {
		for _, b := range m.Content {
			if b.Type == "tool_use" {
				calls = append(calls, b.Name)
			}
		}
	}
	return calls
}

// acpForkParent writes a.txt, then b.txt, then answers.
func acpForkParent(messages []api.Message) string {
	switch calls := acpForkCalls(messages); len(calls) {
	case 0:
		return acpForkWriteA
	case 1:
		return acpForkWriteB
	default:
		return `{"text":"parent done"}`
	}
}

// acpForkReader is a child forked after the write of a.txt: it reads a.txt,
// then answers.
func acpForkReader(messages []api.Message) string {
	calls := acpForkCalls(messages)
	switch {
	case len(calls) == 0:
		return acpForkWriteA
	case calls[len(calls)-1] == "read_file":
		return `{"text":"child done"}`
	default:
		return acpForkReadA
	}
}

// acpForkAnswerer is a child forked after both writes: it answers at once.
func acpForkAnswerer(messages []api.Message) string {
	if len(acpForkCalls(messages)) < 2 {
		return acpForkWriteA
	}
	return `{"text":"child done"}`
}

// acpForkPeer records what one run's decisions sent the ACP peer: each
// decoded claw request, and the method of every frame the peer read.
type acpForkPeer struct {
	mu       sync.Mutex
	requests []api.CreateMessageRequest
	methods  []string
}

func (p *acpForkPeer) provider(t *testing.T, model string, decide func([]api.Message) string) acp.TurnProvider {
	prov := acptest.RecordingProvider(t, func(req api.CreateMessageRequest) string {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.requests = append(p.requests, req)
		return decide(req.Messages)
	}, func(frame []byte) {
		var f struct{ Method string }
		if json.Unmarshal(frame, &f) != nil || f.Method == "" {
			return
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		p.methods = append(p.methods, f.Method)
	})
	prov.Model = model
	return *prov
}

// toolChoice is the tool_choice a decision was asked under, "" for the
// provider's default (auto).
func toolChoice(req api.CreateMessageRequest) string {
	if req.ToolChoice == nil {
		return ""
	}
	return req.ToolChoice.Type
}

// acpForkFixture is a file store and a runner of the one-node claw
// workflow on model through an ACP peer: execute runs runID, or resumes it.
func acpForkFixture(t *testing.T, model string) (runs *store.FilesystemRunStore, root string, execute func(runID string, peer acp.TurnProvider, resume bool) error) {
	t.Helper()
	return acpForkFixtureWithTools(t, model, "write_file, read_file")
}

// acpForkFixtureWithTools is acpForkFixture with the node's tool list.
func acpForkFixtureWithTools(t *testing.T, model, tools string) (runs *store.FilesystemRunStore, root string, execute func(runID string, peer acp.TurnProvider, resume bool) error) {
	t.Helper()
	root = t.TempDir()
	runs, err := store.New(root)
	if err != nil {
		t.Fatal(err)
	}
	return runs, root, acpForkRunner(t, t.Context(), runs, root, model, tools)
}

// acpForkRunner is the runner of acpForkFixture over a store.
func acpForkRunner(t *testing.T, ctx context.Context, runs store.RunStore, root, model, tools string) (execute func(runID string, peer acp.TurnProvider, resume bool) error) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TMPDIR", t.TempDir())
	wf := enginefixture.CompileBotText(t, `agent work:
  backend: claw
  model: "acp/`+model+`"
  tools: [`+tools+`]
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
	ws := t.TempDir()
	return func(runID string, peer acp.TurnProvider, resume bool) error {
		t.Helper()
		spec := preparedExecutorFixture(t, ExecutorSpec{
			Ctx: ctx, RunID: runID, Workflow: wf, Store: runs, StoreDir: root, WorkDir: ws,
			ACPProviders: []acp.TurnProvider{peer}, Logger: iterlog.Nop(), BotID: "acp-fork",
			SandboxOverride: "none", SandboxTiersKnown: true,
		})
		exec, err := BuildExecutor(spec)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = exec.Close() }()
		eng := runtime.New(wf, runs, exec, runtime.WithWorkDir(ws), runtime.WithSandboxOverride("none"), runtime.WithLogger(iterlog.Nop()))
		if resume {
			return eng.Resume(spec.Ctx, runID, nil)
		}
		return eng.Run(spec.Ctx, runID, nil)
	}
}

// acpForkToolsRun names the tools runID's events record as called, in order.
func acpForkToolsRun(t *testing.T, ctx context.Context, runs store.RunStore, runID string) []string {
	t.Helper()
	var names []string
	for _, e := range mustEvents(t, ctx, runs, runID) {
		if e.Type == store.EventToolCalled {
			name, _ := e.Data["tool"].(string)
			names = append(names, name)
		}
	}
	return names
}

func witnessACPRunFork(t *testing.T, model string, priced bool) {
	runs, root, execute := acpForkFixture(t, model)
	witnessACPRunForkOn(t, t.Context(), runs, root, execute, model, priced)
}

func witnessACPRunForkOn(t *testing.T, ctx context.Context, runs store.RunStore, root string, execute func(runID string, peer acp.TurnProvider, resume bool) error, model string, priced bool, options ...ServiceOption) {
	const parentID = "acp-fork-parent"
	turns := store.AsTurnStore(runs)
	callUSD := cost.EstimateUSD(model, 10, 3)
	if priced != (callUSD > 0) {
		t.Fatalf("model %s prices one call at %g USD, want priced=%v", model, callUSD, priced)
	}
	// Each acptest decision reports 10 input and 3 output tokens.
	checkSpend := func(who string, cp *store.Checkpoint, calls int) {
		t.Helper()
		if cp == nil {
			t.Fatalf("%s: no checkpoint", who)
		}
		wantUSD, wantUnpriced, wantUnpricedNodes := float64(calls)*callUSD, 0, 0
		if !priced && calls > 0 {
			wantUnpriced, wantUnpricedNodes = 13*calls, 1
		}
		if cp.BudgetTokensUsed != 13*calls || math.Abs(cp.BudgetCostUSD-wantUSD) > 1e-12 ||
			cp.BudgetUnpricedTokens != wantUnpriced || cp.BudgetUnpricedNodes != wantUnpricedNodes || cp.BudgetUnreportedCalls != 0 {
			t.Errorf("%s spent tokens=%d usd=%g unpriced=%d/%d unreported=%d, want %d calls: %d/%g/%d/%d/0",
				who, cp.BudgetTokensUsed, cp.BudgetCostUSD, cp.BudgetUnpricedTokens, cp.BudgetUnpricedNodes, cp.BudgetUnreportedCalls,
				calls, 13*calls, wantUSD, wantUnpriced, wantUnpricedNodes)
		}
	}
	toolsRun := func(runID string) []string {
		t.Helper()
		return acpForkToolsRun(t, ctx, runs, runID)
	}

	var parentPeer acpForkPeer
	if err := execute(parentID, parentPeer.provider(t, model, acpForkParent), false); err != nil {
		t.Fatalf("parent run: %v", err)
	}
	parent, err := runs.LoadRun(ctx, parentID)
	if err != nil {
		t.Fatal(err)
	}
	if parent.Status != store.RunStatusFinished || parent.Checkpoint == nil || parent.Checkpoint.Outputs["work"]["text"] != "parent done" || len(parentPeer.requests) != 3 {
		t.Fatalf("parent: status=%s decisions=%d", parent.Status, len(parentPeer.requests))
	}
	checkSpend("parent", parent.Checkpoint, 3)
	if got := toolsRun(parentID); !slices.Equal(got, []string{"write_file", "write_file"}) {
		t.Fatalf("parent ran tools %v", got)
	}
	parentTurns, err := turns.ListTurns(ctx, parentID, "work", 0)
	if err != nil || len(parentTurns) != 3 {
		t.Fatalf("parent turn checkpoints: %d, %v", len(parentTurns), err)
	}
	for _, turn := range parentTurns {
		if turn.Backend != "claw" || turn.MessagesRef == "" {
			t.Fatalf("ACP decision captured as backend %q with messages %q: a fork would replay nothing", turn.Backend, turn.MessagesRef)
		}
	}
	anchorMessages, err := turns.LoadTurnMessages(ctx, parentID, "work", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	var anchor []api.Message
	if err := json.Unmarshal(anchorMessages, &anchor); err != nil {
		t.Fatal(err)
	}
	// The fork point is the first tool round: the prompt, the write of
	// a.txt and its result. Nothing the parent did after it.
	if len(anchor) != 3 || !isToolCall(anchor[1], "write_file", "a.txt") || anchor[2].Content[0].ToolUseID != anchor[1].Content[0].ID {
		t.Fatalf("turn 0 holds %s", anchorMessages)
	}
	parentBefore := persistedRun(t, ctx, runs, parentID)
	parentEventsBefore := len(mustEvents(t, ctx, runs, parentID))

	svc, err := NewService(root, append(options, WithLogger(iterlog.Nop()))...)
	if err != nil {
		t.Fatal(err)
	}
	res, err := svc.Fork(ctx, ForkSpec{RunID: parentID, NodeID: "work", TurnIndex: 0})
	if err != nil {
		t.Fatalf("fork: %v", err)
	}
	child, err := runs.LoadRun(ctx, res.NewRunID)
	if err != nil {
		t.Fatal(err)
	}
	if res.ParentRunID != parentID || child.ID == parentID || child.ForkedFrom != parentID || child.ParentRunID != parentID ||
		child.ForkAnchor == nil || child.ForkAnchor.NodeID != "work" || child.ForkAnchor.LoopIter != 0 || child.ForkAnchor.TurnIndex != 0 {
		t.Errorf("child %s: forked from %q, parent %q, anchor %+v", child.ID, child.ForkedFrom, child.ParentRunID, child.ForkAnchor)
	}
	cp := child.Checkpoint
	if cp == nil || cp.NodeID != "work" || !sameCompactJSON(cp.BackendConversation, anchorMessages) {
		t.Errorf("the child does not carry the parent's turn-0 conversation byte for byte")
	}
	if cp != nil && (cp.BackendPendingToolUseID != "" || cp.BackendModelEffect || cp.InteractionID != "") {
		t.Errorf("the child inherits a pending effect: tool_use %q, model effect %v, interaction %q", cp.BackendPendingToolUseID, cp.BackendModelEffect, cp.InteractionID)
	}
	checkSpend("child at fork", cp, 0)

	var childPeer acpForkPeer
	if err := execute(child.ID, childPeer.provider(t, model, acpForkReader), true); err != nil {
		t.Fatalf("child resume: %v", err)
	}
	child, err = runs.LoadRun(ctx, child.ID)
	if err != nil {
		t.Fatal(err)
	}
	if child.Status != store.RunStatusFinished || child.Checkpoint == nil || child.Checkpoint.Outputs["work"]["text"] != "child done" {
		t.Errorf("child: status=%s", child.Status)
	}
	if len(childPeer.requests) < 2 {
		t.Fatalf("child decisions = %d, want 2", len(childPeer.requests))
	}
	if len(childPeer.requests) != 2 {
		t.Errorf("child decisions = %d, want 2", len(childPeer.requests))
	}
	// The child's first decision reaches the peer with the anchor's messages
	// and nothing else: no summary, no answer appended, no later turn.
	first := childPeer.requests[0].Messages
	if !bytes.Equal(canonicalMessages(t, first), canonicalMessages(t, anchor)) {
		t.Errorf("child's first decision sent %s, want the parent's turn 0 %s", canonicalMessages(t, first), canonicalMessages(t, anchor))
	}
	// And under the tool choice the parent's decision from turn 0 had.
	if got, want := toolChoice(childPeer.requests[0]), toolChoice(parentPeer.requests[1]); got != want {
		t.Errorf("child's first decision asked with tool_choice %q, the parent's from the same conversation %q", got, want)
	}
	second := childPeer.requests[1].Messages
	if len(second) != len(anchor)+2 || !bytes.Equal(canonicalMessages(t, second[:len(anchor)]), canonicalMessages(t, anchor)) || !isToolCall(second[len(anchor)], "read_file", "a.txt") {
		t.Errorf("child's second decision sent %s, want turn 0 then its own read of a.txt", canonicalMessages(t, second))
	}
	for i, req := range childPeer.requests {
		sent := string(canonicalMessages(t, req.Messages))
		for _, later := range []string{"b.txt", "beta", "parent done"} {
			if strings.Contains(sent, later) {
				t.Errorf("child decision %d carries %q, from the parent after the fork point", i+1, later)
			}
		}
	}
	// One fresh ACP session per decision: the route never resumes, loads or
	// forks a session natively.
	sessions := 0
	for _, m := range childPeer.methods {
		switch m {
		case "session/new":
			sessions++
		case "initialize", "session/set_title", "session/prompt", "session/close":
		default:
			t.Errorf("the child's decisions sent %s to the peer", m)
		}
	}
	if sessions != 2 {
		t.Errorf("child opened %d ACP sessions for 2 decisions", sessions)
	}
	// The child re-executes none of the parent's tools, before or after the
	// fork point: its only effect is its own read.
	if got := toolsRun(child.ID); !slices.Equal(got, []string{"read_file"}) {
		t.Errorf("child ran tools %v, want only its own read_file", got)
	}
	checkSpend("child", child.Checkpoint, 2)
	childTurns, err := turns.ListTurns(ctx, child.ID, "work", 0)
	if err != nil || len(childTurns) != 2 {
		t.Errorf("child turn checkpoints: %d, %v", len(childTurns), err)
	}
	for _, turn := range childTurns {
		if turn.Usage.InputTokens != 10 || turn.Usage.OutputTokens != 3 {
			t.Errorf("child turn %d bills %+v, want its own 10/3", turn.TurnIndex, turn.Usage)
		}
	}
	// The parent is left as it was: same record, same events.
	if after := persistedRun(t, ctx, runs, parentID); !bytes.Equal(after, parentBefore) {
		t.Errorf("the fork or the child changed the parent's record:\nbefore %s\nafter  %s", parentBefore, after)
	}
	if n := len(mustEvents(t, ctx, runs, parentID)); n != parentEventsBefore {
		t.Errorf("parent events %d after the child, %d before", n, parentEventsBefore)
	}
	if got := toolsRun(parentID); !slices.Equal(got, []string{"write_file", "write_file"}) {
		t.Errorf("parent tools after the child: %v", got)
	}
}

// A fork at the parent's LAST tool round, where the parent's next decision
// was its answer. The child is asked under the same free tool choice and
// answers at once, from the conversation the fork pinned: one decision, no
// tool run, a finished run. A child made to call a tool first would have
// its answer refused by the ACP route as an invalid decision, and end
// failed_resumable with nothing to resume from.
func TestACPRunForkAtTheLastToolRoundAnswersAtOnce(t *testing.T) {
	const parentID = "acp-fork-last-round"
	runs, root, execute := acpForkFixture(t, "test-model")
	ctx := t.Context()
	var parentPeer acpForkPeer
	if err := execute(parentID, parentPeer.provider(t, "test-model", acpForkParent), false); err != nil {
		t.Fatalf("parent run: %v", err)
	}
	if len(parentPeer.requests) != 3 {
		t.Fatalf("parent decisions = %d, want 3", len(parentPeer.requests))
	}
	anchorMessages, err := runs.LoadTurnMessages(ctx, parentID, "work", 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	var anchor []api.Message
	if err := json.Unmarshal(anchorMessages, &anchor); err != nil {
		t.Fatal(err)
	}
	if len(anchor) != 5 || !isToolCall(anchor[3], "write_file", "b.txt") {
		t.Fatalf("turn 1 holds %s", anchorMessages)
	}
	svc, err := NewService(root, WithLogger(iterlog.Nop()))
	if err != nil {
		t.Fatal(err)
	}
	res, err := svc.Fork(ctx, ForkSpec{RunID: parentID, NodeID: "work", TurnIndex: 1})
	if err != nil {
		t.Fatalf("fork: %v", err)
	}
	var childPeer acpForkPeer
	// A refused resume is reported with the rest: what the child's one
	// decision was asked under says why.
	if err := execute(res.NewRunID, childPeer.provider(t, "test-model", acpForkAnswerer), true); err != nil {
		t.Errorf("child resume: %v", err)
	}
	child, err := runs.LoadRun(ctx, res.NewRunID)
	if err != nil {
		t.Fatal(err)
	}
	if child.Status != store.RunStatusFinished || child.Checkpoint == nil || child.Checkpoint.Outputs["work"]["text"] != "child done" {
		t.Errorf("child: status=%s error=%q", child.Status, child.Error)
	}
	if len(childPeer.requests) != 1 {
		t.Fatalf("child decisions = %d, want 1", len(childPeer.requests))
	}
	first := childPeer.requests[0]
	if !bytes.Equal(canonicalMessages(t, first.Messages), canonicalMessages(t, anchor)) {
		t.Errorf("child's decision sent %s, want the parent's turn 1 %s", canonicalMessages(t, first.Messages), anchorMessages)
	}
	if got, want := toolChoice(first), toolChoice(parentPeer.requests[2]); got != want {
		t.Errorf("child's decision asked with tool_choice %q, the parent's from the same conversation %q", got, want)
	}
	if got := acpForkToolsRun(t, t.Context(), runs, res.NewRunID); len(got) != 0 {
		t.Errorf("child ran tools %v, want none", got)
	}
}

// A parent whose only round ran a tool that failed (a read of a missing
// file, an error result) answers at once and finishes: completing the round
// freed it from the forced first tool call. Forked at that round, the child
// is freed the same way, on an always-thinking model (no tool-use
// instruction added to the pinned conversation) and on a native one (no
// forced tool_choice): it answers at once and finishes, where a child made
// to call a tool first would have its answer refused and end
// failed_resumable with nothing to resume from.
func TestACPRunForkAfterARoundThatRanAndFailed(t *testing.T) {
	for _, model := range []string{"claude-opus-5-5", "test-model"} {
		t.Run(model, func(t *testing.T) {
			parentID := "acp-fork-ran-failed-" + model
			runs, root, execute := acpForkFixture(t, model)
			ctx := t.Context()
			var parentPeer acpForkPeer
			readMissing := func(messages []api.Message) string {
				if len(acpForkCalls(messages)) == 0 {
					return `{"calls":[{"name":"read_file","arguments":{"path":"missing.txt"}}]}`
				}
				return `{"text":"parent done"}`
			}
			if err := execute(parentID, parentPeer.provider(t, model, readMissing), false); err != nil {
				t.Fatalf("parent run: %v", err)
			}
			parent, err := runs.LoadRun(ctx, parentID)
			if err != nil {
				t.Fatal(err)
			}
			if parent.Status != store.RunStatusFinished || len(parentPeer.requests) != 2 {
				t.Fatalf("parent: status=%s decisions=%d", parent.Status, len(parentPeer.requests))
			}
			anchorMessages, err := runs.LoadTurnMessages(ctx, parentID, "work", 0, 0)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(anchorMessages), `"is_error":true`) {
				t.Fatalf("turn 0 holds no error result: %s", anchorMessages)
			}
			svc, err := NewService(root, WithLogger(iterlog.Nop()))
			if err != nil {
				t.Fatal(err)
			}
			res, err := svc.Fork(ctx, ForkSpec{RunID: parentID, NodeID: "work", TurnIndex: 0})
			if err != nil {
				t.Fatalf("fork: %v", err)
			}
			var childPeer acpForkPeer
			if err := execute(res.NewRunID, childPeer.provider(t, model, func([]api.Message) string { return `{"text":"child done"}` }), true); err != nil {
				t.Errorf("child resume: %v", err)
			}
			child, err := runs.LoadRun(ctx, res.NewRunID)
			if err != nil {
				t.Fatal(err)
			}
			if child.Status != store.RunStatusFinished || child.Checkpoint == nil || child.Checkpoint.Outputs["work"]["text"] != "child done" {
				t.Errorf("child: status=%s error=%q", child.Status, child.Error)
			}
			if len(childPeer.requests) != 1 {
				t.Fatalf("child decisions = %d, want 1", len(childPeer.requests))
			}
			first := childPeer.requests[0]
			if !bytes.Equal(canonicalMessages(t, first.Messages), canonicalMessages(t, parentPeer.requests[1].Messages)) {
				t.Errorf("child's decision sent %s, want the parent's from turn 0 %s", canonicalMessages(t, first.Messages), canonicalMessages(t, parentPeer.requests[1].Messages))
			}
			if got, want := toolChoice(first), toolChoice(parentPeer.requests[1]); got != want || got != "" {
				t.Errorf("child's decision asked with tool_choice %q, the parent's %q; want both free", got, want)
			}
			if got := acpForkToolsRun(t, t.Context(), runs, res.NewRunID); len(got) != 0 {
				t.Errorf("child ran tools %v, want none", got)
			}
		})
	}
}

// A fork child is a new node execution: forked after the parent's two
// rounds, under tool_max_steps 6, it runs six tool rounds of its own, a
// fresh bound counted from the fork point, not the four the parent had left.
func TestACPRunForkGetsAFreshToolBudgetFromTheForkPoint(t *testing.T) {
	const parentID = "acp-fork-budget"
	runs, root, execute := acpForkFixture(t, "test-model")
	ctx := t.Context()
	var parentPeer acpForkPeer
	if err := execute(parentID, parentPeer.provider(t, "test-model", acpForkParent), false); err != nil {
		t.Fatalf("parent run: %v", err)
	}
	svc, err := NewService(root, WithLogger(iterlog.Nop()))
	if err != nil {
		t.Fatal(err)
	}
	res, err := svc.Fork(ctx, ForkSpec{RunID: parentID, NodeID: "work", TurnIndex: 1})
	if err != nil {
		t.Fatalf("fork: %v", err)
	}
	var childPeer acpForkPeer
	readForever := func([]api.Message) string { return acpForkReadA }
	resumeErr := execute(res.NewRunID, childPeer.provider(t, "test-model", readForever), true)
	got := acpForkToolsRun(t, t.Context(), runs, res.NewRunID)
	if len(got) != 6 || slices.ContainsFunc(got, func(name string) bool { return name != "read_file" }) {
		t.Errorf("child ran tools %v (resume err %v), want six reads of its own", got, resumeErr)
	}
}

// A node holding the `command` tool may have narrowed its tools before the
// fork point, and the fork does not carry that narrowing: the child's resume
// is refused before any decision reaches the peer, the child left
// failed_resumable with the refusal as its error and the parent's record
// unchanged. The failure checkpoint does not keep the pinned conversation:
// a further resume re-executes the node from its prompt, as any failed node,
// and redoes the parent's work before the fork point.
func TestACPRunForkOfANodeHoldingTheCommandToolIsRefused(t *testing.T) {
	const parentID = "acp-fork-command-node"
	runs, root, execute := acpForkFixtureWithTools(t, "test-model", "write_file, read_file, command")
	ctx := t.Context()
	var parentPeer acpForkPeer
	if err := execute(parentID, parentPeer.provider(t, "test-model", acpForkParent), false); err != nil {
		t.Fatalf("parent run: %v", err)
	}
	parentBefore := persistedRun(t, t.Context(), runs, parentID)
	svc, err := NewService(root, WithLogger(iterlog.Nop()))
	if err != nil {
		t.Fatal(err)
	}
	res, err := svc.Fork(ctx, ForkSpec{RunID: parentID, NodeID: "work", TurnIndex: 0})
	if err != nil {
		t.Fatalf("fork: %v", err)
	}
	var refusedPeer acpForkPeer
	if err := execute(res.NewRunID, refusedPeer.provider(t, "test-model", acpForkReader), true); err == nil || !strings.Contains(err.Error(), "cannot carry the workspace command narrowing") {
		t.Errorf("child resume: err = %v, want the refusal", err)
	}
	child, err := runs.LoadRun(ctx, res.NewRunID)
	if err != nil {
		t.Fatal(err)
	}
	if child.Status != store.RunStatusFailedResumable || !strings.Contains(child.Error, "cannot carry the workspace command narrowing") {
		t.Errorf("refused child: status=%s error=%q, want failed_resumable with the refusal", child.Status, child.Error)
	}
	if len(refusedPeer.requests) != 0 || len(refusedPeer.methods) != 0 {
		t.Errorf("the refused child sent %d decisions, %d frames to the peer", len(refusedPeer.requests), len(refusedPeer.methods))
	}
	if got := acpForkToolsRun(t, t.Context(), runs, res.NewRunID); len(got) != 0 {
		t.Errorf("the refused child ran tools %v", got)
	}
	if child.Checkpoint == nil || len(child.Checkpoint.BackendConversation) != 0 {
		t.Errorf("the refused child's checkpoint keeps a conversation, want none")
	}
	if after := persistedRun(t, t.Context(), runs, parentID); !bytes.Equal(after, parentBefore) {
		t.Errorf("the refused child changed the parent's record")
	}

	var againPeer acpForkPeer
	if err := execute(res.NewRunID, againPeer.provider(t, "test-model", acpForkReader), true); err != nil {
		t.Errorf("second resume: %v", err)
	}
	if len(againPeer.requests) == 0 || len(againPeer.requests[0].Messages) != 1 {
		t.Fatalf("second resume: %d decisions, want the first from the prompt alone", len(againPeer.requests))
	}
	if got := acpForkToolsRun(t, t.Context(), runs, res.NewRunID); !slices.Equal(got, []string{"write_file", "read_file"}) {
		t.Errorf("second resume ran tools %v, want the parent's write of a.txt redone, then the read", got)
	}
}

// isToolCall reports whether m is one assistant tool call of name on path.
func isToolCall(m api.Message, name, path string) bool {
	return m.Role == "assistant" && len(m.Content) == 1 && m.Content[0].Type == "tool_use" &&
		m.Content[0].Name == name && m.Content[0].Input["path"] == path
}

func canonicalMessages(t *testing.T, messages []api.Message) []byte {
	t.Helper()
	b, err := json.Marshal(messages)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// sameCompactJSON reports whether a and b are the same JSON bytes once
// insignificant whitespace is removed; invalid or empty JSON is never the same.
func sameCompactJSON(a, b []byte) bool {
	var ca, cb bytes.Buffer
	return json.Compact(&ca, a) == nil && json.Compact(&cb, b) == nil && bytes.Equal(ca.Bytes(), cb.Bytes())
}

func persistedRun(t *testing.T, ctx context.Context, runs store.RunStore, id string) []byte {
	t.Helper()
	r, err := runs.LoadRun(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func mustEvents(t *testing.T, ctx context.Context, runs store.RunStore, id string) []*store.Event {
	t.Helper()
	events, err := runs.LoadEvents(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return events
}
