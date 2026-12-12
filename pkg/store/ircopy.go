package store

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// IRCopy is the ledger's record of one offloaded IR copy: the object a
// publication wrote under its content id (IRContentLogicalID) when its run
// message would exceed the NATS max_payload (ADR-075, ADR-186).
type IRCopy struct {
	// ID is the content id, "<run_id>-bundle-ir-<digest>-<nonce>".
	ID string
	// RunID is the run the copy belongs to.
	RunID string
	// StorageKey is the object's exact key, so the reaper deletes what was
	// written wherever the layout put it.
	StorageKey string
	// ReferencedAt is the last time a message that names the copy started a
	// life: its publication, a DLQ park, an operator's DLQ replay.
	ReferencedAt time.Time
	// ReapingAt is when the reaper claimed the copy; zero when unclaimed.
	ReapingAt time.Time
}

// IRCopyHoldReferenceEvery is how often a runner holding a delivery
// re-references the IR copy its message names (ADR-186): well inside the
// default retention, so no hold outlives its copy.
const IRCopyHoldReferenceEvery = 12 * time.Hour

// IRCopyReference is what ReferenceIRCopy found.
type IRCopyReference int

const (
	// IRCopyReferenced: the record existed unclaimed and now carries the new
	// reference time.
	IRCopyReferenced IRCopyReference = iota
	// IRCopyClaimed: the reaper claimed the copy; its object may be gone.
	IRCopyClaimed
	// IRCopyUnknown: the ledger holds no record of the copy — reclaimed, or
	// written before the ledger existed.
	IRCopyUnknown
)

// ErrIRCopyExists is RecordIRCopy's answer for a content id the ledger
// already holds: a content id is drawn once per publication, so a second
// record of it is a defect, not a retry.
var ErrIRCopyExists = errors.New("store: IR copy already recorded")

// IRCopyLedger is the optional capability that records every offloaded IR
// copy before its object is written and lets one elected reaper reclaim the
// copies no message can name any more (ADR-186). The store that hosts IR
// blobs (IRBlobStore) records each content id inside PutIRBlob, the seam
// every writer of a copy goes through.
type IRCopyLedger interface {
	// RecordIRCopy inserts c. A content id already recorded answers
	// ErrIRCopyExists.
	RecordIRCopy(ctx context.Context, c IRCopy) error
	// AdoptIRCopy inserts c unless its content id is already recorded, and
	// reports whether it did: the path of the copies written before the
	// ledger existed.
	AdoptIRCopy(ctx context.Context, c IRCopy) (bool, error)
	// ReferenceIRCopy moves the copy's ReferencedAt forward to at (never
	// back) when its record exists unclaimed. A claimed record is left as it
	// is: the reaper may already have deleted its object.
	ReferenceIRCopy(ctx context.Context, id string, at time.Time) (IRCopyReference, error)
	// ClaimDueIRCopies claims up to limit records referenced before
	// dueBefore that carry no claim or a claim made before staleClaimBefore,
	// stamping each with now: the unclaimed first, oldest first, then the
	// stale claims — records that fail on every pass never sit in front of
	// ones that can be reclaimed. Each claim is one conditional write, so two
	// reapers never hold the same claim.
	ClaimDueIRCopies(ctx context.Context, dueBefore, staleClaimBefore, now time.Time, limit int) ([]IRCopy, error)
	// ForgetIRCopy deletes the record of id when it still carries the claim
	// made at claimedAt, and does nothing otherwise: a reaper whose claim was
	// taken over once stale never deletes the newer claim's record.
	ForgetIRCopy(ctx context.Context, id string, claimedAt time.Time) error
}

// IRCopyObjects is the capability that deletes the object of one IR copy.
// A missing object is not an error: the reaper's deletes are idempotent.
type IRCopyObjects interface {
	DeleteIRCopyObject(ctx context.Context, c IRCopy) error
}

// IRCopyAdoption is what one page of the adoption found: the IR copies it
// saw in the IR key space, how many of them the ledger did not hold yet, and
// the key to resume after ("" once the key space is exhausted).
type IRCopyAdoption struct {
	Seen    int    `json:"seen"`
	Adopted int    `json:"adopted"`
	Next    string `json:"next"`
}

// IRCopyAdopter is the capability that records, once, the IR copies written
// before the ledger existed (ADR-186), a page at a time: the objects listed
// after the key after, at most limit of them. Idempotent: a copy already
// recorded is left as it is.
type IRCopyAdopter interface {
	AdoptIRCopies(ctx context.Context, after string, limit int) (IRCopyAdoption, error)
}

// AsIRCopyAdopter returns s as IRCopyAdopter, or nil.
func AsIRCopyAdopter(s RunStore) IRCopyAdopter {
	return capability[IRCopyAdopter](s)
}

// AsIRCopyLedger returns s as IRCopyLedger when the store records IR
// copies, or nil.
func AsIRCopyLedger(s RunStore) IRCopyLedger {
	return capability[IRCopyLedger](s)
}

// AsIRCopyObjects returns s as IRCopyObjects when the store can delete an
// IR copy's object, or nil.
func AsIRCopyObjects(s RunStore) IRCopyObjects {
	return capability[IRCopyObjects](s)
}

