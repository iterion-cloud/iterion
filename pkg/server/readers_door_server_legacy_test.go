package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/iterion-cloud/iterion/internal/gittest"
	"github.com/iterion-cloud/iterion/pkg/bundle"
	"github.com/iterion-cloud/iterion/pkg/dispatcher/native"
	"github.com/iterion-cloud/iterion/pkg/forge"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
	"github.com/iterion-cloud/iterion/pkg/lease"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/runwatch"
	"github.com/iterion-cloud/iterion/pkg/store"
	mongostore "github.com/iterion-cloud/iterion/pkg/store/mongo"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
	"github.com/iterion-cloud/iterion/pkg/webhooks"
)

// The answers of the Exact P5e read door (#3952) that a legacy run also sees,
// witnessed in the default build: a run whose deletion began (#4639: its
// marker beside its record, which a bare load still reads) is absent to every
// reader that treats a missing run specially, moved to the router's re-read
// under its claim, and never a store failure; a run read under another run's
// binding is read; a reader that writes nothing takes no write lock, and each
// read keeps its team's scope. The Exact twins live in readers_door_server_exact_test.go
// (-tags iterion_exact).

// beginDeletion leaves run id on rs as an interrupted DeleteRun leaves it: its
// deletion marker beside its record. It fails unless a bare load still reads
// the run and the door answers ErrRunDeleted.
func beginDeletion(t *testing.T, rs *store.FilesystemRunStore, id string) {
	t.Helper()
	if _, err := rs.LoadRun(context.Background(), id); err != nil {
		t.Fatalf("fixture: load run %s: %v", id, err)
	}
	markDeletion(t, rs, id)
	if _, err := rs.LoadRun(context.Background(), id); err != nil {
		t.Fatalf("fixture: a bare load of run %s, its deletion begun = %v, want the run", id, err)
	}
	if _, _, err := store.ObserveRun(context.Background(), rs, id, store.LockFreeObservation()); !errors.Is(err, store.ErrRunDeleted) {
		t.Fatalf("fixture: the door's read of run %s, its deletion begun = %v, want ErrRunDeleted", id, err)
	}
}

