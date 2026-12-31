package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/server/cloudpublisher"
	"github.com/iterion-cloud/iterion/pkg/store"
	mongostore "github.com/iterion-cloud/iterion/pkg/store/mongo"
)

const cancelReplaySource = `tool a:
  command: "true"

tool b:
  command: "true"

workflow w:
  worktree: none
  sandbox: none
  entry: a
  a -> b
  b -> done
`

// cancelReplay is a run cancelled by the real publisher while its execution
// held a live grant. Only the queue and the cancel signal are replaced.
type cancelReplay struct {
	srv       *Server
	st        *store.FilesystemRunStore
	id, path  string
	published []*queue.RunMessage
}

func newCancelReplay(t *testing.T, beforeCancel func(*cancelReplay)) *cancelReplay {
	t.Helper()
	ctx := context.Background()
	h := &cancelReplay{srv: newQueueOutageHTTPTestServer(t), id: "run-cancel-replay"}
	st, err := store.New(h.srv.cfg.StoreDir)
	if err != nil {
		t.Fatal(err)
	}
	h.st, h.path = st, filepath.Join(h.srv.cfg.WorkDir, "w.bot")
	if err := os.WriteFile(h.path, []byte(cancelReplaySource), 0o644); err != nil {
		t.Fatal(err)
	}
	_, hash, err := runview.CompileWorkflowFromSource(h.path, cancelReplaySource, "", store.RunTrustDefault)
	if err != nil {
		t.Fatal(err)
	}
	pub := cloudpublisher.NewForTesting(cloudpublisher.Config{Store: st}, func(_ context.Context, m *queue.RunMessage) error {
		h.published = append(h.published, m)
		return nil
	})
	pub.SetCancelForTesting(func(string, store.LeaseIdentity) error { return nil })
	h.srv.runs = newTestRunviewService(t, h.srv.cfg.StoreDir, runview.WithStore(st), runview.WithLaunchPublisher(pub))
	if _, err := st.CreateRun(ctx, h.id, "w", nil); err != nil {
		t.Fatal(err)
	}
	r := h.load(t)
	r.FilePath, r.WorkflowSource, r.WorkflowHash, r.Status = h.path, cancelReplaySource, hash, store.RunStatusQueued
	if err := st.SaveRun(ctx, r); err != nil {
		t.Fatal(err)
	}
	r = h.load(t)
	if _, ok, err := st.AcquireRunExecutionIf(ctx, h.id, store.RunExecutionExpectation{Status: r.Status, Version: r.CASVersion, Epoch: r.ExecutionEpoch, QueuedAt: r.QueuedAt}, store.ExecutionStart); err != nil || !ok {
		t.Fatalf("acquire: %v %v", ok, err)
	}
	if err := st.SaveCheckpoint(ctx, h.id, &store.Checkpoint{NodeID: "a", Outputs: map[string]map[string]any{"a": {}}}); err != nil {
		t.Fatal(err)
	}
	if beforeCancel != nil {
		beforeCancel(h)
	}
	if code, body := h.post(t, "cancel", "", h.srv.handleCancelRun); code != http.StatusAccepted {
		t.Fatalf("cancel: %d %v", code, body)
	}
	return h
}

func (h *cancelReplay) load(t *testing.T) *store.Run {
	t.Helper()
	r, err := h.st.LoadRun(context.Background(), h.id)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func (h *cancelReplay) post(t *testing.T, verb, body string, handler http.HandlerFunc) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/runs/"+h.id+"/"+verb, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.SetPathValue("id", h.id)
	rec := httptest.NewRecorder()
	handler(rec, req)
	out := map[string]any{}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("%s: %v in %q", verb, err, rec.Body.String())
	}
	return rec.Code, out
}

func (h *cancelReplay) resume(t *testing.T, body string) (int, map[string]any) {
	t.Helper()
	return h.post(t, "resume", body, h.srv.handleResumeRun)
}

