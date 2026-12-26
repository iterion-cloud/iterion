package pricefeed

import (
	"context"
	"crypto/rand"
	"maps"
	"slices"
	"time"

	"github.com/iterion-cloud/iterion/pkg/backend/modelspecs"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
)

// cloneConfigRecord and cloneStateRecord deep-copy the record's maps and
// slices: a store that hands out (or stores) aliased maps shares them with
// every reader and writer — a corruption channel and a data race (round 1
// caught both under -race). The Mongo twin is immune by construction (it
// decodes fresh documents); the memory twin is what the routes, the
// reconciler's tests and the conformance suite share.
func cloneConfigRecord(rec *ConfigRecord) *ConfigRecord {
	if rec == nil {
		return nil
	}
	cp := *rec
	cp.Feeds = append([]FeedConfig(nil), rec.Feeds...)
	for i := range cp.Feeds {
		cp.Feeds[i].Params = maps.Clone(rec.Feeds[i].Params)
	}
	return &cp
}

func cloneStateRecord(rec *StateRecord) *StateRecord {
	if rec == nil {
		return nil
	}
	cp := *rec
	// The capability flags are POINTERS and the accepted efforts a
	// SLICE: a shallow clone hands every reader the same *bool and the
	// same backing array. Clone each.
	cp.Entries = make(map[string]modelspecs.Spec, len(rec.Entries))
	for id, spec := range rec.Entries {
		spec.Reasoning = cloneBool(spec.Reasoning)
		spec.ToolCall = cloneBool(spec.ToolCall)
		spec.Temperature = cloneBool(spec.Temperature)
		spec.ImageInput = cloneBool(spec.ImageInput)
		spec.ReasoningEfforts = slices.Clone(spec.ReasoningEfforts)
		cp.Entries[id] = spec
	}
	return &cp
}

func cloneBool(b *bool) *bool {
	if b == nil {
		return nil
	}
	cp := *b
	return &cp
}

// The feed's durable state (ADR-163 §7): one config document per scope
// (platform, org or team) — the deployment's or the tenant's declaration
// — and one state document per (scope, feed) — the elected reconciler's
// answer. Composite ids carry the scope the way the routing-policy
// records do; org deletion sweeps the org's and its teams' documents of
// both collections by id and prefix (pkg/cloud/orgsweep), and the
// platform documents are no org's rows: they survive every org purge.

// The Mongo collections. ColConfigs holds every scope's feed list, the
// platform's included: one document shape, one reconciler walk, one CAS
// and one route body for the three levels — so the platform level is a
// document id here, not a platformcfg family.
const (
	ColConfigs = "price_feeds"
	ColStates  = "price_feed_state"
)

// PlatformConfigDocID is the platform's feed-list document id: the
// deployment's own feeds, folded below every org and team. Its fetched
// feeds' state documents key "platform/<feed>" (StateDocID).
const PlatformConfigDocID = "platform"

// OrgConfigDocID is an org's feed-list document id.
func OrgConfigDocID(orgID string) string { return "org:" + orgID }

// TeamConfigDocID is a team's feed-list document id.
func TeamConfigDocID(teamID string) string { return "team:" + teamID }

// StateDocID is one (scope, feed) state document id.
func StateDocID(scopeDocID, feed string) string { return scopeDocID + "/" + feed }

// ConfigStore is the feed-list surface: read, CAS write, clear, and the
// list the reconciler walks. The CAS token is the record's UpdatedAt,
// owned by the store: every successful write strictly advances it at the
// twin's own precision (nanoseconds in memory, the BSON millisecond in
// Mongo), so a write landing inside the stored stamp's tick still moves
// the token and a stale editor loses the race as a loud 409, never
// silently drops a concurrent editor's feed list. One known limit: a
// recreate after a delete stamps from the wall clock, so it can reissue
// any token the deleted document carried whose tick the clock has not yet
// passed. The window is the stamp's lead over the wall clock, which bursts
// of writes or a faster-clock writer extend. Closing it needs a tombstone
// or version field, a persisted-format change left out of scope.
type ConfigStore interface {
	Get(ctx context.Context, docID string) (*ConfigRecord, error)
	Put(ctx context.Context, docID string, rec *ConfigRecord) error
	PutIfUnchanged(ctx context.Context, docID string, rec *ConfigRecord, prevUpdatedAt time.Time) (bool, error)
	DeleteIfUnchanged(ctx context.Context, docID string, prevUpdatedAt time.Time) (bool, error)
	List(ctx context.Context) (map[string]*ConfigRecord, error)
}