func markDeletion(t *testing.T, rs *store.FilesystemRunStore, id string) {
	t.Helper()
	marker := filepath.Join(rs.Root(), "runs", id, store.FSRunDeletionMarker)
	if err := os.WriteFile(marker, []byte(time.Now().UTC().Format(time.RFC3339Nano)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// legacyRun creates run id on rs, shaped by shape.
func legacyRun(t *testing.T, rs store.RunStore, id string, inputs map[string]any, shape func(*store.Run)) {
	t.Helper()
	ctx := context.Background()
	if _, err := rs.CreateRun(ctx, id, "wf", inputs); err != nil {
		t.Fatal(err)
	}
	r, err := rs.LoadRun(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	shape(r)
	if err := rs.SaveRun(ctx, r); err != nil {
		t.Fatal(err)
	}
}

func newLegacyFSStore(t *testing.T) *store.FilesystemRunStore {
	t.Helper()
	rs, err := store.New(t.TempDir(), store.WithLogger(iterlog.Nop()))
	if err != nil {
		t.Fatal(err)
	}
	return rs
}

// deletionAfterClaimStore begins the deletion of the run it claims a routing
// decision for, right after the claim: the run's deletion marker sits beside
// its record, as an interrupted DeleteRun leaves it.
type deletionAfterClaimStore struct {
	*store.FilesystemRunStore
	root string
}

func (d deletionAfterClaimStore) ClaimRouteDecision(ctx context.Context, rd store.RouteDecision, staleBefore time.Time) (bool, *store.RouteDecision, error) {
	claimed, existing, err := d.FilesystemRunStore.ClaimRouteDecision(ctx, rd, staleBefore)
	if err == nil && claimed {
		if werr := os.WriteFile(filepath.Join(d.root, "runs", rd.RunID, store.FSRunDeletionMarker), []byte(time.Now().UTC().Format(time.RFC3339Nano)+"\n"), 0o644); werr != nil {
			return false, nil, werr
		}
	}
	return claimed, existing, err
}

// mergeAttemptStore counts the run observations of the merge service's store:
// the merge (runview.PerformMergeCtx) observes its run before anything else,
// so zero is a merge never attempted.
type mergeAttemptStore struct {
	*store.FilesystemRunStore
	observed atomic.Int32
}

func (m *mergeAttemptStore) ObserveRunDataHeader(ctx context.Context, id string) (store.RunDataHeader, error) {
	m.observed.Add(1)
	return m.FilesystemRunStore.ObserveRunDataHeader(ctx, id)
}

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

// TestOutcomeRouterIsSilentOnALegacyDeletionBegun: the router's first read of
// a legacy run whose deletion began finds no run to land: nothing is merged,
// and no store failure is logged. A run the store does not hold still is.
func TestOutcomeRouterIsSilentOnALegacyDeletionBegun(t *testing.T) {
	h := newRouterHarness(t)
	var logged bytes.Buffer
	h.s.logger = iterlog.New(iterlog.LevelWarn, &logged)
	legacyRun(t, h.st, "run-deleting", nil, func(r *store.Run) { r.Status, r.AutoMerge = store.RunStatusFinished, true })
	beginDeletion(t, h.st, "run-deleting")

	h.s.routeOutcomeOffer(context.Background(), "run-deleting")
	if strings.Contains(logged.String(), "run-deleting") {
		t.Fatalf("the router logged a run whose deletion began as a load failure:\n%s", logged.String())
	}
	h.s.routeOutcomeOffer(context.Background(), "run-never-was")
	if !strings.Contains(logged.String(), "load run run-never-was") {
		t.Fatalf("the router stayed silent on a run its store does not hold:\n%s", logged.String())
	}
}

// TestOutcomeRouterReadsALegacyDeletionBegunUnderTheClaimAsMoved: a legacy run
// whose deletion began between the decision and the action moved, and nothing
// is merged.
func TestOutcomeRouterReadsALegacyDeletionBegunUnderTheClaimAsMoved(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skipf("git unavailable: %v", err)
	}
	h := newRouterHarness(t)
	const id = "run-deleted-under-claim"
	repo := intentBankedRun(t, h, id, nil).RepoRoot
	main := strings.TrimSpace(gittest.Run(t, repo, "rev-parse", "main"))
	h.s.cfg.Store = deletionAfterClaimStore{FilesystemRunStore: h.st, root: h.dir}
	merges := &mergeAttemptStore{FilesystemRunStore: h.st}
	h.s.runs = newTestRunviewService(t, "", runview.WithLogger(iterlog.Nop()), runview.WithStore(merges))

	h.s.routeOutcomeOffer(context.Background(), id)

	if _, err := os.Stat(filepath.Join(h.dir, "runs", id, store.FSRunDeletionMarker)); err != nil {
		t.Fatalf("fixture: the deletion never began after the claim: %v", err)
	}
	if n := merges.observed.Load(); n != 0 {
		t.Fatalf("the router attempted the merge (%d observation(s) of the run) of a legacy run whose deletion began after its decision; want it read as moved", n)
	}
	if head := strings.TrimSpace(gittest.Run(t, repo, "rev-parse", "main")); head != main {
		t.Fatalf("a legacy run whose deletion began under the claim was merged: main %s -> %s", main, head)
	}
}

// TestGateOffersReadALegacyDeletionBegunAsAbsent: a gating run whose deletion
// began owes nothing to either lane of the gate: the pass accounts no failure,
// nothing is posted and nothing is launched.
func TestGateOffersReadALegacyDeletionBegunAsAbsent(t *testing.T) {
	t.Run("reconcile", func(t *testing.T) {
		gc := &listingGateClient{fakeGateClient: fakeGateClient{headSHA: "deadbeef"}}
		s, runID := gateReconcileFixture(t, gatingInputs(), gc)
		rs := s.cfg.Store.(*store.FilesystemRunStore)
		if err := rs.UpdateRunStatus(context.Background(), runID, store.RunStatusCancelled, ""); err != nil {
			t.Fatal(err)
		}
		beginDeletion(t, rs, runID)
		var pass lease.Pass
		if err := s.reconcileGateForRunID(withGatePass(context.Background(), &pass), runID, gateTriggerSweep); err != nil {
			t.Fatal(err)
		}
		if got := pass.Verdict(); got != lease.VerdictIdle || gc.setCalls != 0 {
			t.Fatalf("a gating run whose deletion began: verdict %s, %d status(es) posted; want an idle pass, none posted", got, gc.setCalls)
		}
	})
	t.Run("autofix", func(t *testing.T) {
		s, runID := gateAutofixReachFixture(t, stubGateClient{head: autofixReachHead, state: forge.CommitStateFailure, ctxName: autofixReachGate}, true)
		launched := 0
		s.webhookLaunchBot = func(context.Context, string, map[string]string, string, string, string, map[string]string, map[string]string) (string, error) {
			launched++
			return "run-fixer", nil
		}
		beginDeletion(t, s.cfg.Store.(*store.FilesystemRunStore), runID)
		var pass lease.Pass
		s.autofixOffer(withGatePass(context.Background(), &pass), runID)
		if got := pass.Verdict(); got != lease.VerdictIdle || launched != 0 {
			t.Fatalf("a red review whose deletion began: verdict %s, %d fixer(s) launched; want an idle pass, none launched", got, launched)
		}
	})
}

// TestGateRelaunchReadsALegacyDeletionBegunAsAbsent: the relaunch escalation
// cites no error of a run whose deletion began, and names it missing or
// deleted, not unreadable, when asked whether it still runs.
func TestGateRelaunchReadsALegacyDeletionBegunAsAbsent(t *testing.T) {
	rs := newLegacyFSStore(t)
	s := &Server{cfg: Config{Store: rs}}
	legacyRun(t, rs, "run-dead", nil, func(r *store.Run) {
		r.Status, r.Error, r.TenantID = store.RunStatusFailed, "budget exceeded", "team1"
	})
	beginDeletion(t, rs, "run-dead")

	if msg, ok := s.gateRunError(context.Background(), "team1", "run-dead"); ok || msg != "" {
		t.Fatalf("gateRunError of a run whose deletion began = %q, %v; want nothing cited", msg, ok)
	}
	if running, how := s.relaunchStillRunning(context.Background(), "run-dead"); running || how != "run missing or deleted" {
		t.Fatalf("relaunchStillRunning of a run whose deletion began = %v (%s), want false (run missing or deleted)", running, how)
	}
}

// TestGrantExpiryIsSilentOnALegacyDeletionBegun: the grant of a run whose
// deletion began is left as a missing run's is, and the handler reports no
// error for the bus to retry.
func TestGrantExpiryIsSilentOnALegacyDeletionBegun(t *testing.T) {
	rs := newLegacyFSStore(t)
	s, _ := newForgePublishTestServer(t)
	s.cfg.Store = rs
	const token, runID = "tok-life", "run-life"
	registerPublishToken(t, s, token, ForgePublishGrant{
		TeamID: "team1", ConnectionID: "conn1", Repo: "o/r", GateContext: "iterion/review", RunIDs: []string{runID},
	})
	legacyRun(t, rs, runID, map[string]any{forgePublishVarToken: token, "pr_url": "https://github.com/o/r/pull/42"}, func(r *store.Run) { r.Status = store.RunStatusFinished })
	beginDeletion(t, rs, runID)

	if err := s.expireForgePublishGrantForRun(context.Background(), runID); err != nil {
		t.Fatalf("the expiry of a run whose deletion began = %v, want no error", err)
	}
	if g, ok := s.forgePublishTokens.lookup(token); !ok || time.Until(g.ExpiresAt) <= forgePublishPostRunGrace+time.Minute {
		t.Fatalf("the grant of a run whose deletion began was cut back (present %v, expires %s), want it left as a missing run's", ok, g.ExpiresAt)
	}
}

// TestRunIsStoppableLeavesALegacyDeletionBegun: the closed-PR stop has nothing
// to stop on a run whose deletion began. A run it cannot find still fails open.
func TestRunIsStoppableLeavesALegacyDeletionBegun(t *testing.T) {
	rs := newLegacyFSStore(t)
	s := &Server{cfg: Config{Store: rs}}
	legacyRun(t, rs, "run-dead", nil, func(r *store.Run) { r.Status = store.RunStatusFinished })
	beginDeletion(t, rs, "run-dead")

	if s.runIsStoppable(context.Background(), "run-dead") {
		t.Fatal("runIsStoppable of a run whose deletion began = true, want false: there is nothing left to stop")
	}
	if !s.runIsStoppable(context.Background(), "run-never-was") {
		t.Fatal("runIsStoppable of a run the store does not hold = false, want true")
	}
}

// deletionAfterListStore begins the deletion of run id right after the store
// listed it: what a reader that walks a listing meets when a DeleteRun starts
// between the two.
type deletionAfterListStore struct {
	*store.FilesystemRunStore
	t  *testing.T
	id string
}

func (d deletionAfterListStore) ListRunsForPR(ctx context.Context, prURL string) ([]string, error) {
	ids, err := d.FilesystemRunStore.ListRunsForPR(ctx, prURL)
	beginDeletion(d.t, d.FilesystemRunStore, d.id)
	return ids, err
}

func (d deletionAfterListStore) ListDeliverableWatchers(ctx context.Context) ([]string, error) {
	ids, err := d.FilesystemRunStore.ListDeliverableWatchers(ctx)
	beginDeletion(d.t, d.FilesystemRunStore, d.id)
	return ids, err
}

// deletionAfterSourceListStore begins the deletion of run id once the runs of
// an issue are listed, that run among them.
type deletionAfterSourceListStore struct {
	*store.FilesystemRunStore
	t  *testing.T
	id string
}

func (d deletionAfterSourceListStore) ListRunsBySourceIssue(ctx context.Context, issueID string) ([]string, error) {
	ids, err := d.FilesystemRunStore.ListRunsBySourceIssue(ctx, issueID)
	if !slices.Contains(ids, d.id) {
		d.t.Fatalf("fixture: the runs of %s = %v, want %s among them", issueID, ids, d.id)
	}
	beginDeletion(d.t, d.FilesystemRunStore, d.id)
	return ids, err
}

// TestHandoffSkipsALegacyDeletionBegun: the hand-off walk passes a review whose
// deletion began and hands over the older one behind it.
func TestHandoffSkipsALegacyDeletionBegun(t *testing.T) {
	ctx := context.Background()
	s := newBotMetadataTeamServer(t)
	rs := newLegacyFSStore(t)
	const prURL = "https://forge.example/acme/widgets/-/merge_requests/101"
	now := time.Now().UTC()
	for i, id := range []string{"run-older", "run-newest"} {
		legacyRun(t, rs, id, map[string]any{"pr_url": prURL}, func(r *store.Run) {
			r.Status, r.BotID, r.TenantID = store.RunStatusFinished, "reviewer-bot", "t1"
			r.BotSourceTenant, r.BotSourceTier, r.Trust = "t1", store.BotSourceTierTeam, store.RunTrustDefault
			r.CreatedAt = now.Add(time.Duration(i-2) * time.Hour)
		})
		if err := rs.WriteArtifact(ctx, &store.Artifact{RunID: id, NodeID: "publish_fork", Data: map[string]any{
			"total_findings": 1,
			"findings":       []any{map[string]any{"severity": "high", "category": "correctness", "title": "finding of " + id, "file": "a.go"}},
		}}); err != nil {
			t.Fatal(err)
		}
	}
	wrapped := deletionAfterListStore{FilesystemRunStore: rs, t: t, id: "run-newest"}
	s.cfg.Store = wrapped
	s.runs = newTestRunviewService(t, "", runview.WithStore(wrapped))

	got := s.realWebhookHandoff(ctx, webhooks.Config{ID: "wh-1", TenantID: "t1"}, bundle.HandoffKindReview, handoffQuery{PRURL: prURL})
	if !strings.Contains(got, "finding of run-older") || strings.Contains(got, "run-newest") {
		t.Fatalf("the hand-off past a review whose deletion began = %q, want the older review", got)
	}
}

// TestAssistantContextReadsALegacyDeletionBegunAsNotFound: a reference to a
// run whose deletion began resolves as a deleted run's does.
func TestAssistantContextReadsALegacyDeletionBegunAsNotFound(t *testing.T) {
	rs := newLegacyFSStore(t)
	legacyRun(t, rs, "run-ref", nil, func(r *store.Run) { r.Status = store.RunStatusFailed })
	beginDeletion(t, rs, "run-ref")

	out, err := resolveAssistantRun(context.Background(), assistantResolvedReference{}, "run-ref", "", rs)
	if err != nil || out.Resolved || out.Reason != "not_found" {
		t.Fatalf("a reference to a run whose deletion began = %+v, %v; want not_found", out, err)
	}
}

// TestMissionRewindNamesALegacyDeletionBegun: a mission's rewind of a run whose
// deletion began is refused with the typed deletion, no program resolved.
func TestMissionRewindNamesALegacyDeletionBegun(t *testing.T) {
	rs := newLegacyFSStore(t)
	legacyRun(t, rs, "run-target", nil, func(r *store.Run) { r.Status = store.RunStatusFailedResumable })
	beginDeletion(t, rs, "run-target")
	c := &assistantMissionCoordinator{server: &Server{}, runs: newTestRunviewService(t, "", runview.WithStore(rs))}

	path, _, _, release, err := c.rewindCurrentSourceAt(context.Background(), "run-target", 0, "")
	defer release()
	if !errors.Is(err, store.ErrRunDeleted) || path != "" {
		t.Fatalf("the source of a rewind of a run whose deletion began = %q, %v; want ErrRunDeleted", path, err)
	}
}

// createdWatches counts the watches armed on a watch store, those stopped since
// included.
type createdWatches struct {
	runwatch.Store
	n atomic.Int32
}

func (c *createdWatches) CreateWatch(ctx context.Context, w runwatch.Watch) error {
	c.n.Add(1)
	return c.Store.CreateWatch(ctx, w)
}

// TestReconcileArmedWatchesSkipsALegacyDeletionBegun: the sweep arms no watch
// on a target whose deletion began after the store listed it.
func TestReconcileArmedWatchesSkipsALegacyDeletionBegun(t *testing.T) {
	ctx := context.Background()
	f := newArmFixture(t, true)
	const issueID = "native:card"
	assistant := f.assistant(t, "run-assistant", issueID)
	target := f.target(t, "run-target", issueID, assistant.CreatedAt.Add(time.Minute))
	f.coord.runs = newTestRunviewService(t, "", runview.WithStore(deletionAfterSourceListStore{FilesystemRunStore: f.rs.(*store.FilesystemRunStore), t: t, id: target.ID}))
	f.srv.runs = f.coord.runs
	armed := &createdWatches{Store: f.ws}
	f.coord.store = armed

	f.coord.reconcileArmedWatches(ctx)

	if n := armed.n.Load(); n != 0 {
		t.Fatalf("the sweep armed %d watch(es) on a run whose deletion began, want none", n)
	}
}

// TestPipelineReadsALegacyDeletionBegunAsAbsent: a ready ticket whose last run
// is being deleted is launchable, as when the deletion is done, and a ticket in
// progress is not filed on that run.
func TestPipelineReadsALegacyDeletionBegunAsAbsent(t *testing.T) {
	ctx := context.Background()
	rs := newLegacyFSStore(t)
	legacyRun(t, rs, "run-done", nil, func(r *store.Run) { r.Status = store.RunStatusFinished })
	beginDeletion(t, rs, "run-done")

	if !pipelineTicketLaunchable(ctx, rs, &native.Issue{ID: "card", State: native.StateReady, Bot: "feature-dev", LastRunID: "run-done"}) {
		t.Fatal("a ticket whose last run is being deleted is refused, want it launchable as when the deletion is done")
	}
	board, err := native.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = board.Close() })
	iss, err := board.Create(native.Issue{Title: "card", State: native.StateInProgress, Bot: "feature-dev"})
	if err != nil {
		t.Fatal(err)
	}
	if err := board.SetLastRun(iss.ID, "run-done", ""); err != nil {
		t.Fatal(err)
	}
	issues, err := board.List(native.ListFilter{})
	if err != nil {
		t.Fatal(err)
	}
	newSweepTestServer().reconcileFinishedTickets(ctx, board, rs, issues)
	if got, err := board.Get(iss.ID); err != nil || got.State != native.StateInProgress {
		t.Fatalf("a ticket whose run is being deleted = %+v, %v; want it left in progress like a deleted run's", got, err)
	}
}

// TestDLQReplayOfALegacyDeletionBegunIsRefusedAsDeleted: the replay of a run
// whose deletion began is the deleted run's 409, never the 502 an operator
// retries.
func TestDLQReplayOfALegacyDeletionBegunIsRefusedAsDeleted(t *testing.T) {
	w := newDLQAdminServer(t)
	w.park(t, 7, "run-deleting", "max deliver exhausted")
	beginDeletion(t, w.runs.(*store.FilesystemRunStore), "run-deleting")

	code, body := dlqDo(t, w.hs, "POST", "/api/admin/dlq/7/replay", w.admin)
	if code != http.StatusConflict || !strings.Contains(string(body), "missing or deleted") {
		t.Fatalf("the replay of a run whose deletion began = %d %s, want 409 missing or deleted", code, body)
	}
	if republished, _, remaining := w.q.snapshot(); len(republished) != 0 || remaining != 1 {
		t.Fatalf("a refused replay must leave the message parked: republished=%v remaining=%d", republished, remaining)
	}
}

// deletionAfterFirstLoadStore begins the deletion of the run it loaded, right
// after the first load.
type deletionAfterFirstLoadStore struct {
	*store.FilesystemRunStore
	t     *testing.T
	loads atomic.Int32
}

func (d *deletionAfterFirstLoadStore) LoadRun(ctx context.Context, id string) (*store.Run, error) {
	r, err := d.FilesystemRunStore.LoadRun(ctx, id)
	if err == nil && d.loads.Add(1) == 1 {
		markDeletion(d.t, d.FilesystemRunStore, id)
	}
	return r, err
}

// TestDLQReplayRecheckRefusesALegacyDeletionBegun: a run whose deletion began
// after the replay's first read admitted it is refused by the dispatch's
// recheck, and nothing is republished.
func TestDLQReplayRecheckRefusesALegacyDeletionBegun(t *testing.T) {
	a, _, id, _ := platformReplicas(t)
	rs := &deletionAfterFirstLoadStore{FilesystemRunStore: newLegacyFSStore(t), t: t}
	q := &parkedQueue{fakeDLQQueue: newFakeDLQQueue()}
	a.cfg.Store, a.queue = rs, q
	world := dlqWorld{q: q.fakeDLQQueue, runs: rs.FilesystemRunStore}
	world.park(t, 7, "run-parked", "failure")

	r := httptest.NewRequestWithContext(dispatchContext(t, id), http.MethodPost, "/api/admin/dlq/7", nil)
	r.SetPathValue("seq", "7")
	rec := httptest.NewRecorder()
	a.handleDLQReplay(rec, r)

	if rs.loads.Load() == 0 {
		t.Fatal("fixture: the replay's first read loaded no run")
	}
	if rec.Code != http.StatusConflict || len(q.republished) != 0 {
		t.Fatalf("the replay of a run whose deletion began after its first read = %d %s, republished %v; want 409, nothing republished", rec.Code, rec.Body, q.republished)
	}
}

// transactionViewStore answers a read made in a credential transaction with the
// run cancelled, as the transaction's snapshot holds it, and every other read
// with the run as it was.
type transactionViewStore struct {
	*store.FilesystemRunStore
	inTransaction atomic.Int32
}

func (s *transactionViewStore) LoadRun(ctx context.Context, id string) (*store.Run, error) {
	r, err := s.FilesystemRunStore.LoadRun(ctx, id)
	if err == nil && credentialtx.InTransaction(ctx) {
		s.inTransaction.Add(1)
		r.Status = store.RunStatusCancelled
	}
	return r, err
}

// TestDLQReplayRechecksTheRunInTheTransactionsView: the recheck of a replay's
// dispatch reads the run through the door under the transaction: a run
// cancelled in that view is not republished, though the first read admitted it.
func TestDLQReplayRechecksTheRunInTheTransactionsView(t *testing.T) {
	a, _, id, _ := platformReplicas(t)
	rs := &transactionViewStore{FilesystemRunStore: newLegacyFSStore(t)}
	q := &parkedQueue{fakeDLQQueue: newFakeDLQQueue()}
	a.cfg.Store, a.queue = rs, q
	world := dlqWorld{q: q.fakeDLQQueue, runs: rs.FilesystemRunStore}
	world.park(t, 7, "run-parked", "failure")

	r := httptest.NewRequestWithContext(dispatchContext(t, id), http.MethodPost, "/api/admin/dlq/7", nil)
	r.SetPathValue("seq", "7")
	rec := httptest.NewRecorder()
	a.handleDLQReplay(rec, r)

	if rs.inTransaction.Load() == 0 {
		t.Fatalf("the replay's recheck read no run in its transaction (answer %d %s)", rec.Code, rec.Body)
	}
	if rec.Code != http.StatusConflict || len(q.republished) != 0 {
		t.Fatalf("the replay of a run cancelled in the transaction's view = %d %s, republished %v; want 409, nothing republished", rec.Code, rec.Body, q.republished)
	}
}

// TestReadDoorSeesTheTransactionsViewNativeMongo: the read the replay's
// recheck makes, under the context of a Mongo transaction that cancelled the
// run, sees it cancelled while a read outside still sees it queued: the door's
// header observation and its load both join the transaction. Gated on
// ITERION_TEST_MONGO_URI.
func TestReadDoorSeesTheTransactionsViewNativeMongo(t *testing.T) {
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("ITERION_TEST_MONGO_URI not set; the read door inside a Mongo transaction is unverified")
	}
	ctx := store.WithIdentity(t.Context(), "dev", "dev")
	ms, err := mongostore.New(ctx, mongostore.Config{URI: uri, Database: fmt.Sprintf("door_tx_%d", time.Now().UnixNano()), Blob: wsOriginExactBlob{}, RunFilesScratchDir: filepath.Join(t.TempDir(), "scratch")})
	mustWS(t, err)
	t.Cleanup(func() {
		c, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_ = ms.DB().Drop(c)
		_ = ms.Close(c)
	})
	const id = "run-parked"
	_, err = ms.CreateRun(ctx, id, "wf", nil)
	mustWS(t, err)
	mustWS(t, ms.UpdateRunStatus(ctx, id, store.RunStatusQueued, ""))
	read := func(from context.Context) store.RunStatus {
		t.Helper()
		_, r, err := store.ObserveRunFrom(store.WithoutTenantFilter(from), ms, id, store.LockFreeObservation())
		if err != nil {
			t.Fatal(err)
		}
		return r.Status
	}
	session, err := ms.DB().Client().StartSession()
	mustWS(t, err)
	defer session.EndSession(context.WithoutCancel(ctx))
	_, err = session.WithTransaction(ctx, func(tx context.Context) (any, error) {
		res, err := ms.DB().Collection("runs").UpdateOne(tx, bson.M{"_id": id}, bson.M{"$set": bson.M{"status": store.RunStatusCancelled}})
		if err != nil {
			return nil, err
		}
		if res.MatchedCount != 1 {
			return nil, fmt.Errorf("fixture: the transaction matched %d run(s), want 1", res.MatchedCount)
		}
		if in, out := read(tx), read(ctx); in != store.RunStatusCancelled || out != store.RunStatusQueued {
			t.Fatalf("the door read %s in the transaction and %s outside it, want cancelled and queued", in, out)
		}
		return nil, nil
	})
	mustWS(t, err)
}

