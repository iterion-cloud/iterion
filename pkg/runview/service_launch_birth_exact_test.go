//go:build iterion_exact

package runview

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

// The tests of this file hold the process-wide exact-births grant: none calls
// t.Parallel (storetest.GrantExactBirths).

// TestServiceLaunchIsBornExact is the iterion_exact half of the in-process
// launch's move to the launch preimage port (ADR-181 D3, Exact P6): on a
// store whose policy births exact, a launch births its run Exact ×
// Incarnation from the preimage of the engine spawnRun builds, carrying the
// launch facts no engine option states; its start finds the birth equal to
// its stamp and the run finishes. A birth through the creation spec
// (store.NewLegacyRunInvocation) states the legacy binding, which this store
// refuses. A parented launch reads its parent's provenance bare first
// (launchSourceFacts), which refuses an Exact parent until that reader moves
// to the read door (Exact P5e): its birth is witnessed through the engine's
// direct birth (pkg/runtime).
func TestServiceLaunchIsBornExact(t *testing.T) {
	storetest.RequireIncarnation(t)
	storetest.GrantExactBirths(t)
	dir := t.TempDir()
	bot := writeServiceBirthBot(t, dir)
	state := filepath.Join(dir, "state")
	svc := newBirthService(t, state, t.TempDir())
	t.Cleanup(func() { stopService(t, svc) })
	storetest.SetExactBirthsLedger(t, svc.store, store.ExactBirthsApplied)
	format, protocol := store.ExactBirths.Binding()
	res, err := svc.Launch(context.Background(), serviceBirthSpec(bot, "run", ""))
	if err != nil {
		t.Fatalf("Launch under an exact policy: %v", err)
	}
	awaitRunCompletion(t, res.Done, "the launched run did not finish")
	got := observeServiceRun(t, state, "run")
	if store.ValueFormat(got.FormatVersion) != format || got.DataProtocol != protocol || got.BirthBudget == nil || got.Status != store.RunStatusFinished || got.LLMRoutePolicy == nil || got.PoolAttachment == nil || got.BotID != "birth-bot" {
		t.Fatalf("the run reads format %d × protocol %d, birth budget %+v, status %s, route policy %+v, pool %+v, bot %q, want a finished Exact × Incarnation birth carrying its launch facts", got.FormatVersion, got.DataProtocol, got.BirthBudget, got.Status, got.LLMRoutePolicy, got.PoolAttachment, got.BotID)
	}
}
