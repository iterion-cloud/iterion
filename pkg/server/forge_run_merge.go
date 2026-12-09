package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/SocialGouv/iterion/pkg/bundle"
	"github.com/SocialGouv/iterion/pkg/forge"
)

// ---------------------------------------------------------------------------
// Merge gestures through the per-run publish grant.
//
// A gating bot that merges what it audited (the dependency guard) asks the
// server for the gesture, bearer = the run's grant (X-Iterion-Run), instead of
// speaking GraphQL with a mounted forge_token:
//
//   - POST /api/v1/forge/merge-now — merge the grant's pull request now
//     (publishCapMergeNow);
//   - POST /api/v1/forge/merge-enqueue — put it in its base's merge queue, a
//     GitLab merge train (publishCapMergeEnqueue);
//   - POST /api/v1/forge/merge-dequeue — take it out (publishCapMergeDequeue);
//   - POST /api/v1/forge/merge-disarm — take its auto-merge down
//     (publishCapMergeDisarm).
//
// The arming itself stays the publish-review verdict's
// (arm_merge_when_pipeline_succeeds, publishCapMerge). The merge state these
// gestures decide on is a read of the gate history (kind merge_state).
//
// Every gesture is a MUTATION (mutatingCapability) the kill switch strips and
// a grant loses once every run holding it is over (runWriteCapabilities). A
// call passes the shared grant checks bound to the grant's pull request
// (authorizeRunWrite: capability, repository, the run bound to the grant,
// trusted, of its tenant, still running, the pull request number), names the
// full head sha it decided on, and the server re-reads the pull request with
// the same narrowed client before acting: open, head equal to that sha.
// merge-now and merge-enqueue then require what the run cannot forge: the gate
// verdict the server itself posted with this grant (ForgePublishGrant.Verdict)
// green on that very sha; merge-now also the forge's own verdict that the
// merge bypasses nothing (mergeable), no merge queue on the base, and a merge
// method the repository allows. The forge call is pinned to the sha. On a
// GitHub App connection each gesture mints an installation token for the one
// call, narrowed to the one repository: pull_requests write, contents write
// for the merge alone.
// ---------------------------------------------------------------------------

const (
	forgeMergeNowPath     = "/api/v1/forge/merge-now"
	forgeMergeEnqueuePath = "/api/v1/forge/merge-enqueue"
	forgeMergeDequeuePath = "/api/v1/forge/merge-dequeue"
	forgeMergeDisarmPath  = "/api/v1/forge/merge-disarm"
)

// The typed codes a merge gesture answers with on top of the run-write ones.
const (
	runMergeHeadMoved       = "forge_merge_head_moved"
	runMergePullNotOpen     = "forge_merge_pull_not_open"
	runMergeNoGreenVerdict  = "forge_merge_no_green_gate_verdict"
	runMergeNotMergeable    = "forge_merge_not_mergeable"
	runMergeQueueRequired   = "forge_merge_queue_required"
	runMergeNoQueue         = "forge_merge_no_merge_queue"
	runMergeMethodRefused   = "forge_merge_method_not_allowed"
	runMergeStateUnreadable = "forge_merge_state_unreadable"
)

// mergeGestureCapabilities are the gestures of this file.
var mergeGestureCapabilities = []string{
	publishCapMergeNow, publishCapMergeEnqueue, publishCapMergeDequeue, publishCapMergeDisarm,
}

// mergeGestureCapabilitiesOf maps a manifest onto the merge gestures: the
// merge scope at write, on a pull-request lane only — a grant bound to no
// pull request has nothing to merge. A nil manifest mints none.
func mergeGestureCapabilitiesOf(m *bundle.Manifest, pullRequest bool) []string {
	if !pullRequest || !manifestScopeAtWrite(m, bundle.ForgeScopeMerge) {
		return nil
	}
	return slices.Sorted(slices.Values(mergeGestureCapabilities))
}

// The GitHub App permission sets the gestures mint. The merge writes the base
// branch, so it alone carries contents write; the queue and the auto-merge
// are pull-request writes. contents read serves the base's merge-queue read.
func mergeNowPermissions() map[string]string {
	return map[string]string{"contents": "write", "pull_requests": "write", "metadata": "read"}
}

func mergeGesturePermissions() map[string]string {
	return map[string]string{"contents": "read", "pull_requests": "write", "metadata": "read"}
}

func mergeStateReadPermissions() map[string]string {
	return map[string]string{"contents": "read", "pull_requests": "read", "metadata": "read"}
}