// retryFSStore is fakeRetryStore over the records of a filesystem store:
// afterLoad runs once, after load number at of the record.
type retryFSStore struct {
	*fakeRetryStore
	fs        *store.FilesystemRunStore
	at        int32
	afterLoad func()
	loads     atomic.Int32
}

func (r *retryFSStore) ObserveRunDataHeader(ctx context.Context, id string) (store.RunDataHeader, error) {
	return r.fs.ObserveRunDataHeader(ctx, id)
}

func (r *retryFSStore) LoadRun(ctx context.Context, id string) (*store.Run, error) {
	run, err := r.fs.LoadRun(ctx, id)
	if err == nil && r.loads.Add(1) == r.at {
		r.afterLoad()
	}
	return run, err
}

// TestDueRetryOfALegacyDeletionBegunEndsWithTheRun: a claimed retry whose run
// is being deleted, before the pass's first read or between its two, resumes
// nothing, re-arms nothing, abandons nothing and leaves no launch metered.
func TestDueRetryOfALegacyDeletionBegunEndsWithTheRun(t *testing.T) {
	for _, row := range []struct {
		name string
		at   int32
	}{{"before the first read", 0}, {"between the two reads", 1}} {
		t.Run(row.name, func(t *testing.T) {
			fs := newLegacyFSStore(t)
			legacyRun(t, fs, "run-a", nil, func(r *store.Run) { r.Status, r.TenantID = store.RunStatusFailedResumable, "team-1" })
			st := &retryFSStore{fakeRetryStore: newFakeRetryStore(), fs: fs, at: row.at, afterLoad: func() { beginDeletion(t, fs, "run-a") }}
			st.claimWins["run-a"] = true
			if row.at == 0 {
				beginDeletion(t, fs, "run-a")
			}
			s, counter := newMeteredRetrySweeperServer(t, st)
			resumer := &fakeResumer{}

			now := time.Now().UTC()
			s.sweepDueRetries(context.Background(), &fakeRetryLister{refs: []mongostore.RetryDueRef{dueRef("run-a", now.Add(-time.Minute))}}, resumer, now)

			if len(st.claimed) != 1 || st.loads.Load() != row.at {
				t.Fatalf("fixture: claimed %v, record loaded %d time(s); want one claim and %d load(s)", st.claimed, st.loads.Load(), row.at)
			}
			if len(resumer.calls) != 0 || len(st.rearmed) != 0 || len(st.abandoned) != 0 {
				t.Fatalf("the retry of a run being deleted: resumed %d time(s), re-armed %v, abandoned %v; want nothing", len(resumer.calls), st.rearmed, st.abandoned)
			}
			if n := meteredRetryRuns(t, counter); n != 0 {
				t.Fatalf("the retry of a run being deleted left %d launch(es) metered, want 0", n)
			}
		})
	}
}

