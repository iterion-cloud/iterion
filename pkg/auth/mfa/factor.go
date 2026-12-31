package mfa

import (
	"context"
	"errors"
	"slices"
	"time"
)

// KeyRing is shared with the password sealer. A recovery pepper has its own
// derivation domain, independent of both JWT signing and credential-act IDs.
type KeyRing interface {
	CurrentKeyID() string
	SealWith(kid string, data, aad []byte) ([]byte, error)
	OpenWith(kid string, data, aad []byte) ([]byte, error)
	DeriveKey(kid, label string) ([]byte, error)
}

var (
	ErrKeyUnavailable      = errors.New("mfa: key unavailable or sealed value invalid")
	ErrBadCode             = errors.New("mfa: invalid or already used code")
	ErrAmbiguousCode       = errors.New("mfa: confirmation ambiguous, enter a code from a new time step")
	ErrExpiredChallenge    = errors.New("mfa: invalid, spent or expired challenge")
	ErrFactorChanged       = errors.New("mfa: credential changed")
	ErrTransactionRequired = errors.New("mfa: credential transaction required")
	ErrRecordsDormant      = errors.New("mfa: enrolment not armed")
	// ErrLastCodeLeavesChallenge refuses, unspent, a batch's last recovery
	// code whose sign-in the gate still asks more of: spending it removes
	// the credential the continuation would carry.
	ErrLastCodeLeavesChallenge = errors.New("mfa: the last recovery code cannot continue a sign-in that asks for more")
)

// Factor stores no display material. Version identifies the credential,
// LastStep prevents replay and changes independently of its provenance.
type Factor struct {
	ID        string      `bson:"_id"`
	UserID    string      `bson:"user_id"`
	Version   int64       `bson:"version"`
	Method    Kind        `bson:"method"`
	Algorithm string      `bson:"algorithm"`
	Class     Class       `bson:"class"`
	Transport Transport   `bson:"transport"`
	Anchors   Anchors     `bson:"anchors"`
	CreatedAt time.Time   `bson:"created_at"`
	KeyID     string      `bson:"key_id" json:"-"`
	Sealed    []byte      `bson:"sealed" json:"-"`
	Stamp     FactorStamp `bson:"stamp" json:"-"`
	LastStep  int64       `bson:"last_step" json:"-"`
}

func (f Factor) clone() Factor {
	f.Stamp.Steps = slices.Clone(f.Stamp.Steps)
	f.Sealed = slices.Clone(f.Sealed)
	f.Anchors = slices.Clone(f.Anchors)
	return f
}

func (f Factor) credential() Credential {
	return Credential{ID: f.ID, Version: f.Version, Method: f.Method, Algorithm: f.Algorithm, Class: f.Class, Transport: f.Transport, Anchors: slices.Clone(f.Anchors), Level: AAL2}
}

// HeldCredentials is the account's second factors as a store without a key
// ring reads them: held, and unusable, for nothing there proves a secret
// readable.
func HeldCredentials(ctx context.Context, store Store, userID string) ([]Credential, error) {
	factors, err := store.Factors(ctx, userID)
	if err != nil {
		return nil, err
	}
	out := make([]Credential, 0, len(factors)+1)
	for _, f := range factors {
		c := f.credential()
		c.Unusable = true
		out = append(out, c)
	}
	b, err := store.Recovery(ctx, userID)
	if err != nil {
		return nil, err
	}
	if len(b.Digests) > 0 {
		c := b.credential()
		c.Unusable = true
		out = append(out, c)
	}
	return out, nil
}

// Credentials includes unreadable factors, so a missing key can restrict
// an enrolled account but can never turn it into an unenrolled account.
func (s *Service) Credentials(ctx context.Context, userID string) ([]Credential, error) {
	held, _, err := s.FactorDisplay(ctx, userID)
	return held, err
}

// FactorDisplay returns the same credential snapshot and the ID of the
// readable recovery batch that still needs its previous ring key. Keep
// this display hint out of the assurance model and credential bindings.
func (s *Service) FactorDisplay(ctx context.Context, userID string) ([]Credential, string, error) {
	var renew string
	factors, err := s.store.Factors(ctx, userID)
	if err != nil {
		return nil, "", err
	}
	out := make([]Credential, 0, len(factors)+1)
	for _, f := range factors {
		c := f.credential()
		c.Unusable = !s.SeedReadable(f)
		out = append(out, c)
	}
	b, err := s.store.Recovery(ctx, userID)
	if err != nil {
		return nil, "", err
	}
	if len(b.Digests) > 0 {
		c := b.credential()
		c.Unusable = !s.RecoveryReadable(b)
		if !c.Unusable && b.KeyID != s.ring.CurrentKeyID() {
			renew = b.ID
		}
		out = append(out, c)
	}
	return out, renew, nil
}

// WithWriterCheck returns a request-local view of a single claim snapshot.
func (s Service) WithWriterCheck(known func(time.Time, []string) bool) *Service {
	s.writer = known
	return &s
}
func (s *Service) recognizes(stamp FactorStamp) bool {
	return s.writer == nil || s.writer(stamp.WrittenAt, stamp.Steps)
}

// SeedReadable and RecoveryReadable perform the same checks for the key
// retirement report as for the account read model. No raw material leaves.
func (s *Service) SeedReadable(f Factor) bool {
	return s.recognizes(f.Stamp) && f.valid() && s.usable(f)
}
func (s *Service) RecoveryReadable(b RecoveryBatch) bool {
	pepper, err := recoveryPepper(s.ring, b.KeyID)
	clear(pepper)
	return len(b.Digests) > 0 && s.recognizes(b.Stamp) && b.valid() && err == nil && b.Algorithm == HMACSHA384 && b.Class == Symmetric
}

// EnrollRequest carries only server-derived values. The user proves possession
// on confirmation, separately from the account proof authorizing the write.
type EnrollRequest struct {
	UserID    string
	At        time.Time
	Transport Transport
	Anchors   Anchors
}

// Enrollment is a one-time display. The store accepts neither this object nor
// the request which contained the confirmation code.
type Enrollment struct {
	ID        string    `json:"id,omitempty"`
	Ticket    string    `json:"ticket,omitempty" bson:"-"`
	URI       string    `json:"uri,omitempty" bson:"-"`
	ExpiresAt time.Time `json:"expires_at"`
	Codes     []string  `json:"codes,omitempty" bson:"-"`
	factor    Factor
	batch     RecoveryBatch
}

type VerifyRequest struct {
	At      time.Time
	Code    string `json:"-" bson:"-"`
	Confirm bool
	Factor  Factor
	Batch   RecoveryBatch
	mailed  *mailedAnswer
}

// Verification is a candidate. Only a successful transaction applying its
// compare-and-set makes it a proof the caller can use.
type Verification struct {
	Proof     Proof
	confirmed Factor
	step      int64
	digest    []byte
}
