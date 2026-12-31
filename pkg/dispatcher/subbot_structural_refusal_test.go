package dispatcher

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/dispatcher/tracker"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/retrypolicy"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// dispatchRefusalParent is a parent whose one subbot node names source, with
// the node's extra fields (a landing intent) spliced before its inputs.
func dispatchRefusalParent(source, extra string) string {
	return `schema vout:
  validated: bool
  echoed: string

subbot run_ticket:
  source: "` + source + `"
` + extra + `  with { ticket: "T-1" }
  output: vout

workflow parent:
  worktree: none
  sandbox: none
  entry: run_ticket
  run_ticket -> done when validated
  run_ticket -> fail
`
}

// dispatchRefusalChild is a tool-only child that finishes. It declares
// `worktree: none`, so a landing intent on its node is one it cannot act on.
const dispatchRefusalChild = `schema out:
  validated: bool
  echoed: string

vars:
  ticket: string = "none"

tool work:
  command: ` + "`" + `printf '{"validated":true,"echoed":"%s"}' {{vars.ticket}}` + "`" + `
  output: out

workflow child:
  worktree: none
  sandbox: none
  entry: work
  work -> done
`

const dispatchRefusalLandingIntent = `  isolated: true
  auto_merge: true
  merge_into: "main"
  merge_strategy: merge
`