// StateStore holds the reconciler's and manual sync's answers. A conditional
// write compares the UpdatedAt and Revision of the state read before the
// fetch. A nil prev means insert only for PutIfUnchanged and never deletes.
// A non-nil prev requires a live document, even for an unstamped legacy row.
type StateStore interface {
	Get(ctx context.Context, docID string) (*StateRecord, error)
	Put(ctx context.Context, docID string, rec *StateRecord) error
	PutIfUnchanged(ctx context.Context, docID string, rec, prev *StateRecord) (bool, error)
	DeleteIfUnchanged(ctx context.Context, docID string, prev *StateRecord) (bool, error)
	List(ctx context.Context) (map[string]*StateRecord, error)
}

// A timestamp alone can repeat across writes or a delete and recreate in
// one BSON millisecond. Every writer issues a fresh, opaque revision, even
// when handed the previous record verbatim.
func stampedState(rec StateRecord) StateRecord {
	rec.UpdatedAt = time.Now().UTC()
	rec.Revision = rand.Text()
	return rec
}

// nextConfigStamp advances an existing document's CAS token even when two
// writers share a clock tick or their clocks disagree. Mongo needs BSON's
// millisecond precision; memory keeps nanoseconds so rapid delete/recreate
// cycles do not start reusing tokens by rounding away its native precision.
// The caller passes the clock reading, so the same-tick branch is testable.
func nextConfigStamp(previous, now time.Time, precision time.Duration) time.Time {
	now = now.UTC().Truncate(precision)
	if !now.After(previous) {
		return previous.UTC().Truncate(precision).Add(precision)
	}
	return now
}

// MemoryConfigStore is the config surface's in-process twin: tests and
// any single-process shape that wants feeds without a database. The
// conformance suite pins it to the Mongo twin's semantics.
type MemoryConfigStore struct {
	configs map[string]*ConfigRecord
}

// NewMemoryConfigStore builds an empty in-process config store.
func NewMemoryConfigStore() *MemoryConfigStore {
	return &MemoryConfigStore{configs: map[string]*ConfigRecord{}}
}

