package runview

import (
	"context"
	"errors"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/backend/model"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/retrypolicy"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/runtime/recovery"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// inProcessRefusalParent is a parent whose one subbot node names source, with
// the node's extra fields (a landing intent) spliced before its inputs.
func inProcessRefusalParent(source, extra string) string {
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

// inProcessRefusalChild is a tool-only child that finishes. It declares
// `worktree: none`, so a landing intent on its node is one it cannot act on.
const inProcessRefusalChild = `schema out:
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

// inProcessRefusalAgentChild is an agent child whose site a routing policy
// can name: the fold for its bot `kid` is what the launch screens judge.
const inProcessRefusalAgentChild = `schema out:
  validated: bool
  echoed: string

agent act:
  model: "claude-sonnet-4-5"
  output: out

workflow child:
  worktree: none
  sandbox: none
  entry: act
  act -> done
`

const inProcessRefusalLandingIntent = `  isolated: true
  auto_merge: true
  merge_into: "main"
  merge_strategy: merge
`

// A subbot child the studio's in-process runner refuses before its birth for
// a structural reason — the tree nested past maxSubbotDepth, a source that
// does not resolve or does not exist, a program that does not compile, a
// landing intent the child cannot act on, a business-store declaration that
// does not merge with the parent's, a routing fold the launch screens refuse
// — meets the same refusal on every resume. Driven through the parent's
// engine, each refusal settles as the deterministic death it is: the parent
// ends failed_resumable under IR_UNLOADABLE with the refusal's own words and
// its cause in the chain, no child run is recorded, and the engine's recovery
// does not re-run the node. The control children finish.
func TestInProcessSubbotRunner_SettlesAStructurallyRefusedChildAsDeterministic(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv("ITERION_ORPHAN_RECONCILE_INTERVAL", "0")
	kindlessStoreChild := strings.Replace(inProcessRefusalChild, "  entry: work", "  business_stores:\n    crm:\n      namespace: \"a\"\n  entry: work", 1)
	optionalStoreChild := strings.Replace(inProcessRefusalChild, "  entry: work", "  business_stores:\n    crm:\n      kind: db\n      namespace: \"a\"\n  entry: work", 1)
	if kindlessStoreChild == inProcessRefusalChild || optionalStoreChild == inProcessRefusalChild {
		t.Fatal("precondition: the business-store children were not given their declaration")
	}
	requiredCRM := []store.ContextRef{{ID: "crm", Kind: "db", Namespace: "a", Required: true}}
	optionalCRM := []store.ContextRef{{ID: "crm", Kind: "db", Namespace: "a"}}
	composedPair := &store.RunLLMRoutePolicy{Overrides: []store.RunLLMRouteOverride{
		{Selector: "kid/act", Backend: "claw"},
		{Selector: "*/act", Provider: "zai"},
	}}
	for _, tc := range []struct {
		name     string
		source   string
		extra    string
		child    string                   // written at the source, resolved from the parent's directory; "" writes none
		depth    int                      // the subbot depth the parent's engine already runs at
		stores   []store.ContextRef       // the business stores the parent's execution context carries
		policy   *store.RunLLMRoutePolicy // the routing policy the parent's run froze
		words    []string
		sentinel error // a cause the refusal keeps in its chain
	}{
		{name: "recursion too deep", source: "child.bot", child: inProcessRefusalChild, depth: maxSubbotDepth,
			words: []string{"subbot recursion too deep (>8)", `"child.bot"`, "possible cycle"}},
		{name: "bot source that does not resolve", source: "bot://dep/main",
			words: []string{`resolve child "bot://dep/main"`, "manifest.yaml"}},
		{name: "source not found", source: "nowhere.bot",
			words: []string{`compile child "nowhere.bot"`}, sentinel: fs.ErrNotExist},
		{name: "child compile error", source: "broken.bot", child: "workflow broken:\n  entry: nowhere\n  this is not a bot\n",
			words: []string{`compile child "broken.bot"`}},
		{name: "landing intent a worktree:none child cannot act on", source: "child.bot", extra: inProcessRefusalLandingIntent, child: inProcessRefusalChild,
			words: []string{`subbot "child.bot"`, "worktree: none"}},
		{name: "child declares a business store without a kind", source: "child.bot", child: kindlessStoreChild,
			words: []string{`subbot "child.bot"`, "invalid business-store declaration", "business_stores[0].kind is required"}},
		{name: "child's business store conflicts with the parent's", source: "child.bot", child: optionalStoreChild, stores: requiredCRM,
			words: []string{`subbot "child.bot"`, "invalid business-store declaration", `conflicting execution context business store "crm"`}},
		{name: "routing fold the launch screens refuse", source: "../kid/main.bot", child: inProcessRefusalAgentChild, policy: composedPair,
			words: []string{`subbot "../kid/main.bot" (bot "kid")`, "the routing policy's override cell"}},
		{name: "control: the child finishes", source: "child.bot", child: inProcessRefusalChild},
		{name: "control: the child's business store matches the parent's", source: "child.bot", child: optionalStoreChild, stores: optionalCRM},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			parentDir := filepath.Join(dir, "parent")
			parentPath := filepath.Join(parentDir, "main.bot")
			writeFile(t, parentDir, "main.bot", inProcessRefusalParent(tc.source, tc.extra))
			if tc.child != "" {
				writeFile(t, parentDir, tc.source, tc.child)
			}
			wf, hash, err := CompileWorkflowWithHash(parentPath, "", store.RunTrustDefault)
			if err != nil {
				t.Fatalf("compile parent: %v", err)
			}
			svc, err := NewService(filepath.Join(dir, "store"), WithLogger(iterlog.Nop()), WithWorkDir(dir), WithSandboxDefault("none"))
			if err != nil {
				t.Fatal(err)
			}
			defer stopService(t, svc)
			ws := t.TempDir()
			exec := model.NewClawExecutor(nil, wf, model.WithWorkDir(ws))
			t.Cleanup(func() { _ = exec.Close() })
			inner := svc.subbotRunnerFor(parentPath, iterlog.Nop())
			calls := 0
			counted := func(ctx context.Context, req runtime.SubbotRequest) (map[string]any, error) {
				calls++
				return inner(ctx, req)
			}
			production := recovery.Dispatch(recovery.DefaultRecipes())
			opts := []runtime.EngineOption{
				runtime.WithLogger(iterlog.Nop()), runtime.WithWorkflowHash(hash), runtime.WithWorkDir(ws),
				runtime.WithSandboxOverride("none"), runtime.WithSubbotRunner(counted),
				// The service's recovery, minus the wait between two attempts.
				runtime.WithRecoveryDispatch(func(ctx context.Context, derr error, prior func(runtime.ErrorCode) int) (runtime.RecoveryAction, runtime.ErrorCode) {
					action, code := production(ctx, derr, prior)
					action.Delay = 0
					return action, code
				}),
			}
			if tc.policy != nil {
				opts = append(opts, runtime.WithLLMRoutePolicy(tc.policy))
			}
			ctx := t.Context()
			const runID = "run-parent"
			if tc.stores != nil {
				parentContext, err := ResolveExecutionContext(ctx, svc.store, runID, LaunchSpec{FilePath: parentPath, ExecutionContext: &store.ExecutionContext{BusinessStores: tc.stores}}, wf, hash, store.ContextPolicyLegacy, "")
				if err != nil {
					t.Fatalf("resolve the parent's execution context: %v", err)
				}
				opts = append(opts, runtime.WithExecutionContext(parentContext))
			}
			eng := runtime.New(wf, svc.store, exec, opts...)
			runCtx := ctx
			if tc.depth > 0 {
				runCtx = context.WithValue(ctx, subbotDepthKey{}, tc.depth)
			}
			runErr := eng.Run(runCtx, runID, nil)

			run, err := svc.store.LoadRun(ctx, runID)
			if err != nil {
				t.Fatal(err)
			}
			var children []*store.Run
			ids, err := svc.store.ListRuns(ctx)
			if err != nil {
				t.Fatal(err)
			}
			for _, id := range ids {
				r, err := svc.store.LoadRun(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				if r.ParentRunID == runID {
					children = append(children, r)
				}
			}
			if tc.words == nil {
				if runErr != nil || run.Status != store.RunStatusFinished {
					t.Fatalf("parent = %s (%v), want finished through its child", run.Status, runErr)
				}
				if len(children) != 1 || children[0].Status != store.RunStatusFinished {
					t.Fatalf("want one finished child run, got %d", len(children))
				}
				return
			}
			if run.Status != store.RunStatusFailedResumable || run.FailureCode != store.FailureIRUnloadable {
				t.Fatalf("parent = %s/%s (%v), want failed_resumable/IR_UNLOADABLE: the refusal is decided before the child's birth and no resume changes it", run.Status, run.FailureCode, runErr)
			}
			if !retrypolicy.IsDeterministic(run.FailureCode) {
				t.Fatalf("%s is not deterministic in pkg/retrypolicy", run.FailureCode)
			}
			for _, want := range tc.words {
				if !strings.Contains(run.Error, want) {
					t.Fatalf("parent error = %q, want the refusal's own words %q", run.Error, want)
				}
			}
			if tc.sentinel != nil && !errors.Is(runErr, tc.sentinel) {
				t.Fatalf("run error = %v, want its chain to keep %v", runErr, tc.sentinel)
			}
			if len(children) != 0 {
				t.Fatalf("a refused child left %d run(s) behind: the refusal comes before any child run is recorded", len(children))
			}
			if calls != 1 {
				t.Fatalf("the subbot runner was consulted %d times, want once: the engine's recovery retried a refusal no retry changes", calls)
			}
		})
	}
}