// A subbot child the dispatcher's runner refuses before its birth for a
// structural reason — the tree nested past maxSubbotDepth, a source that does
// not exist, a program that does not compile, a landing intent the child
// cannot act on — meets the same refusal on every retry the dispatcher would
// schedule: the same files, the same depth, the same declarations.
// Dispatched through the direct engine path, each refusal settles as the
// deterministic death it is: the parent ends failed_resumable under
// IR_UNLOADABLE with the refusal's own words and its cause in the chain, no
// child run is recorded, and the dispatcher gives the ticket up to its failed
// state instead of climbing the retry ladder. A `bot://` source that does not
// resolve is not one of them: it resolves out of a workspace tree `iterion
// bots sync` rewrites in place, so the dispatcher schedules a retry. The
// control child finishes.
func TestEngineRunner_SettlesAStructurallyRefusedChildAsDeterministic(t *testing.T) {
	for _, tc := range []struct {
		name     string
		source   string
		extra    string
		child    string // written as the source's file beside the parent; "" writes none
		depth    int    // the subbot depth the dispatch already runs at
		words    []string
		sentinel error // a cause the refusal keeps in its chain
		untyped  bool  // the failure is one a retry may cure: the ladder retries it
	}{
		{name: "recursion too deep", source: "child.bot", child: dispatchRefusalChild, depth: maxSubbotDepth,
			words: []string{"subbot recursion too deep (>8)", `"child.bot"`, "possible cycle"}},
		{name: "bot source that does not resolve", source: "bot://dep/main",
			words: []string{`resolve child "bot://dep/main"`, "manifest.yaml"}, untyped: true},
		{name: "source not found", source: "nowhere.bot",
			words: []string{`compile child "nowhere.bot"`}, sentinel: fs.ErrNotExist},
		{name: "child compile error", source: "broken.bot", child: "workflow broken:\n  entry: nowhere\n  this is not a bot\n",
			words: []string{`compile child "broken.bot"`}},
		{name: "landing intent a worktree:none child cannot act on", source: "child.bot", extra: dispatchRefusalLandingIntent, child: dispatchRefusalChild,
			words: []string{`subbot "child.bot"`, "worktree: none"}},
		{name: "control: the child finishes", source: "child.bot", child: dispatchRefusalChild},
	} {
		t.Run(tc.name, func(t *testing.T) {
			botDir := t.TempDir()
			parentPath := filepath.Join(botDir, "parent.bot")
			if err := os.WriteFile(parentPath, []byte(dispatchRefusalParent(tc.source, tc.extra)), 0o644); err != nil {
				t.Fatal(err)
			}
			if tc.child != "" {
				if err := os.WriteFile(filepath.Join(botDir, tc.source), []byte(tc.child), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			storeDir := t.TempDir()
			runner, err := NewEngineRunner(parentPath, iterlog.Nop())
			if err != nil {
				t.Fatalf("NewEngineRunner: %v", err)
			}
			defer func() { _ = runner.Close() }()
			runID, err := store.GenerateRunID()
			if err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			if tc.depth > 0 {
				ctx = context.WithValue(ctx, subbotDepthKey{}, tc.depth)
			}
			derr := runner.Dispatch(ctx, DispatchSpec{
				RunID:         runID,
				WorkspacePath: t.TempDir(),
				StoreDir:      storeDir,
				Issue:         &IssueRef{ID: "native:" + runID, Identifier: runID, Title: "structural subbot refusal under dispatch"},
			})

			s, err := store.New(storeDir, store.WithLogger(iterlog.Nop()))
			if err != nil {
				t.Fatal(err)
			}
			run, err := s.LoadRun(context.Background(), runID)
			if err != nil {
				t.Fatal(err)
			}
			ids, err := s.ListRuns(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			var children []*store.Run
			for _, id := range ids {
				r, err := s.LoadRun(context.Background(), id)
				if err != nil {
					t.Fatal(err)
				}
				if r.ParentRunID == runID {
					children = append(children, r)
				}
			}
			if tc.words == nil {
				if derr != nil || run.Status != store.RunStatusFinished {
					t.Fatalf("parent = %s (%v), want finished through its child", run.Status, derr)
				}
				if len(children) != 1 || children[0].Status != store.RunStatusFinished {
					t.Fatalf("want one finished child run, got %d", len(children))
				}
				return
			}
			if tc.untyped {
				if run.Status != store.RunStatusFailedResumable || run.FailureCode == store.FailureIRUnloadable || retrypolicy.IsDeterministic(runtimeFailureCode(derr)) {
					t.Fatalf("parent = %s/%s (%v), want failed_resumable under a code the dispatcher retries", run.Status, run.FailureCode, derr)
				}
			} else if run.Status != store.RunStatusFailedResumable || run.FailureCode != store.FailureIRUnloadable {
				t.Fatalf("parent = %s/%s (%v), want failed_resumable/IR_UNLOADABLE: the refusal is decided before the child's birth and no retry changes it", run.Status, run.FailureCode, derr)
			}
			for _, want := range tc.words {
				if !strings.Contains(run.Error, want) {
					t.Fatalf("parent error = %q, want the refusal's own words %q", run.Error, want)
				}
			}
			if tc.sentinel != nil && !errors.Is(derr, tc.sentinel) {
				t.Fatalf("dispatch error = %v, want its chain to keep %v", derr, tc.sentinel)
			}
			if len(children) != 0 {
				t.Fatalf("a refused child left %d run(s) behind: the refusal comes before any child run is recorded", len(children))
			}
			if !tc.untyped && !retrypolicy.IsDeterministic(runtimeFailureCode(derr)) {
				t.Fatalf("the dispatcher reads code %q off the dispatch error, want a deterministic one", runtimeFailureCode(derr))
			}

			// The dispatcher's verdict on that error: a structural refusal is
			// given up to its failed state at once, not scheduled up the retry
			// ladder; an untyped failure is scheduled for a retry.
			ft := newStateAwareTracker()
			ft.add(tracker.Issue{ID: "fake:s1", Identifier: "fake#s1", Title: "go", WorkflowState: "in_progress"})
			c, wsDir := newStateTestDispatcher(t, &StubRunner{}, ft, time.Hour, "in_progress")
			cfg := c.cfg.Load()
			cfg.Agent.FailedState = "blocked"
			cfg.Agent.MaxAttempts = 0
			c.cfg.Store(cfg)
			c.state.running["fake:s1"] = &runningEntry{
				IssueID: "fake:s1", Identifier: "fake#s1", RunID: runID,
				WorkflowState: "in_progress",
				WorkspacePath: filepath.Join(wsDir, "fake_s1"),
				StartedAt:     time.Now(), TransitionedFromState: "ready",
			}
			c.finishRun(context.Background(), "fake:s1", derr)
			c.workersWG.Wait()
			if tc.untyped {
				if got := ft.issueState("fake:s1"); got == "blocked" {
					t.Fatal("issue moved to blocked: the dispatcher gave up a failure a retry may cure")
				}
				applyNextCmd(t, c, context.Background())
				if _, ok := c.state.retries["fake:s1"]; !ok {
					t.Fatal("no retry scheduled for a failure a retry may cure")
				}
				return
			}
			if got := ft.issueState("fake:s1"); got != "blocked" {
				t.Fatalf("issue state = %q, want blocked: the dispatcher retried a refusal no retry changes", got)
			}
			applyNextCmd(t, c, context.Background())
			if _, ok := c.state.retries["fake:s1"]; ok {
				t.Fatal("a retry is still scheduled after the give-up: the ticket would retry a refusal no retry changes")
			}
		})
	}
}