// Get answers one config document, nil when never written. A read under
// an expired or cancelled ctx answers the ctx's error, as a database read
// does: the fold's per-level deadline reads the same here as in Mongo.
func (m *MemoryConfigStore) Get(ctx context.Context, docID string) (*ConfigRecord, error) {
	m, unlock, err := m.view(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if rec, ok := m.configs[docID]; ok {
		return cloneConfigRecord(rec), nil
	}
	return nil, nil
}

// Put writes one config document, stamping UpdatedAt.
func (m *MemoryConfigStore) Put(ctx context.Context, docID string, rec *ConfigRecord) error {
	m, unlock, err := m.view(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	cp := cloneConfigRecord(rec)
	var previous time.Time
	if old := m.configs[docID]; old != nil {
		previous = old.UpdatedAt
	}
	cp.UpdatedAt = nextConfigStamp(previous, time.Now(), time.Nanosecond)
	m.configs[docID] = cp
	return nil
}

// PutIfUnchanged CASses on the stored UpdatedAt (zero = no document).
func (m *MemoryConfigStore) PutIfUnchanged(ctx context.Context, docID string, rec *ConfigRecord, prevUpdatedAt time.Time) (bool, error) {
	m, unlock, err := m.view(ctx)
	if err != nil {
		return false, err
	}
	defer unlock()
	old, ok := m.configs[docID]
	if (!ok && !prevUpdatedAt.IsZero()) || (ok && !old.UpdatedAt.Equal(prevUpdatedAt)) {
		return false, nil
	}
	cp := cloneConfigRecord(rec)
	cp.UpdatedAt = nextConfigStamp(prevUpdatedAt, time.Now(), time.Nanosecond)
	m.configs[docID] = cp
	return true, nil
}

// DeleteIfUnchanged removes the document when the stamp still matches.
func (m *MemoryConfigStore) DeleteIfUnchanged(ctx context.Context, docID string, prevUpdatedAt time.Time) (bool, error) {
	m, unlock, err := m.view(ctx)
	if err != nil {
		return false, err
	}
	defer unlock()
	old, ok := m.configs[docID]
	if !ok {
		return false, nil
	}
	if !old.UpdatedAt.Equal(prevUpdatedAt) {
		return false, nil
	}
	delete(m.configs, docID)
	return true, nil
}

// List answers every config document by id.
func (m *MemoryConfigStore) List(ctx context.Context) (map[string]*ConfigRecord, error) {
	m, unlock, err := m.view(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	out := make(map[string]*ConfigRecord, len(m.configs))
	for id, rec := range m.configs {
		out[id] = cloneConfigRecord(rec)
	}
	return out, nil
}

// MemoryStateStore is the state surface's in-process twin.
type MemoryStateStore struct {
	states map[string]*StateRecord
}

// NewMemoryStateStore builds an empty in-process state store.
func NewMemoryStateStore() *MemoryStateStore {
	return &MemoryStateStore{states: map[string]*StateRecord{}}
}

// Get answers one state document, nil when never written; under an
// expired or cancelled ctx, the ctx's error (MemoryConfigStore.Get).
func (m *MemoryStateStore) Get(ctx context.Context, docID string) (*StateRecord, error) {
	m, unlock, err := m.view(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	return cloneStateRecord(m.states[docID]), nil
}

// Put replaces one state document unconditionally.
func (m *MemoryStateStore) Put(ctx context.Context, docID string, rec *StateRecord) error {
	m, unlock, err := m.view(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	m.replace(docID, rec)
	return nil
}

func (m *MemoryStateStore) replace(docID string, rec *StateRecord) {
	stamped := stampedState(*rec)
	m.states[docID] = cloneStateRecord(&stamped)
}

func sameStateVersion(current, prev *StateRecord) bool {
	if current == nil || prev == nil {
		return current == prev
	}
	return current.Revision == prev.Revision && current.UpdatedAt.Equal(prev.UpdatedAt)
}

// PutIfUnchanged inserts an absent state or replaces the observed version.
func (m *MemoryStateStore) PutIfUnchanged(ctx context.Context, docID string, rec, prev *StateRecord) (bool, error) {
	m, unlock, err := m.view(ctx)
	if err != nil {
		return false, err
	}
	defer unlock()
	if !sameStateVersion(m.states[docID], prev) {
		return false, nil
	}
	m.replace(docID, rec)
	return true, nil
}

// DeleteIfUnchanged removes only the observed version.
func (m *MemoryStateStore) DeleteIfUnchanged(ctx context.Context, docID string, prev *StateRecord) (bool, error) {
	m, unlock, err := m.view(ctx)
	if err != nil {
		return false, err
	}
	defer unlock()
	if prev == nil || !sameStateVersion(m.states[docID], prev) {
		return false, nil
	}
	delete(m.states, docID)
	return true, nil
}

// List answers every state document by id.
func (m *MemoryStateStore) List(ctx context.Context) (map[string]*StateRecord, error) {
	m, unlock, err := m.view(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	out := make(map[string]*StateRecord, len(m.states))
	for id, rec := range m.states {
		out[id] = cloneStateRecord(rec)
	}
	return out, nil
}

func (m *MemoryConfigStore) view(ctx context.Context) (*MemoryConfigStore, func(), error) {
	return credentialtx.ViewContext(ctx, credentialtx.SharedMemory(), m, func() *MemoryConfigStore {
		return &MemoryConfigStore{configs: maps.Clone(m.configs)}
	}, func(v *MemoryConfigStore) { m.configs = v.configs })
}

// Stored records are immutable. Replacements and deletions only change
// the view's map, so an aborted manual sync leaves every feed untouched.
func (m *MemoryStateStore) view(ctx context.Context) (*MemoryStateStore, func(), error) {
	return credentialtx.ViewContext(ctx, credentialtx.SharedMemory(), m, func() *MemoryStateStore {
		return &MemoryStateStore{states: maps.Clone(m.states)}
	}, func(v *MemoryStateStore) { m.states = v.states })
}