type runMergeRequest struct {
	RunID  string `json:"run_id,omitempty"`
	Repo   string `json:"repo"`
	Number int    `json:"number"`
	// SHA is the full head commit the run decided the gesture on: the
	// gesture runs on that head or not at all.
	SHA string `json:"sha"`
	// Method is merge-now's method ("merge", "squash", "rebase"); empty
	// takes the first the repository allows of squash, merge, rebase.
	Method string `json:"method,omitempty"`
}

type runMergeResponse struct {
	Repo    string `json:"repo"`
	Number  int    `json:"number"`
	SHA     string `json:"sha"`
	Gesture string `json:"gesture"`
	// Done is false when there was nothing to do: no auto-merge to disarm,
	// not in the queue to dequeue, already queued to enqueue.
	Done   bool   `json:"done"`
	Method string `json:"method,omitempty"`
	Note   string `json:"note,omitempty"`
}

// mergeGesture is one of the four gestures: its capability, the permissions
// it mints, and what it does once the shared checks passed.
type mergeGesture struct {
	name       string
	capability string
	perms      func() map[string]string
	// needsGreenVerdict: the gesture leads to a merge, so the grant's own
	// gate verdict must be green on the sha.
	needsGreenVerdict bool
	act               func(ctx context.Context, client forge.Admin, repo string, number int, sha string, st forge.PullMergeState, req runMergeRequest, out *runMergeResponse) error
}

// preferredMergeMethods is the order merge-now picks a method the repository
// allows when the run names none.
var preferredMergeMethods = []forge.MergeMethod{forge.MergeSquash, forge.MergeMerge, forge.MergeRebase}

// errMergeGesture is a gesture refused on the state the forge reported,
// typed by its code.
type errMergeGesture struct {
	status int
	code   string
	reason string
}

func (e *errMergeGesture) Error() string { return e.reason }

func refuseGesture(status int, code, format string, a ...any) error {
	return &errMergeGesture{status: status, code: code, reason: fmt.Sprintf(format, a...)}
}

var mergeNowGesture = mergeGesture{
	name: "merge now", capability: publishCapMergeNow, perms: mergeNowPermissions, needsGreenVerdict: true,
	act: func(ctx context.Context, client forge.Admin, repo string, number int, sha string, st forge.PullMergeState, req runMergeRequest, out *runMergeResponse) error {
		switch {
		case st.MergeQueue:
			return refuseGesture(http.StatusConflict, runMergeQueueRequired, "the base %q of %s#%d merges through a merge queue: merge-enqueue is the door, a direct merge is never made", st.BaseBranch, repo, number)
		case st.Mergeable != forge.MergeabilityMergeable:
			return refuseGesture(http.StatusConflict, runMergeNotMergeable, "the forge reports %s#%d %s (%s): a merge-now never bypasses what the forge still waits for", repo, number, st.Mergeable, st.MergeStateStatus)
		}
		method, err := pickMergeMethod(req.Method, st.AllowedMethods)
		if err != nil {
			return refuseGesture(http.StatusConflict, runMergeMethodRefused, "%s#%d: %v", repo, number, err)
		}
		m, ok := client.(forge.PullMergerNow)
		if !ok {
			return refuseGesture(http.StatusNotImplemented, runWriteUnsupported, "provider %s merges no pull request now", client.Provider())
		}
		out.Method, out.Done = string(method), true
		return m.MergePullNow(ctx, repo, number, sha, method)
	},
}

var mergeEnqueueGesture = mergeGesture{
	name: "merge enqueue", capability: publishCapMergeEnqueue, perms: mergeGesturePermissions, needsGreenVerdict: true,
	act: func(ctx context.Context, client forge.Admin, repo string, number int, sha string, st forge.PullMergeState, _ runMergeRequest, out *runMergeResponse) error {
		if !st.MergeQueue {
			return refuseGesture(http.StatusConflict, runMergeNoQueue, "the base %q of %s#%d has no merge queue", st.BaseBranch, repo, number)
		}
		if st.QueueEntry != nil {
			out.Note = "already in the merge queue"
			return nil
		}
		q, ok := client.(forge.PullMergeQueuer)
		if !ok {
			return refuseGesture(http.StatusNotImplemented, runWriteUnsupported, "provider %s has no merge queue in iterion", client.Provider())
		}
		out.Done = true
		return q.EnqueuePull(ctx, repo, number, sha)
	},
}

