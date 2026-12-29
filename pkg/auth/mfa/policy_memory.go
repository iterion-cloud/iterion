package mfa

import (
	"context"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
)

type memoryPolicies struct {
	current  map[string]Revision
	history  []Revision
	users    map[string]Timeline
	trust    []TrustChange
	sequence int64
}

func (m memoryPolicies) copy() memoryPolicies {
	return memoryPolicies{maps.Clone(m.current), slices.Clone(m.history), maps.Clone(m.users), slices.Clone(m.trust), m.sequence}
}
func (m *MemoryStore) PolicySnapshot(ctx context.Context, keys []string, after int64) (Snapshot, error) {
	v, unlock, err := m.view(ctx)
	if err != nil {
		return Snapshot{}, err
	}
	defer unlock()
	result := Snapshot{Current: map[string]Revision{}}
	for k, r := range v.policy.current {
		if keys == nil || slices.Contains(keys, k) {
			result.Current[k] = r.clone()
		}
	}
	if after >= 0 {
		for _, r := range v.policy.history {
			if r.Sequence > after && (keys == nil || slices.Contains(keys, r.Key)) {
				result.Changes = append(result.Changes, r.clone())
			}
		}
	}
	return result, nil
}
func (m *MemoryStore) FencePolicy(ctx context.Context, _ []string) error { return inAct(ctx) }
func (m *MemoryStore) CommitPolicy(ctx context.Context, r Revision) error {
	if err := inAct(ctx); err != nil {
		return err
	}
	v, unlock, err := m.view(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	if r.Revision != v.policy.current[r.Key].Revision+1 {
		return credentialtx.ErrConflict
	}
	if v.policy.current == nil {
		v.policy.current = map[string]Revision{}
	}
	r.Sequence = v.policy.nextSequence()
	r = r.clone()
	v.policy.current[r.Key] = r
	v.policy.history = append(v.policy.history, r)
	return nil
}

// nextSequence allocates on the counter policy revisions and trust changes
// share.
func (m *memoryPolicies) nextSequence() int64 {
	m.sequence++
	return m.sequence
}
func (m *MemoryStore) Sequence(ctx context.Context) (int64, error) {
	if err := inAct(ctx); err != nil {
		return 0, err
	}
	v, unlock, err := m.view(ctx)
	if err != nil {
		return 0, err
	}
	defer unlock()
	return v.policy.sequence, nil
}
func (m *MemoryStore) CommitTrustChange(ctx context.Context, c TrustChange) (int64, error) {
	if err := m.FencePolicy(ctx, []string{TrustFenceKey(c.Key)}); err != nil {
		return 0, err
	}
	v, unlock, err := m.view(ctx)
	if err != nil {
		return 0, err
	}
	defer unlock()
	c.Sequence = v.policy.nextSequence()
	v.policy.trust = append(v.policy.trust, c.clone())
	return c.Sequence, nil
}
func (m *MemoryStore) TrustChanges(ctx context.Context, keys []ProviderKey, after int64) ([]TrustChange, error) {
	v, unlock, err := m.view(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	var out []TrustChange
	for _, c := range v.policy.trust {
		if c.Sequence > after && slices.Contains(keys, c.Key) {
			out = append(out, c.clone())
		}
	}
	return out, nil
}
func (m *MemoryStore) ReadTimeline(ctx context.Context, id string) (Timeline, error) {
	v, unlock, err := m.view(ctx)
	if err != nil {
		return Timeline{}, err
	}
	defer unlock()
	t := v.policy.users[id].Clone()
	t.UserID = id
	return t, nil
}
func (m *MemoryStore) SaveTimeline(ctx context.Context, t Timeline) error {
	if err := inAct(ctx); err != nil {
		return err
	}
	v, unlock, err := m.view(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	if v.policy.users[t.UserID].Version != t.Version {
		return credentialtx.ErrConflict
	}
	if v.policy.users == nil {
		v.policy.users = map[string]Timeline{}
	}
	t.Version++
	v.policy.users[t.UserID] = t.Clone()
	return nil
}
func (m *MemoryStore) EraseTimeline(ctx context.Context, id string) error {
	if err := inAct(ctx); err != nil {
		return err
	}
	v, unlock, err := m.view(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	delete(v.policy.users, id)
	return nil
}
func (m *MemoryStore) PurgePolicies(ctx context.Context, keys []string) error {
	v, unlock, err := m.view(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	for _, k := range keys {
		delete(v.policy.current, k)
	}
	v.policy.history = slices.DeleteFunc(v.policy.history, func(r Revision) bool { return slices.Contains(keys, r.Key) })
	for id, t := range v.policy.users {
		before := len(t.Levels) + len(t.Awards) + len(t.Ended) + len(t.Warnings)
		t = t.Clone()
		t.Levels = slices.DeleteFunc(t.Levels, func(d Deadline) bool { return slices.Contains(keys, d.Key) })
		purged := func(a Award) bool { return slices.Contains(keys, a.At) || slices.Contains(keys, a.Setter) }
		t.Awards = slices.DeleteFunc(t.Awards, purged)
		t.Ended = slices.DeleteFunc(t.Ended, purged)
		t.Warnings = slices.DeleteFunc(t.Warnings, func(n Notice) bool { return slices.Contains(keys, n.Scope) })
		if before == len(t.Levels)+len(t.Awards)+len(t.Ended)+len(t.Warnings) {
			continue
		}
		t.Version++
		if !t.NextNotice.IsZero() {
			t.Reschedule(t.NextNotice)
		}
		v.policy.users[id] = t
	}
	return nil
}
func (m *MemoryStore) DueWarnings(ctx context.Context, now time.Time, limit int) ([]string, error) {
	v, unlock, err := m.view(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	var ids []string
	for id, t := range v.policy.users {
		if !t.NextNotice.IsZero() && !t.NextNotice.After(now) {
			ids = append(ids, id)
		}
	}
	slices.SortFunc(ids, func(a, b string) int {
		if c := v.policy.users[a].NextNotice.Compare(v.policy.users[b].NextNotice); c != 0 {
			return c
		}
		return strings.Compare(a, b)
	})
	if limit > 0 && len(ids) > limit {
		ids = ids[:limit]
	}
	return ids, nil
}
