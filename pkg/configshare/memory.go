package configshare

import (
	"context"
	"errors"
	"fmt"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
	"github.com/iterion-cloud/iterion/pkg/internal/storekit"
	"sort"

	"time"
)

// MemoryStore is an in-memory Store for desktop/local mode and tests. Cloud
// uses the Mongo store (multi-replica; survives ephemeral runner pods).
type MemoryStore struct {
	shares     map[string]*Share
	deliveries []*Delivery
}

// NewMemoryStore returns an empty in-memory Store.
func NewMemoryStore() *MemoryStore { return &MemoryStore{shares: map[string]*Share{}} }

func (m *MemoryStore) Create(ctx context.Context, s *Share) error {
	m, release := m.actionView(ctx)
	defer release()
	if _, ok := m.shares[s.ID]; ok {
		return fmt.Errorf("configshare: share %q already exists", s.ID)
	}
	cp := *s
	m.shares[s.ID] = &cp
	return nil
}

func (m *MemoryStore) GetByID(ctx context.Context, id string) (*Share, error) {
	m, release := m.actionView(ctx)
	defer release()
	s, ok := m.shares[id]
	if !ok {
		return nil, ErrNotFound
	}
	cp := *s
	return &cp, nil
}

func (m *MemoryStore) ListByTenant(ctx context.Context, tenantID string) ([]*Share, error) {
	m, release := m.actionView(ctx)
	defer release()
	var out []*Share
	for _, s := range m.shares {
		if s.TenantID == tenantID {
			cp := *s
			out = append(out, &cp)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out, nil
}

func (m *MemoryStore) Update(ctx context.Context, s *Share) error {
	m, release := m.actionView(ctx)
	defer release()
	if _, ok := m.shares[s.ID]; !ok {
		return ErrNotFound
	}
	cp := *s
	m.shares[s.ID] = &cp
	return nil
}

func (m *MemoryStore) Delete(ctx context.Context, id string) error {
	m, release := m.actionView(ctx)
	defer release()
	if _, ok := m.shares[id]; !ok {
		return ErrNotFound
	}
	delete(m.shares, id)
	return nil
}

func (m *MemoryStore) Touch(ctx context.Context, id string, at time.Time) error {
	m, release := m.actionView(ctx)
	defer release()
	s, ok := m.shares[id]
	if !ok {
		return ErrNotFound
	}
	t := at
	s.LastUsedAt = &t
	return nil
}

func (m *MemoryStore) RecordDelivery(ctx context.Context, d *Delivery) error {
	m, release := m.actionView(ctx)
	defer release()
	cp := *d
	m.deliveries = append(m.deliveries, &cp)
	return nil
}

func (m *MemoryStore) ListDeliveries(ctx context.Context, shareID string, limit int) ([]*Delivery, error) {
	m, release := m.actionView(ctx)
	defer release()
	var out []*Delivery
	for i := len(m.deliveries) - 1; i >= 0; i-- {
		if m.deliveries[i].ShareID == shareID {
			cp := *m.deliveries[i]
			out = append(out, &cp)
			if limit > 0 && len(out) >= limit {
				break
			}
		}
	}
	return out, nil
}

func (m *MemoryStore) ScrubActor(ctx context.Context, actor string) (int64, error) {
	if actor == "" {
		return 0, errors.New("configshare: scrub actor: no actor")
	}
	m, release := m.actionView(ctx)
	defer release()
	var n int64
	for _, d := range m.deliveries {
		if d.Actor != actor || (d.SourceIP == "" && d.UserAgent == "") {
			continue
		}
		d.SourceIP, d.UserAgent = "", ""
		n++
	}
	return n, nil
}

func (m *MemoryStore) actionView(ctx context.Context) (*MemoryStore, func()) {
	return credentialtx.View(ctx, credentialtx.SharedMemory(), m, func() *MemoryStore {
		return &MemoryStore{shares: storekit.Snapshot(m.shares), deliveries: storekit.Snapshot(m.deliveries)}
	}, func(v *MemoryStore) {
		m.shares = v.shares
		m.deliveries = v.deliveries
	})
}