// irContentID matches a whole IR content id: the run id, the IR family
// infix, the SHA-256 and the nonce.
var irContentID = regexp.MustCompile(`^(.+)` + regexp.QuoteMeta(IRBlobFamilyInfix) + `ir-[0-9a-f]{64}-[0-9a-f]{32}$`)

// IRContentRunID returns the run id of a content id built by
// IRContentLogicalID, and false for any other id: a frozen program, a
// bundle snapshot, a run id.
func IRContentRunID(id string) (string, bool) {
	m := irContentID.FindStringSubmatch(id)
	if m == nil {
		return "", false
	}
	return m[1], true
}

// IRCopyIDOfKey returns the content id an IR storage key names, and false
// for a key that names no IR copy (a legacy ir/<run_id>.json, a bundle
// snapshot, a frozen program).
func IRCopyIDOfKey(storageKey string) (string, bool) {
	i := strings.LastIndex(storageKey, "ir/")
	if i < 0 || !strings.HasSuffix(storageKey, ".json") {
		return "", false
	}
	id := strings.TrimSuffix(storageKey[i+len("ir/"):], ".json")
	if _, ok := IRContentRunID(id); !ok {
		return "", false
	}
	return id, true
}

// CheckIRCopyKey refuses a record whose storage key does not name its own
// content id's object, "ir/<id>.json". The reaper checks it before deleting anything, so a record that
// names another object can never make it delete one.
func CheckIRCopyKey(c IRCopy) error {
	runID, ok := IRContentRunID(c.ID)
	if !ok {
		return fmt.Errorf("store: IR copy %q is not an IR content id", c.ID)
	}
	if runID != c.RunID {
		return fmt.Errorf("store: IR copy %q belongs to run %q, not %q", c.ID, runID, c.RunID)
	}
	// The canonical ir/<id>.json alone: the only layout written, and the
	// only one the blob delete accepts. A scoped layout joins both together.
	if c.StorageKey != "ir/"+c.ID+".json" {
		return fmt.Errorf("store: IR copy %q names the key %q, not its own object", c.ID, c.StorageKey)
	}
	return nil
}

// MemIRCopyLedger is the in-memory twin of the IR copy ledger, for tests and
// for a store that hosts IR blobs without a database.
type MemIRCopyLedger struct {
	mu     sync.Mutex
	copies map[string]IRCopy
}

// NewMemIRCopyLedger returns an empty in-memory ledger.
func NewMemIRCopyLedger() *MemIRCopyLedger {
	return &MemIRCopyLedger{copies: map[string]IRCopy{}}
}

var _ IRCopyLedger = (*MemIRCopyLedger)(nil)

// RecordIRCopy implements IRCopyLedger.
func (m *MemIRCopyLedger) RecordIRCopy(_ context.Context, c IRCopy) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.copies[c.ID]; ok {
		return fmt.Errorf("%w: %s", ErrIRCopyExists, c.ID)
	}
	c.ReapingAt = time.Time{}
	m.copies[c.ID] = c
	return nil
}

// AdoptIRCopy implements IRCopyLedger.
func (m *MemIRCopyLedger) AdoptIRCopy(_ context.Context, c IRCopy) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.copies[c.ID]; ok {
		return false, nil
	}
	c.ReapingAt = time.Time{}
	m.copies[c.ID] = c
	return true, nil
}

// ReferenceIRCopy implements IRCopyLedger.
func (m *MemIRCopyLedger) ReferenceIRCopy(_ context.Context, id string, at time.Time) (IRCopyReference, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.copies[id]
	switch {
	case !ok:
		return IRCopyUnknown, nil
	case !c.ReapingAt.IsZero():
		return IRCopyClaimed, nil
	}
	if at.After(c.ReferencedAt) {
		c.ReferencedAt = at
		m.copies[id] = c
	}
	return IRCopyReferenced, nil
}

// ClaimDueIRCopies implements IRCopyLedger.
func (m *MemIRCopyLedger) ClaimDueIRCopies(_ context.Context, dueBefore, staleClaimBefore, now time.Time, limit int) ([]IRCopy, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var due []IRCopy
	for _, c := range m.copies {
		if c.ReferencedAt.Before(dueBefore) && (c.ReapingAt.IsZero() || c.ReapingAt.Before(staleClaimBefore)) {
			due = append(due, c)
		}
	}
	sort.Slice(due, func(i, j int) bool {
		if ui, uj := due[i].ReapingAt.IsZero(), due[j].ReapingAt.IsZero(); ui != uj {
			return ui
		}
		if !due[i].ReferencedAt.Equal(due[j].ReferencedAt) {
			return due[i].ReferencedAt.Before(due[j].ReferencedAt)
		}
		return due[i].ID < due[j].ID
	})
	if limit > 0 && len(due) > limit {
		due = due[:limit]
	}
	for i := range due {
		due[i].ReapingAt = now
		m.copies[due[i].ID] = due[i]
	}
	return due, nil
}

// ForgetIRCopy implements IRCopyLedger.
func (m *MemIRCopyLedger) ForgetIRCopy(_ context.Context, id string, claimedAt time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if c, ok := m.copies[id]; ok && !c.ReapingAt.IsZero() && c.ReapingAt.Equal(claimedAt) {
		delete(m.copies, id)
	}
	return nil
}

// Copy returns the record of id, for tests.
func (m *MemIRCopyLedger) Copy(id string) (IRCopy, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.copies[id]
	return c, ok
}
