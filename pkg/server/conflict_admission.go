package server

import (
	"context"
	"errors"
	"math"
	"net/http"
	"os"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/semaphore"

	"github.com/iterion-cloud/iterion/internal/httpx"
	"github.com/iterion-cloud/iterion/pkg/auth"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/runview"
)

// The admission of merge-conflict listings: what the routes that list a
// run's merge conflicts and answer with one (GET /merge/conflicts, POST
// resolve, POST resolve-with-agent) may cost the process together.
//
// The ceiling is a share of the process's memory budget: an eighth of the
// Go memory limit (GOMEMLIMIT, or the one pkg/memlimit derives from the
// pod's cgroup ceiling), so that the listings' worst — the ceiling live and
// as much garbage again — and the DSL readings' gate (read_admission.go)
// stay under the limit together. A process with no memory limit takes a
// fixed ceiling. It is never the DSL readings' ceiling: a caller holding
// listings starves nothing but listings.
//
// Each request takes its weight (runview.MergeConflictsWeight, or
// runview.MergeConflictsAgentWeight for the agent's first phase) at once or
// not at all: past the ceiling it is refused 503 + Retry-After, past its
// team's share of the ceiling 429 + Retry-After — so no team holds more than
// its share, and the rest stays open to the others. The agent's resolution
// resizes its share between its phases (runview.ConflictHold). The write of
// a listing holds only its body, a slice at a time under a deadline each, so
// a client that stops reading releases it then. The ceiling is per replica:
// N replicas admit N × the ceiling.
const (
	// EnvConflictAdmissionMaxMB is the operator's override of the
	// derived ceiling, in MiB. 0 removes the bound.
	EnvConflictAdmissionMaxMB = "ITERION_MERGE_CONFLICT_ADMISSION_MAX_MB"
	// EnvConflictTeamSharePercent is the share of the ceiling, in percent,
	// one team's requests may hold together.
	EnvConflictTeamSharePercent = "ITERION_MERGE_CONFLICT_TEAM_SHARE_PERCENT"
	// EnvConflictWriteTimeout is the time a client has to read each MiB
	// of a listing's response (a Go duration). 0 removes the deadline.
	EnvConflictWriteTimeout = "ITERION_MERGE_CONFLICT_WRITE_TIMEOUT"

	// conflictCeilingDivisor derives the ceiling from the Go memory
	// limit: an eighth of it — 115 MiB on the chart's default 1Gi server
	// (a 921 MiB limit), 230 MiB on a 2Gi one.
	conflictCeilingDivisor = 8
	// defaultConflictAdmissionMaxMB is the ceiling of a process with no
	// memory limit (a local studio).
	defaultConflictAdmissionMaxMB = 256
	// defaultConflictTeamSharePercent keeps half the ceiling open to the
	// other teams: one default listing (about 48 MiB) fits a share on a
	// 1Gi server, and so does every phase of an agent's resolution.
	defaultConflictTeamSharePercent = 50
	// defaultConflictWriteTimeout is a minimum transfer rate of about
	// 68 KiB/s: a slow link reads every slice in time, a client that stops
	// reading frees its share within it.
	defaultConflictWriteTimeout = 15 * time.Second
	// conflictWriteSlice is what a listing's response writes under one
	// deadline.
	conflictWriteSlice = 1 << 20
	// conflictGrowWait is how long an agent's resolution waits for the
	// ceiling to grow its share to its next phase, after its model
	// answered — the answer is lost past it.
	conflictGrowWait = 5 * time.Second
)

// The stable codes of a listing's refusals: past the ceiling (503), past
// the team's share (429), a malformed conflict bound (500; the server log
// names the variable), a pending merge recorded over its bound (409).
const (
	conflictListingCode   = "merge_conflict_admission"
	conflictTeamShareCode = "merge_conflict_team_share"
	conflictBoundsCode    = "merge_conflict_bounds"
	conflictPendingCode   = "merge_pending_over_bound"
)