// TestStandDownReadsALegacyDeletionBegunAsNoProbe: a run whose deletion began
// is nobody's probe: the stand-down defers nothing to a later pass, restores
// nothing and reports no unreadable document.
func TestStandDownReadsALegacyDeletionBegunAsNoProbe(t *testing.T) {
	fs := newLegacyFSStore(t)
	now := time.Now().UTC()
	legacyRun(t, fs, "run-probed", nil, func(r *store.Run) {
		r.Status = store.RunStatusFailedResumable
		r.RetryState = probedRun("run-probed", now, now.Add(4*24*time.Hour)).RetryState
	})
	beginDeletion(t, fs, "run-probed")
	st := &retryFSStore{fakeRetryStore: newFakeRetryStore(), fs: fs}
	s := newRetrySweeperServer(t, st, nil)
	var logged bytes.Buffer
	s.logger = iterlog.New(iterlog.LevelWarn, &logged)

	if s.standDownProbedRetry(context.Background(), st, "team-1", "run-probed", "admission deferred") {
		t.Fatalf("the stand-down deferred a run whose deletion began to a later pass:\n%s", logged.String())
	}
	if len(st.probeRearmed) != 0 || logged.Len() != 0 {
		t.Fatalf("the stand-down of a run whose deletion began restored %v and logged %q, want neither", st.probeRearmed, logged.String())
	}
}

