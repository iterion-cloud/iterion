package server

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// forkRefusingStore answers the fork's read of its parent with refusal, the
// way runview's Fork refuses a parent on a store that births Exact runs. The
// default build never births Exact, so the store stands in for the refusal:
// the handler's mapping of the two typed fork refusals stays held by the
// default build, which CI runs. The handler reads the refusal under Fork's
// "load parent run" wrap, and its mapping reads errors.Is either way; the
// iterion_exact lane holds the real refusals over HTTP
// (runs_control_fork_exact_test.go).
type forkRefusingStore struct {
	store.RunStore
	refusal func(id string) error
}

func (s forkRefusingStore) LoadRun(_ context.Context, id string) (*store.Run, error) {
	return nil, s.refusal(id)
}

// TestAForkRefusalAnswersConflictWithTheRelaunch: POST /api/runs/{id}/fork
// refused as the fork of a legacy run (runview.ErrForkOfLegacyRun, ADR-181
// D5b) or of a pinned run on a workspace that does not clone
// (runview.ErrForkWithoutClone) answers 409 with the refusal's message, which
// tells the operator to relaunch, never the redacted 500 of a server fault.
func TestAForkRefusalAnswersConflictWithTheRelaunch(t *testing.T) {
	for _, tc := range []struct {
		name     string
		refusal  func(id string) error
		relaunch string
	}{
		{"legacy parent", func(id string) error {
			return fmt.Errorf("%w: run %s is bound format 1 × protocol 0, and this store births format 2 × protocol 1 only: relaunch its workflow instead of forking it: %w", runview.ErrForkOfLegacyRun, id, store.ErrBirthRefused)
		}, "relaunch its workflow instead of forking it"},
		{"pinned parent without a clone", func(id string) error {
			return fmt.Errorf("%w: run %s carries a commit pin, a push allowance or a forge provider: relaunch it instead of forking it", runview.ErrForkWithoutClone, id)
		}, "relaunch it instead of forking it"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, rs, ctx := newLaunchAuditServer(t, &countingPublisher{})
			s.runs = newTestRunviewService(t, "", runview.WithStore(forkRefusingStore{RunStore: rs, refusal: tc.refusal}))
			const parentID = "run-parent"
			r := httptest.NewRequest(http.MethodPost, "/api/runs/"+parentID+"/fork", strings.NewReader(`{"node_id":"review"}`)).WithContext(ctx)
			r.SetPathValue("id", parentID)
			rec := httptest.NewRecorder()
			s.handleForkRun(rec, r)
			if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), tc.relaunch) {
				t.Fatalf("fork refused as a %s: HTTP %d %s; want 409 with the relaunch the refusal names", tc.name, rec.Code, rec.Body.String())
			}
		})
	}
}

// TestAForkWhoseChildCannotBeReadSaysSo: shareForkGrant reads the fork child
// to find the grant it inherited; a child it cannot read leaves that grant
// neither bound to it nor shared, and the log says so, naming the child and
// the read's cause, instead of returning without a word. The fork of an
// Exact parent is held over HTTP by the iterion_exact lane
// (runs_control_fork_exact_test.go).
func TestAForkWhoseChildCannotBeReadSaysSo(t *testing.T) {
	s, _, _ := newLaunchAuditServer(t, &countingPublisher{})
	s.forgePublishTokens = NewForgePublishTokenRegistry()
	out := &lockedBuffer{}
	s.logger = iterlog.New(iterlog.LevelWarn, out)
	s.shareForkGrant(context.Background(), "run-never-forked")
	if log := out.String(); !strings.Contains(log, "fork run-never-forked: could not read the fork") || !strings.Contains(log, "not found") {
		t.Fatalf("shareForkGrant of a child it cannot read logged:\n%s\nwant a warning naming the child and the read's cause", log)
	}
}