var mergeDequeueGesture = mergeGesture{
	name: "merge dequeue", capability: publishCapMergeDequeue, perms: mergeGesturePermissions,
	act: func(ctx context.Context, client forge.Admin, repo string, number int, _ string, st forge.PullMergeState, _ runMergeRequest, out *runMergeResponse) error {
		q, ok := client.(forge.PullMergeQueuer)
		if !ok {
			return refuseGesture(http.StatusNotImplemented, runWriteUnsupported, "provider %s has no merge queue in iterion", client.Provider())
		}
		if st.QueueEntry == nil {
			out.Note = "not in the merge queue"
			return nil
		}
		out.Done = true
		return q.DequeuePull(ctx, repo, number)
	},
}

var mergeDisarmGesture = mergeGesture{
	name: "merge disarm", capability: publishCapMergeDisarm, perms: mergeGesturePermissions,
	act: func(ctx context.Context, client forge.Admin, repo string, number int, _ string, st forge.PullMergeState, _ runMergeRequest, out *runMergeResponse) error {
		d, ok := client.(forge.AutoMergeDisarmer)
		if !ok {
			return refuseGesture(http.StatusNotImplemented, runWriteUnsupported, "provider %s disarms no auto-merge", client.Provider())
		}
		if st.AutoMerge == nil {
			out.Note = "no auto-merge is armed"
			return nil
		}
		out.Done = true
		return d.DisarmAutoMerge(ctx, repo, number)
	},
}

// pickMergeMethod is the method merge-now merges with: the one named, if the
// repository allows it; else the first allowed of preferredMergeMethods. A
// named method the repository refuses is refused, never replaced.
func pickMergeMethod(named string, allowed []forge.MergeMethod) (forge.MergeMethod, error) {
	named = strings.ToLower(strings.TrimSpace(named))
	if named != "" {
		m := forge.MergeMethod(named)
		if !slices.Contains(preferredMergeMethods, m) {
			return "", fmt.Errorf("method %q is not merge, squash or rebase", named)
		}
		if !slices.Contains(allowed, m) {
			return "", fmt.Errorf("the repository does not allow merge method %q (it allows %v)", named, allowed)
		}
		return m, nil
	}
	for _, m := range preferredMergeMethods {
		if slices.Contains(allowed, m) {
			return m, nil
		}
	}
	return "", errors.New("the repository allows no merge method")
}

func (s *Server) handleForgeMergeNow(w http.ResponseWriter, r *http.Request) {
	s.serveMergeGesture(w, r, mergeNowGesture)
}

func (s *Server) handleForgeMergeEnqueue(w http.ResponseWriter, r *http.Request) {
	s.serveMergeGesture(w, r, mergeEnqueueGesture)
}

func (s *Server) handleForgeMergeDequeue(w http.ResponseWriter, r *http.Request) {
	s.serveMergeGesture(w, r, mergeDequeueGesture)
}

func (s *Server) handleForgeMergeDisarm(w http.ResponseWriter, r *http.Request) {
	s.serveMergeGesture(w, r, mergeDisarmGesture)
}

