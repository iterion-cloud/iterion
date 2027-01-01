package catalog

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/iterion-cloud/iterion/pkg/llmgateway/ledger"
)

// Memory is a Store in the process. It keeps each entry as the document Mongo
// would, so what is read back is a copy, and the same one.
type Memory struct {
	// AllowPrivateHTTP is MongoOptions.AllowPrivateHTTP. Set it before use.
	AllowPrivateHTTP bool

	mu                                                         sync.Mutex
	providers, models, keys, suspensions, rate, certifications map[string][]byte
}

var _ Store = (*Memory)(nil)

// NewMemory returns an empty catalog.
func NewMemory() *Memory {
	return &Memory{
		providers: map[string][]byte{}, models: map[string][]byte{},
		keys: map[string][]byte{}, suspensions: map[string][]byte{},
		rate: map[string][]byte{}, certifications: map[string][]byte{},
	}
}

func load[T any](m *Memory, from map[string][]byte, id string) (T, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return decode[T](from[id])
}

func decode[T any](doc []byte) (T, error) {
	var v T
	if doc == nil {
		return v, ErrNotFound
	}
	err := bson.Unmarshal(doc, &v)
	return v, err
}

func (m *Memory) KeyByDigest(_ context.Context, sum string) (Key, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.keyByDigest(sum)
}

func (m *Memory) keyByDigest(sum string) (Key, error) {
	return m.keyWhere(func(k Key) bool {
		return slices.ContainsFunc(k.Digests, func(d Digest) bool { return d.Sum == sum })
	})
}

func (m *Memory) KeyByRequest(_ context.Context, team, request string) (Key, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.keyByRequest(team, request)
}

func (m *Memory) keyByRequest(team, request string) (Key, error) {
	return m.keyWhere(func(k Key) bool { return request != "" && k.Team == team && k.Request == request })
}

func (m *Memory) keyWhere(is func(Key) bool) (Key, error) {
	for _, doc := range m.keys {
		if k, err := decode[Key](doc); err != nil || is(k) {
			return k, err
		}
	}
	return Key{}, ErrNotFound
}

func (m *Memory) Model(_ context.Context, name string) (Model, error) {
	return load[Model](m, m.models, name)
}

func (m *Memory) Models(context.Context) ([]Model, error) {
	return list(m, m.models, "", 0, func(Model) bool { return true })
}

func list[T any](m *Memory, from map[string][]byte, after string, limit int, want func(T) bool) ([]T, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []T
	for _, id := range slices.Sorted(maps.Keys(from)) {
		if limit > 0 && len(out) == limit {
			break
		}
		v, err := decode[T](from[id])
		if err != nil {
			return nil, err
		}
		if id > after && want(v) {
			out = append(out, v)
		}
	}
	return out, nil
}

func (m *Memory) Provider(_ context.Context, id string) (Provider, error) {
	return load[Provider](m, m.providers, id)
}

func (m *Memory) Suspended(_ context.Context, digest string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.suspensions[digest] != nil, nil
}

func (m *Memory) Suspend(_ context.Context, s Suspension) error {
	if err := checkShape("suspension id", s.ID, digestShape); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	s.Writes = 0
	if first, err := decode[Suspension](m.suspensions[s.ID]); err == nil {
		s = first
	}
	s.Writes++
	doc, err := bson.Marshal(s)
	if err != nil {
		return err
	}
	m.suspensions[s.ID] = doc
	return nil
}

func (m *Memory) PutProvider(_ context.Context, p Provider) error {
	if err := p.validate(m.AllowPrivateHTTP); err != nil {
		return invalidError{err}
	}
	rev := p.Rev
	p.Rev++
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.put(m.providers, p.ID, rev, p)
}

func (m *Memory) PutModel(_ context.Context, v Model) error {
	if err := v.Validate(); err != nil {
		return invalidError{err}
	}
	rev := v.Rev
	v.Rev++
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.put(m.models, v.Name, rev, v)
}