// One --force accepts every loss at once, so the refusal it answers names
// each of them, beside the stable code and the remedy a client acts on.
func TestCancelledReplayRefusalNamesEveryLossForceAccepts(t *testing.T) {
	const (
		sourceLoss   = "workflow source has also changed"
		lineageLoss  = "copy-based sandbox"
		contractLoss = "artifact contract has also changed"
		approvalLoss = "approved tool may have run"
	)
	edit := func(t *testing.T, h *cancelReplay) {
		edited := strings.Replace(cancelReplaySource, "tool b:\n  command: \"true\"", "tool b:\n  command: \"echo edited\"", 1)
		if err := os.WriteFile(h.path, []byte(edited), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	share := func(t *testing.T, h *cancelReplay) {
		ctx := context.Background()
		r := h.load(t)
		r.ParentRunID = "run-parent"
		if err := h.st.SaveRun(ctx, r); err != nil {
			t.Fatal(err)
		}
		if _, err := h.st.AppendEvent(ctx, h.id, store.Event{Type: store.EventSandboxShared, RunID: h.id, Data: map[string]any{"adopted": true, "copy_based": true, "parent_run": "run-parent"}}); err != nil {
			t.Fatal(err)
		}
	}
	contract := func(t *testing.T, h *cancelReplay) {
		ctx := context.Background()
		r := h.load(t)
		r.ExecutionContext = &store.ExecutionContext{Version: 1, Policy: store.ContextPolicyEnforce}
		r.Checkpoint.ArtifactRevisions = map[string]store.ArtifactRevisionRef{"plan": {NodeID: "a", Version: 0}}
		if err := h.st.SaveRun(ctx, r); err != nil {
			t.Fatal(err)
		}
		if err := h.st.WriteArtifact(ctx, &store.Artifact{RunID: h.id, NodeID: "a", Data: map[string]any{"value": "old"},
			Contract: &store.ArtifactContract{LogicalRef: "plan", ProducerNode: "a"}}); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name         string
		beforeCancel func(*testing.T, *cancelReplay)
		afterCancel  func(*testing.T, *cancelReplay)
		names        []string
	}{
		{name: "the cancel alone"},
		{name: "source", afterCancel: edit, names: []string{sourceLoss}},
		{name: "lineage", afterCancel: share, names: []string{lineageLoss}},
		{name: "source and lineage", afterCancel: func(t *testing.T, h *cancelReplay) { edit(t, h); share(t, h) }, names: []string{sourceLoss, lineageLoss}},
		{name: "artifact contract", afterCancel: contract, names: []string{contractLoss}},
		{name: "source and artifact contract", afterCancel: func(t *testing.T, h *cancelReplay) { edit(t, h); contract(t, h) }, names: []string{sourceLoss, contractLoss}},
		{name: "approval", beforeCancel: spendCancelReplayApproval, names: []string{approvalLoss}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newCancelReplay(t, func(h *cancelReplay) {
				if tc.beforeCancel != nil {
					tc.beforeCancel(t, h)
				}
			})
			if tc.afterCancel != nil {
				tc.afterCancel(t, h)
			}
			code, body := h.resume(t, `{}`)
			if code != http.StatusBadRequest || body["error_code"] != ambiguousEffectErrorCode || body["hint"] == nil || len(h.published) != 0 {
				t.Fatalf("plain resume: %d %v published=%d, want a typed refusal with its remedy", code, body, len(h.published))
			}
			message, _ := body["error"].(string)
			if !strings.Contains(message, "cancellation revoked an active execution") {
				t.Errorf("the cancel is not named: %s", message)
			}
			for _, loss := range []string{sourceLoss, lineageLoss, contractLoss, approvalLoss} {
				want := false
				for _, name := range tc.names {
					want = want || name == loss
				}
				if strings.Contains(message, loss) != want {
					t.Errorf("%q named=%v, want %v: %s", loss, !want, want, message)
				}
			}
			if code, body := h.resume(t, `{"force":true}`); code != http.StatusAccepted || len(h.published) != 1 {
				t.Fatalf("forced resume: %d %v published=%d", code, body, len(h.published))
			}
		})
	}
}

// spendCancelReplayApproval leaves an approved tool call dispatched, with no
// durable continuation, when the cancel lands.
func spendCancelReplayApproval(t *testing.T, h *cancelReplay) {
	t.Helper()
	ctx := context.Background()
	owner := store.RunExecutionAuthority{RunID: h.id, Epoch: h.load(t).ExecutionEpoch}
	if err := h.st.PauseRun(store.WithModelCheckpointOwner(ctx, owner), h.id, &store.Checkpoint{NodeID: "b", InteractionID: "choice", Outputs: map[string]map[string]any{"a": {}}}); err != nil {
		t.Fatal(err)
	}
	r := h.load(t)
	claim := store.ToolApprovalClaim{InteractionID: "choice", Token: "one"}
	claimCtx := store.WithResumeExecutionClaim(ctx, store.ResumeExecutionClaim{ExpectedEpoch: r.ExecutionEpoch, NextEpoch: store.NewExecutionEpoch()})
	if ok, err := h.st.ClaimToolApprovalResume(claimCtx, h.id, claim, r.Status, r.CASVersion); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	if ok, err := h.st.SpendToolApproval(ctx, h.id, claim); err != nil || !ok {
		t.Fatalf("spend: %v %v", ok, err)
	}
}

// The usage window parks an acknowledged resume before any engine claims it:
// the retry sweeper re-drives it on that acknowledgement, without forcing.
func TestAcknowledgedReplayParkedUnclaimedIsRetried(t *testing.T) {
	for _, tc := range []struct {
		name   string
		before func(*testing.T, *cancelReplay)
	}{{"cancel", nil}, {"cancel and approval", spendCancelReplayApproval}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			h := newCancelReplay(t, func(h *cancelReplay) {
				if tc.before != nil {
					tc.before(t, h)
				}
			})
			if code, body := h.resume(t, `{"force":true}`); code != http.StatusAccepted {
				t.Fatalf("forced resume: %d %v", code, body)
			}
			if ok, err := h.st.UpdateRunOutcome(ctx, h.id, store.RunStatusFailedResumable, "the usage window is closed (not started)",
				store.RunOutcomeMeta{Code: store.FailureUsageLimitBlocked, Continuation: store.ContinuationRetryArmed}, []store.RunStatus{store.RunStatusQueued}); err != nil || !ok {
				t.Fatalf("park: %v %v", ok, err)
			}
			h.published = nil
			retries := newFakeRetryStore()
			retries.claimWins[h.id], retries.loadRun[h.id] = true, h.load(t)
			sweeper := newRetrySweeperServer(t, retries, h.srv.runs)
			ref := dueRef(h.id, time.Now().UTC().Add(-time.Minute))
			ref.FilePath = h.path
			sweeper.sweepDueRetries(ctx, &fakeRetryLister{refs: []mongostore.RetryDueRef{ref}}, h.srv.runs, time.Now().UTC())
			if len(h.published) != 1 || len(retries.abandoned) != 0 {
				t.Fatalf("published=%d abandoned=%v, want the acknowledged replay re-driven", len(h.published), retries.abandoned)
			}
			if h.published[0].Resume.Force {
				t.Fatal("the sweeper forced")
			}
		})
	}
}