// TestDueRetryReadsItsRunUnderAnotherRunsBinding: a pass whose context carries
// another run's binding reads the run it claimed, at both of its reads: a run
// parked on the DLQ is disarmed on the first, one cancelled since is abandoned
// on the second. Read under the other run's binding, each is refused, and the
// pass resumes or re-arms it.
func TestDueRetryReadsItsRunUnderAnotherRunsBinding(t *testing.T) {
	for _, row := range []struct {
		name        string
		code        store.FailureCode
		cancelAfter int32
		wantReason  string
	}{
		{"the first read", store.FailureDLQParked, 0, "DLQ_PARKED"},
		{"the read before the resume", "", 1, "run is cancelled"},
	} {
		t.Run(row.name, func(t *testing.T) {
			ctx := context.Background()
			fs := newLegacyFSStore(t)
			legacyRun(t, fs, "run-other", nil, func(r *store.Run) {})
			legacyRun(t, fs, "run-a", nil, func(r *store.Run) {
				r.Status, r.TenantID, r.FailureCode = store.RunStatusFailedResumable, "team-1", row.code
			})
			bound, _, err := store.ObserveRun(ctx, fs, "run-other")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := fs.LoadRun(bound, "run-a"); err == nil {
				t.Fatal("fixture: a bare load of run-a under run-other's binding answers, want it refused")
			}
			st := &retryFSStore{fakeRetryStore: newFakeRetryStore(), fs: fs, at: row.cancelAfter, afterLoad: func() {
				if err := fs.UpdateRunStatus(ctx, "run-a", store.RunStatusCancelled, "closed"); err != nil {
					t.Error(err)
				}
			}}
			st.claimWins["run-a"] = true
			resumer := &fakeResumer{}
			s, _ := newMeteredRetrySweeperServer(t, st)

			s.resumeDueRetry(bound, st, resumer, dueRef("run-a", time.Now().UTC().Add(-time.Minute)))

			if len(resumer.calls) != 0 || len(st.rearmed) != 0 || !strings.Contains(st.abandoned["run-a"], row.wantReason) {
				t.Fatalf("the due retry of run-a under another run's binding: resumed %d time(s), re-armed %v, abandoned %v; want it abandoned on %q", len(resumer.calls), st.rearmed, st.abandoned, row.wantReason)
			}
		})
	}
}

// mintBoardMCPToken mints a node's host-MCP token for runID through the option
// s hands the run service (boardMCPServiceOption): the minter is the service's
// own, called by the engine alone.
func mintBoardMCPToken(t *testing.T, s *Server, rs store.RunStore, runID string) string {
	t.Helper()
	opt, ok := s.boardMCPServiceOption(s.logger, rs)
	if !ok {
		t.Fatal("fixture: no board MCP option")
	}
	svc := &runview.Service{}
	opt(svc)
	field := reflect.ValueOf(svc).Elem().FieldByName("boardRegister")
	mint := reflect.NewAt(field.Type(), unsafe.Pointer(field.UnsafeAddr())).Elem().Interface().(func([]string, string, string) string)
	return mint([]string{"board.read"}, "", runID)
}

