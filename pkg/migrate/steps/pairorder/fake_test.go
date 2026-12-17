package pairorder

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/iterion-cloud/iterion/pkg/botsource"
	"github.com/iterion-cloud/iterion/pkg/llmroute"
	"github.com/iterion-cloud/iterion/pkg/migrate"
)

// memDoc is one seat document of the in-memory store.
type memDoc struct {
	id        string
	tenant    string
	policy    *llmroute.Policy
	version   int64
	updatedAt time.Time
	updatedBy string
	sealed    bool
	sealedBy  string
	expected  *expectation
}

// memStore is the step's store in memory: its seat documents by seat name,
// and what the report reads beside them. Its swap commits under the same
// fence the Mongo one filters on: the pair order as read, the seat's fence
// field as read, the seal unset.
type memStore struct {
	docs     map[string][]*memDoc
	bots     []botsource.BotSource
	runs     []frozenRun
	forfaits []string
	keys     []string
	// beforeSwap runs before each swap: a writer landing between the
	// apply's read and its write.
	beforeSwap func(seat, id string)
	swaps      int
}

func newMemStore() *memStore { return &memStore{docs: map[string][]*memDoc{}} }

func (m *memStore) add(seatName string, d *memDoc) *memDoc {
	m.docs[seatName] = append(m.docs[seatName], d)
	return d
}

func (m *memStore) doc(seatName, id string) *memDoc {
	for _, d := range m.docs[seatName] {
		if d.id == id {
			return d
		}
	}
	return nil
}

func rawOf(v any) bson.RawValue {
	t, data, err := bson.MarshalValue(v)
	if err != nil {
		panic(err)
	}
	return bson.RawValue{Type: t, Value: data}
}

func (m *memStore) rowOf(s seat, d *memDoc) row {
	r := row{id: rawOf(d.id), label: d.id, sealed: d.sealed, expected: d.expected}
	if s.tenant != "" {
		r.tenant = d.tenant
	}
	if s.sealedBy != "" {
		r.sealedBy = d.sealedBy
	}
	r.policy = *d.policy
	r.policy.PairOrder = slices.Clone(d.policy.PairOrder)
	if d.policy.PairOrder != nil {
		r.pairOrder = rawOf(d.policy.PairOrder)
	}
	switch s.fence {
	case "version":
		r.fenced = rawOf(d.version)
	case "updated_at":
		r.fenced = rawOf(d.updatedAt)
	}
	return r
}

func (m *memStore) rows(ctx context.Context, s seat, visit func(row) error) error {
	docs := slices.Clone(m.docs[s.name])
	slices.SortFunc(docs, func(a, b *memDoc) int { return strings.Compare(a.id, b.id) })
	for _, d := range docs {
		if d.policy == nil {
			continue
		}
		if err := visit(m.rowOf(s, d)); err != nil {
			return err
		}
	}
	return nil
}

func (m *memStore) swap(_ context.Context, s seat, r row, next []string, at time.Time) (bool, error) {
	if m.beforeSwap != nil {
		m.beforeSwap(s.name, r.label)
	}
	d := m.doc(s.name, r.label)
	if d == nil || d.policy == nil {
		return false, nil
	}
	cur := m.rowOf(s, d)
	if !cur.pairOrder.Equal(r.pairOrder) || (s.fence != "" && !cur.fenced.Equal(r.fenced)) || (s.sealed != "" && d.sealed) {
		return false, nil
	}
	m.swaps++
	d.policy.PairOrder = slices.Clone(next)
	if s.bumpVersion {
		d.version++
	}
	if s.stampUpdatedAt {
		d.updatedAt = at
	}
	if s.stampUpdatedBy {
		d.updatedBy = UpdatedBy
	}
	return true, nil
}

func (m *memStore) manifests(_ context.Context, visit func(botsource.BotSource) error) error {
	for _, b := range m.bots {
		if err := visit(b); err != nil {
			return err
		}
	}
	return nil
}

func (m *memStore) frozenRuns(context.Context) ([]frozenRun, error) { return m.runs, nil }

func (m *memStore) owners(context.Context) ([]string, []string, error) {
	return m.forfaits, m.keys, nil
}

// state is every seat document as the store holds it, for a before/after
// comparison.
func (m *memStore) state() string {
	var b strings.Builder
	for _, st := range seats {
		docs := slices.Clone(m.docs[st.name])
		slices.SortFunc(docs, func(a, b *memDoc) int { return strings.Compare(a.id, b.id) })
		for _, d := range docs {
			var order []string
			if d.policy != nil {
				order = d.policy.PairOrder
			}
			fmt.Fprintf(&b, "%s %s v%d %s %q %v\n", st.name, d.id, d.version, d.updatedAt.Format(time.RFC3339Nano), d.updatedBy, order)
		}
	}
	return b.String()
}

// memStep is the step over m, with a fixed env and clock.
func memStep(m *memStore, env ...string) *Step {
	return &Step{
		open:       func(migrate.Source) source { return m },
		openTarget: func(migrate.Target) target { return m },
		env:        func() []string { return env },
		now:        func() time.Time { return time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC) },
	}
}

// mongoSource and mongoTarget are handles the in-memory step never reads:
// the step requires a Mongo backend, and memStep opens m in their place.
var (
	mongoSource = migrate.Source{Backend: migrate.BackendMongo, Mongo: &migrate.ReadDB{}}
	mongoTarget = migrate.Target{Backend: migrate.BackendMongo, Mongo: &mongo.Database{}}
)

func census(t *testing.T, s *Step) migrate.Census {
	t.Helper()
	c, err := s.Census(context.Background(), mongoSource)
	if err != nil {
		t.Fatalf("census: %v", err)
	}
	return c
}
