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
	consumeFlow(context.Context, flow, time.Time) error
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
}

func (f flow) clone() flow {
	f.Binding = f.Binding.clone()
	f.Factors = slices.Clone(f.Factors)
	if f.Pending != nil {
		pending := f.Pending.clone()
		f.Pending = &pending
	}
	return f
}
