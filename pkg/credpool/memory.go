package credpool

import (
	"context"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
	"github.com/iterion-cloud/iterion/pkg/internal/storekit"
	"maps"
	"sort"
	"sync"
	"time"
)

// The in-process stores back local mode and tests. Their semantics are the
// contract the Mongo implementations must match — when the two drift, this
// file is the one that is right.

// ---------------------------------------------------------------------------
// Pools
// ---------------------------------------------------------------------------

type MemoryPoolStore struct {
	m map[string]Pool
}

func NewMemoryPoolStore() *MemoryPoolStore { return &MemoryPoolStore{m: map[string]Pool{}} }

func (s *MemoryPoolStore) GetByOrg(ctx context.Context, orgID string) (Pool, error) {
	s, unlock, err := s.view(ctx)
	if err != nil {
		return Pool{}, err
	}
	defer unlock()
	for _, p := range s.m {
		if p.OrgID == orgID {
			return p, nil
		}
	}
	return Pool{}, ErrNotFound
}

func (s *MemoryPoolStore) Get(ctx context.Context, id string) (Pool, error) {
	s, unlock, err := s.view(ctx)
	if err != nil {
		return Pool{}, err
	}
	defer unlock()
	p, ok := s.m[id]
	if !ok {
		return Pool{}, ErrNotFound
	}
	return p, nil
}

