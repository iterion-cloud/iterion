//go:build iterion_exact

package server

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/gittest"
	"github.com/iterion-cloud/iterion/pkg/bundle"
	"github.com/iterion-cloud/iterion/pkg/connection"
	"github.com/iterion-cloud/iterion/pkg/dispatcher/native"
	"github.com/iterion-cloud/iterion/pkg/forge"
	"github.com/iterion-cloud/iterion/pkg/identity"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/schedgate"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
	"github.com/iterion-cloud/iterion/pkg/webhooks"
)

// The pkg/server readers of Exact P5e (#3952) read a run through the read door
// (store.ObserveRunFrom, or store.ObserveRun from a context without the
// caller's binding): the merge-gate reconcile, the auto-fix lane, the relaunch
// escalation's two reads, the grant expiry, the outcome router and spine, the
// closed-PR stop, the hand-off walk and the launch gate's replaced-run credit;
// then the assistant's context, missions and watches, the pipelines' admission,
// the DLQ replay, the retry sweeper, the delegated launch, the schedules'
// overlap gate, the host-MCP grant and the watch fan-out. Each is asked about a run born Exact × Incarnation, which a bare LoadRun
// refuses with ErrRunDataBindingRequired: put back on a bare read, the reader
// fails here. The tests hold the process-wide exact-births grant
// (storetest.GrantExactBirths): none calls t.Parallel.

// exactLedger makes rs birth Exact × Incarnation until t ends: the test grant
// and an applied exact-births ledger.
func exactLedger(t *testing.T, rs store.RunStore) {
	t.Helper()
	storetest.RequireIncarnation(t)
	storetest.GrantExactBirths(t)
	storetest.SetExactBirthsLedger(t, rs, store.ExactBirthsApplied)
}

// exactRunAs births launch Exact on rs (birthExactRun), then saves the record
// as shape leaves it, under the binding of its birth. It returns the run and a
// context bound to it, and fails unless a bare LoadRun refuses the run.
func exactRunAs(t *testing.T, ctx context.Context, rs store.RunStore, launch store.Run, shape func(*store.Run)) (context.Context, *store.Run) {
	t.Helper()
	birthExactRun(t, ctx, rs, launch)
	bound, r, err := store.ObserveRun(ctx, rs, launch.ID)
	if err != nil {
		t.Fatalf("fixture: observe the Exact run %s: %v", launch.ID, err)
	}
	if shape != nil {
		shape(r)
		if err := rs.SaveRun(bound, r); err != nil {
			t.Fatalf("fixture: save the Exact run %s: %v", launch.ID, err)
		}
		if bound, r, err = store.ObserveRun(ctx, rs, launch.ID); err != nil {
			t.Fatalf("fixture: observe the saved Exact run %s: %v", launch.ID, err)
		}
	}
	if _, err := rs.LoadRun(store.WithoutTenantFilter(ctx), launch.ID); !errors.Is(err, store.ErrRunDataBindingRequired) {
		t.Fatalf("fixture: a bare LoadRun of the Exact run %s = %v, want ErrRunDataBindingRequired", launch.ID, err)
	}
	return bound, r
}

// newExactFSStore opens a filesystem store that births Exact until t ends.
func newExactFSStore(t *testing.T) *store.FilesystemRunStore {
	t.Helper()
	rs, err := store.New(t.TempDir(), store.WithLogger(iterlog.Nop()))
	if err != nil {
		t.Fatal(err)
	}
	exactLedger(t, rs)
	return rs
}

// armedRetry parks r on a retry the sweeper will resume: something comes back
// for it (runWillResume).
func armedRetry(r *store.Run) {
	at := time.Now().UTC().Add(time.Hour)
	r.Status = store.RunStatusFailedResumable
	r.RetryState = &store.RunRetryState{RetryAfter: &at, Reason: "usage_window"}
}

// TestGateReconcileAnswersAnEndedExactRun: an Exact gating run that died
// without its verdict gets the synthetic failure on its head, as a legacy one
// does (TestGateReconcile_InterruptedRunPostsAFailure).
func TestGateReconcileAnswersAnEndedExactRun(t *testing.T) {
	ctx := context.Background()
	rs := newExactFSStore(t)
	s := newForgeGateTestServer(t, rs)
	const runID = "run-gating-exact"
	registerPublishToken(t, s, "tok-gate", ForgePublishGrant{
		TeamID: "team1", ConnectionID: "conn1", Repo: "o/r", Bot: "review-pr",
		GateContext: "iterion/review", RunIDs: []string{runID},
	})
	gc := &listingGateClient{fakeGateClient: fakeGateClient{headSHA: "deadbeef"}}
	s.forgeGateClientFor = func(context.Context, forge.Connection) (forgeGateClient, error) { return gc, nil }
	exactRunAs(t, ctx, rs, store.Run{ID: runID, WorkflowName: "review_pr", TenantID: "team1", Trust: store.RunTrustDefault, Inputs: gatingInputs()},
		func(r *store.Run) { r.Status = store.RunStatusCancelled })

	if err := s.reconcileGateForRunID(ctx, runID, gateTriggerEvent); err != nil {
		t.Fatal(err)
	}
	if gc.setCalls != 1 || gc.last.State != forge.CommitStateFailure || gc.last.Context != "iterion/review" || !strings.Contains(gc.last.TargetURL, runID) {
		t.Fatalf("an ended Exact gating run: %d status(es) posted, last %+v; want one synthetic failure on iterion/review naming the run", gc.setCalls, gc.last)
	}
}

