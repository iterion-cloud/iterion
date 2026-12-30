package mfa

import (
	"context"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
)

// MemoryStore uses one coordinator with the account, PAT and session stores.
// Stored values are immutable. Publish replaces maps, never a live slice.
type MemoryStore struct {
	policy  memoryPolicies
	coord   *credentialtx.Memory
	factors map[string]Factor
	batches map[string]RecoveryBatch
	flows   map[string]flow
	devices map[string]RememberedDevice
	risk    map[string]riskMark
	hints   map[string]linkEvidenceRow
}

var _ Store = (*MemoryStore)(nil)
var _ EvidenceStore = (*MemoryStore)(nil)

func NewMemoryStore(coordinators ...*credentialtx.Memory) *MemoryStore {
	var coord *credentialtx.Memory
	if len(coordinators) > 0 {
		coord = coordinators[0]
	}
	if coord == nil {
		coord = credentialtx.SharedMemory()
	}
	return &MemoryStore{coord: coord, factors: map[string]Factor{}, batches: map[string]RecoveryBatch{}, flows: map[string]flow{}, devices: map[string]RememberedDevice{}, risk: map[string]riskMark{}, hints: map[string]linkEvidenceRow{}}
}

func (m *MemoryStore) clone() *MemoryStore {
	devices := make(map[string]RememberedDevice, len(m.devices))
	for k, v := range m.devices {
		devices[k] = v.Clone()
	}
	return &MemoryStore{coord: m.coord, policy: m.policy.copy(), factors: maps.Clone(m.factors), batches: maps.Clone(m.batches), flows: maps.Clone(m.flows), devices: devices, risk: maps.Clone(m.risk), hints: maps.Clone(m.hints)}
}
func (m *MemoryStore) publish(staged *MemoryStore) {
	m.policy = staged.policy
	m.factors, m.batches, m.flows, m.devices, m.risk, m.hints = staged.factors, staged.batches, staged.flows, staged.devices, staged.risk, staged.hints
}

