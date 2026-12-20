package botsource

import (
	"context"
	"fmt"
	"maps"
	"sort"
	"time"

	"github.com/google/uuid"

	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// MemoryStore is an in-process Store for tests and local mode.
type MemoryStore struct {
	byID map[string]BotSource
	// history keeps every written version per (tenant, row id), so a pinned
	// version — the assistant mission's rewind preview, #1381 — resolves
	// to the exact content it certified. Keyed by the row id, not the slug,
	// so a delete-and-recreate of one slug never aliases incarnations.
	// Retained across Delete by design.
	history map[botSourceVersionKey]BotSource
}

// botSourceVersionKey addresses one stored version of one row. A struct
// (not a joined string) so tenant/id values containing separators stay
// unambiguous.
type botSourceVersionKey struct {
	tenantID string
	id       string
	version  int
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{byID: make(map[string]BotSource), history: make(map[botSourceVersionKey]BotSource)}
}

// A stored file map is immutable. No caller receives or supplies a map
// shared with either the live row or a historical version. Transaction
// views may therefore copy rows without duplicating unrelated bundles.
func detached(s BotSource) BotSource {
	s.Files = maps.Clone(s.Files)
	return s
}

func (m *MemoryStore) Create(ctx context.Context, s BotSource) (BotSource, error) {
	if err := s.Validate(); err != nil {
		return BotSource{}, err
	}
	m, unlock, err := m.view(ctx)
	if err != nil {
		return BotSource{}, err
	}
	defer unlock()
	for _, e := range m.byID {
		if e.TenantID == s.TenantID && e.Slug == s.Slug {
			return BotSource{}, ErrSlugConflict
		}
	}
	// The store MINTS identity on create, unconditionally: a caller-supplied
	// id could recycle a deleted row's id and alias its version history —
	// the one shape a recreated slug must never produce. Update is the only
	// write that names an existing row.
	s.ID = uuid.NewString()
	now := time.Now().UTC()
	s.CreatedAt, s.UpdatedAt = now, now
	s.Version = 1
	if s.Origin == "" {
		s.Origin = "tenant"
	}
	s = detached(s)
	m.byID[s.ID] = s
	m.history[botSourceVersionKey{s.TenantID, s.ID, s.Version}] = s
	return detached(s), nil
}

func (m *MemoryStore) Get(ctx context.Context, id string) (BotSource, error) {
	// Same sentinel-scoping defense as MongoStore.Get: a read without a
	// tenant ctx fails closed, and a mismatched one sees a foreign row as
	// absent — the twins must not diverge.
	ctxTenant, ok := store.TenantFromContext(ctx)
	if !ok || ctxTenant == "" {
		return BotSource{}, ErrTenantMissing
	}
	m, unlock, err := m.view(ctx)
	if err != nil {
		return BotSource{}, err
	}
	defer unlock()
	s, ok := m.byID[id]
	if !ok || s.TenantID != ctxTenant {
		return BotSource{}, ErrNotFound
	}
	return detached(s), nil
}

func (m *MemoryStore) GetBySlug(ctx context.Context, tenantID, slug string) (BotSource, error) {
	if tenantID == "" {
		return BotSource{}, ErrTenantMissing
	}
	// Same sentinel-scoping defense as MongoStore (the stores must not
	// diverge): a mismatched scoped read sees a foreign row as absent.
	if ctxTenant, ok := store.TenantFromContext(ctx); ok && ctxTenant != "" && ctxTenant != tenantID {
		return BotSource{}, fmt.Errorf("botsource: tenant mismatch: ctx=%q arg=%q: %w", ctxTenant, tenantID, ErrNotFound)
	}
	m, unlock, err := m.view(ctx)
	if err != nil {
		return BotSource{}, err
	}
	defer unlock()
	for _, s := range m.byID {
		if s.TenantID == tenantID && s.Slug == slug {
			return detached(s), nil
		}
	}
	return BotSource{}, ErrNotFound
}

// Update replaces a source's content. If s.Version is non-zero it acts as an
// if-match token: a mismatch against the stored version returns
// ErrVersionConflict. On success the stored version is incremented.
func (m *MemoryStore) Update(ctx context.Context, s BotSource) (BotSource, error) {
	if err := s.Validate(); err != nil {
		return BotSource{}, err
	}
	m, unlock, err := m.view(ctx)
	if err != nil {
		return BotSource{}, err
	}
	defer unlock()
	prev, ok := m.byID[s.ID]
	if !ok || prev.TenantID != s.TenantID {
		return BotSource{}, ErrNotFound
	}
	if s.Version != 0 && s.Version != prev.Version {
		return BotSource{}, ErrVersionConflict
	}
	for _, e := range m.byID {
		if e.TenantID == s.TenantID && e.Slug == s.Slug && e.ID != s.ID {
			return BotSource{}, ErrSlugConflict
		}
	}
	s.CreatedAt = prev.CreatedAt
	s.CreatedBy = prev.CreatedBy
	if s.Origin == "" {
		s.Origin = prev.Origin
	}
	s.Version = prev.Version + 1
	s.UpdatedAt = time.Now().UTC()
	s = detached(s)
	m.byID[s.ID] = s
	// The snapshot's created_at is the WRITE time — the TTL semantics
	// (#1517): the row's own created_at stays its creation, and a snapshot
	// that carried it would age with the row, not with itself.
	hist := s
	hist.CreatedAt = s.UpdatedAt
	m.history[botSourceVersionKey{s.TenantID, s.ID, s.Version}] = hist
	return detached(s), nil
}

// GetByVersion reads one PAST version of one row from the history the
// store snapshots on every write. Same sentinel-scoping defense as
// GetBySlug: a mismatched scoped read sees a foreign row as absent.
func (m *MemoryStore) GetByVersion(ctx context.Context, tenantID, id string, version int) (BotSource, error) {
	if tenantID == "" {
		return BotSource{}, ErrTenantMissing
	}
	if ctxTenant, ok := store.TenantFromContext(ctx); ok && ctxTenant != "" && ctxTenant != tenantID {
		return BotSource{}, fmt.Errorf("botsource: tenant mismatch: ctx=%q arg=%q: %w", ctxTenant, tenantID, ErrNotFound)
	}
	if version <= 0 {
		return BotSource{}, fmt.Errorf("botsource: version %d: %w", version, ErrNotFound)
	}
	m, unlock, err := m.view(ctx)
	if err != nil {
		return BotSource{}, err
	}
	defer unlock()
	s, ok := m.history[botSourceVersionKey{tenantID, id, version}]
	if !ok {
		return BotSource{}, ErrNotFound
	}
	return detached(s), nil
}

// GetVersionAtOrBefore is the memory twin of the mongo one: the newest
// snapshot of (tenant, id) at or below maxVersion.
func (m *MemoryStore) GetVersionAtOrBefore(ctx context.Context, tenantID, id string, maxVersion int) (BotSource, error) {
	if tenantID == "" {
		return BotSource{}, ErrTenantMissing
	}
	if ctxTenant, ok := store.TenantFromContext(ctx); ok && ctxTenant != "" && ctxTenant != tenantID {
		return BotSource{}, fmt.Errorf("botsource: tenant mismatch: ctx=%q arg=%q: %w", ctxTenant, tenantID, ErrNotFound)
	}
	m, unlock, err := m.view(ctx)
	if err != nil {
		return BotSource{}, err
	}
	defer unlock()
	best, bestV := BotSource{}, 0
	for k, s := range m.history {
		if k.tenantID == tenantID && k.id == id && k.version <= maxVersion && k.version > bestV {
			best, bestV = s, k.version
		}
	}
	if bestV == 0 {
		return BotSource{}, ErrNotFound
	}
	return detached(best), nil
}

// PurgeHistory removes every snapshot of (tenant, id), the live row
// untouched, and returns how many snapshots went.
func (m *MemoryStore) PurgeHistory(ctx context.Context, tenantID, id string) (int64, error) {
	if tenantID == "" {
		return 0, ErrTenantMissing
	}
	if ctxTenant, ok := store.TenantFromContext(ctx); ok && ctxTenant != "" && ctxTenant != tenantID {
		return 0, fmt.Errorf("botsource: tenant mismatch: ctx=%q arg=%q: %w", ctxTenant, tenantID, ErrNotFound)
	}
	m, unlock, err := m.view(ctx)
	if err != nil {
		return 0, err
	}
	defer unlock()
	var n int64
	for k := range m.history {
		if k.tenantID == tenantID && k.id == id {
			delete(m.history, k)
			n++
		}
	}
	if n == 0 {
		return 0, ErrNotFound
	}
	return n, nil
}

// Delete removes a row. If version is non-zero it acts as an if-match token,
// exactly as Update's does: a mismatch against the stored version returns
// ErrVersionConflict and the row survives. The comparison and the removal
// happen under the same lock hold, so a concurrent write cannot land between
// them.
func (m *MemoryStore) Delete(ctx context.Context, id string, version int) error {
	m, unlock, err := m.view(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	stored, ok := m.byID[id]
	tenant, _ := store.TenantFromContext(ctx)
	if !ok || tenant != "" && stored.TenantID != tenant {
		return ErrNotFound
	}
	if version != 0 && version != stored.Version {
		return ErrVersionConflict
	}
	delete(m.byID, id)
	return nil
}

func (m *MemoryStore) ListByTenant(ctx context.Context, tenantID string) ([]BotSource, error) {
	if tenantID == "" {
		return nil, ErrTenantMissing
	}
	if ctxTenant, ok := store.TenantFromContext(ctx); ok && ctxTenant != "" && ctxTenant != tenantID {
		return nil, fmt.Errorf("botsource: tenant mismatch: ctx=%q arg=%q", ctxTenant, tenantID)
	}
	m, unlock, err := m.view(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	var out []BotSource
	for _, s := range m.byID {
		if s.TenantID == tenantID {
			out = append(out, detached(s))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

func (m *MemoryStore) view(ctx context.Context) (*MemoryStore, func(), error) {
	return credentialtx.ViewContext(ctx, credentialtx.SharedMemory(), m, func() *MemoryStore {
		return &MemoryStore{byID: maps.Clone(m.byID), history: maps.Clone(m.history)}
	}, func(v *MemoryStore) { m.byID = v.byID; m.history = v.history })
}