// pauseCancelReplayForChat parks the running run at an ordinary question.
func pauseCancelReplayForChat(t *testing.T, h *cancelReplay) {
	t.Helper()
	owner := store.RunExecutionAuthority{RunID: h.id, Epoch: h.load(t).ExecutionEpoch}
	if err := h.st.PauseRun(store.WithModelCheckpointOwner(context.Background(), owner), h.id, &store.Checkpoint{NodeID: "b", InteractionID: "chat-1", Outputs: map[string]map[string]any{"a": {}}}); err != nil {
		t.Fatal(err)
	}
}

// Once the accepted replay is claimed, the consent is spent and settled: the
// run's next ordinary question takes a plain answer.
func TestAnAnswerAfterAnAcceptedReplayNeedsNoForce(t *testing.T) {
	ctx := context.Background()
	h := newCancelReplay(t, func(h *cancelReplay) { spendCancelReplayApproval(t, h) })
	if code, body := h.resume(t, `{"force":true}`); code != http.StatusAccepted {
		t.Fatalf("forced resume: %d %v", code, body)
	}
	r := h.load(t)
	if _, ok, err := h.st.AcquireRunExecutionIf(ctx, h.id, store.RunExecutionExpectation{Status: r.Status, Version: r.CASVersion, Epoch: r.ExecutionEpoch, QueuedAt: r.QueuedAt}, store.ExecutionResume); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	pauseCancelReplayForChat(t, h)
	h.published = nil
	if code, body := h.resume(t, `{"answers":{"message":"hello"}}`); code != http.StatusAccepted || len(h.published) != 1 {
		t.Fatalf("plain answer: %d %v published=%d", code, body, len(h.published))
	}
}