// RecordLinkEvidence writes next in the caller's transaction, by an exact
// compare-and-set on prior.
func (m *MemoryStore) RecordLinkEvidence(ctx context.Context, user, credential string, prior *LinkEvidence, next LinkEvidence) error {
	if err := inAct(ctx); err != nil {
		return err
	}
	row, err := linkEvidenceRowOf(user, credential, next)
	if err != nil {
		return err
	}
	view, unlock, err := m.view(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	stored, ok := view.hints[row.ID]
	if prior == nil && ok || prior != nil && (!ok || !linkEvidenceEqual(stored.linkEvidence(), *prior)) {
		return credentialtx.ErrConflict
	}
	view.hints[row.ID] = row
	return nil
}

// ObserveLinkEvidence advances prior's watermark under the coordinator's
// lock: outside any transaction the view is the live store, so the
// advance serializes with every memory transaction.
func (m *MemoryStore) ObserveLinkEvidence(ctx context.Context, user, credential string, prior, next LinkEvidence) (bool, error) {
	if credentialtx.InTransaction(ctx) {
		return false, ErrObserveInTransaction
	}
	if err := observeStep(prior, next); err != nil {
		return false, err
	}
	row, err := linkEvidenceRowOf(user, credential, next)
	if err != nil {
		return false, err
	}
	view, unlock, err := m.view(ctx)
	if err != nil {
		return false, err
	}
	defer unlock()
	stored, ok := view.hints[row.ID]
	if !ok || !linkEvidenceEqual(stored.linkEvidence(), prior) {
		return false, nil
	}
	staged := view.clone()
	staged.hints[row.ID] = row
	m.publish(staged)
	return true, nil
}

func (m *MemoryStore) LinkEvidence(ctx context.Context, user string) (map[string]LinkEvidence, error) {
	view, unlock, err := m.view(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	return linkEvidenceOf(view.hints, user), nil
}

func (m *MemoryStore) NewestLinkEvidence(ctx context.Context, key ProviderKey) (LinkEvidence, error) {
	view, unlock, err := m.view(ctx)
	if err != nil {
		return LinkEvidence{}, err
	}
	defer unlock()
	var newest linkEvidenceRow
	for _, r := range view.hints {
		if r.TrustKey == key && (newest.ID == "" || r.FirstSeen.After(newest.FirstSeen) || r.FirstSeen.Equal(newest.FirstSeen) && r.ID < newest.ID) {
			newest = r
		}
	}
	return newest.linkEvidence(), nil
}

func (m *MemoryStore) view(ctx context.Context) (*MemoryStore, func(), error) {
	return credentialtx.ViewContext(ctx, m.coord, m, m.clone, m.publish)
}

func (m *MemoryStore) Factors(ctx context.Context, userID string) ([]Factor, error) {
	view, unlock, err := m.view(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	var factors []Factor
	for _, f := range view.factors {
		if f.UserID == userID {
			factors = append(factors, f.clone())
		}
	}
	slices.SortFunc(factors, func(a, b Factor) int { return strings.Compare(a.ID, b.ID) })
	return factors, nil
}
func (m *MemoryStore) Recovery(ctx context.Context, userID string) (RecoveryBatch, error) {
	view, unlock, err := m.view(ctx)
	if err != nil {
		return RecoveryBatch{}, err
	}
	defer unlock()
	return view.batches[userID].clone(), nil
}
func (m *MemoryStore) Visit(ctx context.Context, visitFactor func(Factor) error, visitBatch func(RecoveryBatch) error) error {
	view, unlock, err := m.view(ctx)
	if err != nil {
		return err
	}
	snapshot := view.clone()
	unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, f := range snapshot.factors {
		if err := visitFactor(f.clone()); err != nil {
			return err
		}
	}
	for _, b := range snapshot.batches {
		if err := visitBatch(b.clone()); err != nil {
			return err
		}
	}
	return ctx.Err()
}
func (m *MemoryStore) putFactor(ctx context.Context, old *Factor, f Factor) error {
	view, unlock, err := m.view(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	current, exists := view.factors[f.ID]
	if old == nil && exists || old != nil && (!exists || current.UserID != old.UserID || current.Stamp.Digest != old.Stamp.Digest || !current.valid()) {
		return ErrFactorChanged
	}
	view.factors[f.ID] = f.clone()
	return nil
}
func (m *MemoryStore) putRecovery(ctx context.Context, oldID string, b RecoveryBatch) error {
	view, unlock, err := m.view(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	if view.batches[b.UserID].ID != oldID {
		return ErrFactorChanged
	}
	view.batches[b.UserID] = b.clone()
	return nil
}
func (m *MemoryStore) RemoveFactor(ctx context.Context, userID, id string, version int64) error {
	if err := inAct(ctx); err != nil {
		return err
	}
	view, unlock, err := m.view(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	f, ok := view.factors[id]
	if !ok || f.UserID != userID || f.Version != version {
		return ErrFactorChanged
	}
	delete(view.factors, id)
	return nil
}
func (m *MemoryStore) RemoveRecovery(ctx context.Context, userID, id string) error {
	if err := inAct(ctx); err != nil {
		return err
	}
	view, unlock, err := m.view(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	if id == "" || view.batches[userID].ID != id {
		return ErrFactorChanged
	}
	delete(view.batches, userID)
	return nil
}

func (m *MemoryStore) putFlow(ctx context.Context, f flow, now time.Time) error {
	view, unlock, err := m.view(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	// Mirror the database TTL using the service clock, including in tests.
	maps.DeleteFunc(view.flows, func(_ string, p flow) bool { return !now.Before(p.ExpiresAt) })
	if _, exists := view.flows[f.ID]; exists {
		return ErrExpiredChallenge
	}
	view.flows[f.ID] = f.clone()
	return nil
}
func (m *MemoryStore) getFlow(ctx context.Context, id string, enrollment, attempt bool, now time.Time) (flow, error) {
	view, unlock, err := m.view(ctx)
	if err != nil {
		return flow{}, err
	}
	defer unlock()
	f, ok := view.flows[id]
	if !ok || (f.Pending != nil) != enrollment || !now.Before(f.ExpiresAt) || f.Attempts >= f.MaxAttempts {
		return flow{}, ErrExpiredChallenge
	}
	if attempt {
		f.Attempts++
		view.flows[id] = f
	}
	return f.clone(), nil
}
func (m *MemoryStore) consumeFlow(ctx context.Context, f flow, now time.Time, mailed bool) error {
	view, unlock, err := m.view(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	current, ok := view.flows[f.ID]
	if !ok || !now.Before(current.ExpiresAt) || !current.Binding.equal(f.Binding) || (current.Pending != nil) != (f.Pending != nil) ||
		mailed && (f.Mailed == nil || current.Mailed.revision() != f.Mailed.Revision) {
		return ErrExpiredChallenge
	}
	delete(view.flows, f.ID)
	return nil
}
func (m *MemoryStore) verifyFlow(ctx context.Context, f flow, receipt Proof, expires, now time.Time) error {
	if err := inAct(ctx); err != nil {
		return err
	}
	view, unlock, err := m.view(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	current, ok := view.flows[f.ID]
	if !ok || !now.Before(current.ExpiresAt) || current.Receipt != nil {
		return ErrExpiredChallenge
	}
	current = current.clone()
	stored := storedProof(receipt)
	current.Receipt, current.ExpiresAt = &stored, expires
	view.flows[f.ID] = current
	return nil
}

// holdsReceipt reports a receipt of one session root.
func (f flow) holdsReceipt(userID, root string, generation int64) bool {
	b := f.Binding
	return b.UserID == userID && b.Generation == generation && b.Root == root && f.Receipt != nil
}

func (m *MemoryStore) listReceipts(ctx context.Context, userID, root string, generation int64, now time.Time) ([]flow, error) {
	view, unlock, err := m.view(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	var out []flow
	for _, f := range view.flows {
		if f.holdsReceipt(userID, root, generation) && now.Before(f.ExpiresAt) {
			out = append(out, f.clone())
		}
	}
	slices.SortFunc(out, func(a, b flow) int { return strings.Compare(a.ID, b.ID) })
	return out, nil
}

func (m *MemoryStore) moveReceipts(ctx context.Context, userID, from, to string, generation int64) error {
	if err := inAct(ctx); err != nil {
		return err
	}
	view, unlock, err := m.view(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	for id, f := range view.flows {
		if f.holdsReceipt(userID, from, generation) {
			f = f.clone()
			f.Binding.Root = to
			view.flows[id] = f
		}
	}
	return nil
}
func (m *MemoryStore) putMailed(ctx context.Context, f flow, next mailedCode, expires, now time.Time) error {
	if err := inAct(ctx); err != nil {
		return err
	}
	view, unlock, err := m.view(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	current, ok := view.flows[f.ID]
	if !ok || !now.Before(current.ExpiresAt) || !current.Binding.equal(f.Binding) || current.Pending != nil {
		return ErrExpiredChallenge
	}
	if current.Mailed.revision() != f.Mailed.revision() {
		return credentialtx.ErrConflict
	}
	current = current.clone()
	mailed := next.clone()
	current.Mailed, current.ExpiresAt = &mailed, expires
	view.flows[f.ID] = current
	return nil
}
func (m *MemoryStore) endMailed(ctx context.Context, userID string) error {
	if err := inAct(ctx); err != nil {
		return err
	}
	view, unlock, err := m.view(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	for id, f := range view.flows {
		if f.Binding.UserID != userID || f.Mailed == nil || len(f.Mailed.Digest) == 0 {
			continue
		}
		f = f.clone()
		cleared := f.Mailed.cleared()
		f.Mailed = &cleared
		view.flows[id] = f
	}
	return nil
}
func (m *MemoryStore) claimMailedCode(ctx context.Context, userID string, now time.Time) (time.Duration, error) {
	if err := inAct(ctx); err != nil {
		return 0, err
	}
	view, unlock, err := m.view(ctx)
	if err != nil {
		return 0, err
	}
	defer unlock()
	r := view.risk[userID]
	kept, wait := mailedWindow(r.MailedCodes, now)
	if wait > 0 {
		return wait, nil
	}
	r.UserID, r.MailedCodes = userID, append(kept, now)
	view.risk[userID] = r
	return 0, nil
}

// Invalidate removes older generations, preserving challenges started under
// the newly raised generation. DeleteByUser also erases every generation.
func (m *MemoryStore) Invalidate(ctx context.Context, userID string, belowGeneration int64) error {
	if err := inAct(ctx); err != nil {
		return err
	}
	view, unlock, err := m.view(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	maps.DeleteFunc(view.flows, func(_ string, f flow) bool {
		return f.Binding.UserID == userID && f.Binding.Generation < belowGeneration
	})
	return nil
}
func (m *MemoryStore) DeleteByUser(ctx context.Context, userID string) error {
	if err := inAct(ctx); err != nil {
		return err
	}
	view, unlock, err := m.view(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	maps.DeleteFunc(view.flows, func(_ string, f flow) bool { return f.Binding.UserID == userID })
	maps.DeleteFunc(view.factors, func(_ string, f Factor) bool { return f.UserID == userID })
	delete(view.batches, userID)
	for id, d := range view.devices {
		if d.UserID == userID {
			delete(view.devices, id)
		}
	}
	delete(view.risk, userID)
	maps.DeleteFunc(view.hints, func(_ string, r linkEvidenceRow) bool { return r.UserID == userID })
	return nil
}