// errConflictCeiling and errConflictTeamShare are a growth the gate
// refuses: past the ceiling, past the team's share.
var (
	errConflictCeiling   = errors.New("server: the merge conflict listings' memory ceiling is reached")
	errConflictTeamShare = errors.New("server: the team's share of the merge conflict listings' memory ceiling is reached")
)

// conflictAdmissionGate is the ceiling's weighted semaphore and the
// share each team holds of it.
type conflictAdmissionGate struct {
	sem            *semaphore.Weighted
	capacity       int64
	share          int64
	mu             sync.Mutex
	teams          map[string]int64
	lastRefusalLog atomicTime
}

// conflictCeiling is the ceiling, in bytes, for a Go memory limit (limit
// math.MaxInt64: none).
func conflictCeiling(limit int64) int64 {
	if limit <= 0 || limit == math.MaxInt64 {
		return defaultConflictAdmissionMaxMB << 20
	}
	return limit / conflictCeilingDivisor
}

// conflictAdmissionFromEnv resolves the gate and the per-slice write
// deadline from the environment, as the process inherited it, and the Go
// memory limit in force. A zero ceiling is the operator's removal of the
// bound (nil gate); an invalid value keeps the default and says so, as an
// error no log level silences — the DSL readings' gate's discipline.
func conflictAdmissionFromEnv() (*conflictAdmissionGate, time.Duration) {
	capacity := conflictCeiling(debug.SetMemoryLimit(-1))
	if v := strings.TrimSpace(envOperator(EnvConflictAdmissionMaxMB)); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		switch {
		case err != nil || n < 0 || n > 1<<30:
			iterlog.NewFromEnv(os.Stderr).Error("server: invalid %s=%q (a count of MiB up to %d, 0 to disable); using the derived %d MiB", EnvConflictAdmissionMaxMB, v, 1<<30, capacity>>20)
		default:
			capacity = n << 20
		}
	}
	percent := int64(defaultConflictTeamSharePercent)
	if v := strings.TrimSpace(envOperator(EnvConflictTeamSharePercent)); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 1 || n > 100 {
			iterlog.NewFromEnv(os.Stderr).Error("server: invalid %s=%q (a percent from 1 to 100); using the default %d", EnvConflictTeamSharePercent, v, defaultConflictTeamSharePercent)
		} else {
			percent = n
		}
	}
	timeout := defaultConflictWriteTimeout
	if v := strings.TrimSpace(envOperator(EnvConflictWriteTimeout)); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < 0 {
			iterlog.NewFromEnv(os.Stderr).Error("server: invalid %s=%q (a Go duration, 0 for no deadline); using the default %s", EnvConflictWriteTimeout, v, defaultConflictWriteTimeout)
		} else {
			timeout = d
		}
	}
	if capacity == 0 {
		return nil, timeout
	}
	return &conflictAdmissionGate{
		sem:      semaphore.NewWeighted(capacity),
		capacity: capacity,
		share:    max(1, capacity/100*percent),
		teams:    map[string]int64{},
	}, timeout
}

// clamp holds a weight past the team's share to the share: such a request
// is admitted alone, into a team holding nothing.
func (g *conflictAdmissionGate) clamp(n int64) int64 {
	return max(0, min(n, g.share))
}

// reserve takes d of team's share, or refuses past it.
func (g *conflictAdmissionGate) reserve(team string, d int64) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.teams[team]+d > g.share {
		return false
	}
	g.teams[team] += d
	return true
}

// unreserve gives d of team's share back.
func (g *conflictAdmissionGate) unreserve(team string, d int64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.teams[team] -= d; g.teams[team] <= 0 {
		delete(g.teams, team)
	}
}

// conflictAdmission is one admitted request's share of the ceiling. It is
// the runview.ConflictHold of the agent's resolution.
type conflictAdmission struct {
	g    *conflictAdmissionGate
	team string
	held int64
}