// put replaces the entry id if its revision is rev. The caller holds the lock.
func (m *Memory) put(in map[string][]byte, id string, rev int64, v any) error {
	doc, err := bson.Marshal(v)
	if err != nil {
		return fmt.Errorf("catalog: write %s: %w", id, err)
	}
	var now struct {
		Rev int64 `bson:"rev"`
	}
	if in[id] != nil {
		if err := bson.Unmarshal(in[id], &now); err != nil {
			return err
		}
	}
	if now.Rev != rev {
		return fmt.Errorf("%w: %s", ErrConflict, id)
	}
	in[id] = doc
	return nil
}

func (m *Memory) PutKey(_ context.Context, k Key) error {
	if err := k.Validate(); err != nil {
		return invalidError{err}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if old, err := decode[Key](m.keys[k.ID]); err == nil && old.Revoked != nil {
		return ErrRevoked
	}
	for _, d := range k.Digests {
		if other, err := m.keyByDigest(d.Sum); err == nil && other.ID != k.ID {
			return ErrSecretTaken
		}
	}
	if other, err := m.keyByRequest(k.Team, k.Request); err == nil && other.ID != k.ID {
		return ErrRepeated
	}
	rev := k.Rev
	k.Rev++
	return m.put(m.keys, k.ID, rev, k)
}

func (m *Memory) StopKey(_ context.Context, id string, mark ledger.Mark, forGood bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	k, err := decode[Key](m.keys[id])
	if err != nil {
		return err
	}
	if forGood {
		k.Revoked = &mark
	} else {
		k.Disabled = &mark
	}
	rev := k.Rev
	k.Rev++
	return m.put(m.keys, id, rev, k)
}

func (m *Memory) Key(_ context.Context, id string) (Key, error) { return load[Key](m, m.keys, id) }

func (m *Memory) Keys(_ context.Context, o Owner, after string, limit int) ([]Key, error) {
	return list(m, m.keys, after, limit, o.has)
}

func (m *Memory) KeysByID(_ context.Context, ids []string) (map[string]Key, error) {
	found, err := list(m, m.keys, "", 0, func(k Key) bool { return slices.Contains(ids, k.ID) })
	out := map[string]Key{}
	for _, k := range found {
		out[k.ID] = k
	}
	return out, err
}

func (m *Memory) DropKeys(_ context.Context, org string) error {
	if err := checkShape("key org", org, idShape); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, doc := range m.keys {
		k, err := decode[Key](doc)
		if err != nil {
			return err
		}
		if k.Org == org {
			delete(m.keys, id)
		}
	}
	return nil
}

func (m *Memory) Providers(context.Context) ([]Provider, error) {
	return list(m, m.providers, "", 0, func(Provider) bool { return true })
}

func (m *Memory) Suspensions(context.Context) ([]Suspension, error) {
	return list(m, m.suspensions, "", 0, func(Suspension) bool { return true })
}

func (m *Memory) Unsuspend(_ context.Context, s Suspension) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if now, err := decode[Suspension](m.suspensions[s.ID]); err != nil || now.Attempt != s.Attempt || now.Writes != s.Writes {
		return fmt.Errorf("%w: the suspension of %s", ErrConflict, s.ID)
	}
	delete(m.suspensions, s.ID)
	return nil
}

func (m *Memory) Rate(context.Context) (Rate, error) {
	r, err := load[Rate](m, m.rate, rateID)
	if errors.Is(err, ErrNotFound) {
		return Rate{}, nil
	}
	return r, err
}

func (m *Memory) PutRate(_ context.Context, r Rate) error {
	if err := r.Validate(); err != nil {
		return invalidError{err}
	}
	rev := r.Rev
	r.Rev++
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.put(m.rate, rateID, rev, r)
}

func (m *Memory) Certifications(context.Context) ([]Certification, error) {
	return list(m, m.certifications, "", 0, func(Certification) bool { return true })
}

func (m *Memory) Certification(_ context.Context, model string) (Certification, error) {
	return load[Certification](m, m.certifications, model)
}

func (m *Memory) PutCertification(_ context.Context, c Certification) error {
	if err := c.Validate(); err != nil {
		return invalidError{err}
	}
	rev := c.Rev
	c.Rev++
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.put(m.certifications, c.Model, rev, c)
}