// TestBoardMCPGrantOfALegacyDeletionBegun: a node of a run whose deletion began
// is granted nothing in cloud mode, and a grant stating no trust in local mode,
// as for a run the store does not hold.
func TestBoardMCPGrantOfALegacyDeletionBegun(t *testing.T) {
	rs := newLegacyFSStore(t)
	legacyRun(t, rs, "run-deleting", nil, func(r *store.Run) {
		r.TenantID, r.Trust, r.Status = "t1", store.RunTrustDefault, store.RunStatusFinished
	})
	beginDeletion(t, rs, "run-deleting")

	cloud := &Server{cfg: Config{Mode: "cloud"}, boardMCPTokens: NewBoardMCPTokenRegistry(), logger: iterlog.Nop()}
	if tok := mintBoardMCPToken(t, cloud, rs, "run-deleting"); tok != "" {
		t.Fatal("a cloud node of a run whose deletion began was granted a token, want none")
	}
	local := &Server{boardMCPTokens: NewBoardMCPTokenRegistry(), logger: iterlog.Nop()}
	g, ok := local.boardMCPTokens.Lookup(mintBoardMCPToken(t, local, rs, "run-deleting"))
	if !ok || g.TrustStated || g.TenantID != "" {
		t.Fatalf("a local node of a run whose deletion began was granted %+v (%v), want a grant stating no trust", g, ok)
	}
}

// TestWatchFanOutSkipsALegacyDeletionBegun: a watcher whose deletion began
// after the store listed it is passed over: no message, no warning.
func TestWatchFanOutSkipsALegacyDeletionBegun(t *testing.T) {
	ctx := context.Background()
	rs := newLegacyFSStore(t)
	const issue = "native:card-1"
	if _, err := rs.CreateRun(ctx, "run-watching", "wf", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := rs.AddWatchedIssues(ctx, "run-watching", []string{issue}); err != nil {
		t.Fatal(err)
	}
	ns, err := native.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ns.Close() })
	var logged bytes.Buffer
	wc := &watchCoordinator{
		runs:   newTestRunviewService(t, "", runview.WithStore(deletionAfterListStore{FilesystemRunStore: rs, t: t, id: "run-watching"})),
		native: ns, logger: iterlog.New(iterlog.LevelWarn, &logged),
	}
	wc.fanOut(native.Event{Type: native.EvtIssueState, IssueID: issue, Payload: map[string]any{"from": "todo", "to": "doing"}})
	if logged.Len() != 0 {
		t.Fatalf("the fan-out warned about a watcher whose deletion began:\n%s", logged.String())
	}
}

// successorAfterFirstLoadStore bears a successor under the ID of the run it
// loaded, before the header observation that follows the first load.
type successorAfterFirstLoadStore struct {
	*store.FilesystemRunStore
	loads atomic.Int32
	bear  func()
}

func (s *successorAfterFirstLoadStore) LoadRun(ctx context.Context, id string) (*store.Run, error) {
	s.loads.Add(1)
	return s.FilesystemRunStore.LoadRun(ctx, id)
}

func (s *successorAfterFirstLoadStore) ObserveRunDataHeader(ctx context.Context, id string) (store.RunDataHeader, error) {
	if bear := s.bear; bear != nil && s.loads.Load() == 1 {
		s.bear = nil
		bear()
	}
	return s.FilesystemRunStore.ObserveRunDataHeader(ctx, id)
}

// TestWatchFanOutWritesToTheWatcherItRead: a run born under a watcher's ID
// after the fan-out read that watcher is not sent the message: the write is
// made under the binding of the run that was read.
func TestWatchFanOutWritesToTheWatcherItRead(t *testing.T) {
	ctx := context.Background()
	rs := newLegacyFSStore(t)
	const issue, id = "native:card-1", "run-watching"
	watcher := func(r *store.Run) { r.Status, r.WatchedIssueIDs = store.RunStatusRunning, []string{issue} }
	legacyRun(t, rs, id, nil, watcher)
	born := false
	wrapped := &successorAfterFirstLoadStore{FilesystemRunStore: rs}
	bear := func() {
		if err := rs.DeleteRun(ctx, id); err != nil {
			t.Fatal(err)
		}
		if _, err := rs.PruneDeletionMarkers(ctx, time.Now().Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		legacyRun(t, rs, id, nil, watcher)
		born = true
	}
	ns, err := native.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ns.Close() })
	wc := &watchCoordinator{runs: newTestRunviewService(t, "", runview.WithStore(wrapped)), native: ns, logger: iterlog.Nop()}
	// Armed once the service is built: its start reads the runs too.
	wrapped.loads.Store(0)
	wrapped.bear = bear

	wc.fanOut(native.Event{Type: native.EvtIssueState, IssueID: issue, Payload: map[string]any{"from": "todo", "to": "doing"}})

	if !born {
		t.Fatal("fixture: no successor was born after the fan-out's read")
	}
	if msgs, err := rs.ListQueuedMessages(ctx, id); err != nil || len(msgs) != 0 {
		t.Fatalf("a successor of the watcher the fan-out read got %+v, %v; want no message", msgs, err)
	}
}

// TestScheduleGateNamesALegacyDeletionBegun: the overlap gate's lister answers
// a run whose deletion began with the typed deletion, which the gate leaves out
// of its count.
func TestScheduleGateNamesALegacyDeletionBegun(t *testing.T) {
	rs := newLegacyFSStore(t)
	legacyRun(t, rs, "run-sched", nil, func(r *store.Run) { r.TenantID, r.Status = "t1", store.RunStatusFinished })
	beginDeletion(t, rs, "run-sched")
	if r, err := (tenantRunLister{s: rs, tenantID: "t1", actor: "a"}).LoadRun(context.Background(), "run-sched"); !errors.Is(err, store.ErrRunDeleted) || r != nil {
		t.Fatalf("the lister's read of a run whose deletion began = %+v, %v; want ErrRunDeleted", r, err)
	}
}

// notFoundAtStore answers load number at of a retry's record with "not found",
// as a store that lost sight of a run without a deletion on record.
type notFoundAtStore struct {
	*retryFSStore
	at, n int32
}

func (s *notFoundAtStore) LoadRun(ctx context.Context, id string) (*store.Run, error) {
	if s.n++; s.n == s.at {
		return nil, fmt.Errorf("run %s: %w", id, store.ErrRunNotFound)
	}
	return s.retryFSStore.LoadRun(ctx, id)
}