var _ runview.ConflictHold = (*conflictAdmission)(nil)

// Resize makes the request's share n bytes (clamped to its team's share).
// Shrinking gives back at once. Growing takes the difference of the team's
// share (errConflictTeamShare past it, at once) and of the ceiling, polled
// for at most conflictGrowWait (errConflictCeiling past it) — polled, never
// queued, so a waiting growth blocks no other team's admission.
func (a *conflictAdmission) Resize(ctx context.Context, n int64) error {
	if a.g == nil {
		return nil
	}
	n = a.g.clamp(n)
	if n <= a.held {
		if d := a.held - n; d > 0 {
			a.g.sem.Release(d)
			a.g.unreserve(a.team, d)
			a.held = n
		}
		return nil
	}
	d := n - a.held
	if !a.g.reserve(a.team, d) {
		return errConflictTeamShare
	}
	deadline := time.Now().Add(conflictGrowWait)
	for !a.g.sem.TryAcquire(d) {
		if time.Now().After(deadline) || ctx.Err() != nil {
			a.g.unreserve(a.team, d)
			return errConflictCeiling
		}
		select {
		case <-ctx.Done():
		case <-time.After(50 * time.Millisecond):
		}
	}
	a.held = n
	return nil
}

// release gives back what the request holds. It MUST run when the
// response is written (defer).
func (a *conflictAdmission) release() {
	_ = a.Resize(context.Background(), 0)
}

// writeAdmissionRefusal answers a request an admission gate refuses: the
// status, Retry-After and the stable code with its sentence, written
// without the failure logger — under a flood the refusals are the answer,
// a log line each would be the flood's second front; the gate logs one
// throttled line instead.
func (s *Server) writeAdmissionRefusal(w http.ResponseWriter, r *http.Request, status, retryAfter int, code, message string) {
	s.reflectAllowedOrigin(w, r)
	w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
	httpx.WriteJSON(w, status, map[string]string{"error": message, "error_code": code})
}

// conflictRefusalMessages are the sentences of the gate's two refusals.
const (
	conflictCeilingMessage   = "the server's concurrent merge conflict listings are at their memory ceiling — retry in a few seconds (operators: " + EnvConflictAdmissionMaxMB + ", 0 disables; the conflict bounds " + runtime.EnvConflictMaxFileMB + " and " + runtime.EnvConflictMaxTotalMB + " set a listing's weight)"
	conflictTeamShareMessage = "this team's merge conflict listings hold their share of the server's memory ceiling — retry when one ends (operators: " + EnvConflictTeamSharePercent + ")"
)

// writeConflictAdmissionRefusal answers err, a refusal of the gate
// (errConflictCeiling: 503, errConflictTeamShare: 429), and reports
// whether err was one.
func (s *Server) writeConflictAdmissionRefusal(w http.ResponseWriter, r *http.Request, err error) bool {
	g := s.conflictAdmission
	switch {
	case errors.Is(err, errConflictCeiling):
		s.writeAdmissionRefusal(w, r, http.StatusServiceUnavailable, 5, conflictListingCode, conflictCeilingMessage)
	case errors.Is(err, errConflictTeamShare):
		s.writeAdmissionRefusal(w, r, http.StatusTooManyRequests, 5, conflictTeamShareCode, conflictTeamShareMessage)
	default:
		return false
	}
	if g != nil && g.lastRefusalLog.swapIfOlder(time.Now(), 10*time.Second) {
		s.logger.Warn("server: refusing merge conflict listings (%v) — %s holds the ceiling, %s the team's share", err, EnvConflictAdmissionMaxMB, EnvConflictTeamSharePercent)
	}
	return true
}

