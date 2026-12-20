package runview

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// A successful action retires its marker, not its execution. A remote
// server cannot use the gap between two actions as evidence of a crash.
func TestReconcileRunWithoutAuthorityAfterContinuation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const id = "still-live"
	r, err := fs.CreateRun(ctx, id, "wf", nil)
	if err != nil {
		t.Fatal(err)
	}
	a, ok, err := fs.AcquireRunExecutionIf(ctx, id, store.RunExecutionExpectation{Status: r.Status, Version: r.CASVersion, Epoch: r.ExecutionEpoch}, store.ExecutionStart)
	if err != nil || !ok {
		t.Fatalf("acquire: %t %v", ok, err)
	}
	if ok, err := fs.ArmModelEffectIf(ctx, id, a, "one"); err != nil || !ok {
		t.Fatalf("arm: %t %v", ok, err)
	}
	if err := fs.SaveCheckpoint(store.WithModelEffectContinuation(ctx, a, "one"), id, &store.Checkpoint{NodeID: "next"}); err != nil {
		t.Fatal(err)
	}
	svc := &Service{store: noLockAuthorityStore{fs}, manager: NewManager()}
	if _, changed, err := svc.reconcileRun(ctx, id); err != nil || changed {
		t.Fatalf("reconciled without a liveness check: %t %v", changed, err)
	}
	got, err := fs.LoadRun(ctx, id)
	if err != nil || !a.Matches(got) || got.Checkpoint.NodeID != "next" || len(got.PendingModelEffects) != 0 {
		t.Fatalf("lost the live execution after its checkpoint: %v", err)
	}
}

// A historical store that implements only RunStore can settle ordinary
// orphans by status, but never a pending effect.
type statusOnlyOrphanStore struct{ store.RunStore }

func TestRecordOrphanLegacySnapshot(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"unchanged", "new owner", "status only"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			fs, err := store.New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			const id = "legacy"
			r, err := fs.CreateRun(ctx, id, "wf", nil)
			if err != nil {
				t.Fatal(err)
			}
			r.ExecutionEpoch, r.CASVersion = "", 0
			data, err := json.Marshal(r)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(fs.Root(), "runs", id, "run.json"), data, 0600); err != nil {
				t.Fatal(err)
			}
			bound, old, err := store.ObserveRun(ctx, fs, id)
			if err != nil || old.ExecutionEpoch != "" || old.CASVersion != 0 || old.Status != store.RunStatusRunning {
				t.Fatalf("invalid legacy fixture: %v", err)
			}
			var runs store.RunStore = fs
			var owner store.RunExecutionAuthority
			switch mode {
			case "new owner":
				var ok bool
				owner, ok, err = fs.AcquireRunExecutionIf(ctx, id, store.RunExecutionExpectation{Status: old.Status}, store.ExecutionStart)
				if err != nil || !ok {
					t.Fatalf("acquire: %t %v", ok, err)
				}
				if ok, err := fs.ArmModelEffectIf(ctx, id, owner, "new"); err != nil || !ok {
					t.Fatalf("arm: %t %v", ok, err)
				}
			case "status only":
				runs = statusOnlyOrphanStore{fs}
			}
			changed, err := RecordOrphan(bound, runs, old, store.RunStatusFailedResumable, "lost", store.RunOutcomeMeta{Code: store.FailureProcessOrphaned})
			if err != nil || changed != (mode != "new owner") {
				t.Fatalf("settled legacy orphan: %t %v", changed, err)
			}
			fresh, err := fs.LoadRun(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if mode == "new owner" {
				if !owner.Matches(fresh) || !fresh.PendingModelEffects["new"] {
					t.Fatal("a stale legacy observation retired the new execution")
				}
				if changed, err := RecordOrphan(bound, statusOnlyOrphanStore{fs}, fresh, store.RunStatusFailedResumable, "lost", store.RunOutcomeMeta{}); changed || err == nil {
					t.Fatal("a store without a revision fence settled a pending effect")
				}
			} else if fresh.Status != store.RunStatusFailedResumable || fresh.FailureCode != store.FailureProcessOrphaned {
				t.Fatal("the legacy orphan was left running")
			}
		})
	}
}
