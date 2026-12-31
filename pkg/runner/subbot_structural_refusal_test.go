package runner

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/runtime/recovery"
	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// structuralParent is a parent whose one subbot node names source, with the
// node's extra fields (a landing intent) spliced before its inputs.
func structuralParent(source, extra string) string {
	return `schema vout:
  validated: bool
  echoed: string

subbot run_ticket:
  source: "` + source + `"
` + extra + `  with { ticket: "T-1" }
  output: vout

workflow parent:
  entry: run_ticket
  run_ticket -> done when validated
  run_ticket -> fail
`
}

const structuralLandingIntent = `  isolated: true
  auto_merge: true
  merge_into: "main"
  merge_strategy: merge
`

const structuralWorktreeNoneChild = `tool noop:
  command: "echo landing"

workflow child:
  worktree: none
  sandbox: none
  entry: noop
  noop -> done
`

// A subbot child refused before its birth for a structural reason — its
// source absent, its program not compiling, the tree nested past
// maxSubbotDepth, a declaration the runner refuses to run — meets the same
// refusal on every redelivery: the same pod image resolves and compiles the
// same source, the same depth and the same declarations. Driven through the
// parent's engine as a pod runs it, each refusal settles as the deterministic
// death it is: the parent ends failed_resumable under IR_UNLOADABLE with the
// refusal's own words, no child run is recorded, the delivery is acked (never
// naked into a redelivery that ends DLQ_PARKED), the attempt is bankable, and
// run_retry_skipped says that no attempt follows. The control child finishes.
func TestPodEngine_SettlesAStructurallyRefusedChildAsDeterministic(t *testing.T) {
	cloneCredentialChild := strings.Replace(subbotTestChild, "vars:\n", "secrets:\n  gitlab_token:\n    as: file\n    optional: true\n\nvars:\n", 1)
	if cloneCredentialChild == subbotTestChild {
		t.Fatal("precondition: the clone-credential child was not given its declaration")
	}
	kindlessStoreChild := strings.Replace(subbotTestChild, "  entry: work", "  business_stores:\n    crm:\n      namespace: \"a\"\n  entry: work", 1)
	optionalStoreChild := strings.Replace(subbotTestChild, "  entry: work", "  business_stores:\n    crm:\n      kind: db\n      namespace: \"a\"\n  entry: work", 1)
	requiredStoreChild := strings.Replace(subbotTestChild, "  entry: work", "  business_stores:\n    crm:\n      kind: db\n      namespace: \"a\"\n      required: true\n  entry: work", 1)
	if kindlessStoreChild == subbotTestChild || optionalStoreChild == subbotTestChild || requiredStoreChild == subbotTestChild {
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
		stores   []store.ContextRef // the business stores the parent's frozen execution context carries
		words    []string
		sentinel error // a cause the refusal keeps in its chain
		refused  bool
	}{
		{name: "recursion too deep", source: "child.bot", child: subbotTestChild, depth: maxSubbotDepth, refused: true,
			words: []string{"subbot recursion too deep (>8)", `"child.bot"`, "possible cycle"}},
		{name: "source not found", source: "../nowhere/main.bot", refused: true,
			words: []string{`subbot source "../nowhere/main.bot"`, "not found beside the parent", "baked catalogue"}},
		{name: "child compile error", source: "broken.bot", child: "workflow broken:\n  entry: nowhere\n  this is not a bot\n", refused: true,
			words: []string{`compile child "broken.bot"`}},
		{name: "child declares a clone credential", source: "child.bot", child: cloneCredentialChild, refused: true,
			words: []string{`subbot "child.bot"`, "gitlab_token"}, sentinel: secrets.ErrCloneCredentialDeclared},
		{name: "landing intent a worktree:none child cannot act on", source: "child.bot", extra: structuralLandingIntent, child: structuralWorktreeNoneChild, refused: true,
			words: []string{`subbot "child.bot"`, "worktree: none"}},
		{name: "child declares a business store without a kind", source: "child.bot", child: kindlessStoreChild, refused: true,
			words: []string{`subbot "child.bot"`, "invalid business-store declaration", "business_stores[0].kind is required"}},
		{name: "child's business store conflicts with the parent's", source: "child.bot", child: optionalStoreChild, stores: requiredCRM, refused: true,
			words: []string{`subbot "child.bot"`, "invalid business-store declaration", `conflicting execution context business store "crm"`}},
		{name: "child's required business store conflicts with the parent's optional one", source: "child.bot", child: requiredStoreChild, stores: optionalCRM, refused: true,
			words: []string{`subbot "child.bot"`, "invalid business-store declaration", `conflicting execution context business store "crm"`}},
		{name: "control: the child finishes", source: "child.bot", child: subbotTestChild},
		{name: "control: the child's business store matches the parent's", source: "child.bot", child: optionalStoreChild, stores: optionalCRM},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, st := subbotTestRunner(t)
			dir := t.TempDir()
			parentDir := filepath.Join(dir, "parent")
			writeSubbotFixture(t, parentDir, "main.bot", structuralParent(tc.source, tc.extra))
			if tc.child != "" {
				writeSubbotFixture(t, parentDir, tc.source, tc.child)
			}
			wf, hash, err := runview.CompileWorkflowWithHash(filepath.Join(parentDir, "main.bot"), "", store.RunTrustDefault)
			if err != nil {
				t.Fatalf("compile parent: %v", err)
			}
			ctx := store.WithIdentity(context.Background(), "t1", "u1")
			msg := &queue.RunMessage{RunID: "run-parent", TenantID: "t1", OwnerID: "u1", BotID: "parent", WorkflowHash: hash}
			if tc.stores != nil {
				msg.ExecutionContext = &store.ExecutionContext{BusinessStores: tc.stores}
			}
			exec, usage, err := r.buildExecutor(preparedRunnerFixture(t, ctx, r, msg.RunID), msg, wf, dir, iterlog.Nop(), nil, nil)
			if err != nil {
				t.Fatalf("buildExecutor: %v", err)
			}
			defer closeExecutor(exec)
			eng := runtime.New(wf, st, exec,
				runtime.WithLogger(iterlog.Nop()), runtime.WithWorkflowHash(hash), runtime.WithWorkDir(dir),
				runtime.WithSandboxOverride("none"), runtime.WithEventObserver(usage.observe),
				runtime.WithRecoveryDispatch(recovery.Dispatch(recovery.DefaultRecipes())),
				runtime.WithSubbotRunner(r.subbotRunnerFor(msg, parentDir, dir, iterlog.Nop())))
			runCtx := ctx
			if tc.depth > 0 {
				runCtx = context.WithValue(ctx, subbotDepthKey{}, tc.depth)
			}
			runErr := eng.Run(runCtx, msg.RunID, nil)

			run, err := st.LoadRun(ctx, msg.RunID)
			if err != nil {
				t.Fatal(err)
			}
			children := childRuns(t, st, ctx, msg.RunID)
			if !tc.refused {
				if runErr != nil || run.Status != store.RunStatusFinished {
					t.Fatalf("parent = %s (%v), want finished through its child", run.Status, runErr)
				}
				if len(children) != 1 || children[0].Status != store.RunStatusFinished {
					t.Fatalf("want one finished child run, got %s", runsShape(children))
				}
				return
			}
			if run.Status != store.RunStatusFailedResumable || run.FailureCode != store.FailureIRUnloadable {
				t.Fatalf("parent = %s/%s (%v), want failed_resumable/IR_UNLOADABLE: the refusal is decided before the child's birth and no redelivery changes it", run.Status, run.FailureCode, runErr)
			}
			for _, want := range tc.words {
				if !strings.Contains(run.Error, want) {
					t.Fatalf("parent error = %q, want the refusal's own words %q", run.Error, want)
				}
				// The subbot node's own words name the child's source once
				// besides the refusal's: the refusal adds no third copy.
				if n := strings.Count(run.Error, want); n > 2 {
					t.Fatalf("parent error carries %q %d times, want at most the node's and the refusal's: %q", want, n, run.Error)
				}
			}
			if tc.sentinel != nil && !errors.Is(runErr, tc.sentinel) {
				t.Fatalf("run error = %v, want its chain to keep %v", runErr, tc.sentinel)
			}
			if len(children) != 0 {
				t.Fatalf("a refused child left %s behind: the refusal comes before any child run is recorded", runsShape(children))
			}
			outcome := classifyExecResult(runErr, msg.RunID)
			if outcome.action != actionAck || outcome.finalStatus != "deterministic_failure" || outcome.op != "ack-deterministic-failure" {
				t.Fatalf("delivery classified %s/%s/%v, want deterministic_failure/ack-deterministic-failure/ack: a nak redelivers the same refusal until the deliveries are spent and the run is DLQ_PARKED", outcome.finalStatus, outcome.op, outcome.action)
			}
			if !bankableStatus(outcome.finalStatus) {
				t.Fatalf("finalStatus %q is not bankable: an acked death after nodes have run banks its attempt", outcome.finalStatus)
			}
			r.recordDeliveryEnd(context.Background(), msg, runErr, outcome.finalStatus, "")
			events, err := st.LoadEvents(ctx, msg.RunID)
			if err != nil {
				t.Fatal(err)
			}
			skipped := lastOf(events, store.EventRunRetrySkipped)
			if skipped == nil {
				t.Fatal("no run_retry_skipped on the acked death: nothing says that no redelivery is coming")
			}
			if code, _ := skipped.Data["code"].(string); code != string(store.FailureIRUnloadable) {
				t.Fatalf("run_retry_skipped code = %q, want IR_UNLOADABLE", code)
			}
			cause, _ := skipped.Data["error"].(string)
			if !strings.Contains(cause, tc.words[0]) {
				t.Fatalf("run_retry_skipped error = %q, want the refusal's words %q", cause, tc.words[0])
			}
			// The engine's chain quotes the child's refusal once, as the
			// run's record does: a node message that already carries its
			// cause does not print it again after the node.
			for _, want := range tc.words {
				if n, inRecord := strings.Count(cause, want), strings.Count(run.Error, want); n > inRecord {
					t.Fatalf("run_retry_skipped error carries %q %d times, the run's record %d: the chain repeats the child's refusal: %q", want, n, inRecord, cause)
				}
			}
		})
	}
}
