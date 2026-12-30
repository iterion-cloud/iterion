package catalog

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// Memory is a Store in the process. It keeps each entry as the document Mongo
// would, so what is read back is a copy, and the same one.
type Memory struct {
	// AllowPrivateHTTP is MongoOptions.AllowPrivateHTTP. Set it before use.
	AllowPrivateHTTP bool

	mu                                   sync.Mutex
	providers, models, keys, suspensions map[string][]byte
}

var _ Store = (*Memory)(nil)

// NewMemory returns an empty catalog.
func NewMemory() *Memory {
	return &Memory{
		providers: map[string][]byte{}, models: map[string][]byte{},
		keys: map[string][]byte{}, suspensions: map[string][]byte{},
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
	for _, doc := range m.keys {
		k, err := decode[Key](doc)
		if err != nil {
			return Key{}, err
		}
		if slices.ContainsFunc(k.Digests, func(d Digest) bool { return d.Sum == sum }) {
			return k, nil
		}
	}
	return Key{}, ErrNotFound
}

func (m *Memory) Model(_ context.Context, name string) (Model, error) {
	return load[Model](m, m.models, name)
}

func (m *Memory) Models(context.Context) ([]Model, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Model
	for _, name := range slices.Sorted(maps.Keys(m.models)) {
		v, err := decode[Model](m.models[name])
		if err != nil {
			return nil, err
		}
		out = append(out, v)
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
	doc, err := bson.Marshal(s)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.suspensions[s.ID] == nil {
		m.suspensions[s.ID] = doc
	}
	return nil
}

func (m *Memory) PutProvider(_ context.Context, p Provider) error {
	if err := p.validate(m.AllowPrivateHTTP); err != nil {
		return err
	}
	return m.put(m.providers, p.ID, p)
}

func (m *Memory) PutModel(_ context.Context, v Model) error {
	if err := v.Validate(); err != nil {
		return err
	}
	return m.put(m.models, v.Name, v)
}

func (m *Memory) put(in map[string][]byte, id string, v any) error {
	doc, err := bson.Marshal(v)
	if err != nil {
		return fmt.Errorf("catalog: write %s: %w", id, err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	in[id] = doc
	return nil
}

func (m *Memory) PutKey(_ context.Context, k Key) error {
	if err := k.Validate(); err != nil {
		return err
	}
	doc, err := bson.Marshal(k)
	if err != nil {
		return fmt.Errorf("catalog: write key %s: %w", k.ID, err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, d := range k.Digests {
		if other, err := m.keyByDigest(d.Sum); err == nil && other.ID != k.ID {
			return ErrSecretTaken
		}
	}
	m.keys[k.ID] = doc
	return nil
}

func (m *Memory) Unsuspend(_ context.Context, digest string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.suspensions, digest)
	return nil
}
