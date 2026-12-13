package cli

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/botlock"
	"github.com/iterion-cloud/iterion/pkg/bundle"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/retrypolicy"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/runtime/recovery"
	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// cliRefusalParent is a parent whose one subbot node names source, with the
// node's extra fields (a landing intent) spliced before its inputs.
func cliRefusalParent(source, extra string) string {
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

// cliRefusalChild is a tool-only child that finishes. It declares
// `worktree: none`, so a landing intent on its node is one it cannot act on.
const cliRefusalChild = `schema out:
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

const cliRefusalLandingIntent = `  isolated: true
  auto_merge: true
  merge_into: "main"
  merge_strategy: merge
`

// A subbot child the CLI runner refuses before its birth for a structural
// reason — the tree nested past maxSubbotDepth, a source that does not
// exist, a program that does not compile, a landing intent the child cannot
// act on, a business-store declaration that does not merge with the
// parent's — meets the same refusal on every resume: the same files, the
// same depth, the same declarations. Driven through the parent's engine as
// `iterion run` wires it, each refusal settles as the deterministic death it
// is: the parent ends failed_resumable under IR_UNLOADABLE with the refusal's
// own words and its cause in the chain, no child run is recorded, and
// `--auto-resume` refuses to re-drive the run. The control children finish.
func TestCLISubbotRunner_SettlesAStructurallyRefusedChildAsDeterministic(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TMPDIR", t.TempDir())
	kindlessStoreChild := strings.Replace(cliRefusalChild, "  entry: work", "  business_stores:\n    crm:\n      namespace: \"a\"\n  entry: work", 1)
	optionalStoreChild := strings.Replace(cliRefusalChild, "  entry: work", "  business_stores:\n    crm:\n      kind: db\n      namespace: \"a\"\n  entry: work", 1)
	if kindlessStoreChild == cliRefusalChild || optionalStoreChild == cliRefusalChild {
		t.Fatal("precondition: the business-store children were not given their declaration")
	}
	requiredCRM := []store.ContextRef{{ID: "crm", Kind: "db", Namespace: "a", Required: true}}
	optionalCRM := []store.ContextRef{{ID: "crm", Kind: "db", Namespace: "a"}}
	for _, tc := range []struct {
		name     string
		source   string
		extra    string
		child    string             // written as the source's file beside the parent; "" writes none
		depth    int                // the subbot depth the parent's engine already runs at
		stores   []store.ContextRef // the business stores the parent's execution context carries
		words    []string
		sentinel error // a cause the refusal keeps in its chain
	}{
		{name: "recursion too deep", source: "child.bot", child: cliRefusalChild, depth: maxSubbotDepth,
			words: []string{"subbot recursion too deep (>8)", `"child.bot"`, "possible cycle"}},
		{name: "source not found", source: "nowhere.bot",
			words: []string{`compile child "nowhere.bot"`}, sentinel: fs.ErrNotExist},
		{name: "child compile error", source: "broken.bot", child: "workflow broken:\n  entry: nowhere\n  this is not a bot\n",
			words: []string{`compile child "broken.bot"`}},
		{name: "landing intent a worktree:none child cannot act on", source: "child.bot", extra: cliRefusalLandingIntent, child: cliRefusalChild,
			words: []string{`subbot "child.bot"`, "worktree: none"}},
		{name: "child declares a business store without a kind", source: "child.bot", child: kindlessStoreChild,
			words: []string{`subbot "child.bot"`, "invalid business-store declaration", "business_stores[0].kind is required"}},
		{name: "child's business store conflicts with the parent's", source: "child.bot", child: optionalStoreChild, stores: requiredCRM,
			words: []string{`subbot "child.bot"`, "invalid business-store declaration", `conflicting execution context business store "crm"`}},
		{name: "control: the child finishes", source: "child.bot", child: cliRefusalChild},
		{name: "control: the child's business store matches the parent's", source: "child.bot", child: optionalStoreChild, stores: optionalCRM},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			parentPath := filepath.Join(dir, "parent.bot")
			if err := os.WriteFile(parentPath, []byte(cliRefusalParent(tc.source, tc.extra)), 0o644); err != nil {
				t.Fatal(err)
			}
			if tc.child != "" {
				if err := os.WriteFile(filepath.Join(dir, tc.source), []byte(tc.child), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			wf, hash, err := runview.CompileWorkflowWithHash(parentPath, "", store.RunTrustDefault)
			if err != nil {
				t.Fatalf("compile parent: %v", err)
			}
			storeDir := filepath.Join(dir, "store")
			st, err := store.New(storeDir)
			if err != nil {
				t.Fatal(err)
			}
			ws := t.TempDir()
			exec := model.NewClawExecutor(nil, wf, model.WithWorkDir(ws))
			t.Cleanup(func() { _ = exec.Close() })
			inner := subbotRunnerForCLI(parentPath, storeDir, st, iterlog.Nop(), RunOptions{NoInteractive: true})
			calls := 0
			counted := func(ctx context.Context, req runtime.SubbotRequest) (map[string]any, error) {
				calls++
				return inner(ctx, req)
			}
			production := recovery.Dispatch(recovery.DefaultRecipes())
			opts := []runtime.EngineOption{
				runtime.WithLogger(iterlog.Nop()), runtime.WithWorkflowHash(hash), runtime.WithWorkDir(ws),
				runtime.WithSandboxOverride("none"), runtime.WithSubbotRunner(counted),
				// The dispatcher `iterion run` wires, minus the wait between two attempts.
				runtime.WithRecoveryDispatch(func(ctx context.Context, derr error, prior func(runtime.ErrorCode) int) (runtime.RecoveryAction, runtime.ErrorCode) {
					action, code := production(ctx, derr, prior)
					action.Delay = 0
					return action, code
				}),
			}
			ctx := t.Context()
			const runID = "run-parent"
			if tc.stores != nil {
				// The parent's context as a launch resolves it, its business
				// stores declared by the caller.
				parentContext, err := runview.ResolveExecutionContext(ctx, st, runID, runview.LaunchSpec{FilePath: parentPath, ExecutionContext: &store.ExecutionContext{BusinessStores: tc.stores}}, wf, hash, store.ContextPolicyLegacy, "")
				if err != nil {
					t.Fatalf("resolve the parent's execution context: %v", err)
				}
				opts = append(opts, runtime.WithExecutionContext(parentContext))
			}
			eng := runtime.New(wf, st, exec, opts...)
			runCtx := ctx
			if tc.depth > 0 {
				runCtx = context.WithValue(ctx, subbotDepthKey{}, tc.depth)
			}
			runErr := eng.Run(runCtx, runID, nil)

			run, err := st.LoadRun(ctx, runID)
			if err != nil {
				t.Fatal(err)
			}
			children := cliChildRuns(t, st, runID)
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
			// `iterion run --auto-resume N` hands the engine's error to this
			// loop: a deterministic code is not re-driven.
			loopErr := autoResumeLoop(ctx, eng, st, runID, autoResumeConfig{MaxAttempts: 3, Retry: retrypolicy.Policy{MaxWait: "1ms"}}, runErr, iterlog.Nop())
			var rt *runtime.RuntimeError
			if !errors.As(loopErr, &rt) || rt.Code != store.FailureIRUnloadable {
				t.Fatalf("auto-resume loop returned %v, want the IR_UNLOADABLE refusal back", loopErr)
			}
			events, err := st.LoadEvents(ctx, runID)
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range events {
				if e.Type == store.EventRunAutoResumed {
					t.Fatalf("--auto-resume re-drove the run (%v): a structural refusal is retried to the attempt ceiling", e.Data)
				}
			}
			if calls != 1 {
				t.Fatalf("the subbot runner was consulted %d times after --auto-resume, want once", calls)
			}
		})
	}
}

// A `bot://` child resolves out of a .botz tree `iterion bots sync` rewrites
// in place: while the sync copies, the installed bundle does not hash to the
// lock, and once it is done the same source resolves. The refusal met
// mid-sync is not the child's program, so the CLI runner leaves it untyped
// and `--auto-resume` re-drives the run to the child the finished sync
// installed.
func TestCLISubbotRunner_AutoResumeRedrivesABotSourceRefusedMidSync(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TMPDIR", t.TempDir())
	root := t.TempDir()
	consumer := filepath.Join(root, "bots", "consumer")
	installed := filepath.Join(root, ".botz", "shared")
	for _, d := range []string{consumer, installed} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(p, body string) {
		t.Helper()
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	parentPath := filepath.Join(consumer, "main.bot")
	write(parentPath, cliRefusalParent("bot://shared/child", ""))
	write(filepath.Join(consumer, "manifest.yaml"), "name: consumer\nschema_version: 1\ndependencies:\n  workflows:\n    - name: shared\n")
	childPath := filepath.Join(installed, "main.bot")
	write(childPath, cliRefusalChild)
	write(filepath.Join(installed, "manifest.yaml"), "name: shared\nversion: 1.0.0\nschema_version: 1\nenabled: false\nexports:\n  workflows:\n    - id: child\n      path: main.bot\n")
	locked, err := bundle.ContentHashDir(installed)
	if err != nil {
		t.Fatal(err)
	}
	if err := botlock.Save(root, &botlock.Lock{Version: botlock.CurrentVersion, Dependencies: map[string]botlock.Dependency{
		"shared": {Source: "https://example.invalid/shared.git", Ref: "v1", BundleSHA256: locked},
	}}); err != nil {
		t.Fatal(err)
	}
	// Mid-sync: the bundle's file is still the previous version.
	write(childPath, cliRefusalChild+"\n# previous version, being replaced\n")

	wf, hash, err := runview.CompileWorkflowWithHash(parentPath, "", store.RunTrustDefault)
	if err != nil {
		t.Fatalf("compile parent: %v", err)
	}
	storeDir := filepath.Join(root, "store")
	st, err := store.New(storeDir)
	if err != nil {
		t.Fatal(err)
	}
	ws := t.TempDir()
	exec := model.NewClawExecutor(nil, wf, model.WithWorkDir(ws))
	t.Cleanup(func() { _ = exec.Close() })
	inner := subbotRunnerForCLI(parentPath, storeDir, st, iterlog.Nop(), RunOptions{NoInteractive: true})
	calls := 0
	counted := func(ctx context.Context, req runtime.SubbotRequest) (map[string]any, error) {
		calls++
		out, err := inner(ctx, req)
		if calls == 1 {
			write(childPath, cliRefusalChild) // the sync finishes
		}
		return out, err
	}
	eng := runtime.New(wf, st, exec,
		runtime.WithLogger(iterlog.Nop()), runtime.WithWorkflowHash(hash), runtime.WithWorkDir(ws),
		runtime.WithSandboxOverride("none"), runtime.WithSubbotRunner(counted))
	ctx := t.Context()
	const runID = "run-parent"
	runErr := eng.Run(ctx, runID, nil)
	run, err := st.LoadRun(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != store.RunStatusFailedResumable || !strings.Contains(run.Error, `resolve child "bot://shared/child"`) || !strings.Contains(run.Error, "lock requires") {
		t.Fatalf("parent = %s (%q), want failed_resumable on the mid-sync hash mismatch", run.Status, run.Error)
	}
	if run.FailureCode == store.FailureIRUnloadable || retrypolicy.IsDeterministic(run.FailureCode) {
		t.Fatalf("a mid-sync resolve refusal is coded %s, which no retry layer re-drives", run.FailureCode)
	}

	loopErr := autoResumeLoop(ctx, eng, st, runID, autoResumeConfig{MaxAttempts: 2, Retry: retrypolicy.Policy{MaxWait: "1ms"}}, runErr, iterlog.Nop())
	if loopErr != nil {
		t.Fatalf("--auto-resume returned %v, want the run re-driven to the child the finished sync installed", loopErr)
	}
	if run, err = st.LoadRun(ctx, runID); err != nil {
		t.Fatal(err)
	}
	if run.Status != store.RunStatusFinished {
		t.Fatalf("parent = %s/%s after --auto-resume, want finished", run.Status, run.FailureCode)
	}
	if children := cliChildRuns(t, st, runID); len(children) != 1 || children[0].Status != store.RunStatusFinished {
		t.Fatalf("want one finished child run after --auto-resume, got %d", len(children))
	}
	if calls != 2 {
		t.Fatalf("the subbot runner was consulted %d times, want twice: the refused attempt and the re-driven one", calls)
	}
}

// cliChildRuns lists the runs recorded under parentRunID.
func cliChildRuns(t *testing.T, st store.RunStore, parentRunID string) []*store.Run {
	t.Helper()
	ids, err := st.ListRuns(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var runs []*store.Run
	for _, id := range ids {
		if id == parentRunID {
			continue
		}
		run, err := st.LoadRun(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		if run.ParentRunID == parentRunID {
			runs = append(runs, run)
		}
	}
	return runs
}
