package agora

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"sync"

	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
)

// MemoryStore keeps the rows in one process, under one lock. OpenFile gives
// it a journal.
type MemoryStore struct {
	mu sync.Mutex
	rows
	// journal makes a change durable before it is applied, nil for none.
	journal *journal
}

type rows struct {
	logs     map[string]Log
	entries  map[string][]Entry // by log, in order: the number n is at n-1
	packages map[string]Package
	handouts map[string]Handout
	volumes  map[string]counted // by countKey
}

// counted is a volume and what it is of.
type counted struct {
	Org     string `bson:"org_id" json:"org_id"`
	Account string `bson:"account" json:"account,omitempty"`
	Bytes   int64  `bson:"bytes" json:"bytes"`
}

func countKey(org, account string) string { return org + "/" + account }

func newRows() rows {
	return rows{
		logs: map[string]Log{}, entries: map[string][]Entry{}, packages: map[string]Package{},
		handouts: map[string]Handout{}, volumes: map[string]counted{},
	}
}

func NewMemoryStore() *MemoryStore { return &MemoryStore{rows: newRows()} }

// change is one atomic write: the rows it puts and those it drops.
type change struct {
	Logs         []Log     `json:"logs,omitempty"`
	Entries      []Entry   `json:"entries,omitempty"`
	Packages     []Package `json:"packages,omitempty"`
	Handouts     []Handout `json:"handouts,omitempty"`
	Volumes      []counted `json:"volumes,omitempty"`
	DropPackages []string  `json:"drop_packages,omitempty"`
	DropHandouts []string  `json:"drop_handouts,omitempty"`
	DropVolumes  []string  `json:"drop_volumes,omitempty"`
}

func (r *rows) apply(c change) {
	for _, l := range c.Logs {
		r.logs[l.ID] = l
	}
	for _, e := range c.Entries {
		if at := int(e.Number) - 1; at < len(r.entries[e.Log]) {
			r.entries[e.Log][at] = e
		} else {
			r.entries[e.Log] = append(r.entries[e.Log], e)
		}
	}
	for _, id := range c.DropPackages {
		delete(r.packages, id)
	}
	for _, id := range c.DropHandouts {
		delete(r.handouts, id)
	}
	for _, id := range c.DropVolumes {
		delete(r.volumes, id)
	}
	for _, p := range c.Packages {
		r.packages[p.ID] = p
	}
	for _, h := range c.Handouts {
		r.handouts[h.Request] = h
	}
	for _, v := range c.Volumes {
		r.volumes[countKey(v.Org, v.Account)] = v
	}
}

// write makes c durable, then visible. The caller holds the lock.
func (m *MemoryStore) write(c change) error {
	if m.journal != nil {
		if err := m.journal.append(c); err != nil {
			return err
		}
	}
	m.apply(c)
	return nil
}

func (m *MemoryStore) LogMadeBy(_ context.Context, org, request string) (Log, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.madeBy(org, request)
}

func (m *MemoryStore) madeBy(org, request string) (Log, error) {
	for _, l := range m.logs {
		if l.Org == org && l.Request == request {
			return l, nil
		}
	}
	return Log{}, ErrNotFound
}

func (m *MemoryStore) CreateLog(_ context.Context, l Log) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, err := m.madeBy(l.Org, l.Request); err == nil {
		return ErrTaken
	}
	return m.write(change{Logs: []Log{l}})
}

func (m *MemoryStore) Directory(_ context.Context, l Log) (Log, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, d := range m.logs {
		if d.Org == l.Org && d.Audience == AudienceDirectory {
			return d, nil
		}
	}
	return l, m.write(change{Logs: []Log{l}})
}

// seenBy is l with account's place alone.
func seenBy(l Log, account string) Log {
	l.Places = slices.DeleteFunc(slices.Clone(l.Places), func(p Place) bool { return p.Account != account })
	return l
}

func (m *MemoryStore) Logs(_ context.Context, org, account string, ids []string) (map[string]Log, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string]Log{}
	for _, id := range ids {
		if l, ok := m.logs[id]; ok && l.Org == org {
			out[id] = seenBy(l, account)
		}
	}
	return out, nil
}

func (m *MemoryStore) ListLogs(_ context.Context, org, account string) ([]Log, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Log
	for _, l := range m.logs {
		if l.Org == org && l.Audience != AudienceDirectory {
			out = append(out, seenBy(l, account))
		}
	}
	slices.SortFunc(out, func(a, b Log) int { return cmp.Compare(a.ID, b.ID) })
	return out, nil
}

func (m *MemoryStore) Places(_ context.Context, log string) ([]Place, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.logs[log].Places), nil
}