// TestDueRetryKeepsTheRetryOfARunNotFound: "not found" is no deletion at
// either read of a due retry: the first, which leaves the run's trust unknown,
// re-arms the retry; the second, a pre-check, leaves the resume to decide.
func TestDueRetryKeepsTheRetryOfARunNotFound(t *testing.T) {
	for _, row := range []struct {
		name             string
		at               int32
		rearmed, resumed int
	}{{"at the first read", 1, 1, 0}, {"at the read before the resume", 2, 0, 1}} {
		t.Run(row.name, func(t *testing.T) {
			fs := newLegacyFSStore(t)
			legacyRun(t, fs, "run-a", nil, func(r *store.Run) { r.Status, r.TenantID = store.RunStatusFailedResumable, "team-1" })
			st := &notFoundAtStore{retryFSStore: &retryFSStore{fakeRetryStore: newFakeRetryStore(), fs: fs}, at: row.at}
			st.claimWins["run-a"] = true
			s, _ := newMeteredRetrySweeperServer(t, st)
			resumer := &fakeResumer{}

			now := time.Now().UTC()
			s.sweepDueRetries(context.Background(), &fakeRetryLister{refs: []mongostore.RetryDueRef{dueRef("run-a", now.Add(-time.Minute))}}, resumer, now)

			if st.n < row.at {
				t.Fatalf("fixture: %d load(s) of the record, want at least %d", st.n, row.at)
			}
			if len(st.rearmed) != row.rearmed || len(resumer.calls) != row.resumed || len(st.abandoned) != 0 {
				t.Fatalf("the due retry of a run not found: re-armed %v, resumed %d time(s), abandoned %v; want %d re-armed, %d resumed, none abandoned",
					st.rearmed, len(resumer.calls), st.abandoned, row.rearmed, row.resumed)
			}
		})
	}
}

// lockedReadStore counts, per run, the header observations made through the
// store's own ObserveRunDataHeader, which takes the run's write lock: a read
// made with store.LockFreeObservation makes none.
type lockedReadStore struct {
	*store.FilesystemRunStore
	mu     sync.Mutex
	locked map[string]int
}

func (s *lockedReadStore) ObserveRunDataHeader(ctx context.Context, id string) (store.RunDataHeader, error) {
	s.mu.Lock()
	s.locked[id]++
	s.mu.Unlock()
	return s.FilesystemRunStore.ObserveRunDataHeader(ctx, id)
}

// TestReadersThatWriteNothingTakeNoRunWriteLock: a reader that writes nothing
// to the run it reads never waits on that run's writer, the fan-out for a
// watcher of another issue included.
func TestReadersThatWriteNothingTakeNoRunWriteLock(t *testing.T) {
	ctx := context.Background()
	const id, issue = "run-read", "native:card-1"
	failed := func(r *store.Run) { r.Status, r.TenantID, r.Error = store.RunStatusFailed, "t1", "boom" }
	for _, row := range []struct {
		name  string
		shape func(*store.Run)
		// read returns whether the reader read the run.
		read func(t *testing.T, rs *lockedReadStore, reset func()) bool
	}{
		{"assistant context", failed, func(_ *testing.T, rs *lockedReadStore, _ func()) bool {
			r, err := loadAssistantRun(ctx, id, rs)
			return err == nil && r.Error == "boom"
		}},
		{"mission rewind", failed, func(t *testing.T, rs *lockedReadStore, reset func()) bool {
			c := &assistantMissionCoordinator{server: &Server{}, runs: newTestRunviewService(t, "", runview.WithStore(rs))}
			reset()
			_, _, _, release, err := c.rewindCurrentSourceAt(ctx, id, 0, "")
			release()
			// The failure of a run without a recorded source names it.
			return err == nil || !strings.Contains(err.Error(), "load the run to rewind")
		}},
		{"armed-watch sweep", func(r *store.Run) {
			r.Status, r.Source = store.RunStatusRunning, &store.RunSource{Kind: store.RunSourceKindDispatcher, IssueID: issue}
		}, func(t *testing.T, rs *lockedReadStore, reset func()) bool {
			f := newArmFixture(t, true)
			f.rs = rs
			f.assistant(t, "run-assistant", issue)
			f.coord.runs = newTestRunviewService(t, "", runview.WithStore(rs))
			f.srv.runs = f.coord.runs
			reset()
			f.coord.reconcileArmedWatches(ctx)
			return true
		}},
		{"ticket launchable", failed, func(_ *testing.T, rs *lockedReadStore, _ func()) bool {
			return pipelineTicketLaunchable(ctx, rs, &native.Issue{ID: "c", State: native.StateReady, Bot: "feature-dev", LastRunID: id})
		}},
		{"finished tickets", func(r *store.Run) { r.Status = store.RunStatusFinished }, func(t *testing.T, rs *lockedReadStore, _ func()) bool {
			board, err := native.NewStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = board.Close() })
			iss, err := board.Create(native.Issue{Title: "c", State: native.StateInProgress, Bot: "feature-dev"})
			if err != nil {
				t.Fatal(err)
			}
			if err := board.SetLastRun(iss.ID, id, ""); err != nil {
				t.Fatal(err)
			}
			issues, err := board.List(native.ListFilter{})
			if err != nil {
				t.Fatal(err)
			}
			newSweepTestServer().reconcileFinishedTickets(ctx, board, rs, issues)
			got, err := board.Get(iss.ID)
			return err == nil && got.State == native.StateDone
		}},
		{"DLQ replay", func(r *store.Run) { r.Status = store.RunStatusQueued }, func(t *testing.T, rs *lockedReadStore, _ func()) bool {
			a, _, admin, _ := platformReplicas(t)
			q := &parkedQueue{fakeDLQQueue: newFakeDLQQueue()}
			a.cfg.Store, a.queue = rs, q
			q.park(7, id, "failure")
			r := httptest.NewRequestWithContext(dispatchContext(t, admin), http.MethodPost, "/api/admin/dlq/7", nil)
			r.SetPathValue("seq", "7")
			rec := httptest.NewRecorder()
			a.handleDLQReplay(rec, r)
			return rec.Code == http.StatusOK
		}},
		{"retry budget", func(r *store.Run) { r.RetryPolicy = &store.RunRetryPolicy{MaxAttempts: 9} }, func(_ *testing.T, rs *lockedReadStore, _ func()) bool {
			return (&Server{cfg: Config{Store: rs}}).retryMaxAttempts(ctx, id) == 9
		}},
		{"delegation walk", func(r *store.Run) { r.Status = store.RunStatusFinished }, func(t *testing.T, rs *lockedReadStore, reset func()) bool {
			legacyRun(t, rs, "run-source", nil, func(r *store.Run) {
				r.Status, r.Error = store.RunStatusFailed, "boom"
				r.BotOrigin = &store.BotOrigin{Kind: "git", RepoURL: "https://forge.example/acme/widgets", Commit: "abc123", ConnectionID: "c1"}
			})
			s := &Server{runs: newTestRunviewService(t, "", runview.WithStore(rs))}
			reset()
			_, _, _, d, err := s.prepareRunDelegation(ctx, "run-source", "", "repair", nil)
			return err == nil && d.Attempt == 1
		}},
		{"schedule lister", failed, func(_ *testing.T, rs *lockedReadStore, _ func()) bool {
			r, err := tenantRunLister{s: rs, tenantID: "t1", actor: "a"}.LoadRun(ctx, id)
			return err == nil && r.ID == id
		}},
		{"host-MCP grant", failed, func(t *testing.T, rs *lockedReadStore, _ func()) bool {
			s := &Server{cfg: Config{Mode: "cloud"}, boardMCPTokens: NewBoardMCPTokenRegistry(), logger: iterlog.Nop()}
			_, ok := s.boardMCPTokens.Lookup(mintBoardMCPToken(t, s, rs, id))
			return ok
		}},
		{"watch fan-out", func(r *store.Run) { r.Status, r.WatchedIssueIDs = store.RunStatusRunning, []string{"native:card-2"} }, func(t *testing.T, rs *lockedReadStore, reset func()) bool {
			ns, err := native.NewStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = ns.Close() })
			wc := &watchCoordinator{runs: newTestRunviewService(t, "", runview.WithStore(rs)), native: ns, logger: iterlog.Nop()}
			reset()
			wc.fanOut(native.Event{Type: native.EvtIssueState, IssueID: issue, Payload: map[string]any{"from": "todo", "to": "doing"}})
			return true
		}},
	} {
		t.Run(row.name, func(t *testing.T) {
			rs := &lockedReadStore{FilesystemRunStore: newLegacyFSStore(t), locked: map[string]int{}}
			legacyRun(t, rs, id, nil, row.shape)
			reset := func() {
				rs.mu.Lock()
				defer rs.mu.Unlock()
				clear(rs.locked)
			}
			if !row.read(t, rs, reset) {
				t.Fatal("fixture: the reader did not read the run")
			}
			rs.mu.Lock()
			defer rs.mu.Unlock()
			if n := rs.locked[id]; n != 0 {
				t.Fatalf("the reader took the write lock of the run %d time(s), want none", n)
			}
		})
	}
}