// writeConflictPendingRefusal answers a run whose pending merge is over its
// bound (runview.ErrPendingMergeOverBound): 409 with its code, the sentence
// naming the remedy. It reports whether err was one.
func (s *Server) writeConflictPendingRefusal(w http.ResponseWriter, r *http.Request, err error) bool {
	if !errors.Is(err, runview.ErrPendingMergeOverBound) {
		return false
	}
	s.httpErrorCode(w, r, http.StatusConflict, conflictPendingCode, "conflicts: %v", err)
	return true
}

// admitConflictListing takes the request's weight of the listings'
// ceiling for the team the request acts in — the run's: the route's scope
// re-anchors the caller's identity on the team that owns the run (a local
// server has one, unnamed) — at once or not at all: agent selects the
// weight of the agent's first phase. On a refusal it has already answered
// (503 past the ceiling, 429 past the team's share, 500 on a malformed
// conflict bound — its logged detail names the variable); the caller
// returns. A nil gate (the operator's 0) admits every request.
func (s *Server) admitConflictListing(w http.ResponseWriter, r *http.Request, agent bool) (*conflictAdmission, bool) {
	weigh := func() (int64, error) { return runview.MergeConflictsWeight(1) }
	if agent {
		weigh = runview.MergeConflictsAgentWeight
	}
	weight, err := weigh()
	if err != nil {
		s.httpErrorCode(w, r, http.StatusInternalServerError, conflictBoundsCode, "conflicts: %v", err)
		return nil, false
	}
	g := s.conflictAdmission
	if g == nil {
		return &conflictAdmission{}, true
	}
	var team string
	if id, ok := auth.FromContext(r.Context()); ok {
		team = id.TeamID
	}
	if weight > g.share {
		s.logger.Info("server: a merge conflict listing weighing %d bytes exceeds a team's share of the listings' ceiling (%d) — admitted only into a team holding nothing (%s, %s)", weight, g.share, EnvConflictAdmissionMaxMB, EnvConflictTeamSharePercent)
	}
	a := &conflictAdmission{g: g, team: team}
	n := g.clamp(weight)
	if !g.reserve(team, n) {
		s.writeConflictAdmissionRefusal(w, r, errConflictTeamShare)
		return nil, false
	}
	if !g.sem.TryAcquire(n) {
		g.unreserve(team, n)
		s.writeConflictAdmissionRefusal(w, r, errConflictCeiling)
		return nil, false
	}
	a.held = n
	return a, true
}

// writeConflictListing answers with res: encoded at its exact length in one
// allocation (runview.MergeConflictsResponse.AppendJSON), after which the
// request holds only the body of its admission, then written a slice at a
// time, each under the write deadline (EnvConflictWriteTimeout) — a client
// that stops reading ends the write, and the request's share, within it.
func (s *Server) writeConflictListing(w http.ResponseWriter, r *http.Request, a *conflictAdmission, res *runview.MergeConflictsResponse) {
	body := res.AppendJSON(make([]byte, 0, res.JSONLen()+1))
	body = append(body, '\n')
	// res is not read again: the listing is garbage once encoded, and the
	// write holds the body only.
	_ = a.Resize(r.Context(), runtime.AllocSize(int64(cap(body))))
	s.reflectAllowedOrigin(w, r)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	d := s.conflictWriteTimeout
	rc := http.NewResponseController(w)
	setDeadline := func() {
		if d <= 0 {
			return
		}
		if err := rc.SetWriteDeadline(time.Now().Add(d)); err != nil {
			s.logger.Warn("server: the merge conflict listing of %s is written with no deadline: %v", r.URL.Path, err)
			d = 0
		}
	}
	for off := 0; off < len(body); off += conflictWriteSlice {
		setDeadline()
		if _, err := w.Write(body[off:min(off+conflictWriteSlice, len(body))]); err != nil {
			return
		}
	}
	if d > 0 {
		// The last bytes the server buffers go out under a deadline too;
		// the connection's next request is written with none.
		setDeadline()
		_ = rc.Flush()
		_ = rc.SetWriteDeadline(time.Time{})
	}
}
