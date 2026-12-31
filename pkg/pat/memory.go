package pat

import (
	"context"
	"sort"
	"time"

	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
	"github.com/iterion-cloud/iterion/pkg/internal/storekit"
)

// MemoryStore is the in-process PAT store for tests and local mode.
// Keep semantics in lock-step with MongoStore.
type MemoryStore struct {
	coord *credentialtx.Memory
	kit   *storekit.Memory[Token]
}

func NewMemoryStore() *MemoryStore {
	return NewMemoryStoreWithCoordinator(credentialtx.SharedMemory())
}

func NewMemoryStoreWithCoordinator(coord *credentialtx.Memory) *MemoryStore {
	return &MemoryStore{coord: coord, kit: storekit.NewMemory[Token](ErrNotFound)}
}

func (s *MemoryStore) Create(ctx context.Context, t Token) error {
	s, unlock, err := s.view(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	s.kit.Put(t.ID, t.snapshot())
	return nil
}

func (s *MemoryStore) GetByTokenHash(ctx context.Context, hash string) (Token, error) {
	s, unlock, err := s.view(ctx)
	if err != nil {
		return Token{}, err
	}
	defer unlock()
	row, err := s.kit.Find(func(t Token) bool { return t.TokenHash == hash })
	return row.snapshot(), err
}

func (s *MemoryStore) Get(ctx context.Context, id string) (Token, error) {
	s, unlock, err := s.view(ctx)
	if err != nil {
		return Token{}, err
	}
	defer unlock()
	row, err := s.kit.Get(id)
	return row.snapshot(), err
}

func (s *MemoryStore) ListByUser(ctx context.Context, userID string) ([]Token, error) {
	s, unlock, err := s.view(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	out := s.kit.List(func(t Token) bool { return t.UserID == userID })
	for i := range out {
		out[i] = out[i].snapshot()
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out, nil
}

func (s *MemoryStore) Revoke(ctx context.Context, id string, at time.Time) error {
	s, unlock, err := s.view(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	_, err = s.kit.Mutate(id, func(t *Token) bool {
		if t.RevokedAt != nil {
			return false // the first instant stands
		}
		t.RevokedAt = &at
		return true
	})
	return err
}

func (s *MemoryStore) RevokeIfLive(ctx context.Context, id string, at time.Time) (bool, error) {
	s, unlock, err := s.view(ctx)
	if err != nil {
		return false, err
	}
	defer unlock()
	return s.kit.Mutate(id, func(t *Token) bool {
		if t.RevokedAt != nil {
			return false
		}
		t.RevokedAt = &at
		return true
	})
}

func (s *MemoryStore) RevokeAllByUser(ctx context.Context, userID string, at time.Time) (int64, error) {
	s, unlock, err := s.view(ctx)
	if err != nil {
		return 0, err
	}
	defer unlock()
	var n int64
	for _, t := range s.kit.List(func(t Token) bool { return t.UserID == userID && t.RevokedAt == nil }) {
		changed, err := s.kit.Mutate(t.ID, func(t *Token) bool {
			if t.RevokedAt != nil {
				return false
			}
			t.RevokedAt = &at
			return true
		})
		if err != nil {
			return n, err
		}
		if changed {
			n++
		}
	}
	return n, nil
}

func (s *MemoryStore) Disable(ctx context.Context, id string, at time.Time) error {
	s, unlock, err := s.view(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	revoked := false
	_, err = s.kit.Mutate(id, func(t *Token) bool {
		if t.RevokedAt != nil {
			revoked = true
			return false
		}
		if t.DisabledAt != nil {
			return false // the first instant stands
		}
		t.DisabledAt = &at
		return true
	})
	if err == nil && revoked {
		return ErrRevoked
	}
	return err
}

func (s *MemoryStore) Enable(ctx context.Context, id string) error {
	s, unlock, err := s.view(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	revoked := false
	_, err = s.kit.Mutate(id, func(t *Token) bool {
		if t.RevokedAt != nil {
			revoked = true
			return false
		}
		if t.DisabledAt == nil {
			return false
		}
		t.DisabledAt = nil
		return true
	})
	if err == nil && revoked {
		return ErrRevoked
	}
	return err
}

func (s *MemoryStore) Purge(ctx context.Context, id string) error {
	s, unlock, err := s.view(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	purged := false
	s.kit.DeleteWhere(func(t Token) bool {
		if t.ID == id && t.RevokedAt != nil {
			purged = true
			return true
		}
		return false
	})
	if purged {
		return nil
	}
	if _, err := s.kit.Get(id); err != nil {
		return err
	}
	return ErrNotRevoked
}

func (s *MemoryStore) MarkUsed(ctx context.Context, id string, at time.Time) error {
	s, unlock, err := s.view(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	_, err = s.kit.Mutate(id, func(t *Token) bool {
		t.LastUsedAt = &at
		return true
	})
	return err
}

func (m *MemoryStore) view(ctx context.Context) (*MemoryStore, func(), error) {
	return credentialtx.ViewContext(ctx, m.coord, m, m.clone, m.publish)
}
func (m *MemoryStore) clone() *MemoryStore {
	v := *m
	v.kit = storekit.NewMemory[Token](ErrNotFound)
	for _, row := range m.kit.List(func(Token) bool { return true }) {
		v.kit.Put(row.ID, row.snapshot())
	}
	return &v
}
func (m *MemoryStore) publish(v *MemoryStore) { m.kit = v.kit }