// serveMergeGesture is the one door of the four gestures.
func (s *Server) serveMergeGesture(w http.ResponseWriter, r *http.Request, g mergeGesture) {
	var req runMergeRequest
	h := &runWriteHandler{s: s, w: w, what: g.name}
	call, ok := s.authorizeRunWrite(h, r, &req, &req.RunID, &req.Repo, g.capability, func() int { return req.Number })
	if !ok {
		return
	}
	if req.Number <= 0 {
		h.refuse(http.StatusBadRequest, runWriteRefusedBadRequest, "number is the grant's pull request number")
		return
	}
	sha := strings.ToLower(strings.TrimSpace(req.SHA))
	if !gateHistorySHA.MatchString(sha) {
		h.refuse(http.StatusBadRequest, runWriteRefusedBadRequest, "sha must be the full 40-hex head commit the gesture was decided on")
		return
	}
	// The run reports the sha; the server recorded which head its own gate
	// verdict landed on, and in which state. A gesture that leads to a merge
	// needs both to agree, green: no run merges a head the gate did not pass.
	if g.needsGreenVerdict {
		v := call.grant.Verdict
		switch {
		case v == nil:
			h.refuse(http.StatusConflict, runMergeNoGreenVerdict, "the grant carries no gate verdict: a merge follows the gate this run posted through publish-review, green on the head it merges")
			return
		case !strings.EqualFold(strings.TrimSpace(v.SHA), sha):
			h.refuse(http.StatusConflict, runMergeNoGreenVerdict, fmt.Sprintf("the gate verdict this grant posted is on %s, not %s", shortSHA(v.SHA), shortSHA(sha)))
			return
		case v.State != string(forge.CommitStateSuccess):
			h.refuse(http.StatusConflict, runMergeNoGreenVerdict, fmt.Sprintf("the gate verdict this grant posted on %s is %s, not success", shortSHA(sha), v.State))
			return
		}
	}
	repo := call.grant.Repo
	client, err := s.runGrantClientFor(r.Context(), call.conn, repo, g.perms())
	if err != nil {
		status, code, reason := runWriteMintFailure(err)
		h.fail(call, status, code, reason)
		return
	}
	reader, ok := client.(forge.PullMergeStateReader)
	if !ok {
		h.fail(call, http.StatusNotImplemented, runWriteUnsupported, fmt.Sprintf("provider %s reads no merge state in iterion", call.conn.Provider))
		return
	}
	ctx := r.Context()
	st, err := reader.PullMergeState(ctx, repo, req.Number)
	if err != nil {
		status, code, reason := runWriteFailure(err)
		if code == runWriteForgeError {
			code = runMergeStateUnreadable
		}
		h.fail(call, status, code, "read the merge state: "+reason)
		return
	}
	switch {
	case st.State != "open":
		h.fail(call, http.StatusConflict, runMergePullNotOpen, fmt.Sprintf("%s#%d is %s", repo, req.Number, st.State))
		return
	case !strings.EqualFold(st.HeadSHA, sha):
		h.fail(call, http.StatusConflict, runMergeHeadMoved, fmt.Sprintf("the head of %s#%d is %s, not %s: a gesture runs on the head it was decided on, never retargeted", repo, req.Number, shortSHA(st.HeadSHA), shortSHA(sha)))
		return
	}
	out := runMergeResponse{Repo: repo, Number: req.Number, SHA: sha, Gesture: g.capability}
	if err := g.act(ctx, client, repo, req.Number, sha, st, req, &out); err != nil {
		var ge *errMergeGesture
		if errors.As(err, &ge) {
			h.fail(call, ge.status, ge.code, ge.reason)
			return
		}
		status, code, reason := mergeGestureFailure(err)
		h.fail(call, status, code, reason)
		return
	}
	s.auditRunWrite(call, h.what, fmt.Sprintf("#%d@%s done=%v %s", req.Number, sha, out.Done, out.Method), "")
	writeJSONStatus(w, http.StatusOK, out)
}

// mergeGestureFailure types a gesture the forge did not take: a head that
// moved and a pull request the forge would not merge are the forge's own
// refusals of the pin and of the state, 409; the rest as any run write.
func mergeGestureFailure(err error) (int, string, string) {
	switch {
	case errors.Is(err, forge.ErrStaleHead):
		return http.StatusConflict, runMergeHeadMoved, err.Error()
	case errors.Is(err, forge.ErrNotMergeable):
		return http.StatusConflict, runMergeNotMergeable, err.Error()
	default:
		return runWriteFailure(err)
	}
}

// serveMergeStateRead answers the gate-history kind merge_state: the merge
// state of the grant's pull request, read with the client the gate-history
// door minted (mergeStateReadPermissions), from any provider that reads it.
func (s *Server) serveMergeStateRead(w http.ResponseWriter, r *http.Request, call securityAlertsCall, client forge.Admin, req runReadGateHistoryRequest) {
	repo := call.grant.Repo
	what := "gate_history:" + req.Kind
	reader, ok := client.(forge.PullMergeStateReader)
	if !ok {
		s.auditRunRead(call, what, 0, runReadUnsupported)
		runReadAnswer(w, http.StatusNotImplemented, runReadUnsupported, fmt.Sprintf("provider %s reads no merge state in iterion", call.conn.Provider), nil)
		return
	}
	st, err := reader.PullMergeState(r.Context(), repo, req.Number)
	if err != nil {
		status, code, reason := runReadFailure(err)
		s.auditRunRead(call, what, 0, code)
		runReadAnswer(w, status, code, reason, runReadGateHistoryResponse{Code: code, Reason: reason, Repo: repo, Number: req.Number, Kind: req.Kind, GrantBot: call.grant.Bot})
		return
	}
	s.auditRunRead(call, what, 1, "")
	writeJSONStatus(w, http.StatusOK, runReadGateHistoryResponse{Repo: repo, Number: req.Number, Kind: req.Kind, MergeState: &st, Count: intPtr(1), GrantBot: call.grant.Bot})
}
