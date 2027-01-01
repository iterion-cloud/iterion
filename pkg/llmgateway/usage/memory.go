package usage

import (
	"cmp"
	"context"
	"maps"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/iterion-cloud/iterion/pkg/llmgateway/ledger"
)

// Memory is the Store of a test and of a gateway without a database.
type Memory struct {
	records ledger.Store
	kept    time.Duration
	loc     *time.Location

	mu     sync.Mutex
	last   time.Time
	cells  map[Cell]Sums
	trials map[string]Trial
}

var _ Store = (*Memory)(nil)

// NewMemory counts the records of a ledger that keeps them for kept and whose days
// begin in loc.
func NewMemory(records ledger.Store, kept time.Duration, loc *time.Location) *Memory {
	return &Memory{records: records, kept: kept, loc: loc, cells: map[Cell]Sums{}, trials: map[string]Trial{}}
}

func (m *Memory) Count(ctx context.Context, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	last := since(m.last, now)
	from := first(last, now, m.kept, m.loc)
	ever := now.Add(100 * 365 * 24 * time.Hour)
	sent, err := m.records.Due(ctx, ledger.Sent, ever, math.MaxInt)
	if err != nil {
		return err
	}
	var open time.Time
	for _, a := range sent {
		if open.IsZero() || a.At.Before(open) {
			open = a.At
		}
	}
	closed, err := m.records.Due(ctx, ledger.Closed, ever, math.MaxInt)
	if err != nil {
		return err
	}
	cells := map[Cell]Sums{}
	for _, a := range closed {
		if c, s, ok := cellOf(a); ok && c.Day >= from {
			sum := cells[c]
			sum.add(s)
			cells[c] = sum
		}
	}
	maps.Copy(m.cells, cells)
	maps.DeleteFunc(m.cells, func(c Cell, _ Sums) bool { return c.Day < oldest(now, m.loc) })
	maps.DeleteFunc(m.trials, func(_ string, t Trial) bool { return t.Day < oldest(now, m.loc) })
	if at := until(open, now); last.IsZero() || at.After(m.last) {
		m.last = at
	}
	return nil
}

func (m *Memory) Report(_ context.Context, q Query) (Report, error) {
	q, err := q.normal()
	if err != nil {
		return Report{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	r := report(q, m.cells)
	r.Counted = m.last
	return r, nil
}

func (m *Memory) PutTrial(_ context.Context, t Trial) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if was, there := m.trials[t.ID]; !there || t.after(was) {
		m.trials[t.ID] = t
	}
	return nil
}

func (m *Memory) Trials(_ context.Context, from, to string) ([]Trial, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Trial
	for _, t := range m.trials {
		if t.Day >= from && t.Day <= to {
			out = append(out, t)
		}
	}
	slices.SortFunc(out, func(a, b Trial) int { return cmp.Or(cmp.Compare(a.Day, b.Day), cmp.Compare(a.ID, b.ID)) })
	return out, nil
}
