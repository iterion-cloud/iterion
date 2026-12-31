package pluginsource

import (
	"context"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
	"github.com/iterion-cloud/iterion/pkg/internal/storekit"

	"time"

	"github.com/google/uuid"
)

// MemoryStore is an in-process Store for tests and local mode.
type MemoryStore struct {
	byID map[string]PluginSource
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{byID: make(map[string]PluginSource)}
}

func (m *MemoryStore) Create(ctx context.Context, s PluginSource) error {
	if err := s.Validate(); err != nil {
		return err
	}
	m, release := m.actionView(ctx)
	defer release()
	// (tenant, name) is the identity an operator reasons about: two sources
	// with the same name would race for the same registry directory.
	for _, e := range m.byID {
		if e.TenantID == s.TenantID && e.Name == s.Name && e.ID != s.ID {
			return ErrNameConflict
		}
	}
	if s.ID == "" {
		s.ID = uuid.NewString()
	}
	now := time.Now().UTC()
	s.CreatedAt, s.UpdatedAt = now, now
	m.byID[s.ID] = s
	return nil
}

func (m *MemoryStore) Get(ctx context.Context, id string) (PluginSource, error) {
	m, release := m.actionView(ctx)
	defer release()
	s, ok := m.byID[id]
	if !ok {
		return PluginSource{}, ErrNotFound
	}
	return s, nil
}

func (m *MemoryStore) Update(ctx context.Context, s PluginSource) error {
	if err := s.Validate(); err != nil {
		return err
	}
	m, release := m.actionView(ctx)
	defer release()
	prev, ok := m.byID[s.ID]
	if !ok {
		return ErrNotFound
	}
	for _, e := range m.byID {
		if e.TenantID == s.TenantID && e.Name == s.Name && e.ID != s.ID {
			return ErrNameConflict
		}
	}
	s.CreatedAt = prev.CreatedAt
	s.CreatedBy = prev.CreatedBy
	// Health is the engine's readout, written only by Mark/ClearDegraded.
	s.DegradedReason, s.DegradedAt = prev.DegradedReason, prev.DegradedAt
	s.UpdatedAt = time.Now().UTC()
	m.byID[s.ID] = s
	return nil
}

func (m *MemoryStore) MarkDegraded(ctx context.Context, tenantID, id, reason string) error {
	m, release := m.actionView(ctx)
	defer release()
	s, ok := m.byID[id]
	if !ok || s.TenantID != tenantID {
		return ErrNotFound
	}
	now := time.Now().UTC()
	s.DegradedReason, s.DegradedAt = reason, &now
	m.byID[id] = s
	return nil
}

func (m *MemoryStore) ClearDegraded(ctx context.Context, tenantID, id string) error {
	m, release := m.actionView(ctx)
	defer release()
	s, ok := m.byID[id]
	if !ok || s.TenantID != tenantID {
		return ErrNotFound
	}
	s.DegradedReason, s.DegradedAt = "", nil
	m.byID[id] = s
	return nil
}

func (m *MemoryStore) Delete(ctx context.Context, id string) error {
	m, release := m.actionView(ctx)
	defer release()
	if _, ok := m.byID[id]; !ok {
		return ErrNotFound
	}
	delete(m.byID, id)
	return nil
}

func (m *MemoryStore) ListEnabledByTenant(ctx context.Context, tenantID string) ([]PluginSource, error) {
	all, err := m.ListByTenant(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	out := make([]PluginSource, 0, len(all))
	for _, s := range all {
		if s.Enabled {
			out = append(out, s)
		}
	}
	return out, nil
}

func (m *MemoryStore) ListByTenant(ctx context.Context, tenantID string) ([]PluginSource, error) {
	if tenantID == "" {
		return nil, ErrTenantMissing
	}
	m, release := m.actionView(ctx)
	defer release()
	var out []PluginSource
	for _, s := range m.byID {
		if s.TenantID == tenantID {
			out = append(out, s)
		}
	}
	return out, nil
}

func (m *MemoryStore) actionView(ctx context.Context) (*MemoryStore, func()) {
	return credentialtx.View(ctx, credentialtx.SharedMemory(), m, func() *MemoryStore {
		return &MemoryStore{byID: storekit.Snapshot(m.byID)}
	}, func(v *MemoryStore) { m.byID = v.byID })
}