// TestGateReconcileRelaunchesAnExactRunUnderTheHandlersContext: an Exact
// gating run that died without its verdict is relaunched once (TestGateRelaunch),
// and the relaunch is made under the handler's context, which carries no
// binding of the run that was read: the relaunch is another run.
func TestGateReconcileRelaunchesAnExactRunUnderTheHandlersContext(t *testing.T) {
	const (
		team   = "t1"
		repo   = "acme/widgets"
		prURL  = "https://github.com/acme/widgets/pull/7"
		head   = "cafe1234cafe1234cafe1234cafe1234cafe1234"
		gateNm = "revi/review"
		botID  = "dep-update-guard"
	)
	ctx := context.Background()
	s := newWebhookTestServer(t)
	rs := newExactFSStore(t)
	s.cfg.Store = rs
	s.cfg.PublicURL = "https://iterion.test"
	conns := connection.NewMemoryForgeStore()
	if err := conns.Create(ctx, forge.Connection{ID: "c1", TenantID: team, Provider: forge.ProviderGitHub}); err != nil {
		t.Fatal(err)
	}
	s.forgeConnections = conns
	s.forgePublishTokens = NewForgePublishTokenRegistry()
	if err := s.forgePublishTokens.Register("run-token", ForgePublishGrant{TeamID: team, ConnectionID: "c1", Repo: repo}); err != nil {
		t.Fatal(err)
	}
	ints := forge.NewMemoryRepoIntegrationStore()
	if err := ints.Create(ctx, forge.RepoIntegration{
		ID: "i1", TenantID: team, ConnectionID: "c1", RepoFullName: repo,
		BotIDs: []string{botID}, WebhookID: "w1",
		LaunchVars: map[string]string{gateContextVar: gateNm},
	}); err != nil {
		t.Fatal(err)
	}
	s.forgeIntegrations = ints
	if err := s.webhookConfigs.Create(ctx, webhooks.Config{ID: "w1", TenantID: team, Enabled: true, BotIDs: []string{botID}}); err != nil {
		t.Fatal(err)
	}
	gc := &listingGateClient{fakeGateClient: fakeGateClient{headSHA: head}}
	s.forgeGateClientFor = func(context.Context, forge.Connection) (forgeGateClient, error) { return gc, nil }
	launched := 0
	var gotCtx context.Context
	s.webhookLaunchBot = func(ctx context.Context, _ string, _ map[string]string, _, _, _ string, _, _ map[string]string) (string, error) {
		launched++
		gotCtx = ctx
		return "run-relaunched", nil
	}
	const runID = "run-gating-dead-exact"
	exactRunAs(t, ctx, rs, store.Run{ID: runID, WorkflowName: "dep_update_guard", BotID: botID, TenantID: team, Trust: store.RunTrustDefault, Inputs: map[string]any{
		"pr_url": prURL, "gate_context": gateNm, "head_sha": head, forgePublishVarToken: "run-token",
	}}, func(r *store.Run) { r.Status, r.Error = store.RunStatusFailed, "boom" })

	if err := s.reconcileGateForRunID(ctx, runID, gateTriggerEvent); err != nil {
		t.Fatal(err)
	}
	if launched != 1 {
		t.Fatalf("a dead Exact gating run was relaunched %d time(s), want once", launched)
	}
	if b, bound := store.RunDataBindingFrom(gotCtx); bound {
		t.Fatalf("the relaunch is made under a context bound to run %s, the dead run it read: a birth under another run's binding is refused", b.Header().RunID)
	}
}

// TestAutofixActsOnAnEndedExactRun: an Exact review that finished red
// launches the repo's fixer (TestAutofixLaunchesTheFixerOnARedGate), and the
// launch is made under the handler's context, which carries no binding of the
// run that was read: the fixer is another run.
func TestAutofixActsOnAnEndedExactRun(t *testing.T) {
	const (
		team  = "t1"
		repo  = "acme/widgets"
		prURL = "https://github.com/acme/widgets/pull/7"
		head  = "cafe1234cafe1234cafe1234cafe1234cafe1234"
	)
	ctx := context.Background()
	s := newWebhookTestServer(t)
	s.cfg.WorkDir = writeConsumerBotFixture(t, "fixer-bot", "prior_review")
	rs := newExactFSStore(t)
	s.cfg.Store = rs
	conns := connection.NewMemoryForgeStore()
	if err := conns.Create(ctx, forge.Connection{ID: "c1", TenantID: team, Provider: forge.ProviderGitHub}); err != nil {
		t.Fatal(err)
	}
	s.forgeConnections = conns
	s.forgePublishTokens = NewForgePublishTokenRegistry()
	if err := s.forgePublishTokens.Register("run-token", ForgePublishGrant{TeamID: team, ConnectionID: "c1", Repo: repo}); err != nil {
		t.Fatal(err)
	}
	ints := forge.NewMemoryRepoIntegrationStore()
	if err := ints.Create(ctx, forge.RepoIntegration{
		ID: "i1", TenantID: team, ConnectionID: "c1", RepoFullName: repo,
		BotIDs: []string{"fixer-bot"}, WebhookID: "w1", AutoFixOnGateFailure: true,
		LaunchVars: map[string]string{gateContextVar: "iterion/review"},
	}); err != nil {
		t.Fatal(err)
	}
	s.forgeIntegrations = ints
	if err := s.webhookConfigs.Create(ctx, webhooks.Config{ID: "w1", TenantID: team, Enabled: true, BotIDs: []string{"fixer-bot"}}); err != nil {
		t.Fatal(err)
	}
	s.forgeGateClientFor = func(context.Context, forge.Connection) (forgeGateClient, error) {
		return stubGateClient{head: head, state: forge.CommitStateFailure, ctxName: "iterion/review"}, nil
	}
	var gotBot string
	var gotCtx context.Context
	s.webhookLaunchBot = func(ctx context.Context, botID string, _ map[string]string, _, _, _ string, _, _ map[string]string) (string, error) {
		gotBot, gotCtx = botID, ctx
		return "run-fixer", nil
	}
	const runID = "run-review-exact"
	exactRunAs(t, ctx, rs, store.Run{ID: runID, WorkflowName: "reviewer-bot", BotID: "reviewer-bot", TenantID: team, Trust: store.RunTrustDefault, Inputs: map[string]any{
		"pr_url": prURL, "gate_context": "iterion/review", "head_sha": head, forgePublishVarToken: "run-token",
	}}, func(r *store.Run) { r.Status = store.RunStatusFinished })

	if err := s.autofixForRunID(ctx, runID, gateTriggerEvent); err != nil {
		t.Fatal(err)
	}
	if gotBot != "fixer-bot" {
		t.Fatalf("an Exact review that finished red launched %q, want the repo's fixer", gotBot)
	}
	if b, bound := store.RunDataBindingFrom(gotCtx); bound {
		t.Fatalf("the fixer is launched under a context bound to run %s, the review it read: a birth under another run's binding is refused", b.Header().RunID)
	}
}