func (m *MemoryStore) SwapPlace(_ context.Context, log string, before, after *Place, by *Holder) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	l, ok := m.logs[log]
	if !ok {
		return ErrNotFound
	}
	subject := before
	if subject == nil {
		subject = after
	}
	places := slices.Clone(l.Places)
	of := func(account string) int {
		return slices.IndexFunc(places, func(p Place) bool { return p.Account == account })
	}
	differs := func(at int, want *Place) bool {
		if want == nil {
			return at >= 0
		}
		return at < 0 || places[at] != *want
	}
	at := of(subject.Account)
	switch {
	case differs(at, before), by != nil && differs(of(by.Account), by.Place):
		return ErrTaken
	case before == nil:
		places = append(places, *after)
	case after == nil:
		places = slices.Delete(places, at, at+1)
	default:
		places[at] = *after
	}
	l.Places = places
	return m.write(change{Logs: []Log{l}})
}

func (m *MemoryStore) head(log string) Head {
	entries := m.entries[log]
	if len(entries) == 0 {
		return Head{}
	}
	return headOf(entries[len(entries)-1])
}

func (m *MemoryStore) Heads(_ context.Context, logs []string) (map[string]Head, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string]Head{}
	for _, id := range logs {
		if len(m.entries[id]) > 0 {
			out[id] = m.head(id)
		}
	}
	return out, nil
}

func (m *MemoryStore) Tail(_ context.Context, log, request string) (Head, *Entry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.head(log), m.made(log, request), nil
}

func (m *MemoryStore) made(log, request string) *Entry {
	if request == "" {
		return nil
	}
	for _, e := range m.entries[log] {
		if e.Request == request {
			return &e
		}
	}
	return nil
}

func (m *MemoryStore) Insert(_ context.Context, e Entry) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if int(e.Number) != len(m.entries[e.Log])+1 || m.made(e.Log, e.Request) != nil {
		return ErrTaken
	}
	return m.write(change{Entries: []Entry{e}})
}

func (m *MemoryStore) Page(_ context.Context, log string, after int64, count int, bytes int64) ([]Entry, Head, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	head := m.head(log)
	p := pager{count: count, bytes: bytes}
	for n := after; n < head.Last && p.add(m.entries[log][n]); n++ {
	}
	return p.entries, head, nil
}

// pager gathers entries until one does not fit. The first one always does.
type pager struct {
	entries []Entry
	count   int
	bytes   int64
}

func (p *pager) add(e Entry) bool {
	var size int64
	if e.Body != nil {
		size = e.Body.Size
	}
	if len(p.entries) == p.count || len(p.entries) > 0 && size > p.bytes {
		return false
	}
	p.bytes -= size
	p.entries = append(p.entries, e)
	return true
}

func (m *MemoryStore) KnownPackages(_ context.Context, ids []string, now int64) (map[string]bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string]bool{}
	for _, id := range ids {
		if p, ok := m.packages[id]; ok && p.Expires > now {
			out[id] = true
		}
	}
	return out, nil
}

func (m *MemoryStore) AddPackage(_ context.Context, p Package, now int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if old, ok := m.packages[p.ID]; ok && old.Expires > now {
		return ErrTaken
	}
	var c change
	if p.LastResort {
		for _, old := range m.packages {
			if old.Device == p.Device && old.Current > 0 {
				p.Current = max(p.Current, old.Current)
				old.Current = 0
				c.Packages = append(c.Packages, old)
			}
		}
		p.Current++
	}
	c.Packages = append(c.Packages, p)
	return m.write(c)
}

// left lists the ordinary packages of a device, oldest first.
func (m *MemoryStore) left(device, membership string, now int64) []Package {
	var out []Package
	for _, p := range m.packages {
		if p.Device == device && p.Membership == membership && p.Expires > now && !p.LastResort && p.TakenBy == "" {
			out = append(out, p)
		}
	}
	slices.SortFunc(out, func(a, b Package) int { return cmp.Compare(a.Order, b.Order) })
	return out
}

func (m *MemoryStore) lastResort(device, membership string, now int64) *Package {
	for _, p := range m.packages {
		if p.Device == device && p.Current > 0 && p.Membership == membership && p.Expires > now {
			return &p
		}
	}
	return nil
}

func (m *MemoryStore) PackageStock(_ context.Context, device, membership string, now int64) (int64, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return int64(len(m.left(device, membership, now))), m.lastResort(device, membership, now) != nil, nil
}

func (m *MemoryStore) HandedOut(_ context.Context, request string, now int64) (*Handout, *Package, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	h, ok := m.handouts[request]
	if !ok {
		return nil, nil, nil
	}
	if p, ok := m.packages[h.Package]; ok && h.Expires > now {
		return &h, &p, nil
	}
	return nil, nil, m.write(change{DropHandouts: []string{request}})
}

func (m *MemoryStore) TakePackage(_ context.Context, device, membership, mark string, now int64) (*Package, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, p := range m.packages {
		if p.TakenBy == mark && p.Expires > now {
			return &p, nil
		}
	}
	left := m.left(device, membership, now)
	if len(left) == 0 {
		return nil, nil
	}
	p := left[0]
	p.TakenBy = mark
	return &p, m.write(change{Packages: []Package{p}})
}

func (m *MemoryStore) LastResort(_ context.Context, device, membership string, now int64) (*Package, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lastResort(device, membership, now), nil
}

