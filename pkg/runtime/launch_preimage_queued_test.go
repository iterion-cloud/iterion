package runtime

import (
	"context"
	"reflect"
	"slices"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/bundle"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/scripthost"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// queuedStamp is the stamp an engine built with QueuedLaunchOptions(msg)
// writes on run.
func queuedStamp(t *testing.T, msg *queue.RunMessage, run store.Run) store.Run {
	t.Helper()
	e := New(stampWorkflow(nil), newCountingRunStore(t), nil, QueuedLaunchOptions(msg)...)
	if err := e.stampRunMetadata(&run); err != nil {
		t.Fatal(err)
	}
	return run
}

// TestQueuedLaunchOptionsStampTheMessagesLaunchFacts: the engine a queue
// message's projection builds stamps each launch fact the message states,
// and a message that states no override stamps none: an absence stays an
// absence, and the run keeps the override its launch stamped.
func TestQueuedLaunchOptionsStampTheMessagesLaunchFacts(t *testing.T) {
	boundary := &store.RunContentBoundary{Kind: "gateway", KeyID: "key-1", GatewayHost: "gw.example"}
	bounds := &scripthost.Limits{ToolCalls: 4096}
	ec := &store.ExecutionContext{
		Policy:        store.ContextPolicyReport,
		RunStore:      store.ContextRef{ID: "runs", Kind: "filesystem"},
		Workspace:     store.WorkspaceContext{Mode: store.WorkspaceInherited},
		Workflow:      store.WorkflowContext{WorkflowRevision: "sha256:wf"},
		Lineage:       store.LineageContext{RootRunID: "queued"},
		LaunchSurface: "cloudpublisher",
	}
	got := queuedStamp(t, &queue.RunMessage{
		WorkflowHash: "sha256:wf", RunnerPool: "pool-a", BotSourceTier: store.BotSourceTierTeam,
		Trust: store.RunTrustFork, RepoSHAExpected: "0123456789abcdef", ContentBoundary: boundary,
		SandboxImage: "registry.example/sandbox@sha256:0000", Permission: "deny", Codemode: "off", CodemodeBounds: bounds,
		ExecutionContext: ec,
	}, store.Run{ID: "queued"})
	if got.WorkflowHash != "sha256:wf" || got.RunnerPool != "pool-a" || got.BotSourceTier != store.BotSourceTierTeam ||
		got.Trust != store.RunTrustFork || got.RepoSHAExpected != "0123456789abcdef" || !reflect.DeepEqual(got.ContentBoundary, boundary) ||
		got.SandboxDefaultImage != "registry.example/sandbox@sha256:0000" {
		t.Fatalf("the projection's stamp %+v misses a launch fact the message states", got)
	}
	if got.PermissionOverride != "deny" || got.PermissionMode != "deny" || got.CodemodeOverride != "off" || !reflect.DeepEqual(got.CodemodeBoundsOverride, bounds) {
		t.Fatalf("the projection's stamp holds overrides %q/%q/%q/%+v, want the message's deny, off and bounds", got.PermissionOverride, got.PermissionMode, got.CodemodeOverride, got.CodemodeBoundsOverride)
	}
	if got.ExecutionContext == nil || got.ExecutionContext.LaunchSurface != "cloudpublisher" {
		t.Fatalf("the projection's stamp holds execution context %+v, want the message's", got.ExecutionContext)
	}

	kept := queuedStamp(t, &queue.RunMessage{WorkflowHash: "sha256:wf"}, store.Run{ID: "queued", PermissionOverride: "deny", CodemodeOverride: "off", CodemodeBoundsOverride: bounds})
	if kept.PermissionOverride != "deny" || kept.CodemodeOverride != "off" || !reflect.DeepEqual(kept.CodemodeBoundsOverride, bounds) {
		t.Fatalf("a message stating no override stamped %q/%q/%+v over the run's deny, off and bounds", kept.PermissionOverride, kept.CodemodeOverride, kept.CodemodeBoundsOverride)
	}
	if opts := QueuedLaunchOptions(nil); opts != nil {
		t.Fatalf("no message projects %d options, want none", len(opts))
	}
}

// TestApplyQueuedBudget: the message's budget ask is applied to the
// workflow's budget, an ask that does not validate is refused with the
// workflow untouched, and no ask applies nothing.
func TestApplyQueuedBudget(t *testing.T) {
	declared := func() *ir.Workflow {
		return &ir.Workflow{Budget: &ir.Budget{MaxTokens: 900, WarnTokens: 700, MaxIterations: 9}}
	}
	wf := declared()
	o, err := ApplyQueuedBudget(wf, &queue.BudgetOverrides{MaxIterations: 4})
	if err != nil || o == nil || o.MaxIterations != 4 {
		t.Fatalf("ApplyQueuedBudget = (%+v, %v), want the applied ask", o, err)
	}
	if want := (ir.Budget{MaxTokens: 900, WarnTokens: 700, MaxIterations: 4}); *wf.Budget != want {
		t.Fatalf("budget %+v under the ask, want %+v", *wf.Budget, want)
	}
	wf = declared()
	if o, err := ApplyQueuedBudget(wf, &queue.BudgetOverrides{MaxIterations: 4, MaxDuration: "forever"}); err == nil || o != nil {
		t.Fatalf("an ask whose duration does not parse = (%+v, %v), want refused", o, err)
	}
	if *wf.Budget != *declared().Budget {
		t.Fatalf("a refused ask left budget %+v, want the declared %+v", *wf.Budget, *declared().Budget)
	}
	for _, none := range []*queue.BudgetOverrides{nil, {}} {
		wf = declared()
		if o, err := ApplyQueuedBudget(wf, none); err != nil || o != nil || *wf.Budget != *declared().Budget {
			t.Fatalf("no ask (%+v) = (%+v, %v), budget %+v, want nothing applied", none, o, err, *wf.Budget)
		}
	}
}

// TestQueuedLaunchPreimageIsTheRunnersStamp: the preimage of a queued launch
// carries what the engine a runner builds for its message stamps — the
// message's launch facts, the workflow's budget under the message's ask, the
// public contract, the bundle's identity — and not where the bundle lies on
// the launcher's host. The launcher's workflow and bundle are left untouched.
func TestQueuedLaunchPreimageIsTheRunnersStamp(t *testing.T) {
	ctx := context.Background()
	s := newCountingRunStore(t)
	wf := stampWorkflow(launchBudget())
	b := &bundle.Bundle{Dir: "/host/bots/stamp", SourcePath: "/host/bots/stamp", Manifest: &bundle.Manifest{Name: "stamp", Version: "1.2.3", DisplayName: "Stamp"}}
	msg := &queue.RunMessage{WorkflowHash: "sha256:wf", SandboxImage: "registry.example/sandbox@sha256:0000", Permission: "deny", Budget: &queue.BudgetOverrides{MaxIterations: 4}}
	p, err := QueuedLaunchPreimage(ctx, wf, s, store.Run{ID: "queued", Status: store.RunStatusQueued, WorkflowHash: "sha256:wf"}, msg, b)
	if err != nil {
		t.Fatalf("QueuedLaunchPreimage: %v", err)
	}
	if _, err := store.PersistLaunchBirth(ctx, s, p); err != nil {
		t.Fatal(err)
	}
	_, born, err := store.ObserveRun(ctx, s, "queued")
	if err != nil {
		t.Fatal(err)
	}
	wantBudget := SnapshotBudgetForPersist(&ir.Budget{MaxCostUSD: 12.5, MaxTokens: 900, WarnTokens: 700, MaxIterations: 4, MaxDuration: "30m", MaxParallelBranches: 3})
	if !reflect.DeepEqual(born.Budget, wantBudget) {
		t.Fatalf("born budget %+v, want the workflow's under the message's ask %+v", born.Budget, wantBudget)
	}
	if born.SandboxDefaultImage != msg.SandboxImage || born.PermissionOverride != "deny" || len(born.PublicContract) == 0 {
		t.Fatalf("born image %q, permission %q, contract %s: want the message's image and permission, and the workflow's contract", born.SandboxDefaultImage, born.PermissionOverride, born.PublicContract)
	}
	if born.BundleName != "stamp" || born.BundleVersion != "1.2.3" || born.BundleDisplayName != "Stamp" || born.BundlePath != "" {
		t.Fatalf("born bundle %q %q %q at %q, want the bundle's identity and no host path", born.BundleName, born.BundleVersion, born.BundleDisplayName, born.BundlePath)
	}
	if *wf.Budget != *launchBudget() || b.SourcePath != "/host/bots/stamp" {
		t.Fatalf("the launcher's workflow budget reads %+v and its bundle's path %q after the preimage: left untouched, want %+v and /host/bots/stamp", *wf.Budget, b.SourcePath, *launchBudget())
	}
	if _, err := QueuedLaunchPreimage(ctx, wf, s, store.Run{ID: "refused"}, &queue.RunMessage{Budget: &queue.BudgetOverrides{MaxDuration: "forever"}}, nil); err == nil {
		t.Fatal("a queued launch whose budget ask does not parse was frozen")
	}
	if _, err := QueuedLaunchPreimage(ctx, wf, s, store.Run{ID: "refused"}, nil, nil); err == nil {
		t.Fatal("a queued launch with no message was frozen")
	}
}

// TestHostStatedLaunchFieldsAreLaunchFields holds hostStatedLaunchFields to
// the store's classification (ADR-181 D3): each names a field of the
// immutable launch projection, and its predicate reads that field.
func TestHostStatedLaunchFieldsAreLaunchFields(t *testing.T) {
	launch, err := store.LaunchProjectionFields()
	if err != nil {
		t.Fatal(err)
	}
	for field, stated := range hostStatedLaunchFields {
		if !slices.Contains(launch, field) {
			t.Errorf("host-stated field %s is no launch field of the store's classification", field)
			continue
		}
		var run store.Run
		if stated(&run) {
			t.Errorf("a run that states no %s reads as stating it", field)
		}
		v := reflect.ValueOf(&run).Elem().FieldByName(field)
		if v.Kind() != reflect.String {
			t.Errorf("host-stated field %s is a %s, the predicates read strings", field, v.Kind())
			continue
		}
		v.SetString("host")
		if !stated(&run) {
			t.Errorf("a run stating %s reads as leaving it unstated", field)
		}
		if !unstatedHostFact(field, &store.Run{}) || unstatedHostFact(field, &run) {
			t.Errorf("unstatedHostFact(%s) does not follow its predicate", field)
		}
	}
	if unstatedHostFact("WorkflowName", &store.Run{}) {
		t.Error("a field no host states reads as an unstated host fact")
	}
}