// TestGateRunErrorCitesAnExactRunOfItsTeamOnly: the escalation cites an Exact
// run's error, and still refuses a run of another team (the lane's tenant
// boundary).
func TestGateRunErrorCitesAnExactRunOfItsTeamOnly(t *testing.T) {
	ctx := context.Background()
	rs := newExactFSStore(t)
	s := &Server{cfg: Config{Store: rs}}
	failed := func(r *store.Run) { r.Status, r.Error = store.RunStatusFailed, "budget exceeded" }
	exactRunAs(t, ctx, rs, store.Run{ID: "run-own", WorkflowName: "review_pr", TenantID: "team1"}, failed)
	exactRunAs(t, ctx, rs, store.Run{ID: "run-foreign", WorkflowName: "review_pr", TenantID: "team2"}, failed)

	if msg, ok := s.gateRunError(ctx, "team1", "run-own"); !ok || msg != "budget exceeded" {
		t.Fatalf("gateRunError of an Exact run of the team = %q, %v; want its error cited", msg, ok)
	}
	if msg, ok := s.gateRunError(ctx, "team1", "run-foreign"); ok || msg != "" {
		t.Fatalf("gateRunError of an Exact run of another team = %q, %v; want it refused", msg, ok)
	}
}

// TestRelaunchStillRunningReadsAnExactRun: a parked Exact relaunch whose retry
// is armed is still running; an ended one is not.
func TestRelaunchStillRunningReadsAnExactRun(t *testing.T) {
	ctx := context.Background()
	rs := newExactFSStore(t)
	s := &Server{cfg: Config{Store: rs}}
	exactRunAs(t, ctx, rs, store.Run{ID: "run-parked", WorkflowName: "review_pr"}, armedRetry)
	exactRunAs(t, ctx, rs, store.Run{ID: "run-ended", WorkflowName: "review_pr"}, func(r *store.Run) { r.Status = store.RunStatusFailed })

	if running, how := s.relaunchStillRunning(ctx, "run-parked"); !running {
		t.Fatalf("relaunchStillRunning of a parked Exact run with an armed retry = false (%s), want true", how)
	}
	if running, how := s.relaunchStillRunning(ctx, "run-ended"); running {
		t.Fatalf("relaunchStillRunning of an ended Exact run = true (%s), want false", how)
	}
}

// TestGrantExpiryReadsAnExactHolder: the terminal outcome of an Exact run cuts
// its grant back to the post-run grace; a parked one, whose retry is armed,
// keeps it (TestForgePublishGrantExpiresOnTheRunsTerminalOutcome).
func TestGrantExpiryReadsAnExactHolder(t *testing.T) {
	for _, row := range []struct {
		name      string
		shape     func(*store.Run)
		wantShort bool
	}{
		{"ended", func(r *store.Run) { r.Status = store.RunStatusFinished }, true},
		{"parked", armedRetry, false},
	} {
		t.Run(row.name, func(t *testing.T) {
			ctx := context.Background()
			rs := newExactFSStore(t)
			s, _ := newForgePublishTestServer(t)
			s.cfg.Store = rs
			const token, runID = "tok-life", "run-life-exact"
			registerPublishToken(t, s, token, ForgePublishGrant{
				TeamID: "team1", ConnectionID: "conn1", Repo: "o/r", GateContext: "iterion/review", RunIDs: []string{runID},
			})
			exactRunAs(t, ctx, rs, store.Run{ID: runID, WorkflowName: "review_pr", Inputs: map[string]any{
				forgePublishVarToken: token, "pr_url": "https://github.com/o/r/pull/42",
			}}, row.shape)

			if err := s.expireForgePublishGrantForRun(ctx, runID); err != nil {
				t.Fatal(err)
			}
			g, ok := s.forgePublishTokens.lookup(token)
			if !ok {
				t.Fatal("the grant vanished; it must stay usable through the repair window")
			}
			if short := time.Until(g.ExpiresAt) <= forgePublishPostRunGrace+time.Minute; short != row.wantShort {
				t.Fatalf("the grant of an Exact run %s lives %s; cut back = %v, want %v", row.name, time.Until(g.ExpiresAt).Round(time.Minute), short, row.wantShort)
			}
		})
	}
}

