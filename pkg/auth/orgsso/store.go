package orgsso

import (
	"context"
	"maps"
	"sort"
	"time"

	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
)

// Store persists per-tenant SSO provider rows. Get is keyed by id only — the
// HTTP layer asserts tenant ownership (row.TenantID == teamID) before mutating,
// matching the forge OAuthAppStore convention.
type Store interface {
	Create(ctx context.Context, p OrgSSOProvider) error
	Get(ctx context.Context, id string) (OrgSSOProvider, error)
	Update(ctx context.Context, p OrgSSOProvider) error
	Delete(ctx context.Context, id string) error

	// ListByTenant returns every provider for a tenant, oldest first.
	ListByTenant(ctx context.Context, tenantID string) ([]OrgSSOProvider, error)
	// ListByTenantKind narrows ListByTenant to one Kind (e.g. enabled OIDC
	// rows for the org-scoped login picker).
	ListByTenantKind(ctx context.Context, tenantID string, kind Kind) ([]OrgSSOProvider, error)

	// FindGitHubGrantingOrgs is the load-bearing reverse lookup for GitHub
	// team-gating: every ENABLED KindGitHub row whose GitHubTeamKeys intersect
	// keys. Backed by a multikey $in index — never a cross-tenant scan.
	FindGitHubGrantingOrgs(ctx context.Context, keys []string) ([]OrgSSOProvider, error)

	// GitHubGatingActive reports whether any enabled KindGitHub row exists at
	// all. When true, a GitHub login that matches no allow-listed team and has
	// no prior access is refused (ErrSSORestricted); when false, GitHub login
	// behaves as before (no team-gating in this deployment).
	GitHubGatingActive(ctx context.Context) (bool, error)

	// MarkUsed writes ONLY last_used_at. Missing → ErrNotFound.
	MarkUsed(ctx context.Context, id string, at time.Time) error
}

// ---- in-memory store (tests / local) ----

// MemoryStore is an in-process Store for tests and local mode.
type MemoryStore struct {
	rows map[string]OrgSSOProvider
}

// NewMemoryStore returns an empty in-memory store.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{rows: make(map[string]OrgSSOProvider)}
}

func (m *MemoryStore) Create(ctx context.Context, p OrgSSOProvider) error {
	p.Normalize()
	m, unlock, err := m.view(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	if p.Kind == KindGitHub {
		for _, ex := range m.rows {
			if ex.TenantID == p.TenantID && ex.Kind == KindGitHub {
				return ErrExists
			}
		}
	}
	m.rows[p.ID] = p
	return nil
}

func (m *MemoryStore) Get(ctx context.Context, id string) (OrgSSOProvider, error) {
	m, unlock, err := m.view(ctx)
	if err != nil {
		return OrgSSOProvider{}, err
	}
	defer unlock()
	p, ok := m.rows[id]
	if !ok {
		return OrgSSOProvider{}, ErrNotFound
	}
	return p, nil
}

func (m *MemoryStore) Update(ctx context.Context, p OrgSSOProvider) error {
	p.Normalize()
	m, unlock, err := m.view(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	prev, ok := m.rows[p.ID]
	if !ok {
		return ErrNotFound
	}
	p.LastUsedAt = prev.LastUsedAt
	m.rows[p.ID] = p
	return nil
}

func (m *MemoryStore) MarkUsed(ctx context.Context, id string, at time.Time) error {
	m, unlock, err := m.view(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	p, ok := m.rows[id]
	if !ok {
		return ErrNotFound
	}
	t := at
	p.LastUsedAt = &t
	m.rows[id] = p
	return nil
}

func (m *MemoryStore) Delete(ctx context.Context, id string) error {
	m, unlock, err := m.view(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	if _, ok := m.rows[id]; !ok {
		return ErrNotFound
	}
	delete(m.rows, id)
	return nil
}

func (m *MemoryStore) ListByTenant(ctx context.Context, tenantID string) ([]OrgSSOProvider, error) {
	m, unlock, err := m.view(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	var out []OrgSSOProvider
	for _, p := range m.rows {
		if p.TenantID == tenantID {
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

func (m *MemoryStore) ListByTenantKind(ctx context.Context, tenantID string, kind Kind) ([]OrgSSOProvider, error) {
	m, unlock, err := m.view(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	var out []OrgSSOProvider
	for _, p := range m.rows {
		if p.TenantID == tenantID && p.Kind == kind {
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

func (m *MemoryStore) GitHubGatingActive(ctx context.Context) (bool, error) {
	m, unlock, err := m.view(ctx)
	if err != nil {
		return false, err
	}
	defer unlock()
	for _, p := range m.rows {
		if p.Kind == KindGitHub && p.Enabled {
			return true, nil
		}
	}
	return false, nil
}

func (m *MemoryStore) FindGitHubGrantingOrgs(ctx context.Context, keys []string) ([]OrgSSOProvider, error) {
	want := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		want[k] = struct{}{}
	}
	m, unlock, err := m.view(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	var out []OrgSSOProvider
	for _, p := range m.rows {
		if p.Kind != KindGitHub || !p.Enabled {
			continue
		}
		for _, k := range p.GitHubTeamKeys {
			if _, ok := want[k]; ok {
				out = append(out, p)
				break
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

// A provider or domain changed in a standing write is published with
// the actor touch and its receipt. Standalone reads use the same lock.
func (m *MemoryStore) view(ctx context.Context) (*MemoryStore, func(), error) {
	return credentialtx.ViewContext(ctx, credentialtx.SharedMemory(), m,
		func() *MemoryStore { return &MemoryStore{rows: maps.Clone(m.rows)} },
		func(next *MemoryStore) { m.rows = next.rows })
}
