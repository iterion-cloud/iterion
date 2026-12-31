//go:build iterion_exact

package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

// The tests of this file hold the process-wide exact-births grant: none calls
// t.Parallel (storetest.GrantExactBirths).

// exactForkServer is the launch-audit server over a filesystem store whose
// birth policy births Exact: the test grant and an applied exact-births
// ledger. seed runs before the ledger is applied, so a run it creates is born
// legacy.
func exactForkServer(t *testing.T, seed func(ctx context.Context, rs *store.FilesystemRunStore)) (*Server, *store.FilesystemRunStore, context.Context) {
	t.Helper()
	storetest.RequireIncarnation(t)
	storetest.GrantExactBirths(t)
	s, rs, ctx := newLaunchAuditServer(t, &countingPublisher{})
	if seed != nil {
		seed(ctx, rs)
	}
	storetest.SetExactBirthsLedger(t, rs, store.ExactBirthsApplied)
	return s, rs, ctx
}

// birthExactRun births launch on rs, whose policy births Exact, through the
// birth port from its launch preimage, and fails unless it is born Exact ×
// Incarnation.
func birthExactRun(t *testing.T, ctx context.Context, rs store.RunStore, launch store.Run) *store.Run {
	t.Helper()
	preimage, err := store.FreezeRunLaunch(ctx, &launch)
	if err != nil {
		t.Fatal(err)
	}
	born, err := store.PrepareRunInvocation(ctx, rs, store.LaunchBirthInvocation{Preimage: preimage})
	if err != nil {
		t.Fatal(err)
	}
	if format, protocol := store.ExactBirths.Binding(); store.ValueFormat(born.Run.FormatVersion) != format || born.Run.DataProtocol != protocol {
		t.Fatalf("fixture: run %s is born format %d × protocol %d, want Exact × Incarnation", launch.ID, born.Run.FormatVersion, born.Run.DataProtocol)
	}
	return born.Run
}

// postFork posts the fork of parentID at node review to the handler, under
// ctx.
func postFork(s *Server, ctx context.Context, parentID string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/api/runs/"+parentID+"/fork", strings.NewReader(`{"node_id":"review"}`)).WithContext(ctx)
	r.SetPathValue("id", parentID)
	rec := httptest.NewRecorder()
	s.handleForkRun(rec, r)
	return rec
}

// TestForkOfALegacyRunAnswersConflictWithTheRelaunch: POST
// /api/runs/{id}/fork of a legacy run on a store that births Exact runs,
// refused by the fork itself (ADR-181 D5b, runview.ErrForkOfLegacyRun),
// answers 409 with the refusal's message, read bare under the handler's own
// "fork:" prefix, which tells the operator to relaunch, never the redacted 500
// of a server fault.
func TestForkOfALegacyRunAnswersConflictWithTheRelaunch(t *testing.T) {
	const parentID = "run-legacy-parent"
	s, _, ctx := exactForkServer(t, func(ctx context.Context, rs *store.FilesystemRunStore) {
		if _, err := rs.CreateRun(ctx, parentID, "wf", nil); err != nil {
			t.Fatal(err)
		}
	})
	rec := postFork(s, ctx, parentID)
	body := rec.Body.String()
	if rec.Code != http.StatusConflict || !strings.Contains(body, "fork: "+runview.ErrForkOfLegacyRun.Error()+": run "+parentID) || !strings.Contains(body, "relaunch its workflow instead of forking it") {
		t.Fatalf("fork of a legacy run on a store that births Exact runs: HTTP %d %s; want 409 with the fork's refusal and the relaunch it names", rec.Code, body)
	}
}

// TestForkOfAPinnedRunOnANonCloningArmAnswersConflictWithTheRelaunch: POST
// /api/runs/{id}/fork of an Exact run carrying a commit pin on its local arm,
// whose child would inherit the pin with no clone to certify it, is the
// fork's typed refusal (runview.ErrForkWithoutClone): 409 with the message,
// which tells the operator to relaunch, never the redacted 500 of a server
// fault.
func TestForkOfAPinnedRunOnANonCloningArmAnswersConflictWithTheRelaunch(t *testing.T) {
	const parentID = "run-pinned-parent"
	s, rs, ctx := exactForkServer(t, nil)
	birthExactRun(t, ctx, rs, store.Run{ID: parentID, WorkflowName: "wf", RepoSHAExpected: "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"})
	rec := postFork(s, ctx, parentID)
	body := rec.Body.String()
	if rec.Code != http.StatusConflict || !strings.Contains(body, "fork: "+runview.ErrForkWithoutClone.Error()+": run "+parentID) || !strings.Contains(body, "relaunch it instead of forking it") {
		t.Fatalf("fork of a pinned Exact run on its local arm: HTTP %d %s; want 409 with the fork's refusal and the relaunch it names", rec.Code, body)
	}
}

// TestAnExactForkSharesItsInheritedGrant: POST /api/runs/{id}/fork of an
// Exact run holding a publish grant births an Exact child, which a bare read
// refuses (its data binding is required). The handler reads the child through
// the read door: the grant the child inherited is bound to it and shared,
// with no warning.
func TestAnExactForkSharesItsInheritedGrant(t *testing.T) {
	const parentID, token = "run-grant-parent", "grant-fork"
	s, rs, ctx := exactForkServer(t, nil)
	s.forgePublishTokens = NewForgePublishTokenRegistry()
	if err := s.forgePublishTokens.Register(token, ForgePublishGrant{TeamID: "t1", ConnectionID: "c1", Repo: "acme/widgets", RunIDs: []string{parentID}}); err != nil {
		t.Fatal(err)
	}
	parent := birthExactRun(t, ctx, rs, store.Run{ID: parentID, WorkflowName: "wf", Inputs: map[string]any{forgePublishVarToken: token}})
	parentCtx, _, err := store.ObserveRun(ctx, rs, parentID)
	if err != nil {
		t.Fatal(err)
	}
	if parked, err := rs.UpdateRunStatusIf(parentCtx, parentID, store.RunStatusCancelled, "", []store.RunStatus{parent.Status}); err != nil || !parked {
		t.Fatalf("fixture: park the parent: %v, %v", parked, err)
	}
	if err := rs.WriteTurn(parentCtx, &store.TurnCheckpoint{RunID: parentID, NodeID: "review", TurnIndex: 0, Backend: "claw"}); err != nil {
		t.Fatal(err)
	}
	out := &lockedBuffer{}
	s.logger = iterlog.New(iterlog.LevelWarn, out)
	rec := postFork(s, ctx, parentID)
	var res runview.ForkResult
	if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &res) != nil || res.NewRunID == "" {
		t.Fatalf("fork of an Exact run holding a publish grant: HTTP %d %s; want 201 with the child", rec.Code, rec.Body.String())
	}
	if _, child, err := store.ObserveRun(ctx, rs, res.NewRunID); err != nil || child.DataProtocol != parent.DataProtocol || child.FormatVersion != parent.FormatVersion {
		t.Fatalf("the fork's child %s = %+v, %v; want it born Exact as its parent", res.NewRunID, child, err)
	}
	g, ok := s.forgePublishTokens.lookup(token)
	if !ok || !g.Shared || !slices.Contains(g.RunIDs, res.NewRunID) || out.String() != "" {
		t.Fatalf("the grant the Exact fork child %s inherited = %+v (present=%v); want it bound to the child and shared, with no warning; log:\n%s", res.NewRunID, g, ok, out.String())
	}
}
