package runview

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

// serviceBirthBot is a bot of one compute node and one declared var: it runs
// to its end with no backend.
const serviceBirthBot = `vars:
  target: string = "main"

schema checked:
  ok: bool

compute check:
  output: checked
  expr:
    ok: "true"

workflow service_birth:
  worktree: none
  sandbox: none
  entry: check
  check -> done
`

// serviceBirthSpec is an in-process launch of run id stating, beside its
// vars and bot, the launch facts no engine option carries: the
// routing-policy snapshot, the pool attachment and a budget ask.
func serviceBirthSpec(bot, id, parentID string) LaunchSpec {
	return LaunchSpec{
		RunID:          id,
		FilePath:       bot,
		BotID:          "birth-bot",
		ParentRunID:    parentID,
		Vars:           map[string]string{"target": "prod"},
		LLMRoutePolicy: &store.RunLLMRoutePolicy{PairOrder: []string{"a", "b"}, Triggers: []string{"auth"}},
		PoolAttachment: &store.RunPoolAttachment{PoolID: "pool-1", ScopeID: "platform"},
		Budget:         &ir.BudgetOverrides{MaxCostUSD: 7},
	}
}

// newBirthService is a service on storeDir whose runs root at workDir.
func newBirthService(t *testing.T, storeDir, workDir string) *Service {
	t.Helper()
	svc, err := NewService(storeDir, WithLogger(iterlog.Nop()), WithWorkDir(workDir))
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	return svc
}

// writeServiceBirthBot writes serviceBirthBot under dir.
func writeServiceBirthBot(t *testing.T, dir string) string {
	t.Helper()
	bot := filepath.Join(dir, "birth.bot")
	if err := os.WriteFile(bot, []byte(serviceBirthBot), 0o644); err != nil {
		t.Fatal(err)
	}
	return bot
}

// observeServiceRun reads run id from the filesystem store at dir through the
// read door.
func observeServiceRun(t *testing.T, dir, id string) *store.Run {
	t.Helper()
	_, r, err := store.ObserveRun(context.Background(), store.Open(dir), id)
	if err != nil {
		t.Fatalf("ObserveRun(%s, %s): %v", dir, id, err)
	}
	return r
}

// TestServiceLaunchKeepsTheLegacyRecord is the default build's half of the
// in-process launch's move to the launch preimage port (ADR-181 D3, Exact
// P6): a launch births its run from the preimage of the engine spawnRun
// builds, carrying the launch facts no engine option states, and on a store
// whose policy births legacy the finished run is the record today's path
// gives, field by field. Today's path is the creation spec's legacy birth
// (store.NewLegacyRunInvocation, the fields the launch stated there), then
// the same launch started on the existing run, which stamps the routing
// policy, the pool attachment and the budget intent and lets the engine stamp
// and save. Both runs live in the same store directory in turn.
func TestServiceLaunchKeepsTheLegacyRecord(t *testing.T) {
	dir := t.TempDir()
	bot := writeServiceBirthBot(t, dir)
	state, workDir := filepath.Join(dir, "state"), t.TempDir()
	spec := serviceBirthSpec(bot, "run", "")

	svc := newBirthService(t, state, workDir)
	res, err := svc.Launch(context.Background(), spec)
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	awaitRunCompletion(t, res.Done, "the launched run did not finish")
	stopService(t, svc)
	fresh := filepath.Join(dir, "fresh")
	if err := os.Rename(state, fresh); err != nil {
		t.Fatal(err)
	}

	svc = newBirthService(t, state, workDir)
	t.Cleanup(func() { stopService(t, svc) })
	if _, err := store.PrepareRunInvocation(context.Background(), svc.store, store.NewLegacyRunInvocation{Spec: store.RunCreateSpec{ID: "run", WorkflowName: "service_birth", Inputs: map[string]any{"target": "prod"}, BotID: "birth-bot"}}); err != nil {
		t.Fatalf("the creation spec's legacy birth: %v", err)
	}
	res, err = svc.startInProcess(context.Background(), "run", spec, false)
	if err != nil {
		t.Fatalf("today's start of the legacy birth: %v", err)
	}
	awaitRunCompletion(t, res.Done, "today's run did not finish")

	got := observeServiceRun(t, fresh, "run")
	if got.Status != store.RunStatusFinished || got.FormatVersion != int(store.LegacyValueFormat) || got.BirthBudget != nil || got.LLMRoutePolicy == nil || got.PoolAttachment == nil || got.BotID != "birth-bot" {
		t.Fatalf("the launched run reads status %s format %d birth budget %+v route policy %+v pool %+v bot %q, want a finished legacy run carrying its launch facts", got.Status, got.FormatVersion, got.BirthBudget, got.LLMRoutePolicy, got.PoolAttachment, got.BotID)
	}
	legacy := observeServiceRun(t, state, "run")
	if got.ExecutionGrantEpoch == "" || legacy.ExecutionGrantEpoch == "" {
		t.Fatalf("both completed launches must carry an acquired execution grant: new=%t legacy=%t", got.ExecutionGrantEpoch != "", legacy.ExecutionGrantEpoch != "")
	}
	storetest.RequireSameRunRecord(t, legacy, got)
}
