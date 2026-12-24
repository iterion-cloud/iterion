package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

const subbotFlooredParent = `schema vout:
  validated: bool
  echoed: string

subbot run_ticket:
  source: "../floored-child/main.bot"
  with { ticket: "T-1" }
  output: vout

workflow parent:
  entry: run_ticket
  run_ticket -> done when validated
  run_ticket -> fail
`

// flooredSubbotFixture is a parent beside a child bundle of its OWN — the
// shape the runner's guard did not reach, a `child.bot` sibling sharing the
// parent's bundle having been guarded at the parent's launch — whose manifest
// declares the given `requires.iterion` floor (empty = none).
func flooredSubbotFixture(t *testing.T, requires string) (dir, parentDir string) {
	t.Helper()
	dir = t.TempDir()
	parentDir = filepath.Join(dir, "parent")
	childDir := filepath.Join(dir, "floored-child")
	writeSubbotFixture(t, parentDir, "main.bot", subbotFlooredParent)
	writeSubbotFixture(t, childDir, "main.bot", subbotTestChild)
	manifest := "name: floored-child\nversion: 1.0.0\n"
	if requires != "" {
		manifest += "requires:\n  iterion: \"" + requires + "\"\n"
	}
	if err := os.WriteFile(filepath.Join(childDir, "manifest.yaml"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir, parentDir
}

// childRuns loads every run of the store but the parent's.
func childRuns(t *testing.T, st store.RunStore, ctx context.Context, parentRunID string) []*store.Run {
	t.Helper()
	ids, err := st.ListRuns(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var runs []*store.Run
	for _, id := range ids {
		if id == parentRunID {
			continue
		}
		run, err := st.LoadRun(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		runs = append(runs, run)
	}
	return runs
}

// A subbot child that opens a bundle of its own meets the runner's engine gate
// where it is opened, as the parent's own bundle did at launch: on a build
// that carries no orderable version a floored child is refused — the refusal
// naming the child, its floor, the build and the escape hatch — unless the
// hatch is set, and a child declaring no floor runs. A refused child is never
// recorded as a run, and the parent's document is left to its engine.
func TestSubbotRunner_GuardsTheChildsOwnBundle(t *testing.T) {
	for _, tc := range []struct {
		name, build, hatch, requires string
		refused, unorderable         bool
	}{
		{"a floored child on a dev build is refused", "dev", "", ">= 3.112.14", true, true},
		{"a floored child on a prerelease build is refused", "v8.0.0-rc.1+abc123def456", "", ">= 3.112.14", true, true},
		{"a floored child on a build below the floor is refused", "v3.112.7", "", ">= 3.112.14", true, false},
		{"the escape hatch lets a floored child run", "dev", "1", ">= 3.112.14", false, false},
		{"a child declaring no floor runs on a dev build", "dev", "", "", false, false},
		{"a floor the build meets runs", "v3.112.14", "", ">= 3.112.14", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pinEngineBuild(t, tc.build)
			t.Setenv(AllowUnorderedBuildEnv, tc.hatch)
			r, st := subbotTestRunner(t)
			dir, parentDir := flooredSubbotFixture(t, tc.requires)
			ctx := store.WithIdentity(context.Background(), "t1", "u1")
			msg := &queue.RunMessage{RunID: "run-parent", TenantID: "t1", OwnerID: "u1", BotID: "parent"}
			storetest.SeedParentRun(t, r.cfg.Store, msg.RunID)

			out, err := r.subbotRunnerFor(msg, parentDir, dir, iterlog.Nop())(boundLegacySubbotFixture(t, ctx, msg.RunID), runtime.SubbotRequest{
				Source: "../floored-child/main.bot", ParentRunID: msg.RunID, NodeID: "run_ticket", ReattachKey: "run_ticket",
			})

			children := childRuns(t, st, ctx, msg.RunID)
			parent, lerr := st.LoadRun(ctx, msg.RunID)
			if lerr != nil {
				t.Fatal(lerr)
			}
			if !tc.refused {
				if err != nil {
					t.Fatalf("the child did not run: %v", err)
				}
				if v, _ := out["validated"].(bool); !v {
					t.Fatalf("child output = %v, want validated=true", out)
				}
				if len(children) != 1 || children[0].ParentRunID != msg.RunID || children[0].Status != store.RunStatusFinished {
					t.Fatalf("want one finished child run linked to the parent, got %s", runsShape(children))
				}
				return
			}
			if err == nil {
				t.Fatal("a floored child ran: want the engine-floor refusal of its bundle")
			}
			// The engine records a node failure under its RuntimeError's code:
			// anything but this one lands on the parent as EXECUTION_FAILED.
			if code := runtime.ClassifyError(err); code != runtime.ErrCodeBotRequiresNewerEngine {
				t.Fatalf("the refusal classifies as %s, want BOT_REQUIRES_NEWER_ENGINE", code)
			}
			// The node failure carries none of the runner's pre-engine sentinels: a
			// sentinel settles the delivery through the arm written for a refusal
			// raised BEFORE the engine ran, and this death comes after nodes have
			// run (the bank and run_retry_skipped witnesses below).
			if errors.Is(err, ErrBotRequiresNewerEngine) || errors.Is(err, ErrEngineBuildUnorderable) {
				t.Fatalf("the refusal wraps a pre-engine sentinel: %v", err)
			}
			text := err.Error()
			for _, want := range []string{"floored-child", ">= 3.112.14", tc.build} {
				if !strings.Contains(text, want) {
					t.Fatalf("refusal = %q, want it to name %q", text, want)
				}
			}
			if namesHatch := strings.Contains(text, AllowUnorderedBuildEnv); namesHatch != tc.unorderable {
				t.Fatalf("refusal = %q: names the escape hatch %v, want %v", text, namesHatch, tc.unorderable)
			}
			if len(children) != 0 {
				t.Fatalf("a refused child left %s behind: the refusal comes before any child run is recorded", runsShape(children))
			}
			// The child has no run to carry a verdict, and the parent's is
			// its engine's to settle: the guard writes on neither.
			if parent.Status != store.RunStatusRunning || parent.Error != "" || parent.FailureCode != "" {
				t.Fatalf("the child's refusal wrote on the parent: %s %q %q", parent.Status, parent.FailureCode, parent.Error)
			}
		})
	}
}

// A child's declaration refusal is decided from the child alone, before the
// transient read of the root run: with the root absent — a read a redelivery
// may well win — a floored child declaring a clone credential, the floor out
// of the way under the hatch, is refused IR_UNLOADABLE on its declaration,
// never EXECUTION_FAILED on an unreadable parent.
func TestSubbotRunner_RefusesAChildsDeclarationBeforeReadingTheRoot(t *testing.T) {
	pinEngineBuild(t, "dev")
	t.Setenv(AllowUnorderedBuildEnv, "1")
	r, st := subbotTestRunner(t)
	dir, parentDir := flooredSubbotFixture(t, ">= 3.112.14")
	cloneCredentialChild := strings.Replace(subbotTestChild, "vars:\n", "secrets:\n  gitlab_token:\n    as: file\n    optional: true\n\nvars:\n", 1)
	if cloneCredentialChild == subbotTestChild {
		t.Fatal("precondition: the child was not given its clone credential declaration")
	}
	writeSubbotFixture(t, filepath.Join(dir, "floored-child"), "main.bot", cloneCredentialChild)
	ctx := store.WithIdentity(context.Background(), "t1", "u1")
	msg := &queue.RunMessage{RunID: "run-parent", TenantID: "t1", OwnerID: "u1", BotID: "parent"}

	_, err := r.subbotRunnerFor(msg, parentDir, dir, iterlog.Nop())(boundLegacySubbotFixture(t, ctx, msg.RunID), runtime.SubbotRequest{
		Source: "../floored-child/main.bot", ParentRunID: msg.RunID, NodeID: "run_ticket", ReattachKey: "run_ticket",
	})
	if err == nil {
		t.Fatal("a child declaring a clone credential ran")
	}
	if code := runtime.ClassifyError(err); code != store.FailureIRUnloadable || !errors.Is(err, secrets.ErrCloneCredentialDeclared) {
		t.Fatalf("refusal = %v (classified %s, clone credential %v), want IR_UNLOADABLE wrapping secrets.ErrCloneCredentialDeclared: the declaration is judged before the root run is read",
			err, code, errors.Is(err, secrets.ErrCloneCredentialDeclared))
	}
	if errors.Is(err, store.ErrChildParentUnreadable) {
		t.Fatalf("refusal = %v: reads as an unreadable parent, a transient death, over a deterministic one", err)
	}
	if ids, lerr := st.ListRuns(ctx); lerr != nil || len(ids) != 0 {
		t.Fatalf("the store holds %v (%v), want no run: the refusal comes before any child run is recorded", ids, lerr)
	}
}

// TestPodEngine_SettlesARefusedChildOnTheParent: driven through the parent's
// engine, the child's refusal is the parent's subbot node failure, recorded
// under BOT_REQUIRES_NEWER_ENGINE with the child's floor, this build and the
// way out in the parent's error. The parent's delivery is acked through the
// arm every death met while the engine runs takes: never redelivered, its log
// line naming the hatch exactly when the build cannot be ordered, and
// run_retry_skipped saying that no attempt follows. No terminal verdict is
// written under the engine: one written there is overwritten by this
// settlement. With the hatch set, the parent reaches done through its child.
// A floored child that also declares something the runner refuses — a clone
// credential, a landing intent its `worktree: none` cannot act on, a store
// without a kind, or one conflicting with the parent's frozen execution
// context — is refused on its floor first: the remedy the floor names (the
// hatch, a build that meets it) is the one a redelivery would need before
// those declarations are ever judged. On a build ordered below the floor the
// refusal names the build and a newer engine, no hatch: none would apply; on
// a build that cannot be ordered it names the hatch and no newer engine. Once
// the floor is out of the way — the hatch set, or a build that meets it —
// those declarations are refused on their own, IR_UNLOADABLE, the floor named
// nowhere.
func TestPodEngine_SettlesARefusedChildOnTheParent(t *testing.T) {
	kindlessStoreChild := strings.Replace(subbotTestChild, "  entry: work", "  business_stores:\n    crm:\n      namespace: \"a\"\n  entry: work", 1)
	optionalStoreChild := strings.Replace(subbotTestChild, "  entry: work", "  business_stores:\n    crm:\n      kind: db\n      namespace: \"a\"\n  entry: work", 1)
	cloneCredentialChild := strings.Replace(subbotTestChild, "vars:\n", "secrets:\n  gitlab_token:\n    as: file\n    optional: true\n\nvars:\n", 1)
	if kindlessStoreChild == subbotTestChild || optionalStoreChild == subbotTestChild || cloneCredentialChild == subbotTestChild {
		t.Fatal("precondition: the refused children were not given their declaration")
	}
	for _, tc := range []struct {
		name, hatch string
		build       string             // the pinned engine build; "" is "dev"
		parent      string             // the parent's main.bot; "" keeps subbotFlooredParent
		child       string             // the floored child's main.bot; "" keeps subbotTestChild
		stores      []store.ContextRef // the business stores the parent's frozen execution context carries
		refused     bool
		unloadable  bool // refused on a declaration, the floor out of the way: IR_UNLOADABLE
		clone       bool // the refusal wraps secrets.ErrCloneCredentialDeclared
	}{
		{name: "a floored child on a dev build fails its parent, acked", refused: true},
		{name: "the escape hatch lets the parent reach done through its child", hatch: "1"},
		{name: "a floored child declaring a store without a kind is refused on its floor", child: kindlessStoreChild, refused: true},
		{name: "a floored child whose store conflicts with the parent's is refused on its floor", child: optionalStoreChild,
			stores: []store.ContextRef{{ID: "crm", Kind: "db", Namespace: "a", Required: true}}, refused: true},
		{name: "a floored child declaring a clone credential is refused on its floor", child: cloneCredentialChild, refused: true},
		{name: "a floored worktree:none child under a landing intent is refused on its floor",
			parent: structuralParent("../floored-child/main.bot", structuralLandingIntent), child: structuralWorktreeNoneChild, refused: true},
		{name: "a floored child with a store without a kind on a build below its floor is refused on its floor",
			build: "v3.112.7", child: kindlessStoreChild, refused: true},
		{name: "under the escape hatch a floored child declaring a clone credential is refused on its declaration",
			hatch: "1", child: cloneCredentialChild, refused: true, unloadable: true, clone: true},
		{name: "on a build meeting its floor a worktree:none child under a landing intent is refused on its declaration",
			build: "v3.112.14", parent: structuralParent("../floored-child/main.bot", structuralLandingIntent), child: structuralWorktreeNoneChild,
			refused: true, unloadable: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			build := tc.build
			if build == "" {
				build = "dev"
			}
			unorderable := build == "dev"
			pinEngineBuild(t, build)
			t.Setenv(AllowUnorderedBuildEnv, tc.hatch)
			r, st := subbotTestRunner(t)
			dir, parentDir := flooredSubbotFixture(t, ">= 3.112.14")
			if tc.parent != "" {
				writeSubbotFixture(t, parentDir, "main.bot", tc.parent)
			}
			if tc.child != "" {
				writeSubbotFixture(t, filepath.Join(dir, "floored-child"), "main.bot", tc.child)
			}
			parentPath := filepath.Join(parentDir, "main.bot")
			wf, hash, err := runview.CompileWorkflowWithHash(parentPath, "", store.RunTrustDefault)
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
				runtime.WithSubbotRunner(r.subbotRunnerFor(msg, parentDir, dir, iterlog.Nop())))
			runErr := eng.Run(ctx, msg.RunID, nil)

			run, err := st.LoadRun(ctx, msg.RunID)
			if err != nil {
				t.Fatal(err)
			}
			children := childRuns(t, st, ctx, msg.RunID)
			if !tc.refused {
				if runErr != nil || run.Status != store.RunStatusFinished {
					t.Fatalf("parent = %s (%v), want finished: the hatch is set and the child declares the same floor", run.Status, runErr)
				}
				if len(children) != 1 || children[0].Status != store.RunStatusFinished {
					t.Fatalf("want one finished child run, got %s", runsShape(children))
				}
				return
			}
			if tc.unloadable {
				if run.Status != store.RunStatusFailedResumable || run.FailureCode != store.FailureIRUnloadable {
					t.Fatalf("parent = %s/%s (%q), want failed_resumable/IR_UNLOADABLE: the floor is out of the way, the declaration is the cause", run.Status, run.FailureCode, run.Error)
				}
				if tc.clone && !errors.Is(runErr, secrets.ErrCloneCredentialDeclared) {
					t.Fatalf("parent err = %v, want it to wrap secrets.ErrCloneCredentialDeclared", runErr)
				}
				if strings.Contains(run.Error, ">= 3.112.14") || strings.Contains(run.Error, AllowUnorderedBuildEnv) {
					t.Fatalf("parent error = %q: names the floor or its hatch, neither the cause", run.Error)
				}
				if len(children) != 0 {
					t.Fatalf("a refused child left %s behind", runsShape(children))
				}
				if outcome := classifyExecResult(runErr, msg.RunID); outcome.action != actionAck || outcome.finalStatus != "deterministic_failure" {
					t.Fatalf("classified as %s/%v, want deterministic_failure/ack: a redelivery would meet the same declaration", outcome.finalStatus, outcome.action)
				}
				return
			}
			if run.Status != store.RunStatusFailedResumable || run.FailureCode != store.FailureBotRequiresNewerEngine {
				t.Fatalf("parent = %s/%s (%q), want failed_resumable/BOT_REQUIRES_NEWER_ENGINE", run.Status, run.FailureCode, run.Error)
			}
			// The build is matched as the refusal names it, never on the remedy's
			// words ("an explicit dev runner" holds "dev").
			namedBuild := "this build is " + build
			if unorderable {
				namedBuild = fmt.Sprintf("the running build %q", build)
			}
			for _, want := range []string{"floored-child", ">= 3.112.14", namedBuild} {
				if !strings.Contains(run.Error, want) {
					t.Fatalf("parent error = %q, want it to name %q", run.Error, want)
				}
			}
			if namesHatch := strings.Contains(run.Error, AllowUnorderedBuildEnv); namesHatch != unorderable {
				t.Fatalf("parent error = %q: names the escape hatch %v, want %v on build %q", run.Error, namesHatch, unorderable, build)
			}
			// A newer engine is the remedy of a build below the floor, and only of
			// it: neither phrase on a build that cannot be ordered, both on one that is.
			up, relax := strings.Contains(run.Error, "upgrade the engine"), strings.Contains(run.Error, "relax the manifest's requires.iterion")
			if (unorderable && (up || relax)) || (!unorderable && (!up || !relax)) {
				t.Fatalf("parent error = %q: names an engine upgrade %v and a relaxed floor %v as the remedy on build %q, want both %v", run.Error, up, relax, build, !unorderable)
			}
			if strings.Contains(run.Error, "bump the runner image") {
				t.Fatalf("parent error = %q: names an image bump, a hint the subbot refusal does not carry", run.Error)
			}
			if n := runFailedEvents(t, st, msg.RunID); n != 1 {
				t.Fatalf("the parent's timeline holds %d run_failed events, want the engine's one", n)
			}
			if len(children) != 0 {
				t.Fatalf("a refused child left %s behind", runsShape(children))
			}
			outcome := classifyExecResult(runErr, msg.RunID)
			if outcome.action != actionAck || outcome.finalStatus != "deterministic_failure" || outcome.op != "ack-deterministic-failure" {
				t.Fatalf("classified as %s/%s/%v, want deterministic_failure/ack-deterministic-failure/ack: a redelivery would reach the same child, the same build and the same verdict", outcome.finalStatus, outcome.op, outcome.action)
			}
			var logged strings.Builder
			logAt(iterlog.New(iterlog.LevelError, &logged), outcome.level, outcome.logFmt, outcome.logArgs...)
			if line := logged.String(); strings.Contains(line, AllowUnorderedBuildEnv) != unorderable || strings.Contains(line, "bump the runner image") {
				t.Fatalf("delivery log line = %q, want the escape hatch named %v and no image to bump", line, unorderable)
			}
			// A failed_resumable parent on an acked delivery otherwise reads like
			// one whose next attempt is in flight.
			r.recordDeliveryEnd(context.Background(), msg, runErr, outcome.finalStatus, "")
			events, err := st.LoadEvents(ctx, msg.RunID)
			if err != nil {
				t.Fatal(err)
			}
			skipped := lastOf(events, store.EventRunRetrySkipped)
			if skipped == nil {
				t.Fatal("no run_retry_skipped on the acked death: nothing says that no redelivery is coming")
			}
			if code, _ := skipped.Data["code"].(string); code != string(store.FailureBotRequiresNewerEngine) {
				t.Fatalf("run_retry_skipped code = %q, want BOT_REQUIRES_NEWER_ENGINE", code)
			}
			if cause, _ := skipped.Data["error"].(string); !strings.Contains(cause, ">= 3.112.14") || strings.Contains(cause, AllowUnorderedBuildEnv) != unorderable {
				t.Fatalf("run_retry_skipped error = %q, want the refusal with its floor, the escape hatch named %v", cause, unorderable)
			}
		})
	}
}

// lastOf returns the last event of the type, or nil.
func lastOf(events []*store.Event, typ store.EventType) *store.Event {
	for i := len(events) - 1; i >= 0; i-- {
		if events[i] != nil && events[i].Type == typ {
			return events[i]
		}
	}
	return nil
}

// A refusal met while the engine runs is a death after nodes have run: the
// parent's delivery is acked and never redelivered, so this attempt is the
// only one that can put its commits on the forge — it banks, as every acked
// death does. Settled through the arm of a refusal raised before the engine,
// it banked nothing and the work died with the pod.
func TestASubbotChildsRefusalMetMidRunBanksTheAttempt(t *testing.T) {
	pinEngineBuild(t, "v3.112.7")
	t.Setenv(AllowUnorderedBuildEnv, "")
	refusing, _ := subbotTestRunner(t)
	dir, parentDir := flooredSubbotFixture(t, ">= 3.112.14")
	parent := &queue.RunMessage{RunID: "run-parent", TenantID: "t1", OwnerID: "u1", BotID: "parent"}
	storetest.SeedParentRun(t, refusing.cfg.Store, parent.RunID)
	ctx := store.WithIdentity(context.Background(), "t1", "u1")
	_, refusal := refusing.subbotRunnerFor(parent, parentDir, dir, iterlog.Nop())(boundLegacySubbotFixture(t, ctx, parent.RunID), runtime.SubbotRequest{
		Source: "../floored-child/main.bot", ParentRunID: parent.RunID, NodeID: "run_ticket", ReattachKey: "run_ticket",
	})
	if refusal == nil || runtime.ClassifyError(refusal) != runtime.ErrCodeBotRequiresNewerEngine {
		t.Fatalf("subbot runner err = %v, want the engine-floor refusal of the child's bundle", refusal)
	}

	r, msg, work, origin, base := bankFixture(t)
	gitOut(t, work, "commit", "--allow-empty", "-m", "this attempt's work, committed before the subbot node")
	head := gitOut(t, work, "rev-parse", "HEAD")
	r.bankIfBankable(context.Background(), msg, work, base, runtime.WorkspaceIntegrity{}, refusal)

	got, present := bankedBranch(t, origin, msg.RunID)
	if !present || got != head {
		t.Fatalf("an ACKED mid-run death left this attempt's commit off the forge: finalStatus=%q, branch %q (present=%v), want %s", classifyExecResult(refusal, msg.RunID).finalStatus, got, present, head)
	}
}

const subbotFlooredMid = `schema vout:
  validated: bool
  echoed: string

subbot run_leaf:
  source: "../floored-child/main.bot"
  with { ticket: "T-1" }
  output: vout

workflow mid:
  entry: run_leaf
  run_leaf -> done when validated
  run_leaf -> fail
`

const subbotFlooredTop = `schema vout:
  validated: bool
  echoed: string

subbot run_mid:
  source: "../mid/main.bot"
  with { ticket: "T-1" }
  output: vout

workflow top:
  entry: run_mid
  run_mid -> done when validated
  run_mid -> fail
`

// flooredGrandchildFixture is a three-level tree whose leaf alone declares a
// floor: a top, a mid that declares none, and the floored bundle the mid opens.
func flooredGrandchildFixture(t *testing.T, requires string) (dir, topDir string) {
	t.Helper()
	dir = t.TempDir()
	topDir = filepath.Join(dir, "top")
	midDir := filepath.Join(dir, "mid")
	writeSubbotFixture(t, topDir, "main.bot", subbotFlooredTop)
	writeSubbotFixture(t, midDir, "main.bot", subbotFlooredMid)
	leaf, _ := flooredSubbotFixture(t, requires)
	if err := os.Rename(filepath.Join(leaf, "floored-child"), filepath.Join(dir, "floored-child")); err != nil {
		t.Fatal(err)
	}
	return dir, topDir
}

// runPodEngine drives a run through its engine as the pod's executor does,
// this runner's subbot runner wired under it, and returns what the engine
// returned.
func runPodEngine(t *testing.T, r *Runner, st store.RunStore, msg *queue.RunMessage, botDir, cat string) error {
	t.Helper()
	wf, hash, err := runview.CompileWorkflowWithHash(filepath.Join(botDir, "main.bot"), "", store.RunTrustDefault)
	if err != nil {
		t.Fatalf("compile %s: %v", filepath.Base(botDir), err)
	}
	msg.WorkflowHash = hash
	ctx := store.WithIdentity(context.Background(), "t1", "u1")
	exec, usage, err := r.buildExecutor(preparedRunnerFixture(t, ctx, r, msg.RunID), msg, wf, cat, iterlog.Nop(), nil, nil)
	if err != nil {
		t.Fatalf("buildExecutor: %v", err)
	}
	t.Cleanup(func() { closeExecutor(exec) })
	eng := runtime.New(wf, st, exec,
		runtime.WithLogger(iterlog.Nop()), runtime.WithWorkflowHash(hash), runtime.WithWorkDir(cat),
		runtime.WithSandboxOverride("none"), runtime.WithEventObserver(usage.observe),
		runtime.WithSubbotRunner(r.subbotRunnerFor(msg, botDir, cat, iterlog.Nop())))
	return eng.Run(ctx, msg.RunID, nil)
}

// The same manifest refused on a stored bot must also settle a child
// before its birth, with no redelivery of the parent.
func TestPodEngine_AnUndecodableChildManifestIsUnloadable(t *testing.T) {
	pinEngineBuild(t, "v3.112.7")
	t.Setenv(AllowUnorderedBuildEnv, "")
	for _, manifest := range undecodableBotManifests() {
		t.Run(manifest.name, func(t *testing.T) {
			r, st := subbotTestRunner(t)
			dir, parentDir := flooredSubbotFixture(t, "")
			writeSubbotFixture(t, filepath.Join(dir, "floored-child"), "manifest.yaml", manifest.body)
			msg := &queue.RunMessage{RunID: "run-parent", TenantID: "t1", OwnerID: "u1", BotID: "parent"}
			runErr := runPodEngine(t, r, st, msg, parentDir, dir)
			ctx := store.WithIdentity(context.Background(), "t1", "u1")
			run, err := st.LoadRun(ctx, msg.RunID)
			if err != nil {
				t.Fatal(err)
			}
			if run.Status != store.RunStatusFailedResumable || run.FailureCode != store.FailureIRUnloadable || !strings.Contains(run.Error, "manifest") {
				t.Fatalf("parent = %s/%s (%q), want failed_resumable/IR_UNLOADABLE on the manifest", run.Status, run.FailureCode, run.Error)
			}
			out := classifyExecResult(runErr, msg.RunID)
			if runErr == nil || out.action != actionAck || out.finalStatus != "deterministic_failure" {
				t.Fatalf("parent error = %v (%s/%s), want a deterministic failure acked mid-run", runErr, out.op, out.finalStatus)
			}
			if children := childRuns(t, st, ctx, msg.RunID); len(children) != 0 {
				t.Fatalf("a refused child left %s behind", runsShape(children))
			}
		})
	}
}

// The guard holds at every depth of a subbot tree. A top whose mid child
// declares no floor opens a floored bundle of its own: the refusal is the
// mid's node failure, the mid's failure the top's, and the top ends
// failed_resumable/BOT_REQUIRES_NEWER_ENGINE with the leaf and the hatch in
// its error. No leaf run is recorded, and the top's delivery is acked. A
// guard kept at the first level alone leaves every other test green.
func TestPodEngine_SettlesAFlooredGrandchildOnTheTop(t *testing.T) {
	pinEngineBuild(t, "dev")
	t.Setenv(AllowUnorderedBuildEnv, "")
	r, st := subbotTestRunner(t)
	cat, topDir := flooredGrandchildFixture(t, ">= 3.112.14")
	msg := &queue.RunMessage{RunID: "run-top", TenantID: "t1", OwnerID: "u1", BotID: "top"}
	runErr := runPodEngine(t, r, st, msg, topDir, cat)

	ctx := store.WithIdentity(context.Background(), "t1", "u1")
	top, err := st.LoadRun(ctx, msg.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if top.Status != store.RunStatusFailedResumable || top.FailureCode != store.FailureBotRequiresNewerEngine {
		t.Fatalf("top = %s/%s (%v), want failed_resumable/BOT_REQUIRES_NEWER_ENGINE", top.Status, top.FailureCode, runErr)
	}
	for _, want := range []string{"floored-child", ">= 3.112.14", AllowUnorderedBuildEnv} {
		if !strings.Contains(top.Error, want) {
			t.Fatalf("top error = %q, want it to name %q", top.Error, want)
		}
	}
	// The mid is the top's child run; a run under any other parent is the leaf's.
	for _, run := range childRuns(t, st, ctx, msg.RunID) {
		if run.ParentRunID != msg.RunID {
			t.Fatalf("the floored leaf left a run behind: %s", runsShape([]*store.Run{run}))
		}
	}
	outcome := classifyExecResult(runErr, msg.RunID)
	if outcome.action != actionAck {
		t.Fatalf("the top's delivery classifies as %s/%v, want an ack", outcome.finalStatus, outcome.action)
	}
}

func runsShape(runs []*store.Run) string {
	parts := make([]string, 0, len(runs))
	for _, run := range runs {
		parts = append(parts, fmt.Sprintf("%s (parent %s, %s/%s)", run.ID, run.ParentRunID, run.Status, run.FailureCode))
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

// newerSyntaxChild is subbotTestChild carrying a top-level construct this
// build's parser does not know: the shape of a child written for an engine
// newer than the runner's.
var newerSyntaxChild = strings.Replace(subbotTestChild, "workflow child:\n", "sentinel watch:\n  every: \"5m\"\n\nworkflow child:\n", 1)

// A floored child written for a newer engine carries syntax this build cannot
// parse. Its floor is judged on its bundle's manifest BEFORE it compiles, so,
// driven through the parent's engine, the parent settles on
// BOT_REQUIRES_NEWER_ENGINE naming the floor and this build — and the escape
// hatch on a build that cannot be ordered — never on the compile error that
// would send the operator to fix a correct bot. Once the floor is out of the
// way (a build that meets it, or the hatch set), the compile error is the
// cause again, IR_UNLOADABLE, the floor named nowhere.
func TestPodEngine_JudgesAChildsFloorBeforeCompilingIt(t *testing.T) {
	if newerSyntaxChild == subbotTestChild {
		t.Fatal("precondition: the child was not given its newer construct")
	}
	for _, tc := range []struct {
		name, build, hatch        string
		floorRefused, unorderable bool
	}{
		{"a build below the floor refuses the child on its floor", "v3.112.7", "", true, false},
		{"a build that cannot be ordered refuses the child on its floor, the hatch named", "dev", "", true, true},
		{"a build meeting the floor refuses the child on its compile error", "v3.112.14", "", false, false},
		{"under the escape hatch the child is refused on its compile error", "dev", "1", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pinEngineBuild(t, tc.build)
			t.Setenv(AllowUnorderedBuildEnv, tc.hatch)
			r, st := subbotTestRunner(t)
			dir, parentDir := flooredSubbotFixture(t, ">= 3.112.14")
			childPath := writeSubbotFixture(t, filepath.Join(dir, "floored-child"), "main.bot", newerSyntaxChild)
			if _, _, _, err := runview.CompileWorkflowPath(childPath, "", store.RunTrustDefault); err == nil {
				t.Fatal("precondition: the child compiles on this build, so its compile error cannot hide its floor")
			}
			msg := &queue.RunMessage{RunID: "run-parent", TenantID: "t1", OwnerID: "u1", BotID: "parent"}
			runErr := runPodEngine(t, r, st, msg, parentDir, dir)

			ctx := store.WithIdentity(context.Background(), "t1", "u1")
			run, err := st.LoadRun(ctx, msg.RunID)
			if err != nil {
				t.Fatal(err)
			}
			if children := childRuns(t, st, ctx, msg.RunID); len(children) != 0 {
				t.Fatalf("a refused child left %s behind", runsShape(children))
			}
			if !tc.floorRefused {
				if run.Status != store.RunStatusFailedResumable || run.FailureCode != store.FailureIRUnloadable || !strings.Contains(run.Error, "compile child") {
					t.Fatalf("parent = %s/%s (%q, %v), want failed_resumable/IR_UNLOADABLE on the child's compile error: the floor is out of the way", run.Status, run.FailureCode, run.Error, runErr)
				}
				if strings.Contains(run.Error, ">= 3.112.14") {
					t.Fatalf("parent error = %q names the floor, which is not the cause", run.Error)
				}
				return
			}
			if run.Status != store.RunStatusFailedResumable || run.FailureCode != store.FailureBotRequiresNewerEngine {
				t.Fatalf("parent = %s/%s (%q), want failed_resumable/BOT_REQUIRES_NEWER_ENGINE: the child's floor is judged before its syntax", run.Status, run.FailureCode, run.Error)
			}
			if strings.Contains(run.Error, "compile child") {
				t.Fatalf("parent error = %q names the compile, which a newer engine would pass", run.Error)
			}
			for _, want := range []string{"floored-child", ">= 3.112.14", tc.build} {
				if !strings.Contains(run.Error, want) {
					t.Fatalf("parent error = %q, want it to name %q", run.Error, want)
				}
			}
			if namesHatch := strings.Contains(run.Error, AllowUnorderedBuildEnv); namesHatch != tc.unorderable {
				t.Fatalf("parent error = %q: names the escape hatch %v, want %v on build %q", run.Error, namesHatch, tc.unorderable, tc.build)
			}
		})
	}
}
