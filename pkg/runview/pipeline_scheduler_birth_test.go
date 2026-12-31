package runview

import (
	"context"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

var updatePipelineLegacyGolden = flag.String("update-pipeline-legacy-golden", "", "write the parked root's normalized files to this path instead of comparing them with pipelineLegacyQueuedGolden")

// queuedBirthService is a service on its own store whose pipeline queue
// holds one slot, taken by another root: the next root it launches is parked
// (enqueuePipeline). No scheduler runs: the test starts the parked root
// itself (startQueuedRun).
func queuedBirthService(t *testing.T) (*Service, string, string, string) {
	t.Helper()
	dir, workDir := t.TempDir(), t.TempDir()
	bot := writeServiceBirthBot(t, dir)
	state := filepath.Join(dir, "state")
	svc := newBirthService(t, state, workDir)
	t.Cleanup(func() { stopService(t, svc) })
	svc.pipelineQueue = newPipelineQueue(1)
	if admitted, _ := svc.pipelineQueue.admitOrEnqueue("holder", LaunchSpec{FilePath: bot}); !admitted {
		t.Fatal("the holder did not take the pipeline slot")
	}
	return svc, bot, state, workDir
}

// startParkedRoot frees the holder's slot, starts the parked root and waits
// until its engine returned and it reads a terminal status through observe. The
// status alone is not the end: the engine appends the run's last event after it.
func startParkedRoot(t *testing.T, svc *Service, id string, observe func() *store.Run) *store.Run {
	t.Helper()
	svc.pipelineQueue.slotFreed("holder")
	ready := svc.pipelineQueue.dequeueReady()
	if len(ready) != 1 || ready[0].runID != id {
		t.Fatalf("the queue releases %+v, want the parked root %s", ready, id)
	}
	svc.startQueuedRun(ready[0])
	deadline := time.Now().Add(30 * time.Second)
	for {
		active := svc.Active(id)
		run := observe()
		if !active && run.Status.IsTerminal() {
			return run
		}
		if time.Now().After(deadline) {
			t.Fatalf("the parked root %s reads %s after 30s (engine running: %t), want a terminal status and its engine returned", id, run.Status, active)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestPipelineQueuedRootKeepsTheLegacyRecord is the legacy-equivalence
// witness of the pipeline queue's move to the birth port (ADR-181 D3, Exact
// P7a): on a store whose policy births legacy, a root the concurrency cap
// parks is persisted queued with the record this path has always written,
// and its start leaves the record, events and files it always left:
// pipelineLegacyQueuedGolden, generated with
// -update-pipeline-legacy-golden on the tree before the move, byte for byte
// once a birth's minted values are masked (storetest.NormalizedRunFiles).
// The queued record is compared bar its record writes (cas_version): the
// port births it in one insert where the creation spec and its save took
// two.
func TestPipelineQueuedRootKeepsTheLegacyRecord(t *testing.T) {
	svc, bot, state, workDir := queuedBirthService(t)
	res, err := svc.Launch(context.Background(), serviceBirthSpec(bot, "queued", ""))
	if err != nil {
		t.Fatalf("Launch over the pipeline cap: %v", err)
	}
	if res.QueuePosition != 1 {
		t.Fatalf("the launch reads queue position %d, want 1", res.QueuePosition)
	}
	dir := filepath.Dir(state)
	queued := withoutRecordWrites(storetest.NormalizedRunFiles(t, state, "queued", dir, "<dir>", workDir, "<workdir>"))
	startParkedRoot(t, svc, "queued", func() *store.Run { return observeServiceRun(t, state, "queued") })
	got := "queued:\n" + queued + "started:\n" + withoutRecordWrites(storetest.NormalizedRunFiles(t, state, "queued", dir, "<dir>", workDir, "<workdir>"))
	if *updatePipelineLegacyGolden != "" {
		if err := os.WriteFile(*updatePipelineLegacyGolden, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	if got != pipelineLegacyQueuedGolden {
		t.Fatalf("the parked root's files differ from the legacy queue's (pipelineLegacyQueuedGolden):\n--- got\n%s\n--- want\n%s", got, pipelineLegacyQueuedGolden)
	}
}

// withoutRecordWrites drops the cas_version line of a normalized record.
func withoutRecordWrites(text string) string {
	lines := strings.Split(text, "\n")
	kept := lines[:0]
	for _, line := range lines {
		if !strings.Contains(line, `"cas_version":`) {
			kept = append(kept, line)
		}
	}
	return strings.Join(kept, "\n")
}