// TestDoorReadsKeepTheirTenantScope: over a store that scopes a load by team,
// the host-MCP grant finds the run of any team, which it discovers the team
// from, and the schedules' lister reads its own team's runs alone.
func TestDoorReadsKeepTheirTenantScope(t *testing.T) {
	ctx := context.Background()
	fs := newLegacyFSStore(t)
	legacyRun(t, fs, "run-t1", nil, func(r *store.Run) { r.TenantID, r.Status = "t1", store.RunStatusRunning })
	rs := tenantScopedStore{fs}

	s := &Server{cfg: Config{Mode: "cloud"}, boardMCPTokens: NewBoardMCPTokenRegistry(), logger: iterlog.Nop()}
	if g, ok := s.boardMCPTokens.Lookup(mintBoardMCPToken(t, s, rs, "run-t1")); !ok || g.TenantID != "t1" {
		t.Fatalf("the grant of a node of t1's run = %+v (%v), want t1's", g, ok)
	}
	if r, err := (tenantRunLister{s: rs, tenantID: "t1", actor: "a"}).LoadRun(ctx, "run-t1"); err != nil || r.ID != "run-t1" {
		t.Fatalf("t1's lister read of its run = %+v, %v; want the run", r, err)
	}
	if r, err := (tenantRunLister{s: rs, tenantID: "t2", actor: "a"}).LoadRun(ctx, "run-t1"); !errors.Is(err, store.ErrRunNotFound) {
		t.Fatalf("t2's lister read of t1's run = %+v, %v; want it not found", r, err)
	}
}

// TestAssistantReferencesSurviveARunReplacedWhileRead: a run born again
// between the load and the event scan of a reference is lost to that reference
// alone, never an error that fails the whole request: a run reference is not
// found, or its origin lost when it carried the birth it expects, and a card
// stands without its last run.
func TestAssistantReferencesSurviveARunReplacedWhileRead(t *testing.T) {
	board, err := native.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = board.Close() })
	card, err := board.Create(native.Issue{Title: "c", State: native.StateInProgress, Bot: "feature-dev"})
	if err != nil {
		t.Fatal(err)
	}
	if err := board.SetLastRun(card.ID, "run-ref", ""); err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct {
		name     string
		ref      func(r *store.Run) string
		resolved bool
		reason   string
	}{
		{"run", func(*store.Run) string { return "run/run-ref" }, false, "not_found"},
		{"run with its birth", func(r *store.Run) string { return "run/run-ref@" + r.BirthID }, false, referenceRunOriginLost},
		{"card", func(*store.Run) string { return "card/" + card.ID }, true, ""},
	} {
		t.Run(row.name, func(t *testing.T) {
			fs := newLegacyFSStore(t)
			for _, id := range []string{"run-ref", "run-other"} {
				legacyRun(t, fs, id, nil, func(r *store.Run) { r.Status, r.Error = store.RunStatusFailed, "boom" })
			}
			r, err := fs.LoadRun(context.Background(), "run-ref")
			if err != nil {
				t.Fatal(err)
			}
			replaced := storetest.NewDoorStore(t, fs, nil)
			replaced.RebirthAfterLoad = "run-ref"

			out, err := resolveAssistantReferences(context.Background(), []string{row.ref(r), "run/run-other"}, replaced, board)
			if !replaced.Born() {
				t.Fatal("fixture: the run was not born again")
			}
			if err != nil || len(out) != 2 || !out[1].Resolved {
				t.Fatalf("a request naming a run replaced while it was read = %+v, %v; want its other reference resolved", out, err)
			}
			if out[0].Resolved != row.resolved || out[0].Reason != row.reason || out[0].Run != nil {
				t.Fatalf("the reference to the replaced run = %+v, want resolved=%v, reason %q and no run", out[0], row.resolved, row.reason)
			}
		})
	}
}

// TestDelegationEnvelopeIsOfTheBirthTheRequestExpected: a source replaced
// between the delegation's first read and the read its envelope is built from
// is refused as lost, never described to the worker as the run it expected.
func TestDelegationEnvelopeIsOfTheBirthTheRequestExpected(t *testing.T) {
	fs := newLegacyFSStore(t)
	failed := func(cause string) func(*store.Run) {
		return func(r *store.Run) {
			r.Status, r.Error = store.RunStatusFailed, cause
			r.BotOrigin = &store.BotOrigin{Kind: "git", RepoURL: "https://forge.example/acme/widgets", Commit: "abc123", ConnectionID: "c1"}
		}
	}
	legacyRun(t, fs, "run-source", nil, failed("first"))
	first, err := fs.LoadRun(context.Background(), "run-source")
	if err != nil {
		t.Fatal(err)
	}
	replaced := storetest.NewDoorStore(t, fs, func(t *testing.T, st *store.FilesystemRunStore, r *store.Run) {
		failed("successor")(r)
		if err := st.SaveRun(context.Background(), r); err != nil {
			t.Fatal(err)
		}
	})
	s := &Server{runs: newTestRunviewService(t, "", runview.WithStore(replaced))}
	replaced.RebirthAfterLoad = "run-source"

	vars, _, _, _, err := s.prepareRunDelegation(context.Background(), "run-source", first.BirthID, "repair", nil)
	if !replaced.Born() {
		t.Fatal("fixture: the source was not born again")
	}
	var lost errCarriedRunOriginLost
	if !errors.As(err, &lost) {
		t.Fatalf("the delegation of a source replaced since its first read = %v, envelope %s; want its origin lost", err, vars[delegationFailureContextVar])
	}
}
