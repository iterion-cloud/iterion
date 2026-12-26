package server

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/store"
	mongostore "github.com/iterion-cloud/iterion/pkg/store/mongo"
)

type staleEffectStore struct {
	*store.FilesystemRunStore
	before func()
}

func (s *staleEffectStore) UpdateRunOutcomeIf(ctx context.Context, id string, expected store.RunOutcomeExpectation, status store.RunStatus, reason string, meta store.RunOutcomeMeta, from []store.RunStatus) (bool, string, error) {
	if s.before != nil {
		s.before()
		s.before = nil
	}
	return s.FilesystemRunStore.UpdateRunOutcomeIf(ctx, id, expected, status, reason, meta, from)
}

func TestSweepOrphanRunsPendingModelEffect(t *testing.T) {
	for _, mode := range []string{"locked", "fresh", "orphan", "owner completed"} {
		t.Run(mode, func(t *testing.T) {
			ctx := store.WithIdentity(t.Context(), "tenant", "operator")
			fs, err := store.New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			const id = "orphan"
			if _, err := fs.CreateRun(ctx, id, "wf", nil); err != nil {
				t.Fatal(err)
			}
			_, run, err := store.ObserveRun(ctx, fs, id)
			if err != nil {
				t.Fatal(err)
			}
			a := store.RunExecutionAuthority{RunID: id, Epoch: run.ExecutionEpoch}
			if ok, err := fs.ArmModelEffectIf(ctx, id, a, "one"); err != nil || !ok {
				t.Fatalf("arm: %t %v", ok, err)
			}
			st := &staleEffectStore{FilesystemRunStore: fs}
			if mode == "owner completed" {
				st.before = func() {
					write := store.WithModelEffectContinuation(ctx, a, "one")
					if err := fs.SaveCheckpoint(write, id, &store.Checkpoint{NodeID: "next"}); err != nil {
						t.Fatal(err)
					}
				}
			}
			s := newOrgTestServer(t)
			s.cfg.Store = st
			lister := &fakeStaleLister{refs: map[string][]mongostore.StaleRunRef{
				"running": {{ID: id, TenantID: "tenant", Status: "running"}},
			}}
			leases := &fakeLeases{locked: map[string]bool{id: mode == "locked"}}
			now := time.Now().UTC()
			if mode != "fresh" {
				now = now.Add(sweepRunningAfter + time.Minute)
			}
			s.sweepOrphanRuns(t.Context(), lister, leases, now)
			_, got, err := store.ObserveRun(ctx, fs, id)
			if err != nil || st.before != nil {
				t.Fatalf("CAS not exercised or load failed: %v", err)
			}
			if mode == "orphan" {
				if got.Status != store.RunStatusFailedResumable || !got.PendingModelEffects["one"] || got.FailureCode != store.FailureAmbiguousEffect || got.ContinuationState != store.ContinuationFinal {
					t.Fatalf("orphan outcome = %s/%s/%s", got.Status, got.FailureCode, got.ContinuationState)
				}
			} else if !a.Matches(got) || got.PendingModelEffects["one"] != (mode != "owner completed") {
				t.Fatal("sweep clobbered an active execution")
			}
		})
	}
}

func TestPendingModelEffectDisarmsRetryAndRefusesDLQ(t *testing.T) {
	st := newFakeRetryStore()
	st.claimWins["run-amb"] = true
	st.loadRun["run-amb"] = &store.Run{ID: "run-amb", TenantID: "team-1", Status: store.RunStatusFailedResumable,
		FailureCode: store.FailureProcessOrphaned, PendingModelEffects: map[string]bool{"a": true}}
	resumer := &fakeResumer{}
	s := newRetrySweeperServer(t, st, resumer)
	s.sweepDueRetries(t.Context(), &fakeRetryLister{refs: []mongostore.RetryDueRef{dueRef("run-amb", time.Now().UTC().Add(-time.Minute))}}, resumer, time.Now().UTC())
	if len(resumer.calls) != 0 || !strings.Contains(st.abandoned["run-amb"], "AMBIGUOUS_EFFECT") {
		t.Fatal("armed retry escaped the pending effect")
	}

	w := newDLQAdminServer(t)
	w.seedRun(t, "run-amb", store.RunStatusRunning)
	_, r, err := store.ObserveRun(t.Context(), w.runs, "run-amb")
	if err != nil {
		t.Fatal(err)
	}
	a := store.RunExecutionAuthority{RunID: r.ID, Epoch: r.ExecutionEpoch}
	if ok, err := store.AsModelEffectStore(w.runs).ArmModelEffectIf(t.Context(), r.ID, a, "one"); err != nil || !ok {
		t.Fatalf("arm: %t %v", ok, err)
	}
	w.q.parkPublished(302, r.ID, "exhausted", time.Now().UTC())
	code, body := dlqDo(t, w.hs, "POST", "/api/admin/dlq/302/replay", w.admin)
	published, _, remaining := w.q.snapshot()
	if code != http.StatusConflict || !strings.Contains(string(body), "AMBIGUOUS_EFFECT") || len(published) != 0 || remaining != 1 {
		t.Fatalf("DLQ status %d, published %d, remaining %d", code, len(published), remaining)
	}
}