// answer-human resumes the run it answers, and reports that resume's refusal
// as the resume route does: a stable code and a remedy, never a server error.
func TestAnswerHumanReportsTheResumeRefusal(t *testing.T) {
	const answer = `{"answers":{"message":"hello"}}`
	for _, tc := range []struct {
		name, code string
		arrange    func(*testing.T, *cancelReplay)
	}{
		{"replay", ambiguousEffectErrorCode, func(t *testing.T, h *cancelReplay) {
			r := h.load(t)
			claim := store.ToolApprovalClaim{InteractionID: "chat-1", Token: "one"}
			claimCtx := store.WithResumeExecutionClaim(t.Context(), store.ResumeExecutionClaim{ExpectedEpoch: r.ExecutionEpoch, NextEpoch: store.NewExecutionEpoch()})
			if ok, err := h.st.ClaimToolApprovalResume(claimCtx, h.id, claim, r.Status, r.CASVersion); err != nil || !ok {
				t.Fatalf("claim: %v %v", ok, err)
			}
			if ok, err := h.st.SpendToolApproval(t.Context(), h.id, claim); err != nil || !ok {
				t.Fatalf("spend: %v %v", ok, err)
			}
			pauseCancelReplayForChat(t, h)
		}},
		{"source", workflowSourceChangedErrorCode, func(t *testing.T, h *cancelReplay) {
			if err := os.WriteFile(h.path, []byte(strings.Replace(cancelReplaySource, "tool b:\n  command: \"true\"", "tool b:\n  command: \"echo edited\"", 1)), 0o644); err != nil {
				t.Fatal(err)
			}
		}},
		{"scratch", scratchNotPortableErrorCode, loseCancelReplayScratch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			newCancelReplay(t, func(h *cancelReplay) {
				pauseCancelReplayForChat(t, h)
				tc.arrange(t, h)
				code, body := h.post(t, "answer-human", answer, h.srv.handleAnswerHuman)
				if code != http.StatusBadRequest || body["error_code"] != tc.code {
					t.Errorf("answer-human: %d %v, want 400 %s", code, body, tc.code)
				}
				resumed, same := h.resume(t, answer)
				if resumed != code || same["error_code"] != body["error_code"] || same["hint"] != body["hint"] {
					t.Errorf("resume answers %d %v, answer-human %d %v", resumed, same, code, body)
				}
			})
		})
	}
}

func loseCancelReplayScratch(t *testing.T, h *cancelReplay) {
	t.Helper()
	if _, err := h.st.AppendEvent(t.Context(), h.id, store.Event{Type: store.EventSandboxScratchBanked, RunID: h.id, Data: map[string]any{
		"banked": false, "empty": false, "reason": "the scratch compresses past the 256 MiB cap",
	}}); err != nil {
		t.Fatal(err)
	}
}

