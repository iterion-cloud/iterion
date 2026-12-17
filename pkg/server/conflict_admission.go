package server

import (
	"context"
	"crypto/tls"
	"errors"
	"math"
	"net"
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
// organization's share of the ceiling 429 + Retry-After — so no
// organization holds more than its share, and the rest stays open to the
// others. The share is keyed on the organization the run belongs to
// (conflictShareKey), which a tenant cannot mint: teams are self-service,
// organizations are created by a super-admin, or one per sign-up under open
// signup — several organizations still sum to the whole ceiling. The ceiling
// is always charged a request's whole weight (up to the ceiling itself);
// only the organization's ledger is clamped to its share, so a request
// heavier than the share is admitted only into an organization holding
// nothing, and the memory bound never shrinks with the share. The agent's
// resolution resizes its admission between its phases
// (runview.ConflictHold). The write of a listing holds only its body, a slice
// at a time under a deadline each, so a client that stops reading releases
// it then — and its connection is reset, so the kernel drops the unsent tail
// too. The ceiling is per replica: N replicas admit N × the ceiling.
const (
	// EnvConflictAdmissionMaxMB is the operator's override of the
	// derived ceiling, in MiB. 0 removes the bound.
	EnvConflictAdmissionMaxMB = "ITERION_MERGE_CONFLICT_ADMISSION_MAX_MB"
	// EnvConflictOrgSharePercent is the share of the ceiling, in percent,
	// the requests on one organization's runs may hold together.
	EnvConflictOrgSharePercent = "ITERION_MERGE_CONFLICT_ORG_SHARE_PERCENT"
	// EnvConflictWriteTimeout is the time a client has to read each MiB
	// of a listing's response, counted from the response's start (a Go
	// duration). 0 removes the deadline.
	EnvConflictWriteTimeout = "ITERION_MERGE_CONFLICT_WRITE_TIMEOUT"

	// conflictCeilingDivisor derives the ceiling from the Go memory
	// limit: an eighth of it — 115 MiB on the chart's default 1Gi server
	// (a 921 MiB limit), 230 MiB on a 2Gi one.
	conflictCeilingDivisor = 8
	// defaultConflictAdmissionMaxMB is the ceiling of a process with no
	// memory limit (a local studio).
	defaultConflictAdmissionMaxMB = 256
	// defaultConflictOrgSharePercent keeps half the ceiling open to the
	// other organizations: one default listing (about 45 MiB) fits a share
	// on a 1Gi server, and so does every phase of an agent's resolution.
	defaultConflictOrgSharePercent = 50
	// defaultConflictWriteTimeout is a minimum transfer rate of about
	// 68 KiB/s, judged over the whole response: a slow link reads every
	// slice in time, a client that stops reading frees its share within
	// conflictStallWindows of them.
	defaultConflictWriteTimeout = 15 * time.Second
	// conflictWriteSlice is the MiB of a listing's response each write
	// deadline counts.
	conflictWriteSlice = 1 << 20
	// conflictStallWindows is how many write deadlines a client may go
	// without progress, however far ahead of the minimum rate it was: the
	// lead it carries never holds a stalled response longer than this.
	conflictStallWindows = 2
	// conflictGrowWait is how long an agent's resolution waits for the
	// ceiling to grow its share to its next phase, after its model
	// answered — the answer is lost past it.
	conflictGrowWait = 5 * time.Second
)

// The stable codes of a listing's refusals: past the ceiling (503), past
// the organization's share (429), a malformed conflict bound (500; the
// server log names the variable), a pending merge recorded over its bound
// (409).
const (
	conflictListingCode  = "merge_conflict_admission"
	conflictOrgShareCode = "merge_conflict_org_share"
	conflictBoundsCode   = "merge_conflict_bounds"
	conflictPendingCode  = "merge_pending_over_bound"
)

// errConflictCeiling and errConflictOrgShare are a growth the gate
// refuses: past the ceiling, past the organization's share.
var (
	errConflictCeiling  = errors.New("server: the merge conflict listings' memory ceiling is reached")
	errConflictOrgShare = errors.New("server: the organization's share of the merge conflict listings' memory ceiling is reached")
)

// conflictAdmissionGate is the ceiling's weighted semaphore and the share
// each organization holds of it (its ledger, keyed by conflictShareKey).
type conflictAdmissionGate struct {
	sem            *semaphore.Weighted
	capacity       int64
	share          int64
	mu             sync.Mutex
	orgs           map[string]int64
	lastRefusalLog atomicTime
}

// conflictShareKey is the ledger key of a request acting as id: the
// organization of the run it acts on — the route's scope re-anchors the
// identity on the run's team and that team's organization
// (identityInTeam). A run whose team has no organization (an operator
// migration's leftover; a tenant cannot create one) keeps the caller's own
// organization, or the team when the caller's credential names none. A
// super-admin keeps its own organization; a local server (no identity)
// shares one unnamed key.
func conflictShareKey(id auth.Identity) string {
	switch {
	case id.OrgID != "":
		return "org:" + id.OrgID
	case id.TeamID != "":
		return "team:" + id.TeamID
	default:
		return ""
	}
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
	percent := int64(defaultConflictOrgSharePercent)
	if v := strings.TrimSpace(envOperator(EnvConflictOrgSharePercent)); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 1 || n > 100 {
			iterlog.NewFromEnv(os.Stderr).Error("server: invalid %s=%q (a percent from 1 to 100); using the default %d", EnvConflictOrgSharePercent, v, defaultConflictOrgSharePercent)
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
	g := &conflictAdmissionGate{
		sem:      semaphore.NewWeighted(capacity),
		capacity: capacity,
		share:    max(1, capacity/100*percent),
		orgs:     map[string]int64{},
	}
	g.warnShareTooSmall(iterlog.NewFromEnv(os.Stderr))
	return g, timeout
}

// warnShareTooSmall says, once, when an organization's share cannot hold a
// default listing or the first phase of an agent's resolution: such a
// request is then admitted only into an organization holding nothing, and
// charged its whole weight to the ceiling.
func (g *conflictAdmissionGate) warnShareTooSmall(log *iterlog.Logger) {
	listing, lerr := runview.MergeConflictsWeight(1)
	agent, aerr := runview.MergeConflictsAgentWeight()
	if lerr != nil || aerr != nil || max(listing, agent) <= g.share {
		return
	}
	log.Warn("server: an organization's share of the merge conflict listings' ceiling (%d MiB) is smaller than a listing (%d MiB) or an agent's resolution (%d MiB): each is admitted only into an organization holding nothing, and charged its whole weight to the %d MiB ceiling (%s, %s, %s, %s)", g.share>>20, listing>>20, agent>>20, g.capacity>>20, EnvConflictOrgSharePercent, EnvConflictAdmissionMaxMB, runtime.EnvConflictMaxFileMB, runtime.EnvConflictMaxTotalMB)
}

// ceilingPart is what the ceiling is charged for a request weighing n: its
// whole weight, at most the ceiling itself.
func (g *conflictAdmissionGate) ceilingPart(n int64) int64 {
	return max(0, min(n, g.capacity))
}

// ledgerPart is what an organization's ledger is charged for a request
// weighing n: at most the share, so a request heavier than the share fits
// only an organization holding nothing.
func (g *conflictAdmissionGate) ledgerPart(n int64) int64 {
	return max(0, min(n, g.share))
}

// reserve takes d of org's share, or refuses past it.
func (g *conflictAdmissionGate) reserve(org string, d int64) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.orgs[org]+d > g.share {
		return false
	}
	g.orgs[org] += d
	return true
}

// unreserve gives d of org's share back.
func (g *conflictAdmissionGate) unreserve(org string, d int64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.orgs[org] -= d; g.orgs[org] <= 0 {
		delete(g.orgs, org)
	}
}

// conflictAdmission is one admitted request's hold: held of the ceiling,
// ledger of its organization's share. It is the runview.ConflictHold of the
// agent's resolution.
type conflictAdmission struct {
	g      *conflictAdmissionGate
	org    string
	held   int64
	ledger int64
}

var _ runview.ConflictHold = (*conflictAdmission)(nil)

// Resize makes the request's hold n bytes: the ceiling charged ceilingPart(n),
// the organization's ledger ledgerPart(n). Shrinking gives back at once.
// Growing takes the ledger's difference (errConflictOrgShare past the share,
// at once), then the ceiling's, polled for at most conflictGrowWait
// (errConflictCeiling past it) — polled, never queued, so a waiting growth
// blocks no other organization's admission.
func (a *conflictAdmission) Resize(ctx context.Context, n int64) error {
	if a.g == nil {
		return nil
	}
	held, ledger := a.g.ceilingPart(n), a.g.ledgerPart(n)
	if held <= a.held {
		if d := a.held - held; d > 0 {
			a.g.sem.Release(d)
			a.held = held
		}
		if d := a.ledger - ledger; d > 0 {
			a.g.unreserve(a.org, d)
			a.ledger = ledger
		}
		return nil
	}
	dl := max(0, ledger-a.ledger)
	if !a.g.reserve(a.org, dl) {
		return errConflictOrgShare
	}
	dh := held - a.held
	deadline := time.Now().Add(conflictGrowWait)
	for !a.g.sem.TryAcquire(dh) {
		if time.Now().After(deadline) || ctx.Err() != nil {
			a.g.unreserve(a.org, dl)
			return errConflictCeiling
		}
		select {
		case <-ctx.Done():
		case <-time.After(50 * time.Millisecond):
		}
	}
	a.held, a.ledger = held, a.ledger+dl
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
// throttled line instead. A 5xx body carries the public
// httpx.InternalServerError in place of the sentence, as every 5xx does.
func (s *Server) writeAdmissionRefusal(w http.ResponseWriter, r *http.Request, status, retryAfter int, code, message string) {
	s.reflectAllowedOrigin(w, r)
	w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
	if status >= http.StatusInternalServerError {
		message = httpx.InternalServerError
	}
	httpx.WriteJSON(w, status, map[string]string{"error": message, "error_code": code})
}

// conflictOrgShareMessage is the sentence of the organization-share
// refusal (429); the ceiling's (503) carries the public 5xx text.
const conflictOrgShareMessage = "this organization's merge conflict listings hold their share of the server's memory ceiling — retry when one ends (operators: " + EnvConflictOrgSharePercent + ")"

// writeConflictAdmissionRefusal answers err, a refusal of the gate
// (errConflictCeiling: 503, errConflictOrgShare: 429), and reports
// whether err was one.
func (s *Server) writeConflictAdmissionRefusal(w http.ResponseWriter, r *http.Request, err error) bool {
	g := s.conflictAdmission
	switch {
	case errors.Is(err, errConflictCeiling):
		s.writeAdmissionRefusal(w, r, http.StatusServiceUnavailable, 5, conflictListingCode, "")
	case errors.Is(err, errConflictOrgShare):
		s.writeAdmissionRefusal(w, r, http.StatusTooManyRequests, 5, conflictOrgShareCode, conflictOrgShareMessage)
	default:
		return false
	}
	if g != nil && g.lastRefusalLog.swapIfOlder(time.Now(), 10*time.Second) {
		s.logger.Warn("server: refusing merge conflict listings (%v) — %s holds the ceiling (0 disables; %s and %s set a listing's weight), %s an organization's share", err, EnvConflictAdmissionMaxMB, runtime.EnvConflictMaxFileMB, runtime.EnvConflictMaxTotalMB, EnvConflictOrgSharePercent)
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
// ceiling, and its organization's ledger (conflictShareKey of the identity
// the route's scope re-anchored on the run), at once or not at all: agent
// selects the weight of the agent's first phase. On a refusal it has
// already answered (503 past the ceiling, 429 past the organization's
// share, 500 on a malformed conflict bound — its logged detail names the
// variable); the caller returns. A nil gate (the operator's 0) admits every
// request.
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
	var org string
	if id, ok := auth.FromContext(r.Context()); ok {
		org = conflictShareKey(id)
	}
	a := &conflictAdmission{g: g, org: org}
	held, ledger := g.ceilingPart(weight), g.ledgerPart(weight)
	if !g.reserve(org, ledger) {
		s.writeConflictAdmissionRefusal(w, r, errConflictOrgShare)
		return nil, false
	}
	if !g.sem.TryAcquire(held) {
		g.unreserve(org, ledger)
		s.writeConflictAdmissionRefusal(w, r, errConflictCeiling)
		return nil, false
	}
	a.held, a.ledger = held, ledger
	return a, true
}

// writeConflictListing answers with res: encoded at its exact length in one
// allocation (runview.MergeConflictsResponse.AppendJSON), after which the
// request holds only the body of its admission, then written a slice (a
// MiB) at a time at a minimum rate judged over the whole response: the k-th
// MiB is due k write deadlines (EnvConflictWriteTimeout) after the write
// began, so a client ahead of the rate carries its lead from one slice to
// the next, but never more than conflictStallWindows deadlines after that
// slice's write begins — a client that stops reading ends the write, and
// the request's share, within them.
//
// The response is not over when the server's writes are: what the kernel
// has accepted but the peer has not, it keeps in the socket's send queue —
// outside the gate and the Go memory limit — and a peer that stops reading
// keeps it there for as long as it holds the connection, past any close.
// So, over HTTP/1 on TCP (abortableConn), the connection is set to reset on
// close (SO_LINGER 0) for the length of the write: a write the deadline
// ends closes it with its queued tail dropped. After the last flush the
// request waits, still holding its share, for the send queue to drain by
// the response's whole budget plus one deadline, with no stall longer than
// conflictStallWindows deadlines (sendQueueDrains); a queue that does not
// drain is reset, a drained one gets its graceful close back.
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
	start := time.Now()
	// setDeadline bounds the write of the response's first mib MiB: mib
	// deadlines after the start, and at most conflictStallWindows from now.
	setDeadline := func(mib int) {
		if d <= 0 {
			return
		}
		due := start.Add(time.Duration(mib) * d)
		if stall := time.Now().Add(conflictStallWindows * d); due.After(stall) {
			due = stall
		}
		if err := rc.SetWriteDeadline(due); err != nil {
			s.logger.Warn("server: the merge conflict listing of %s is written with no deadline: %v", r.URL.Path, err)
			d = 0
		}
	}
	var conn *net.TCPConn
	if d > 0 {
		if conn = abortableConn(r); conn != nil && conn.SetLinger(0) != nil {
			conn = nil
		}
	}
	slices := 0
	for off := 0; off < len(body); off += conflictWriteSlice {
		slices++
		setDeadline(slices)
		if _, err := w.Write(body[off:min(off+conflictWriteSlice, len(body))]); err != nil {
			return
		}
	}
	if d <= 0 {
		return
	}
	// The last bytes the server buffers go out within the response's
	// budget too; the connection's next request is written with none.
	setDeadline(slices)
	if err := rc.Flush(); err != nil {
		return
	}
	_ = rc.SetWriteDeadline(time.Time{})
	if conn == nil {
		return
	}
	if !sendQueueDrains(conn, start.Add(time.Duration(slices+1)*d), conflictStallWindows*d) {
		_ = conn.Close()
		return
	}
	_ = conn.SetLinger(-1)
}

// sendQueueDrains waits until c's kernel send queue is empty: by until, and
// with no stretch longer than stall in which the queue does not shrink. It
// reports false when it does not drain so, true once empty — or at once
// where the queue cannot be read (socketSendQueue).
func sendQueueDrains(c *net.TCPConn, until time.Time, stall time.Duration) bool {
	q, ok := socketSendQueue(c)
	if !ok {
		return true
	}
	last, progressed := q, time.Now()
	for q > 0 {
		if now := time.Now(); now.After(until) || now.Sub(progressed) > stall {
			return false
		}
		time.Sleep(20 * time.Millisecond)
		if q, ok = socketSendQueue(c); !ok {
			return true
		}
		if q < last {
			last, progressed = q, time.Now()
		}
	}
	return true
}

// servedConnKey carries, in a request's context, the connection the
// server accepted it on (withServedConn).
type servedConnKey struct{}

// withServedConn is the server's ConnContext: it puts the accepted
// connection in every request's context, for abortableConn.
func withServedConn(ctx context.Context, c net.Conn) context.Context {
	return context.WithValue(ctx, servedConnKey{}, c)
}

// abortableConn is the TCP connection r arrived on, when its close may be
// made an abortive reset: HTTP/1 only — an HTTP/2 connection carries other
// streams (its stream is reset by the protocol) — and nil for a connection
// that is not TCP (a test's, a unix socket), which queues no such tail.
func abortableConn(r *http.Request) *net.TCPConn {
	if r.ProtoMajor != 1 {
		return nil
	}
	c, _ := r.Context().Value(servedConnKey{}).(net.Conn)
	if tc, ok := c.(*tls.Conn); ok {
		c = tc.NetConn()
	}
	tcp, _ := c.(*net.TCPConn)
	return tcp
}