func (s *MemoryPoolStore) ListEnabled(ctx context.Context) ([]Pool, error) {
	s, unlock, err := s.view(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	var out []Pool
	for _, p := range s.m {
		if p.Enabled {
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (s *MemoryPoolStore) ListAll(ctx context.Context) ([]Pool, error) {
	s, unlock, err := s.view(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	out := make([]Pool, 0, len(s.m))
	for _, p := range s.m {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (s *MemoryPoolStore) Upsert(ctx context.Context, p Pool) error {
	s, unlock, err := s.view(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	now := time.Now().UTC()
	if existing, ok := s.m[p.ID]; ok {
		p.CreatedAt = existing.CreatedAt
	} else if p.CreatedAt.IsZero() {
		p.CreatedAt = now
	}
	p.UpdatedAt = now
	s.m[p.ID] = p
	return nil
}

func (s *MemoryPoolStore) Delete(ctx context.Context, id string) error {
	s, unlock, err := s.view(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	if _, ok := s.m[id]; !ok {
		return ErrNotFound
	}
	delete(s.m, id)
	return nil
}

// ---------------------------------------------------------------------------
// Pledges
// ---------------------------------------------------------------------------

type MemoryPledgeStore struct {
	m map[string]Pledge
}

func NewMemoryPledgeStore() *MemoryPledgeStore { return &MemoryPledgeStore{m: map[string]Pledge{}} }

func (s *MemoryPledgeStore) Get(ctx context.Context, id string) (Pledge, error) {
	s, unlock, err := s.view(ctx)
	if err != nil {
		return Pledge{}, err
	}
	defer unlock()
	p, ok := s.m[id]
	if !ok {
		return Pledge{}, ErrNotFound
	}
	return p, nil
}

func (s *MemoryPledgeStore) ListByPool(ctx context.Context, poolID string) ([]Pledge, error) {
	s, unlock, err := s.view(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	var out []Pledge
	for _, p := range s.m {
		if p.PoolID == poolID {
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (s *MemoryPledgeStore) ListByUser(ctx context.Context, userID string) ([]Pledge, error) {
	s, unlock, err := s.view(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	var out []Pledge
	for _, p := range s.m {
		if p.UserID == userID {
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (s *MemoryPledgeStore) Upsert(ctx context.Context, p Pledge) error {
	s, unlock, err := s.view(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	if p.ID == "" {
		p.ID = PledgeID(p.UserID, p.Source, p.Ref, p.KeyID)
	}
	now := time.Now().UTC()
	if existing, ok := s.m[p.ID]; ok {
		p.CreatedAt = existing.CreatedAt
	} else if p.CreatedAt.IsZero() {
		p.CreatedAt = now
	}
	p.UpdatedAt = now
	s.m[p.ID] = p
	return nil
}

func (s *MemoryPledgeStore) TouchLastServed(ctx context.Context, id string, when time.Time) error {
	s, unlock, err := s.view(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	p, ok := s.m[id]
	if !ok {
		return ErrNotFound
	}
	t := when.UTC()
	p.LastServedAt = &t
	p.UpdatedAt = t
	s.m[id] = p
	return nil
}

func (s *MemoryPledgeStore) Delete(ctx context.Context, id string) error {
	s, unlock, err := s.view(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	if _, ok := s.m[id]; !ok {
		return ErrNotFound
	}
	delete(s.m, id)
	return nil
}

// ---------------------------------------------------------------------------
// Leases
// ---------------------------------------------------------------------------

type MemoryLeaseStore struct {
	m map[string]Lease
}

func NewMemoryLeaseStore() *MemoryLeaseStore { return &MemoryLeaseStore{m: map[string]Lease{}} }

func (s *MemoryLeaseStore) Put(ctx context.Context, l Lease) error {
	s, release := s.actionView(ctx)
	defer release()
	if l.ID == "" {
		return ErrNotFound
	}
	s.m[l.ID] = l
	return nil
}

func (s *MemoryLeaseStore) Get(ctx context.Context, leaseID string) (Lease, error) {
	s, release := s.actionView(ctx)
	defer release()
	l, ok := s.m[leaseID]
	if !ok {
		return Lease{}, ErrNotFound
	}
	return l, nil
}

func (s *MemoryLeaseStore) GetOpenByRun(ctx context.Context, runID string) (Lease, error) {
	open, err := s.ListOpenByRun(ctx, runID)
	if err != nil {
		return Lease{}, err
	}
	if len(open) == 0 {
		return Lease{}, ErrNotFound
	}
	return open[0], nil // newest first
}

func (s *MemoryLeaseStore) ListOpenByRun(ctx context.Context, runID string) ([]Lease, error) {
	s, release := s.actionView(ctx)
	defer release()
	var out []Lease
	for _, l := range s.m {
		if l.RunID == runID && !l.Closed {
			out = append(out, l)
		}
	}
	// Newest first: a map's iteration order is randomised, and picking
	// arbitrarily here would charge an arbitrary donor.
	sort.Slice(out, func(i, j int) bool { return out[i].AcquiredAt.After(out[j].AcquiredAt) })
	return out, nil
}

func (s *MemoryLeaseStore) HasServedAttempt(ctx context.Context, runID, pledgeID string) (bool, error) {
	s, release := s.actionView(ctx)
	defer release()
	for _, l := range s.m {
		if l.RunID == runID && l.PledgeID == pledgeID && !isNonAdmission(l.Outcome) {
			return true, nil
		}
	}
	return false, nil
}

func (s *MemoryLeaseStore) Close(ctx context.Context, leaseID string, costUSD float64, outcome string, when time.Time) (bool, error) {
	s, release := s.actionView(ctx)
	defer release()
	l, ok := s.m[leaseID]
	if !ok {
		return false, ErrNotFound
	}
	if l.Closed {
		// Already reported. Losing this race is how a redelivered report
		// learns not to charge the donor a second time.
		return false, nil
	}
	l.Closed = true
	l.CostUSD += costUSD
	l.Outcome = outcome
	t := when.UTC()
	l.ClosedAt = &t
	s.m[leaseID] = l
	return true, nil
}

func (s *MemoryLeaseStore) Reopen(ctx context.Context, leaseID string, supersededAt time.Time) (bool, error) {
	s, release := s.actionView(ctx)
	defer release()
	l, ok := s.m[leaseID]
	if !ok {
		return false, ErrNotFound
	}
	if !l.Closed || l.Outcome != OutcomeSuperseded || l.ClosedAt == nil || !l.ClosedAt.Equal(supersededAt) {
		return false, nil
	}
	l.Closed = false
	l.Outcome = ""
	l.ClosedAt = nil
	s.m[leaseID] = l
	return true, nil
}

// ClearHeld lifts the reset_hold mark from every lease of the entry — see
// LeaseStore.ClearHeld.
func (s *MemoryLeaseStore) ClearHeld(ctx context.Context, pledgeID string) (int, error) {
	s, release := s.actionView(ctx)
	defer release()
	n := 0
	for id, l := range s.m {
		if l.PledgeID == pledgeID && l.Held {
			l.Held = false
			s.m[id] = l
			n++
		}
	}
	return n, nil
}

// ListByRun returns every lease of a run, any state, newest acquired
// first — see LeaseStore.ListByRun.
func (s *MemoryLeaseStore) ListByRun(ctx context.Context, runID string) ([]Lease, error) {
	s, release := s.actionView(ctx)
	defer release()
	var out []Lease
	for _, l := range s.m {
		if l.RunID == runID {
			out = append(out, l)
		}
	}
	// Newest acquired first; a tie (rows written before the acquisition
	// floor) is ordered by lease id, descending, so the report's pin is
	// deterministic.
	sort.Slice(out, func(i, j int) bool {
		if !out[i].AcquiredAt.Equal(out[j].AcquiredAt) {
			return out[i].AcquiredAt.After(out[j].AcquiredAt)
		}
		return out[i].ID > out[j].ID
	})
	return out, nil
}

// StampSupersededReport marks a superseded lease as reported by its own
// attempt — see LeaseStore.StampSupersededReport.
func (s *MemoryLeaseStore) StampSupersededReport(ctx context.Context, leaseID string, costUSD float64, when time.Time) (bool, error) {
	s, release := s.actionView(ctx)
	defer release()
	l, ok := s.m[leaseID]
	if !ok {
		return false, ErrNotFound
	}
	if !l.Closed || (l.Outcome != OutcomeSuperseded && l.Outcome != OutcomeSupersededGrantless) {
		return false, nil
	}
	l.Outcome = OutcomeSupersededReported
	l.CostUSD += costUSD
	t := when.UTC()
	l.ClosedAt = &t
	s.m[leaseID] = l
	return true, nil
}

// SetSupersededByPublication records the publication a grantless takeover
// was published at — see LeaseStore.SetSupersededByPublication.
func (s *MemoryLeaseStore) SetSupersededByPublication(ctx context.Context, leaseID string, publishedAt time.Time) error {
	s, release := s.actionView(ctx)
	defer release()
	l, ok := s.m[leaseID]
	if !ok {
		return ErrNotFound
	}
	t := publishedAt.UTC()
	l.SupersededByPublishedAt = &t
	s.m[leaseID] = l
	return nil
}

func (s *MemoryLeaseStore) AddCost(ctx context.Context, leaseID string, costUSD float64) (bool, error) {
	s, release := s.actionView(ctx)
	defer release()
	l, ok := s.m[leaseID]
	if !ok {
		return false, ErrNotFound
	}
	if l.Closed && l.Outcome != OutcomeSuperseded && l.Outcome != OutcomeSupersededGrantless {
		return false, nil
	}
	l.CostUSD += costUSD
	s.m[leaseID] = l
	return true, nil
}

func (s *MemoryLeaseStore) LiveCommitment(ctx context.Context, pledgeID, excludeRunID string, now time.Time) (int, float64, error) {
	s, release := s.actionView(ctx)
	defer release()
	n, committed := 0, 0.0
	for _, l := range s.m {
		if excludeRunID != "" && l.RunID == excludeRunID {
			continue
		}
		if l.PledgeID == pledgeID && !l.Closed && now.Before(l.ExpiresAt) {
			n++
			committed += l.GrantedCostUSD
		}
	}
	return n, committed, nil
}

func (s *MemoryLeaseStore) ListExpired(ctx context.Context, now time.Time, limit int) ([]Lease, error) {
	s, release := s.actionView(ctx)
	defer release()
	var out []Lease
	for _, l := range s.m {
		if !l.Closed && !now.Before(l.ExpiresAt) {
			out = append(out, l)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ExpiresAt.Before(out[j].ExpiresAt) })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *MemoryLeaseStore) ListByDonor(ctx context.Context, donorID string, limit int) ([]Lease, error) {
	s, release := s.actionView(ctx)
	defer release()
	var out []Lease
	for _, l := range s.m {
		if l.DonorID == donorID {
			out = append(out, l)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].AcquiredAt.After(out[j].AcquiredAt) })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// Ledger
// ---------------------------------------------------------------------------

type memBucket struct {
	runs                     int
	costMillis               int64
	inputTokens, outputToken int64
	aggregateTokens          int64
}

type MemoryLedger struct {
	mu sync.Mutex
	m  map[string]*memBucket
}

func NewMemoryLedger() *MemoryLedger { return &MemoryLedger{m: map[string]*memBucket{}} }

func (l *MemoryLedger) bucket(key string) *memBucket {
	b, ok := l.m[key]
	if !ok {
		b = &memBucket{}
		l.m[key] = b
	}
	return b
}

func (l *MemoryLedger) Reserve(_ context.Context, pledgeID string, when time.Time, lim Limits, live LiveCommitment) (float64, DenyReason, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if lim.MaxConcurrentRuns > 0 && live.Runs >= lim.MaxConcurrentRuns {
		return 0, DenyConcurrency, nil
	}
	day := l.bucket(ledgerKey(pledgeID, periodDay, dayKey(when)))
	week := l.bucket(ledgerKey(pledgeID, periodWeek, weekKey(when)))

	// day.runs+1 — the judgement covers the admission at hand.
	remaining, deny := decide(lim, day.runs+1, millisToCost(day.costMillis), millisToCost(week.costMillis), live)
	if deny != DenyNone {
		return 0, deny, nil
	}
	day.runs++
	return remaining, DenyNone, nil
}

func (l *MemoryLedger) Renew(_ context.Context, pledgeID string, when time.Time, lim Limits, live LiveCommitment) (float64, DenyReason, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if lim.MaxConcurrentRuns > 0 && live.Runs >= lim.MaxConcurrentRuns {
		return 0, DenyConcurrency, nil
	}
	day := l.bucket(ledgerKey(pledgeID, periodDay, dayKey(when)))
	week := l.bucket(ledgerKey(pledgeID, periodWeek, weekKey(when)))
	// runsAfterAdmit = 0 skips the run-count ceiling: this run was already
	// counted when it was first admitted.
	return decideRenew(lim, millisToCost(day.costMillis), millisToCost(week.costMillis), live)
}

// decideRenew is decide() with the run-count ceiling left out — and ONLY
// that one. MaxConcurrentRuns must survive: decide derives the per-slot
// share from it, so dropping it would hand a resumed run the donor's whole
// remaining allowance and refuse the very siblings they allowed.
func decideRenew(lim Limits, daySpent, weekSpent float64, live LiveCommitment) (float64, DenyReason, error) {
	remaining, deny := decide(Limits{
		MaxUSDPerDay:      lim.MaxUSDPerDay,
		MaxUSDPerWeek:     lim.MaxUSDPerWeek,
		MaxConcurrentRuns: lim.MaxConcurrentRuns,
	}, 0, daySpent, weekSpent, live)
	return remaining, deny, nil
}

func (l *MemoryLedger) ReleaseRun(_ context.Context, pledgeID string, when time.Time) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if b, ok := l.m[ledgerKey(pledgeID, periodDay, dayKey(when))]; ok && b.runs > 0 {
		b.runs--
	}
	return nil
}

func (l *MemoryLedger) AddSpend(_ context.Context, pledgeID string, when time.Time, costUSD float64, in, out, aggregate int64) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	millis := CostToMillis(costUSD)
	if millis == 0 && in <= 0 && out <= 0 && aggregate <= 0 {
		return nil
	}
	for _, key := range []string{
		ledgerKey(pledgeID, periodDay, dayKey(when)),
		ledgerKey(pledgeID, periodWeek, weekKey(when)),
	} {
		b := l.bucket(key)
		b.costMillis += millis
		if in > 0 {
			b.inputTokens += in
		}
		if out > 0 {
			b.outputToken += out
		}
		if aggregate > 0 {
			b.aggregateTokens += aggregate
		}
	}
	return nil
}

func (l *MemoryLedger) Usage(_ context.Context, pledgeID string, when time.Time) (Usage, Usage, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.usageLocked(pledgeID, periodDay, dayKey(when)), l.usageLocked(pledgeID, periodWeek, weekKey(when)), nil
}

func (l *MemoryLedger) usageLocked(pledgeID, period, key string) Usage {
	u := Usage{Period: periodName(period), Key: key}
	if b, ok := l.m[ledgerKey(pledgeID, period, key)]; ok {
		u.Runs = b.runs
		u.CostUSD = millisToCost(b.costMillis)
		u.InputTokens = b.inputTokens
		u.OutputTokens = b.outputToken
	}
	return u
}

func (l *MemoryLedger) UsageMany(_ context.Context, pledgeIDs []string, when time.Time) (map[string]Usage, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	key := dayKey(when)
	out := make(map[string]Usage, len(pledgeIDs))
	for _, id := range pledgeIDs {
		out[id] = l.usageLocked(id, periodDay, key)
	}
	return out, nil
}

func periodName(period string) string {
	if period == periodWeek {
		return "week"
	}
	return "day"
}

// ---------------------------------------------------------------------------
// Pool patch + attachments (ADR-164)
// ---------------------------------------------------------------------------

// Patch applies the named fields to the stored row (PoolPatch.applyTo).
func (s *MemoryPoolStore) Patch(ctx context.Context, id string, p PoolPatch) (Pool, error) {
	s, unlock, err := s.view(ctx)
	if err != nil {
		return Pool{}, err
	}
	defer unlock()
	cur, ok := s.m[id]
	if !ok {
		return Pool{}, ErrNotFound
	}
	p.applyTo(&cur)
	cur.UpdatedAt = time.Now().UTC()
	s.m[id] = cur
	return cur, nil
}

// MemoryAttachmentStore is the in-process attachment twin. Its semantics
// are the contract the Mongo twin must match.
type MemoryAttachmentStore struct {
	m map[string]Attachment
}

func NewMemoryAttachmentStore() *MemoryAttachmentStore {
	return &MemoryAttachmentStore{m: map[string]Attachment{}}
}

func (s *MemoryAttachmentStore) Get(ctx context.Context, scopeID string) (Attachment, error) {
	s, unlock, err := s.view(ctx)
	if err != nil {
		return Attachment{}, err
	}
	defer unlock()
	a, ok := s.m[scopeID]
	if !ok {
		return Attachment{}, ErrNotFound
	}
	return a, nil
}

func (s *MemoryAttachmentStore) Put(ctx context.Context, a Attachment) error {
	s, unlock, err := s.view(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	now := time.Now().UTC()
	if prev, ok := s.m[a.ScopeID]; ok {
		a.CreatedAt = prev.CreatedAt
	} else if a.CreatedAt.IsZero() {
		a.CreatedAt = now
	}
	if a.UpdatedAt.IsZero() {
		a.UpdatedAt = now
	}
	s.m[a.ScopeID] = a
	return nil
}

func (s *MemoryAttachmentStore) PutIfAbsent(ctx context.Context, a Attachment) (bool, error) {
	s, unlock, err := s.view(ctx)
	if err != nil {
		return false, err
	}
	defer unlock()
	if _, exists := s.m[a.ScopeID]; exists {
		return false, nil
	}
	a.CreatedAt = time.Now().UTC()
	a.UpdatedAt = a.CreatedAt
	s.m[a.ScopeID] = a
	return true, nil
}

func (s *MemoryAttachmentStore) PutIfUnchanged(ctx context.Context, a Attachment, expected time.Time) (bool, error) {
	s, unlock, err := s.view(ctx)
	if err != nil {
		return false, err
	}
	defer unlock()
	prev, ok := s.m[a.ScopeID]
	if !ok {
		return false, ErrNotFound
	}
	if !prev.UpdatedAt.Equal(expected) {
		return false, nil
	}
	a.UpdatedAt = time.Now().UTC()
	s.m[a.ScopeID] = a
	return true, nil
}

func (s *MemoryAttachmentStore) DeleteIfUnchanged(ctx context.Context, scopeID string, expected time.Time) (bool, error) {
	s, unlock, err := s.view(ctx)
	if err != nil {
		return false, err
	}
	defer unlock()
	prev, ok := s.m[scopeID]
	if !ok {
		return false, ErrNotFound
	}
	if !prev.UpdatedAt.Equal(expected) {
		return false, nil
	}
	delete(s.m, scopeID)
	return true, nil
}

func (s *MemoryAttachmentStore) Delete(ctx context.Context, scopeID string) error {
	s, unlock, err := s.view(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	if _, ok := s.m[scopeID]; !ok {
		return ErrNotFound
	}
	delete(s.m, scopeID)
	return nil
}

func (s *MemoryAttachmentStore) List(ctx context.Context) ([]Attachment, error) {
	s, unlock, err := s.view(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	var out []Attachment
	for _, a := range s.m {
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ScopeID < out[j].ScopeID })
	return out, nil
}

// LiveCommitmentByAttachment reports what ONE ATTACHMENT currently has at
// stake across its open leases — the attachment-level twin of the pledge
// LiveCommitment. Same "the asking run excludes itself" rule.
func (s *MemoryLeaseStore) LiveCommitmentByAttachment(ctx context.Context, attachmentScopeID, excludeRunID string, now time.Time) (int, float64, error) {
	s, release := s.actionView(ctx)
	defer release()
	runs, committed := 0, 0.0
	for _, l := range s.m {
		if l.AttachmentID != attachmentScopeID || l.Closed || !l.ExpiresAt.After(now) {
			continue
		}
		if excludeRunID != "" && l.RunID == excludeRunID {
			continue
		}
		runs++
		committed += l.GrantedCostUSD
	}
	return runs, committed, nil
}

func (m *MemoryPoolStore) view(ctx context.Context) (*MemoryPoolStore, func(), error) {
	return credentialtx.ViewContext(ctx, credentialtx.SharedMemory(), m, func() *MemoryPoolStore {
		return &MemoryPoolStore{m: maps.Clone(m.m)}
	}, func(v *MemoryPoolStore) { m.m = v.m })
}

func (m *MemoryAttachmentStore) view(ctx context.Context) (*MemoryAttachmentStore, func(), error) {
	return credentialtx.ViewContext(ctx, credentialtx.SharedMemory(), m, func() *MemoryAttachmentStore {
		return &MemoryAttachmentStore{m: maps.Clone(m.m)}
	}, func(v *MemoryAttachmentStore) { m.m = v.m })
}

func (m *MemoryPledgeStore) view(ctx context.Context) (*MemoryPledgeStore, func(), error) {
	return credentialtx.ViewContext(ctx, credentialtx.SharedMemory(), m, func() *MemoryPledgeStore {
		return &MemoryPledgeStore{m: maps.Clone(m.m)}
	}, func(v *MemoryPledgeStore) { m.m = v.m })
}

func (m *MemoryLeaseStore) actionView(ctx context.Context) (*MemoryLeaseStore, func()) {
	return credentialtx.View(ctx, credentialtx.SharedMemory(), m, func() *MemoryLeaseStore {
		return &MemoryLeaseStore{m: storekit.Snapshot(m.m)}
	}, func(v *MemoryLeaseStore) { m.m = v.m })
}
