package mfa

import (
	"context"
	"slices"
	"time"

	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
)

// Store is shared by sign-in, credential acts and erasure. Only the service
// can publish prepared credentials. The caller supplies the same transaction
// used for the owner's standing, account version and session effects.
type Store interface {
	PolicyStore
	Factors(context.Context, string) ([]Factor, error)
	Recovery(context.Context, string) (RecoveryBatch, error) // zero value means absent
	RemoveFactor(ctx context.Context, userID, id string, version int64) error
	RemoveRecovery(ctx context.Context, userID, batchID string) error
	Invalidate(ctx context.Context, userID string, belowGeneration int64) error
	DeleteByUser(ctx context.Context, userID string) error
	Visit(context.Context, func(Factor) error, func(RecoveryBatch) error) error

	putFactor(context.Context, *Factor, Factor) error
	putRecovery(context.Context, string, RecoveryBatch) error
	putFlow(context.Context, flow, time.Time) error
	getFlow(ctx context.Context, id string, enrollment, attempt bool, now time.Time) (flow, error)
	// consumeFlow deletes the flow under its binding and expiry; mailed
	// also requires the mailed code's revision the caller read.
	consumeFlow(ctx context.Context, f flow, now time.Time, mailed bool) error
	// verifyFlow stores the receipt of a link proof in f, once, and sets
	// its expiry. It reads and writes no attempt: a reservation made since f
	// was read stays counted.
	verifyFlow(ctx context.Context, f flow, receipt Proof, expires, now time.Time) error
	// listReceipts lists the live flows of one session root that hold a
	// receipt, by ID, whatever their attempts.
	listReceipts(ctx context.Context, userID, root string, generation int64, now time.Time) ([]flow, error)
	// moveReceipts gives a root's receipts to the root that replaces it at
	// the same generation. A ceremony still open stays behind.
	moveReceipts(ctx context.Context, userID, from, to string, generation int64) error
	// putMailed replaces the flow's mailed code under the revision the
	// caller read and sets its expiry; a superseded read is a conflict.
	putMailed(ctx context.Context, f flow, next mailedCode, expires, now time.Time) error
	// endMailed clears every mailed code of the account's live flows.
	endMailed(ctx context.Context, userID string) error
	// claimMailedCode counts a send against the account's rolling window.
	// A positive wait refuses it and claims nothing.
	claimMailedCode(ctx context.Context, userID string, now time.Time) (time.Duration, error)
}

func inAct(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !credentialtx.InTransaction(ctx) {
		return ErrTransactionRequired
	}
	return nil
}

// Reanchor applies the gate's Rule 5 decision under the original version and
// anchor set. The caller audits a successful change after commit.
func (s *Service) Reanchor(ctx context.Context, userID string, was Credential, next Anchors) error {
	if err := inAct(ctx); err != nil {
		return err
	}
	if !next.SubsetOf(was.Anchors) || was.Anchors.Equal(next) {
		return ErrFactorChanged
	}
	if was.Method == KindRecovery {
		b, err := s.store.Recovery(ctx, userID)
		if err != nil {
			return err
		}
		if b.ID != was.ID || b.Version != was.Version || !b.Anchors.Equal(was.Anchors) || len(b.Digests) == 0 || !b.valid() {
			return ErrFactorChanged
		}
		b.Anchors = Union(next)
		b.stamp(s.now())
		return s.store.putRecovery(ctx, b.ID, b)
	}
	f, err := s.factor(ctx, userID, was.ID)
	if err != nil {
		return err
	}
	if f.Version != was.Version || f.Method != was.Method || !f.Anchors.Equal(was.Anchors) || !f.valid() {
		return ErrFactorChanged
	}
	changed := f.clone()
	changed.Anchors = Union(next)
	changed.stamp(s.now())
	return s.store.putFactor(ctx, &f, changed)
}

func (s *Service) factor(ctx context.Context, userID, id string) (Factor, error) {
	factors, err := s.store.Factors(ctx, userID)
	if err != nil {
		return Factor{}, err
	}
	for _, f := range factors {
		if f.ID == id && f.UserID == userID {
			return f, nil
		}
	}
	return Factor{}, ErrFactorChanged
}

// Reseal moves exactly the seed observed by the re-seal pass. A concurrent
// removal, use, replacement or provenance change wins over that pass.
func (s *Service) Reseal(ctx context.Context, f Factor) error {
	if !f.valid() {
		return ErrFactorChanged
	}
	seed, err := openSeed(s.ring, f, false)
	if err != nil {
		return err
	}
	defer clear(seed)
	if f.KeyID == s.ring.CurrentKeyID() {
		return nil
	}
	changed := f.clone()
	if err := sealSeed(s.ring, &changed, seed, false); err != nil {
		return err
	}
	changed.rebind()
	return s.store.putFactor(ctx, &f, changed)
}

// Inventory counts only active records. Pending enrolments and challenges
// are transient. An exhausted batch releases its pepper key.
type InventoryItem struct {
	Method    Kind   `json:"method"`
	Algorithm string `json:"algorithm"`
	Class     Class  `json:"class"`
}

func (s *Service) Inventory(ctx context.Context) (map[InventoryItem]int64, error) {
	counts := make(map[InventoryItem]int64)
	err := s.store.Visit(ctx, func(f Factor) error {
		counts[InventoryItem{f.Method, f.Algorithm, f.Class}]++
		return nil
	}, func(b RecoveryBatch) error {
		if len(b.Digests) > 0 {
			counts[InventoryItem{KindRecovery, b.Algorithm, b.Class}]++
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return counts, nil
}

// A flow has a random ticket as its sole lookup capability. Only its digest
// crosses the storage boundary. The primary proof and destination come from
// the gate, never from the HTTP form answering a challenge.
type flow struct {
	ID          string    `bson:"_id"`
	Binding     Binding   `bson:"binding"`
	Attempts    int       `bson:"attempts"`
	MaxAttempts int       `bson:"max_attempts"`
	ExpiresAt   time.Time `bson:"expires_at"`
	Factors     []Choice  `bson:"factors,omitempty"`
	Pending     *Factor   `bson:"pending,omitempty"`
	// Mailed is the email OTP the flow last mailed (absent before any send).
	Mailed *mailedCode `bson:"mailed,omitempty"`
	// Receipt is the verified proof of a ProveLink flow (absent before).
	Receipt *Proof `bson:"receipt,omitempty"`
}

func (f flow) clone() flow {
	f.Binding = f.Binding.clone()
	f.Factors = slices.Clone(f.Factors)
	if f.Pending != nil {
		pending := f.Pending.clone()
		f.Pending = &pending
	}
	if f.Mailed != nil {
		mailed := f.Mailed.clone()
		f.Mailed = &mailed
	}
	if f.Receipt != nil {
		receipt := storedProof(*f.Receipt)
		f.Receipt = &receipt
	}
	return f
}

// mailedWindow keeps the sends of the rolling window ending at now, oldest
// first, and the wait before another send fits under the cap.
func mailedWindow(sent []time.Time, now time.Time) ([]time.Time, time.Duration) {
	since := now.Add(-EmailOTPWindow)
	kept := make([]time.Time, 0, len(sent)+1)
	for _, at := range sent {
		if at.After(since) {
			kept = append(kept, at)
		}
	}
	slices.SortFunc(kept, func(a, b time.Time) int { return a.Compare(b) })
	if len(kept) < EmailOTPSendsPerWindow {
		return kept, 0
	}
	return kept, max(kept[len(kept)-EmailOTPSendsPerWindow].Add(EmailOTPWindow).Sub(now), time.Millisecond)
}
