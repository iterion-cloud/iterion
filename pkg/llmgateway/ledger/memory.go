package ledger

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"
)

// Memory is a Store in this process, for tests and single-process use.
type Memory struct {
	mu       sync.Mutex
	now      func() time.Time
	attempts map[string]Attempt
	holders  map[HolderID]Holder
}

// NewMemory returns an empty store.
func NewMemory() *Memory {
	return &Memory{now: time.Now, attempts: map[string]Attempt{}, holders: map[HolderID]Holder{}}
}

var _ Store = (*Memory)(nil)

func (m *Memory) Clock() (time.Time, error) { return m.now().UTC(), nil }

func (m *Memory) Insert(_ context.Context, a Attempt) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	a.Holders, a.Windows = slices.Clone(a.Holders), slices.Clone(a.Windows)
	if _, ok := m.attempts[a.ID]; ok {
		return fmt.Errorf("ledger: attempt %s exists", a.ID)
	}
	m.attempts[a.ID] = a
	return nil
}

func (m *Memory) Hold(_ context.Context, id HolderID, a Attempt) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	h, ok := m.holders[id]
	if !ok || len(h.blocks(a)) > 0 || !h.paced(a) {
		return false, nil
	}
	if _, ok := h.Holds[a.ID]; ok {
		return false, nil
	}
	m.place(h, a)
	return true, nil
}

func (m *Memory) place(h Holder, a Attempt) {
	h.Holds[a.ID] = a.hold()
	for _, w := range a.Windows {
		n := h.Windows[w.Key]
		n.End = w.End
		n.Held += a.Held
		h.Windows[w.Key] = n
	}
	for _, t := range a.counts[h.ID] {
		h.Counts[t.key] = Count{End: t.end, N: h.Counts[t.key].N + 1}
	}
}

func (m *Memory) Move(_ context.Context, id string, mv Move, from ...State) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.attempts[id]
	if !ok || !slices.Contains(from, a.State) {
		return false, nil
	}
	a.State, a.Due = mv.To, mv.Due
	if mv.To == Closed {
		a.Amount, a.Estimated, a.Usage, a.Status = mv.Amount, mv.Estimated, mv.Usage, mv.Status
	}
	m.attempts[id] = a
	return true, nil
}

func (m *Memory) Settle(_ context.Context, h HolderID, id string, hold Hold, amount Micros) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.holders[h].Holds[id]; !ok {
		return false, nil
	}
	m.count(h, id, hold, amount)
	return true, nil
}

func (m *Memory) count(id HolderID, attempt string, hold Hold, amount Micros) {
	h := m.holders[id]
	delete(h.Holds, attempt)
	for _, k := range hold.Windows {
		n := h.Windows[k]
		n.Held -= hold.Amount
		n.Spent += amount
		h.Windows[k] = n
	}
}

func (m *Memory) Report(_ context.Context, id string, amount Micros) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.attempts[id]
	if !ok || a.State != Closed {
		return false, nil
	}
	a.Reported = &amount
	m.attempts[id] = a
	return true, nil
}

func (m *Memory) Due(_ context.Context, state State, now time.Time, limit int) ([]Attempt, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Attempt
	for _, a := range m.attempts {
		if a.State == state && !a.Due.After(now) {
			out = append(out, a)
		}
	}
	slices.SortFunc(out, func(a, b Attempt) int { return cmp.Or(a.Due.Compare(b.Due), cmp.Compare(a.ID, b.ID)) })
	return out[:min(limit, len(out))], nil
}

func (m *Memory) Attempts(_ context.Context, ids []string) (map[string]Attempt, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string]Attempt{}
	for _, id := range ids {
		if a, ok := m.attempts[id]; ok {
			out[id] = a
		}
	}
	return out, nil
}

func (m *Memory) Holding(_ context.Context, after HolderID, limit int) ([]Holder, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Holder
	for id, h := range m.holders {
		if id > after && len(h.Holds) > 0 {
			out = append(out, Holder{ID: id, Holds: copyHolds(h.Holds)})
		}
	}
	slices.SortFunc(out, func(a, b Holder) int { return cmp.Compare(a.ID, b.ID) })
	return out[:min(limit, len(out))], nil
}

func (m *Memory) Remove(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.attempts[id].State == Closed {
		delete(m.attempts, id)
	}
	return nil
}

func (m *Memory) Prune(_ context.Context, before, counts time.Time) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for id, h := range m.holders {
		keys, cutoff := h.prunable(before)
		past := h.pastCounts(counts)
		if len(keys)+len(past) == 0 {
			continue
		}
		for _, k := range keys {
			delete(h.Windows, k)
		}
		for _, k := range past {
			delete(h.Counts, k)
		}
		if cutoff.After(h.Cutoff) {
			h.Cutoff = cutoff
		}
		m.holders[id] = h
		n++
	}
	return n, nil
}

