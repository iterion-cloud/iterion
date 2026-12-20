package cloudpublisher

import (
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/store"
)

func TestSubmitResumeRefusesPendingModelEffect(t *testing.T) {
	g := newWarmPublisherRig(t, false)
	if err := g.st.UpdateRunStatus(g.ctx, g.runID, store.RunStatusRunning, ""); err != nil {
		t.Fatal(err)
	}
	r := g.load(t)
	a := store.RunExecutionAuthority{RunID: r.ID, Epoch: r.ExecutionEpoch}
	if ok, err := g.st.ArmModelEffectIf(g.ctx, r.ID, a, "one"); err != nil || !ok {
		t.Fatalf("arm: %t %v", ok, err)
	}
	if err := g.st.PauseRun(g.ctx, r.ID, &store.Checkpoint{NodeID: "gate", InteractionID: "i-2"}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	if ok, err := g.st.SetWarmHold(g.ctx, r.ID, store.WarmHold{Since: now, Until: now.Add(time.Hour), NodeID: "gate", InteractionID: "i-2", RunnerID: "runner-a", PauseSeq: 4}); err != nil || !ok {
		t.Fatalf("hold: %t %v", ok, err)
	}
	before := g.load(t)
	for _, spec := range []runview.ResumeSpec{{}, {Force: true}, {Automatic: true}} {
		if err := g.resume(t, spec); !runtime.IsAmbiguousEffect(err) {
			t.Fatalf("pending effect escaped a resume guard: %v", err)
		}
	}
	if len(g.fake.kinds()) != 0 || len(g.published) != 0 || g.load(t).CASVersion != before.CASVersion {
		t.Fatal("a refused resume touched the warm owner or claimed the run")
	}
}