func (m *MemoryStore) RecordHandout(_ context.Context, h Handout) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.handouts[h.Request]; ok {
		return ErrTaken
	}
	return m.write(change{Handouts: []Handout{h}})
}

func (m *MemoryStore) Reserve(_ context.Context, org, account string, bytes, limit int64) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v := m.volumes[countKey(org, account)]
	if v.Bytes > limit-bytes {
		return false, nil
	}
	return true, m.write(change{Volumes: []counted{{Org: org, Account: account, Bytes: v.Bytes + bytes}}})
}

func (m *MemoryStore) Release(_ context.Context, org, account string, bytes int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	v := m.volumes[countKey(org, account)]
	return m.write(change{Volumes: []counted{{Org: org, Account: account, Bytes: v.Bytes - bytes}}})
}

// afterCommit runs remove once the transaction of the identity rows it goes
// with is committed: this store is not part of it.
func afterCommit(ctx context.Context, remove func() error) error {
	if credentialtx.InTransaction(ctx) {
		credentialtx.AfterCommit(ctx, func() { _ = remove() })
		return nil
	}
	return remove()
}

// remove drops the packages and the places that match, and the directory
// volumes of an erased account.
func (m *MemoryStore) remove(places, packages func(org, account, device string) bool, erased string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	var c change
	for _, l := range m.logs {
		n := len(l.Places)
		l.Places = slices.DeleteFunc(slices.Clone(l.Places), func(p Place) bool { return places(l.Org, p.Account, "") })
		if len(l.Places) < n {
			c.Logs = append(c.Logs, l)
		}
	}
	for id, p := range m.packages {
		if packages(p.Org, p.Account, p.Device) {
			c.DropPackages = append(c.DropPackages, id)
		}
	}
	for id, v := range m.volumes {
		if erased != "" && v.Account == erased {
			c.DropVolumes = append(c.DropVolumes, id)
		}
	}
	return m.write(c)
}

func (m *MemoryStore) RemoveMember(ctx context.Context, org, account string) error {
	match := func(o, a, _ string) bool { return o == org && a == account }
	return afterCommit(ctx, func() error { return m.remove(match, match, "") })
}

func (m *MemoryStore) RemoveAccount(ctx context.Context, account string) error {
	match := func(_, a, _ string) bool { return a == account }
	return afterCommit(ctx, func() error { return m.remove(match, match, account) })
}

func (m *MemoryStore) RemovePackages(ctx context.Context, account, device string) error {
	none := func(_, _, _ string) bool { return false }
	match := func(_, a, d string) bool { return a == account && (device == "" || d == device) }
	return afterCommit(ctx, func() error { return m.remove(none, match, "") })
}

func (m *MemoryStore) Sweep(_ context.Context, cutoff, now int64) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	next := newRows()
	maps.Copy(next.logs, m.logs)
	var emptied int64
	for log, entries := range m.entries {
		entries = slices.Clone(entries)
		for i, e := range entries {
			if e.Body != nil && e.Body.Ages != 0 && e.Body.Ages < cutoff {
				entries[i].Body = nil
				emptied++
			}
		}
		next.entries[log] = entries
	}
	for id, p := range m.packages {
		if p.Expires > now {
			next.packages[id] = p
		}
	}
	for id, h := range m.handouts {
		if _, ok := next.packages[h.Package]; ok {
			next.handouts[id] = h
		}
	}
	maps.Copy(next.volumes, m.volumes)
	for id, v := range next.volumes {
		if v.Account == "" {
			v.Bytes = next.volume(v.Org)
			next.volumes[id] = v
		}
	}
	if m.journal != nil {
		if err := m.journal.rewrite(next.whole()); err != nil {
			return 0, err
		}
	}
	m.rows = next
	return emptied, nil
}

// volume counts all that stays of an organisation.
func (r *rows) volume(org string) int64 {
	var n int64
	for _, l := range r.logs {
		if l.Org == org && l.Audience != AudienceDirectory {
			n += rowBytes
		}
	}
	for _, entries := range r.entries {
		for _, e := range entries {
			if e.Org != org {
				continue
			}
			n += rowBytes
			if e.Body != nil {
				n += e.Body.Size
			}
		}
	}
	for _, p := range r.packages {
		if p.Org == org {
			n += rowBytes + p.Size
		}
	}
	for _, h := range r.handouts {
		if h.Org == org {
			n += rowBytes
		}
	}
	return n
}

// whole is one change per row: what a journal rewritten from nothing holds.
func (r *rows) whole() []change {
	var out []change
	for _, l := range r.logs {
		out = append(out, change{Logs: []Log{l}})
	}
	for _, entries := range r.entries {
		for _, e := range entries {
			out = append(out, change{Entries: []Entry{e}})
		}
	}
	for _, p := range r.packages {
		out = append(out, change{Packages: []Package{p}})
	}
	for _, h := range r.handouts {
		out = append(out, change{Handouts: []Handout{h}})
	}
	for _, v := range r.volumes {
		out = append(out, change{Volumes: []counted{v}})
	}
	return out
}
