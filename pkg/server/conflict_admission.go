package server

import (
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sync/semaphore"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/runview"
)

// The admission of merge-conflict listings: what the routes that list a
// run's merge conflicts and answer with one (GET /merge/conflicts, POST
// resolve, POST resolve-with-agent) may cost the process together. Each
// request takes its weight (runview.MergeConflictsWeight, or
// runview.MergeConflictsAgentWeight) of a ceiling of its own — never the DSL
// readings' (read_admission.go), so a caller holding listings starves
// nothing but listings — and a request past it is refused 503 + Retry-After
// at once, never queued. The weight is held while the listing is built and
// encoded; the write of the encoded body holds only the body, and lasts at
// most the write deadline, so a client that does not read releases it
// then. The ceiling is per replica: N replicas admit N × the ceiling.
const (
	// EnvConflictAdmissionMaxMB is the operator's override of the
	// ceiling, in MiB. 0 removes the bound.
	EnvConflictAdmissionMaxMB = "ITERION_MERGE_CONFLICT_ADMISSION_MAX_MB"
	// EnvConflictWriteTimeout is the write deadline of a listing's
	// response (a Go duration). 0 removes it.
	EnvConflictWriteTimeout = "ITERION_MERGE_CONFLICT_WRITE_TIMEOUT"
	// defaultConflictAdmissionMaxMB admits four listings under the
	// default conflict bounds (about 90 MiB each), or an agent's
	// resolution (about 285 MiB) and one listing.
	defaultConflictAdmissionMaxMB = 384
	// defaultConflictWriteTimeout is long enough for a 32 MiB body over a
	// slow link, short enough that a client that stops reading frees its
	// share soon.
	defaultConflictWriteTimeout = 30 * time.Second
)

// The stable codes of a listing's refusals: past the ceiling (503), and a
// malformed conflict bound (500; the server log names the variable).
const (
	conflictListingCode = "merge_conflict_admission"
	conflictBoundsCode  = "merge_conflict_bounds"
)

// conflictAdmissionGate is the ceiling's weighted semaphore.
type conflictAdmissionGate struct {
	sem            *semaphore.Weighted
	capacity       int64
	lastRefusalLog atomicTime
}

// conflictAdmissionFromEnv resolves the gate and the write deadline from
// the environment, as the process inherited it. A zero ceiling is the
// operator's removal of the bound (nil gate); an invalid value keeps the
// default and says so, as an error no log level silences — the DSL
// readings' gate's discipline.
func conflictAdmissionFromEnv() (*conflictAdmissionGate, time.Duration) {
	maxMB := int64(defaultConflictAdmissionMaxMB)
	if v := strings.TrimSpace(envOperator(EnvConflictAdmissionMaxMB)); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		switch {
		case err != nil || n < 0 || n > 1<<30:
			iterlog.NewFromEnv(os.Stderr).Error("server: invalid %s=%q (a count of MiB up to %d, 0 to disable); using the default %d", EnvConflictAdmissionMaxMB, v, 1<<30, defaultConflictAdmissionMaxMB)
		default:
			maxMB = n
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
	if maxMB == 0 {
		return nil, timeout
	}
	capacity := maxMB << 20
	return &conflictAdmissionGate{sem: semaphore.NewWeighted(capacity), capacity: capacity}, timeout
}

// conflictAdmission is one admitted request's share of the ceiling.
type conflictAdmission struct {
	g    *conflictAdmissionGate
	held int64
}

// shrinkTo gives back what the request holds past n.
func (a *conflictAdmission) shrinkTo(n int64) {
	if a.g == nil || n >= a.held {
		return
	}
	a.g.sem.Release(a.held - n)
	a.held = n
}

// release gives back what the request holds. It MUST run when the
// response is written (defer).
func (a *conflictAdmission) release() {
	a.shrinkTo(0)
}

// admitConflictListing takes a request's weight of the listings' ceiling,
// at once or not at all: agent selects the agent's resolution weight. On a
// refusal it has already written 503 + Retry-After (conflictListingCode); on
// a malformed conflict bound a 500 (conflictBoundsCode; its logged detail
// names the variable); the caller returns. A weight past the whole ceiling
// is admitted only into an empty gate, alone. A nil gate (the operator's 0)
// admits every request.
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
	if weight > g.capacity {
		s.logger.Info("server: a merge conflict listing weighing %d bytes exceeds the listings' ceiling (%d) alone — admitted only into an empty gate (%s)", weight, g.capacity, EnvConflictAdmissionMaxMB)
		weight = g.capacity
	}
	if g.sem.TryAcquire(weight) {
		return &conflictAdmission{g: g, held: weight}, true
	}
	w.Header().Set("Retry-After", "5")
	s.httpErrorCode(w, r, http.StatusServiceUnavailable, conflictListingCode,
		"the server's concurrent merge conflict listings are at their memory ceiling — retry in a few seconds (operators: %s, 0 disables; the conflict bounds %s and %s set a listing's weight)",
		EnvConflictAdmissionMaxMB, runtime.EnvConflictMaxFileMB, runtime.EnvConflictMaxTotalMB)
	if g.lastRefusalLog.swapIfOlder(time.Now(), 10*time.Second) {
		s.logger.Warn("server: refusing merge conflict listings with 503 — the listings' ceiling is reached (%s)", EnvConflictAdmissionMaxMB)
	}
	return nil, false
}

// writeConflictListing answers with res: encoded at its exact length in one
// allocation (runview.MergeConflictsResponse.AppendJSON), after which the
// request holds only the body of its admission, then written under the
// write deadline (EnvConflictWriteTimeout) — a client that does not read
// ends the write, and the request's share, when it passes.
func (s *Server) writeConflictListing(w http.ResponseWriter, r *http.Request, a *conflictAdmission, res *runview.MergeConflictsResponse) {
	body := res.AppendJSON(make([]byte, 0, res.JSONLen()+1))
	body = append(body, '\n')
	// res is not read again: the listing is garbage once encoded, and the
	// write holds the body only.
	a.shrinkTo(runtime.AllocSize(int64(cap(body))))
	s.reflectAllowedOrigin(w, r)
	w.Header().Set("Content-Type", "application/json")
	if d := s.conflictWriteTimeout; d > 0 {
		rc := http.NewResponseController(w)
		if err := rc.SetWriteDeadline(time.Now().Add(d)); err != nil {
			s.logger.Warn("server: the merge conflict listing of %s is written with no deadline: %v", r.URL.Path, err)
		} else {
			defer func() { _ = rc.SetWriteDeadline(time.Time{}) }()
		}
	}
	_, _ = w.Write(body)
}