func (m *Memory) Holders(_ context.Context, ids []HolderID) (map[HolderID]Holder, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[HolderID]Holder{}
	for _, id := range ids {
		if h, ok := m.holders[id]; ok {
			out[id] = h.copy()
		}
	}
	return out, nil
}

func (m *Memory) HoldersFrom(_ context.Context, prefix string, after HolderID, limit int) ([]Holder, error) {
	if err := page(limit); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Holder
	for id, h := range m.holders {
		if id > after && strings.HasPrefix(string(id), prefix) {
			h = h.copy()
			h.Holds = nil
			out = append(out, h)
		}
	}
	slices.SortFunc(out, func(a, b Holder) int { return cmp.Compare(a.ID, b.ID) })
	return out[:min(limit, len(out))], nil
}

func (s Settings) copy() Settings {
	s.Limits, s.Models, s.MemberLimits = maps.Clone(s.Limits), slices.Clone(s.Models), maps.Clone(s.MemberLimits)
	s.Quotas, s.MemberQuotas = maps.Clone(s.Quotas), maps.Clone(s.MemberQuotas)
	return s
}

// copy is a holder its reader may change.
func (h Holder) copy() Holder {
	h.Settings, h.Windows, h.Stops, h.Holds = h.Settings.copy(), maps.Clone(h.Windows), maps.Clone(h.Stops), copyHolds(h.Holds)
	h.Counts = maps.Clone(h.Counts)
	return h
}

func copyHolds(holds map[string]Hold) map[string]Hold {
	out := maps.Clone(holds)
	for id, h := range out {
		out[id] = Hold{Amount: h.Amount, Windows: slices.Clone(h.Windows)}
	}
	return out
}

func newHolder(id HolderID) Holder {
	return Holder{ID: id, Windows: map[string]Amounts{}, Holds: map[string]Hold{}, Stops: map[Stop]Mark{}, Counts: map[string]Count{}}
}

// edit runs change on the holder id if its revision is rev.
func (m *Memory) edit(id HolderID, rev int64, change func(h *Holder)) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	h, ok := m.holders[id]
	if h.Rev != rev { // zero for a holder that does not exist
		return fmt.Errorf("%w: %s", ErrConflict, id)
	}
	if !ok {
		h = newHolder(id)
	}
	change(&h)
	h.Rev++
	m.holders[id] = h
	return nil
}

func (m *Memory) Configure(_ context.Context, id HolderID, rev int64, s Settings) error {
	if err := s.Validate(); err != nil {
		return err
	}
	return m.edit(id, rev, func(h *Holder) {
		h.Settings = s.copy()
		delete(h.Stops, StopUnset)
	})
}

func (m *Memory) Stop(_ context.Context, id HolderID, s Stop, mark Mark) error {
	return m.stop(id, -1, s, mark)
}

func (m *Memory) StopAt(_ context.Context, id HolderID, rev int64, s Stop, mark Mark) error {
	return m.stop(id, rev, s, mark)
}

// stop puts s on the holder id if its revision is rev, or whatever it is when rev
// is negative.
func (m *Memory) stop(id HolderID, rev int64, s Stop, mark Mark) error {
	if err := s.validate(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	h, ok := m.holders[id]
	if rev >= 0 && h.Rev != rev {
		return fmt.Errorf("%w: %s", ErrConflict, id)
	}
	if !ok {
		h = newHolder(id)
		h.Stops[StopUnset] = mark
	}
	h.Stops[s] = mark
	h.Rev++
	m.holders[id] = h
	return nil
}

func (m *Memory) Lift(_ context.Context, id HolderID, rev int64, s Stop) error {
	if err := errors.Join(s.validate(), existing(id, rev)); err != nil {
		return err
	}
	return m.edit(id, rev, func(h *Holder) { delete(h.Stops, s) })
}

func (m *Memory) Drop(_ context.Context, id HolderID) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if h, ok := m.holders[id]; ok && (len(h.Stops) == 0 || len(h.Holds) > 0) {
		return false, nil
	}
	delete(m.holders, id)
	return true, nil
}

func (m *Memory) TopUp(_ context.Context, id HolderID, rev int64, w Window, amount Micros) error {
	if amount < 0 || amount > MaxLimit {
		return fmt.Errorf("ledger: top-up %d is outside 0..%d", amount, MaxLimit)
	}
	if err := errors.Join(w.validate(), existing(id, rev)); err != nil {
		return err
	}
	return m.edit(id, rev, func(h *Holder) {
		n := h.Windows[w.Key]
		n.End, n.TopUp = w.End, amount
		h.Windows[w.Key] = n
	})
}

// prunable returns h's windows that ended by before and hold nothing, and the
// end of the latest.
func (h Holder) prunable(before time.Time) (keys []string, cutoff time.Time) {
	for k, n := range h.Windows {
		if n.End.IsZero() || n.End.After(before) || n.Held != 0 {
			continue
		}
		keys = append(keys, k)
		if n.End.After(cutoff) {
			cutoff = n.End
		}
	}
	return keys, cutoff
}