// Two consents, one refusal: the scratch's loss, which --force never accepts,
// is refused first and names the replay, and each consent given alone is told
// to keep itself while it adds the other.
func TestAReplayAndALostScratchAreAskedForTogether(t *testing.T) {
	h := newCancelReplay(t, nil)
	loseCancelReplayScratch(t, h)
	const replay = "may run again"
	for _, tc := range []struct {
		body, code, hint string
		needsForce       bool
	}{
		{`{}`, scratchNotPortableErrorCode, "--force accepts that replay", true},
		{`{"force":true}`, scratchNotPortableErrorCode, "keep --force, which accepts that replay", false},
		{`{"accept_scratch_loss":true}`, ambiguousEffectErrorCode, "resume with --force", false},
	} {
		code, body := h.resume(t, tc.body)
		message, _ := body["error"].(string)
		hint, _ := body["hint"].(string)
		if code != http.StatusBadRequest || body["error_code"] != tc.code || !strings.Contains(hint, tc.hint) || (body["also_needs_force"] == true) != tc.needsForce {
			t.Errorf("%s: %d %v, want %s with hint %q", tc.body, code, body, tc.code, tc.hint)
		}
		if tc.code == scratchNotPortableErrorCode && !strings.Contains(message, replay) {
			t.Errorf("%s: the scratch's refusal does not name the replay: %s", tc.body, message)
		}
	}
	if code, body := h.resume(t, `{"force":true,"accept_scratch_loss":true}`); code != http.StatusAccepted || len(h.published) != 1 {
		t.Fatalf("both consents: %d %v published=%d", code, body, len(h.published))
	}
}

// A loss that cannot be read is not one to accept: the operator would consent
// to what nobody named.
func TestAnUnreadLossIsNotOfferedToForce(t *testing.T) {
	unread := errors.New("event log unavailable")
	for _, tc := range []struct {
		name  string
		store func(*store.FilesystemRunStore) store.RunStore
	}{
		{"scratch", func(st *store.FilesystemRunStore) store.RunStore { return unscannedEvents{st, unread} }},
		{"lineage", func(st *store.FilesystemRunStore) store.RunStore { return unloadedEvents{st, unread} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newCancelReplay(t, nil)
			r := h.load(t)
			r.ParentRunID = "run-parent"
			if err := h.st.SaveRun(t.Context(), r); err != nil {
				t.Fatal(err)
			}
			h.srv.runs = newTestRunviewService(t, h.srv.cfg.StoreDir, runview.WithStore(tc.store(h.st)))
			code, body := h.resume(t, `{}`)
			message, _ := body["error"].(string)
			if code == http.StatusAccepted || body["error_code"] == ambiguousEffectErrorCode || body["hint"] != nil || !strings.Contains(message, unread.Error()) {
				t.Fatalf("plain resume: %d %v, want the read error and no offer", code, body)
			}
		})
	}
}

// unscannedEvents and unloadedEvents each fail one way of reading the log: the
// scratch is judged on a scan, the lineage on a load.
type unscannedEvents struct {
	*store.FilesystemRunStore
	err error
}

func (s unscannedEvents) ScanEvents(context.Context, string, func(*store.Event) bool) error {
	return s.err
}

type unloadedEvents struct {
	*store.FilesystemRunStore
	err error
}

func (s unloadedEvents) LoadEvents(context.Context, string) ([]*store.Event, error) {
	return nil, s.err
}

// Cancel, rewind to a named node, resume: the rewind is the consent, and an
// edited source is still the next thing asked about.
func TestRewindSettlesACancelledReplay(t *testing.T) {
	ctx := context.Background()
	h := newCancelReplay(t, nil)
	if _, err := h.srv.runs.Rewind(ctx, runview.RewindSpec{RunID: h.id, NodeID: "a", RestoreScope: runview.RestoreScopeNone}); err != nil {
		t.Fatalf("rewind: %v", err)
	}
	if code, body := h.resume(t, `{}`); code != http.StatusAccepted || len(h.published) != 1 {
		t.Fatalf("plain resume after a rewind: %d %v published=%d", code, body, len(h.published))
	}
}
