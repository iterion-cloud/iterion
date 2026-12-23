package server

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/identity"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// The two answers of the Exact P5e read door (#3952) that a legacy run also
// sees, witnessed in the default build: the outcome spine reads a run whose
// deletion began as absent, and the launch gate credits a replaced run read
// under another run's binding. Their Exact twins live in
// readers_door_server_exact_test.go (-tags iterion_exact).

// TestRunOutcomeSpineIsSilentOnALegacyDeletionBegun: a legacy run whose
// deletion began is absent to the spine, like a purged one: no load-failure
// warning, nothing stamped on its schedule.
func TestRunOutcomeSpineIsSilentOnALegacyDeletionBegun(t *testing.T) {
	f := newSpineFixture(t)
	var logged bytes.Buffer
	f.srv.logger = iterlog.New(iterlog.LevelWarn, &logged)
	rs := f.srv.runs.RunStore()
	fs, ok := rs.(*store.FilesystemRunStore)
	if !ok {
		t.Fatalf("fixture: the spine's run store is %T, want the filesystem store", rs)
	}
	ctx := context.Background()
	const scheduleID, tenantID, runID = "sched-deleted", "tenant-A", "run-deletion-begun"
	f.seedSchedule(t, scheduleID, tenantID)
	f.seedRun(t, runID, tenantID, scheduleID, store.RunStatusFailed, "boom", "", time.Now().Add(-time.Hour))
	marker := filepath.Join(fs.Root(), "runs", runID, store.FSRunDeletionMarker)
	if err := os.WriteFile(marker, []byte(time.Now().UTC().Format(time.RFC3339Nano)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.ObserveRun(ctx, rs, runID, store.LockFreeObservation()); !errors.Is(err, store.ErrRunDeleted) {
		t.Fatalf("fixture: the door's read of a legacy run whose deletion began = %v, want ErrRunDeleted", err)
	}

	f.srv.stampRunOutcome(ctx, runID, time.Time{})

	if strings.Contains(logged.String(), "load run "+runID) {
		t.Fatalf("the spine logged the read of a legacy run whose deletion began as a load failure:\n%s", logged.String())
	}
	got, err := f.sched.Get(ctx, scheduleID)
	if err != nil {
		t.Fatal(err)
	}
	if got.LastRunID != "" {
		t.Fatalf("the spine stamped run %q, whose deletion began, on its schedule; want nothing stamped", got.LastRunID)
	}
}

// TestLaunchGateCreditsALegacyReplacedRunUnderAnotherRunsBinding: a launch
// whose context carries legacy run A's data binding, replacing running legacy
// run B at the cap, has B's slot credited: the gate reads B without A's
// binding.
func TestLaunchGateCreditsALegacyReplacedRunUnderAnotherRunsBinding(t *testing.T) {
	ctx := store.WithIdentity(context.Background(), "t1", "u1")
	rs := newReplacementRunStore(t, "run-b-legacy", "t1", store.RunStatusRunning, 1)
	if _, err := rs.CreateRun(ctx, "run-a", "wf", nil); err != nil {
		t.Fatal(err)
	}
	boundA, _, err := store.ObserveRun(ctx, rs, "run-a")
	if err != nil {
		t.Fatal(err)
	}
	if _, bound := store.RunDataBindingFrom(boundA); !bound {
		t.Fatal("fixture: the door bound no binding of legacy run A")
	}
	s := &Server{cfg: Config{Store: rs}}
	if d := s.gateConcurrency(boundA, identity.Team{ID: "t1", MaxConcurrentRuns: 1}, gateFloor{}, launchSubject{ReplacingRunIDs: []string{"run-b-legacy"}}); d != nil {
		t.Fatalf("a launch under legacy run A's binding replacing running legacy run B at the cap was denied (%s), want its slot credited", d.detail)
	}
}
