package devicetoken

import (
	"context"
	"errors"
	"sort"
	"time"

	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
	"github.com/iterion-cloud/iterion/pkg/internal/storekit"
)

// MemoryStore is the in-process store for tests and local mode. It joins the
// transactions of the in-memory identity stores.
type MemoryStore struct {
	coord   *credentialtx.Memory
	devices *storekit.Memory[Device]
	grants  *storekit.Memory[Grant]
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		coord:   credentialtx.SharedMemory(),
		devices: storekit.NewMemory[Device](ErrNotFound),
		grants:  storekit.NewMemory[Grant](ErrNotFound),
	}
}

func (m *MemoryStore) view(ctx context.Context) (*MemoryStore, func(), error) {
	return credentialtx.ViewContext(ctx, m.coord, m, m.clone, m.publish)
}

func (m *MemoryStore) clone() *MemoryStore {
	v := &MemoryStore{coord: m.coord, devices: storekit.NewMemory[Device](ErrNotFound), grants: storekit.NewMemory[Grant](ErrNotFound)}
	for _, d := range m.devices.List(func(Device) bool { return true }) {
		v.devices.Put(d.ID, d.snapshot())
	}
	for _, g := range m.grants.List(func(Grant) bool { return true }) {
		v.grants.Put(g.CodeHash, g.snapshot())
	}
	return v
}

func (m *MemoryStore) publish(v *MemoryStore) { m.devices, m.grants = v.devices, v.grants }

func (m *MemoryStore) PutGrant(ctx context.Context, g Grant) error {
	s, unlock, err := m.view(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	return s.grants.Insert(g.CodeHash, g.snapshot(), ErrDuplicate)
}

func (m *MemoryStore) TakeGrant(ctx context.Context, codeHash string, now time.Time) (Grant, error) {
	s, unlock, err := m.view(ctx)
	if err != nil {
		return Grant{}, err
	}
	defer unlock()
	g, err := s.grants.Get(codeHash)
	if err != nil {
		return Grant{}, err
	}
	if err := s.grants.Delete(codeHash); err != nil {
		return Grant{}, err
	}
	if !now.Before(g.ExpiresAt) {
		return Grant{}, ErrNotFound
	}
	return g, nil
}

func (m *MemoryStore) Create(ctx context.Context, d Device) error {
	s, unlock, err := m.view(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	return s.devices.InsertUnless(d.ID, d.snapshot(), func(o Device) bool { return o.ID == d.ID || o.TokenHash == d.TokenHash }, ErrDuplicate)
}

func (m *MemoryStore) Renew(ctx context.Context, r Renewal) (Device, error) {
	s, unlock, err := m.view(ctx)
	if err != nil {
		return Device{}, err
	}
	defer unlock()
	d, err := s.devices.Get(r.ID)
	if err != nil {
		return Device{}, err
	}
	if d.UserID != r.UserID || d.OrgID != r.OrgID {
		return Device{}, ErrNotFound
	}
	if d.RevokedAt != nil {
		return Device{}, ErrRevoked
	}
	if _, err := s.devices.Find(func(o Device) bool { return o.ID != d.ID && o.TokenHash == r.TokenHash }); err == nil {
		return Device{}, ErrDuplicate
	}
	d.Proof, d.TokenHash, d.IssuedAt = r.snapshot(), r.TokenHash, r.IssuedAt
	s.devices.Put(d.ID, d)
	return d.snapshot(), nil
}

func (m *MemoryStore) Get(ctx context.Context, id string) (Device, error) {
	s, unlock, err := m.view(ctx)
	if err != nil {
		return Device{}, err
	}
	defer unlock()
	d, err := s.devices.Get(id)
	return d.snapshot(), err
}

func (m *MemoryStore) GetByTokenHash(ctx context.Context, hash string) (Device, error) {
	s, unlock, err := m.view(ctx)
	if err != nil {
		return Device{}, err
	}
	defer unlock()
	d, err := s.devices.Find(func(d Device) bool { return d.TokenHash == hash })
	return d.snapshot(), err
}

func (m *MemoryStore) ListByUser(ctx context.Context, userID string) ([]Device, error) {
	s, unlock, err := m.view(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	out := s.devices.List(func(d Device) bool { return d.UserID == userID })
	for i := range out {
		out[i] = out[i].snapshot()
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func (m *MemoryStore) Revoke(ctx context.Context, id, userID string, at time.Time) (bool, error) {
	s, unlock, err := m.view(ctx)
	if err != nil {
		return false, err
	}
	defer unlock()
	d, err := s.devices.Get(id)
	if err != nil {
		return false, err
	}
	if d.UserID != userID {
		return false, ErrNotFound
	}
	return s.revoke(func(d Device) bool { return d.ID == id }, at) == 1, nil
}

func (m *MemoryStore) RevokeAllByUser(ctx context.Context, userID string, at time.Time) (int64, error) {
	s, unlock, err := m.view(ctx)
	if err != nil {
		return 0, err
	}
	defer unlock()
	s.grants.DeleteWhere(func(g Grant) bool { return g.UserID == userID })
	return s.revoke(func(d Device) bool { return d.UserID == userID }, at), nil
}

func (m *MemoryStore) RevokeByUserInOrg(ctx context.Context, userID, orgID string, at time.Time) (int64, error) {
	s, unlock, err := m.view(ctx)
	if err != nil {
		return 0, err
	}
	defer unlock()
	s.grants.DeleteWhere(func(g Grant) bool { return g.UserID == userID && g.OrgID == orgID })
	return s.revoke(func(d Device) bool { return d.UserID == userID && d.OrgID == orgID }, at), nil
}

// revoke stamps the live devices match selects. The caller holds the view.
func (m *MemoryStore) revoke(match func(Device) bool, at time.Time) int64 {
	rows := m.devices.List(func(d Device) bool { return d.RevokedAt == nil && match(d) })
	for _, d := range rows {
		d.RevokedAt = &at
		m.devices.Put(d.ID, d)
	}
	return int64(len(rows))
}

func (m *MemoryStore) Discard(ctx context.Context, id, userID string) error {
	s, unlock, err := m.view(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	s.devices.DeleteWhere(func(d Device) bool { return d.ID == id && d.UserID == userID })
	return nil
}

func (m *MemoryStore) DeleteByUser(ctx context.Context, userID string) (int64, error) {
	s, unlock, err := m.view(ctx)
	if err != nil {
		return 0, err
	}
	defer unlock()
	s.grants.DeleteWhere(func(g Grant) bool { return g.UserID == userID })
	n := int64(len(s.devices.List(func(d Device) bool { return d.UserID == userID })))
	s.devices.DeleteWhere(func(d Device) bool { return d.UserID == userID })
	return n, nil
}

func (m *MemoryStore) MarkUsed(ctx context.Context, id string, at time.Time) error {
	s, unlock, err := m.view(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	_, err = s.devices.Mutate(id, func(d *Device) bool {
		d.LastUsedAt = &at
		return true
	})
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}