// exactBank is the bank fixture of an auto_merge run (intentBankedRun): a repo
// whose run branch is one commit ahead of main, HEAD back on main. It returns
// the repo and the run branch's commit.
func exactBank(t *testing.T, id string) (string, string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Fatalf("the merge witness needs git: %v", err)
	}
	repo := t.TempDir()
	gittest.Run(t, repo, "init", "-q", "-b", "main")
	gittest.Run(t, repo, "config", "user.email", "t@t.t")
	gittest.Run(t, repo, "config", "user.name", "t")
	gittest.Run(t, repo, "config", "commit.gpgsign", "false")
	if err := os.WriteFile(filepath.Join(repo, "f.txt"), []byte("a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, repo, "add", "f.txt")
	gittest.Run(t, repo, "commit", "-qm", "base")
	gittest.Run(t, repo, "checkout", "-qb", "iterion/run/"+id)
	if err := os.WriteFile(filepath.Join(repo, "f.txt"), []byte("a\nb\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, repo, "commit", "-qam", "work")
	sha := strings.TrimSpace(gittest.Run(t, repo, "rev-parse", "HEAD"))
	gittest.Run(t, repo, "checkout", "-q", "main")
	return repo, sha
}

// exactBankedRun births id Exact on h's store as a finished auto_merge run
// banked on its own repo, and returns the repo.
func exactBankedRun(t *testing.T, h *routerHarness, id string) string {
	t.Helper()
	repo, sha := exactBank(t, id)
	exactRunAs(t, context.Background(), h.st, store.Run{ID: id, WorkflowName: "wf"}, func(r *store.Run) {
		r.Status = store.RunStatusFinished
		r.Worktree = true
		r.RepoRoot = repo
		r.WorkDir = repo
		r.FinalBranch = "iterion/run/" + id
		r.FinalCommit = sha
		r.MergeStrategy = store.MergeStrategySquash
		r.AutoMerge = true
	})
	return repo
}

// TestOutcomeRouterMergesAFinishedExactRun: the router lands a finished Exact
// auto_merge run (TestOutcomeRouter_LandsAnAutoMergeRunByItsLaunchIntent). Its
// claim, re-read, merge and registry row are made under the binding its first
// read observed.
func TestOutcomeRouterMergesAFinishedExactRun(t *testing.T) {
	h := newRouterHarness(t)
	exactLedger(t, h.st)
	ctx := context.Background()
	const id = "exact-intent"
	exactBankedRun(t, h, id)

	h.s.routeOutcomeOffer(ctx, id)

	bound, got, err := store.ObserveRun(ctx, h.st, id)
	if err != nil {
		t.Fatal(err)
	}
	ds, err := h.st.ListRouteDecisions(bound, id)
	if err != nil {
		t.Fatal(err)
	}
	if got.MergeStatus != store.MergeStatusMerged || len(ds) != 1 || ds[0].Decision != "merge" || ds[0].State != store.RouteDecisionSucceeded {
		t.Fatalf("a finished Exact auto_merge run: merge_status %q, decisions %+v; want it merged, one merge row succeeded", got.MergeStatus, ds)
	}
}

// TestOutcomeRouterReadsADeletionBegunUnderTheClaimAsMoved: the re-read under
// the claim goes through the door, which answers a run whose deletion began
// since the decision with ErrRunDeleted (where a load still reads it): the run
// moved, and no merge is attempted.
func TestOutcomeRouterReadsADeletionBegunUnderTheClaimAsMoved(t *testing.T) {
	h := newRouterHarness(t)
	exactLedger(t, h.st)
	ctx := context.Background()
	const id = "exact-deleted-under-claim"
	repo := exactBankedRun(t, h, id)
	main := strings.TrimSpace(gittest.Run(t, repo, "rev-parse", "main"))
	h.s.cfg.Store = deletionAfterClaimStore{FilesystemRunStore: h.st, root: h.dir}
	merges := &mergeAttemptStore{FilesystemRunStore: h.st}
	h.s.runs = newTestRunviewService(t, "", runview.WithLogger(iterlog.Nop()), runview.WithStore(merges))

	h.s.routeOutcomeOffer(ctx, id)

	if _, err := os.Stat(filepath.Join(h.dir, "runs", id, store.FSRunDeletionMarker)); err != nil {
		t.Fatalf("fixture: the deletion never began after the claim: %v", err)
	}
	if n := merges.observed.Load(); n != 0 {
		t.Fatalf("the router attempted the merge (%d observation(s) of the run) of a run whose deletion began after its decision; want it read as moved", n)
	}
	if head := strings.TrimSpace(gittest.Run(t, repo, "rev-parse", "main")); head != main {
		t.Fatalf("a run whose deletion began under the claim was merged: main %s -> %s", main, head)
	}
}

// successorAfterClaimStore bears the run it claims a routing decision for
// again under its ID, right after the claim: bear deletes the run and births
// its successor.
type successorAfterClaimStore struct {
	*store.FilesystemRunStore
	bear func(id string)
}

func (s successorAfterClaimStore) ClaimRouteDecision(ctx context.Context, rd store.RouteDecision, staleBefore time.Time) (bool, *store.RouteDecision, error) {
	claimed, existing, err := s.FilesystemRunStore.ClaimRouteDecision(ctx, rd, staleBefore)
	if err == nil && claimed {
		s.bear(rd.RunID)
	}
	return claimed, existing, err
}

// TestOutcomeRouterReadsASuccessorBornUnderTheClaimAsMoved: the re-read under
// the claim is made under tctx, which carries the binding of the run decided
// on. A successor born under the ID since the decision, finished on the same
// episode and not merged, matches every field the re-read compares: the
// binding refuses it (ErrRunDataIdentityChanged), the run moved, and no merge
// is attempted.
func TestOutcomeRouterReadsASuccessorBornUnderTheClaimAsMoved(t *testing.T) {
	h := newRouterHarness(t)
	exactLedger(t, h.st)
	ctx := context.Background()
	const id = "exact-reborn-under-claim"
	repo := exactBankedRun(t, h, id)
	boundA, a, err := store.ObserveRun(ctx, h.st, id)
	if err != nil {
		t.Fatal(err)
	}
	main := strings.TrimSpace(gittest.Run(t, repo, "rev-parse", "main"))
	var b *store.Run
	h.s.cfg.Store = successorAfterClaimStore{FilesystemRunStore: h.st, bear: func(id string) {
		if b != nil {
			t.Fatalf("fixture: run %s was claimed twice", id)
		}
		if err := h.st.DeleteRun(boundA, id); err != nil {
			t.Fatalf("fixture: delete %s: %v", id, err)
		}
		if _, err := h.st.PruneDeletionMarkers(ctx, time.Now().Add(time.Hour)); err != nil {
			t.Fatalf("fixture: prune the deletion marker of %s: %v", id, err)
		}
		_, b = exactRunAs(t, ctx, h.st, store.Run{ID: id, WorkflowName: "wf"}, func(r *store.Run) {
			r.Status = store.RunStatusFinished
			r.Worktree, r.RepoRoot, r.WorkDir = a.Worktree, a.RepoRoot, a.WorkDir
			r.FinalBranch, r.FinalCommit = a.FinalBranch, a.FinalCommit
			r.MergeStrategy, r.AutoMerge = a.MergeStrategy, a.AutoMerge
		})
	}}
	merges := &mergeAttemptStore{FilesystemRunStore: h.st}
	h.s.runs = newTestRunviewService(t, "", runview.WithLogger(iterlog.Nop()), runview.WithStore(merges))

	h.s.routeOutcomeOffer(ctx, id)

	if b == nil {
		t.Fatal("fixture: no successor was born under the claim")
	}
	if b.BirthID == a.BirthID || b.Status != a.Status || b.OutcomeSeq != a.OutcomeSeq || b.MergeStatus == store.MergeStatusMerged {
		t.Fatalf("fixture: decided run birth %q %s episode %d; successor birth %q %s episode %d merge_status %q; want another birth, finished on the same episode, not merged",
			a.BirthID, a.Status, a.OutcomeSeq, b.BirthID, b.Status, b.OutcomeSeq, b.MergeStatus)
	}
	if _, _, err := store.ObserveRunFrom(boundA, h.st, id); !errors.Is(err, store.ErrRunDataIdentityChanged) {
		t.Fatalf("fixture: the door's read of the successor under the decided run's binding = %v, want ErrRunDataIdentityChanged", err)
	}
	if n := merges.observed.Load(); n != 0 {
		t.Fatalf("the router attempted the merge (%d observation(s) of the run) of a successor born under the ID after its decision; want it read as moved", n)
	}
	if head := strings.TrimSpace(gittest.Run(t, repo, "rev-parse", "main")); head != main {
		t.Fatalf("a successor born under the claim was merged: main %s -> %s", main, head)
	}
}

// TestRunOutcomeSpineStampsAnEndedExactRun: the spine stamps the schedule an
// ended Exact run reports to (TestRunOutcomeSpineSweepStampsASilentTerminal).
func TestRunOutcomeSpineStampsAnEndedExactRun(t *testing.T) {
	f := newSpineFixture(t)
	rs := f.srv.runs.RunStore()
	exactLedger(t, rs)
	ctx := context.Background()
	const scheduleID, tenantID, runID = "sched-exact", "tenant-A", "run-exact-outcome"
	f.seedSchedule(t, scheduleID, tenantID)
	exactRunAs(t, store.WithTenant(ctx, tenantID), rs, store.Run{
		ID: runID, WorkflowName: "feed-watch", TenantID: tenantID,
		Source: &store.RunSource{Kind: store.RunSourceKindSchedule, ScheduleID: scheduleID},
	}, func(r *store.Run) { r.Status, r.Error = store.RunStatusFailed, "boom" })

	f.srv.stampRunOutcome(ctx, runID, time.Time{})

	got, err := f.sched.Get(ctx, scheduleID)
	if err != nil {
		t.Fatal(err)
	}
	if got.LastRunID != runID || got.LastRunStatus != string(store.RunStatusFailed) || got.LastRunError != "boom" {
		t.Fatalf("the schedule an ended Exact run reports to: last run %q status %q error %q; want %q failed \"boom\"", got.LastRunID, got.LastRunStatus, got.LastRunError, runID)
	}
}

// TestRunOutcomeSpineIsSilentOnADeletionBegun: the door answers a run whose
// deletion began (its marker beside its record) with ErrRunDeleted, where a
// load still read it. The spine reads that as the purge it is silent on: it
// stamps nothing and logs no load failure.
func TestRunOutcomeSpineIsSilentOnADeletionBegun(t *testing.T) {
	f := newSpineFixture(t)
	var logged bytes.Buffer
	f.srv.logger = iterlog.New(iterlog.LevelWarn, &logged)
	rs := f.srv.runs.RunStore()
	fs, ok := rs.(*store.FilesystemRunStore)
	if !ok {
		t.Fatalf("fixture: the spine's run store is %T, want the filesystem store", rs)
	}
	exactLedger(t, rs)
	ctx := context.Background()
	const scheduleID, tenantID, runID = "sched-deleted", "tenant-A", "run-deletion-begun"
	f.seedSchedule(t, scheduleID, tenantID)
	exactRunAs(t, store.WithTenant(ctx, tenantID), rs, store.Run{
		ID: runID, WorkflowName: "feed-watch", TenantID: tenantID,
		Source: &store.RunSource{Kind: store.RunSourceKindSchedule, ScheduleID: scheduleID},
	}, func(r *store.Run) { r.Status, r.Error = store.RunStatusFailed, "boom" })
	marker := filepath.Join(fs.Root(), "runs", runID, store.FSRunDeletionMarker)
	if err := os.WriteFile(marker, []byte(time.Now().UTC().Format(time.RFC3339Nano)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.ObserveRun(ctx, rs, runID, store.LockFreeObservation()); !errors.Is(err, store.ErrRunDeleted) {
		t.Fatalf("fixture: the door's read of a run whose deletion began = %v, want ErrRunDeleted", err)
	}

	f.srv.stampRunOutcome(ctx, runID, time.Time{})

	if strings.Contains(logged.String(), "load run "+runID) {
		t.Fatalf("the spine logged the read of a run whose deletion began as a load failure:\n%s", logged.String())
	}
	got, err := f.sched.Get(ctx, scheduleID)
	if err != nil {
		t.Fatal(err)
	}
	if got.LastRunID != "" {
		t.Fatalf("the spine stamped run %q, whose deletion began, on its schedule; want nothing stamped", got.LastRunID)
	}
}

// TestRunIsStoppableReadsAnExactRun: the closed-PR stop leaves an ended Exact
// run alone (a refused read fails open to "stoppable") and stops a parked one
// whose retry is armed.
func TestRunIsStoppableReadsAnExactRun(t *testing.T) {
	ctx := context.Background()
	rs := newExactFSStore(t)
	s := &Server{cfg: Config{Store: rs}}
	exactRunAs(t, ctx, rs, store.Run{ID: "run-ended", WorkflowName: "review_pr"}, func(r *store.Run) { r.Status = store.RunStatusFinished })
	exactRunAs(t, ctx, rs, store.Run{ID: "run-parked", WorkflowName: "review_pr"}, armedRetry)

	if s.runIsStoppable(ctx, "run-ended") {
		t.Fatal("runIsStoppable of an ended Exact run = true, want false: a stop reason written onto a finished review says something false about it")
	}
	if !s.runIsStoppable(ctx, "run-parked") {
		t.Fatal("runIsStoppable of a parked Exact run with an armed retry = false, want true")
	}
}

// TestHandoffRendersAnEndedExactProducer: the hand-off walk renders the review
// an ended Exact producer run wrote, read under the context the door bound to
// that run (TestHandoff_AnUntrustedRunsReviewSeedsNobody's trusted control).
func TestHandoffRendersAnEndedExactProducer(t *testing.T) {
	ctx := context.Background()
	s := newBotMetadataTeamServer(t)
	rs := newExactFSStore(t)
	s.cfg.Store = rs
	s.runs = newTestRunviewService(t, "", runview.WithStore(rs))
	const prURL = "https://forge.example/acme/widgets/-/merge_requests/101"
	tctx := store.WithTenant(ctx, "t1")
	bound, run := exactRunAs(t, tctx, rs, store.Run{
		ID: "run-review-exact", WorkflowName: "reviewer-bot", BotID: "reviewer-bot", TenantID: "t1",
		BotSourceTenant: "t1", BotSourceTier: store.BotSourceTierTeam, Trust: store.RunTrustDefault,
		Inputs: map[string]any{"pr_url": prURL},
	}, func(r *store.Run) { r.Status = store.RunStatusFinished })
	if err := rs.WriteArtifact(bound, &store.Artifact{RunID: run.ID, NodeID: "publish_fork", Data: map[string]any{
		"total_findings": 1,
		"findings": []any{map[string]any{
			"severity": "high", "category": "correctness", "title": "off-by-one", "file": "a.go",
		}},
	}}); err != nil {
		t.Fatal(err)
	}

	got := s.realWebhookHandoff(ctx, webhooks.Config{ID: "wh-1", TenantID: "t1"}, bundle.HandoffKindReview, handoffQuery{PRURL: prURL})
	if !strings.Contains(got, "off-by-one") {
		t.Fatalf("the review of an ended Exact producer run was not handed over (seed %q)", got)
	}
}

// TestLaunchGateCreditsAReplacedRunUnderAnotherRunsBinding: a launch admitted
// under a context bound to Exact run A, which replaces run B running on the
// same team, at the cap: B's slot is credited, whether B is Exact or legacy,
// and the launch is allowed (#4394 item 7).
func TestLaunchGateCreditsAReplacedRunUnderAnotherRunsBinding(t *testing.T) {
	ctx := store.WithIdentity(context.Background(), "t1", "u1")
	rs, err := store.New(t.TempDir(), store.WithLogger(iterlog.Nop()))
	if err != nil {
		t.Fatal(err)
	}
	const legacyB = "run-b-legacy"
	if _, err := rs.CreateRun(ctx, legacyB, "wf", nil); err != nil {
		t.Fatal(err)
	}
	r, err := rs.LoadRun(ctx, legacyB)
	if err != nil {
		t.Fatal(err)
	}
	r.TenantID, r.Status = "t1", store.RunStatusRunning
	if err := rs.SaveRun(ctx, r); err != nil {
		t.Fatal(err)
	}
	exactLedger(t, rs)
	boundA, _ := exactRunAs(t, ctx, rs, store.Run{ID: "run-a", WorkflowName: "wf", TenantID: "t1"}, nil)
	const exactB = "run-b-exact"
	exactRunAs(t, ctx, rs, store.Run{ID: exactB, WorkflowName: "wf", TenantID: "t1"}, func(r *store.Run) { r.Status = store.RunStatusRunning })
	if _, legacy, err := store.ObserveRun(ctx, rs, legacyB); err != nil || legacy.DataProtocol == store.IncarnationRunData {
		t.Fatalf("fixture: run %s = %+v, %v; want a legacy run", legacyB, legacy, err)
	}

	s := &Server{cfg: Config{Store: replacementRunStore{FilesystemRunStore: rs, active: 1}}}
	for _, b := range []string{exactB, legacyB} {
		t.Run(b, func(t *testing.T) {
			if d := s.gateConcurrency(boundA, identity.Team{ID: "t1", MaxConcurrentRuns: 1}, gateFloor{}, launchSubject{ReplacingRunIDs: []string{b}}); d != nil {
				t.Fatalf("a launch under Exact run A's binding replacing running run %s at the cap was denied (%s), want its slot credited", b, d.detail)
			}
		})
	}
}

// TestWebhookRunLiveJudgesALiveExactRunLive: the re-request collapse reads a
// live Exact run as live, through runview's LoadRunCtx, which reads through
// the door.
func TestWebhookRunLiveJudgesALiveExactRunLive(t *testing.T) {
	ctx := context.Background()
	rs := newExactFSStore(t)
	s := &Server{runs: newTestRunviewService(t, "", runview.WithStore(rs))}
	exactRunAs(t, ctx, rs, store.Run{ID: "run-live", WorkflowName: "review_pr"}, func(r *store.Run) { r.Status = store.RunStatusRunning })

	if !s.webhookRunLive(ctx, "run-live") {
		t.Fatal("webhookRunLive of a running Exact run = false, want true: a re-request would relaunch a live review")
	}
}

// TestAssistantContextReadsAnExactRun: the context an assistant is handed for
// an Exact run names its failure and the node its events say failed, read under
// the binding the door returns, whatever run the caller's context is bound to.
func TestAssistantContextReadsAnExactRun(t *testing.T) {
	ctx := context.Background()
	rs := newExactFSStore(t)
	other, _ := exactRunAs(t, ctx, rs, store.Run{ID: "run-assistant", WorkflowName: "chatbot"}, nil)
	bound, _ := exactRunAs(t, ctx, rs, store.Run{ID: "run-target", WorkflowName: "wf"}, func(r *store.Run) { r.Status, r.Error = store.RunStatusFailed, "boom" })
	if _, err := rs.AppendEvent(bound, "run-target", store.Event{Type: store.EventRunFailed, NodeID: "build", Data: map[string]any{"code": "EXIT"}}); err != nil {
		t.Fatal(err)
	}
	for name, from := range map[string]context.Context{"unbound": ctx, "bound to another run": other} {
		got, err := loadAssistantRun(from, "run-target", rs)
		if err != nil || got.Error != "boom" || got.FailingNode != "build" || got.ErrorCode != "EXIT" {
			t.Fatalf("%s: the assistant's context of a failed Exact run = %+v, %v; want boom at build (EXIT)", name, got, err)
		}
	}
}

// TestMissionRewindResolvesTheSourceOfAnExactRun: a mission's rewind reads its
// Exact target: a baked bot's run resolves no stored source, and no error.
func TestMissionRewindResolvesTheSourceOfAnExactRun(t *testing.T) {
	rs := newExactFSStore(t)
	exactRunAs(t, context.Background(), rs, store.Run{ID: "run-target", WorkflowName: "wf"}, armedRetry)
	c := &assistantMissionCoordinator{server: &Server{}, runs: newTestRunviewService(t, "", runview.WithStore(rs))}

	_, _, _, release, err := c.rewindCurrentSourceAt(context.Background(), "run-target", 0, "")
	defer release()
	if err != nil {
		t.Fatalf("the source of a rewind of an Exact run: %v", err)
	}
}

// TestReconcileArmedWatchesArmsOnAnExactTarget: the sweep arms the watch a
// dropped outcome event left out on each Exact target of a card
// (TestReconcileArmedWatches_RecoversADroppedOutcomeEvent).
func TestReconcileArmedWatchesArmsOnAnExactTarget(t *testing.T) {
	ctx := context.Background()
	f := newArmFixture(t, true)
	const issueID = "native:card"
	assistant := f.assistant(t, "run-assistant", issueID)
	exactLedger(t, f.rs)
	targets := []string{"run-target-1", "run-target-2"}
	for _, id := range targets {
		exactRunAs(t, ctx, f.rs, store.Run{ID: id, WorkflowName: "worker", Source: &store.RunSource{Kind: store.RunSourceKindDispatcher, IssueID: issueID}},
			func(r *store.Run) {
				r.Status, r.CreatedAt = store.RunStatusFailed, assistant.CreatedAt.Add(time.Minute)
			})
	}

	f.coord.reconcileArmedWatches(ctx)

	for _, id := range targets {
		watches, err := f.ws.ListActiveByTarget(ctx, "", id)
		if err != nil {
			t.Fatal(err)
		}
		if len(watches) != 1 {
			t.Fatalf("the sweep armed %d watch(es) on Exact target %s, want 1", len(watches), id)
		}
	}
}

// TestPipelineAdmissionReadsAnExactLastRun: a ready ticket whose last run is a
// failed Exact one is launchable, and a ticket in progress whose Exact run
// finished is filed as done.
func TestPipelineAdmissionReadsAnExactLastRun(t *testing.T) {
	ctx := context.Background()
	rs := newExactFSStore(t)
	exactRunAs(t, ctx, rs, store.Run{ID: "run-failed", WorkflowName: "wf"}, func(r *store.Run) { r.Status = store.RunStatusFailed })
	exactRunAs(t, ctx, rs, store.Run{ID: "run-finished", WorkflowName: "wf"}, func(r *store.Run) { r.Status = store.RunStatusFinished })

	if !pipelineTicketLaunchable(ctx, rs, &native.Issue{ID: "card", State: native.StateReady, Bot: "feature-dev", LastRunID: "run-failed"}) {
		t.Fatal("a ticket whose last run is a failed Exact one is refused, want it launchable")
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
	if err := board.SetLastRun(iss.ID, "run-finished", ""); err != nil {
		t.Fatal(err)
	}
	issues, err := board.List(native.ListFilter{})
	if err != nil {
		t.Fatal(err)
	}
	newSweepTestServer().reconcileFinishedTickets(ctx, board, rs, issues)
	if got, err := board.Get(iss.ID); err != nil || got.State != native.StateDone {
		t.Fatalf("a ticket whose Exact run finished = %+v, %v; want it filed as done", got, err)
	}
}

// TestDLQReplayReadsAnExactRunAtBothReads: the replay of a queued Exact run is
// admitted on the handler's read and on the dispatch's recheck, made in the
// credential transaction, and the message is republished once.
func TestDLQReplayReadsAnExactRunAtBothReads(t *testing.T) {
	a, _, id, _ := platformReplicas(t)
	rs := newExactFSStore(t)
	exactRunAs(t, context.Background(), rs, store.Run{ID: "run-parked", WorkflowName: "wf"}, func(r *store.Run) { r.Status = store.RunStatusQueued })
	q := &parkedQueue{fakeDLQQueue: newFakeDLQQueue()}
	a.cfg.Store, a.queue = rs, q
	q.park(7, "run-parked", "failure")

	r := httptest.NewRequestWithContext(dispatchContext(t, id), http.MethodPost, "/api/admin/dlq/7", nil)
	r.SetPathValue("seq", "7")
	rec := httptest.NewRecorder()
	a.handleDLQReplay(rec, r)
	if rec.Code != http.StatusOK || len(q.republished) != 1 {
		t.Fatalf("the replay of a queued Exact run = %d %s, republished %v; want 200, republished once", rec.Code, rec.Body, q.republished)
	}
}

// TestRetrySweeperReadsAnExactRunItIsNotBoundTo: the stand-down of a probe puts
// the announced instant back on an Exact run, under the binding its read
// returned, and the attempt budget is the one the Exact run was launched with.
func TestRetrySweeperReadsAnExactRunItIsNotBoundTo(t *testing.T) {
	ctx := context.Background()
	rs := newExactFSStore(t)
	now := time.Now().UTC()
	exactRunAs(t, ctx, rs, store.Run{ID: "run-probed", WorkflowName: "wf", RetryPolicy: &store.RunRetryPolicy{MaxAttempts: 9}}, func(r *store.Run) {
		r.Status = store.RunStatusFailedResumable
		r.RetryState = probedRun("run-probed", now, now.Add(4*24*time.Hour)).RetryState
	})
	fence := &incarnationFence{RunStore: rs, runID: "run-probed"}
	s := newRetrySweeperServer(t, fence, nil)

	if !s.standDownProbedRetry(ctx, fence, "team-1", "run-probed", "admission deferred") || len(fence.writes) != 1 || fence.writes[0] != "RearmProbedRunRetry" {
		t.Fatalf("the stand-down of a probed Exact run wrote %v, want its announced instant restored", fence.writes)
	}
	if n := s.retryMaxAttempts(ctx, "run-probed"); n != 9 {
		t.Fatalf("the attempt budget of an Exact run = %d, want the 9 it was launched with", n)
	}
}

// TestDelegationCountsAnExactWorker: a delegated launch counts the Exact
// workers of its failure episode: an ended one takes attempt 1, a live one
// refuses another.
func TestDelegationCountsAnExactWorker(t *testing.T) {
	ctx := context.Background()
	rs := newExactFSStore(t)
	s := &Server{runs: newTestRunviewService(t, "", runview.WithStore(rs))}
	exactRunAs(t, ctx, rs, store.Run{ID: "run-source", WorkflowName: "wf"}, func(r *store.Run) {
		r.Status, r.Error = store.RunStatusFailed, "boom"
		r.BotOrigin = &store.BotOrigin{Kind: "git", RepoURL: "https://forge.example/acme/widgets", Commit: "abc123", ConnectionID: "c1"}
	})
	_, _, _, first, err := s.prepareRunDelegation(ctx, "run-source", "", "repair", nil)
	if err != nil || first.Attempt != 1 {
		t.Fatalf("fixture: the first delegation = %+v, %v; want attempt 1", first, err)
	}
	exactRunAs(t, ctx, rs, store.Run{ID: "run-worker-1", WorkflowName: "worker", Delegation: first}, func(r *store.Run) { r.Status = store.RunStatusFailed })
	_, _, _, second, err := s.prepareRunDelegation(ctx, "run-source", "", "repair", nil)
	if err != nil || second.Attempt != 2 {
		t.Fatalf("the delegation after an ended Exact worker = %+v, %v; want attempt 2", second, err)
	}
	exactRunAs(t, ctx, rs, store.Run{ID: "run-worker-2", WorkflowName: "worker", Delegation: second}, func(r *store.Run) { r.Status = store.RunStatusRunning })
	if _, _, _, third, err := s.prepareRunDelegation(ctx, "run-source", "", "repair", nil); err == nil || !strings.Contains(err.Error(), "run-worker-2") {
		t.Fatalf("the delegation beside a live Exact worker = %+v, %v; want it refused naming run-worker-2", third, err)
	}
}

// TestScheduleGateCountsALiveExactRun: the overlap gate counts a live Exact run
// of the schedule, through the lister the cloud gate hands it.
func TestScheduleGateCountsALiveExactRun(t *testing.T) {
	ctx := context.Background()
	rs := newExactFSStore(t)
	exactRunAs(t, store.WithTenant(ctx, "t1"), rs, store.Run{
		ID: "run-sched", WorkflowName: "wf", TenantID: "t1", Source: &store.RunSource{Kind: store.RunSourceKindSchedule, ScheduleID: "sched-1"},
	}, func(r *store.Run) { r.Status = store.RunStatusRunning })

	live := schedgate.LiveRunsForSchedule(ctx, tenantRunLister{s: rs, tenantID: "t1", actor: "a"}, "sched-1", iterlog.Nop())
	if len(live) != 1 || live[0] != "run-sched" {
		t.Fatalf("the live runs of a schedule whose Exact run is running = %v, want run-sched: a second one would overlap it", live)
	}
}

// TestBoardMCPGrantIsMintedFromAnExactRun: a node of an Exact run is granted
// its tenant, its trust and its workspace, in cloud mode and in local mode.
func TestBoardMCPGrantIsMintedFromAnExactRun(t *testing.T) {
	rs := newExactFSStore(t)
	exactRunAs(t, store.WithTenant(context.Background(), "t1"), rs, store.Run{ID: "run-node", WorkflowName: "wf", TenantID: "t1", Trust: store.RunTrustDefault},
		func(r *store.Run) { r.Status, r.WorkDir = store.RunStatusRunning, "/work/issue-1" })
	for _, mode := range []string{"cloud", ""} {
		s := &Server{cfg: Config{Mode: mode}, boardMCPTokens: NewBoardMCPTokenRegistry(), logger: iterlog.Nop()}
		g, ok := s.boardMCPTokens.Lookup(mintBoardMCPToken(t, s, rs, "run-node"))
		if !ok || g.TenantID != "t1" || !g.TrustStated || g.WorkDir != "/work/issue-1" {
			t.Fatalf("mode %q: the grant of a node of an Exact run = %+v (%v), want its tenant, trust and workspace", mode, g, ok)
		}
	}
}

// TestWatchFanOutReachesEveryExactWatcher: each Exact run watching an issue is
// notified of its transition: the second is not read under the first's binding.
func TestWatchFanOutReachesEveryExactWatcher(t *testing.T) {
	ctx := context.Background()
	rs := newExactFSStore(t)
	const issue = "native:card-1"
	bounds := map[string]context.Context{}
	for _, id := range []string{"run-watcher-1", "run-watcher-2"} {
		bounds[id], _ = exactRunAs(t, ctx, rs, store.Run{ID: id, WorkflowName: "wf"}, func(r *store.Run) {
			r.Status, r.WatchedIssueIDs = store.RunStatusRunning, []string{issue}
		})
	}
	ns, err := native.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ns.Close() })
	wc := &watchCoordinator{runs: newTestRunviewService(t, "", runview.WithStore(rs)), native: ns, logger: iterlog.Nop()}

	wc.fanOut(native.Event{Type: native.EvtIssueState, IssueID: issue, Payload: map[string]any{"from": "todo", "to": "doing"}})

	for id, bound := range bounds {
		msgs, err := rs.ListQueuedMessages(bound, id)
		if err != nil || len(msgs) != 1 || !strings.Contains(msgs[0].Text, issue) {
			t.Fatalf("Exact watcher %s got %+v, %v; want one notification naming %s", id, msgs, err, issue)
		}
	}
}
