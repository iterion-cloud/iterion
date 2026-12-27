// Package devicetoken holds the devices that reach the Agora relay, their
// `iag_` tokens, and the one-time codes a person's approval gives.
//
// A device is one row: its identifier is drawn by the server and stays the
// same for its whole life, because the relay's logs cite it. A renewal
// replaces the token's hash on that row. A revoked device is never renewed:
// it comes back as another one.
//
// A token is bound to one account and one organisation. It opens Agora's
// routes and nothing else, and mints nothing. What the row cannot say —
// whether the account is active, is still a member, has signed out everywhere
// since — is asked at each use (auth.Service.DeviceStanding).
//
// A code is the only thing the browser ever carries. It is stored by its
// hash, serves once, and is worth nothing without the PKCE verifier (RFC
// 7636, S256) its client kept.
package devicetoken

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/pat"
)

const (
	// TokenPrefix marks a device token. requireAuth refuses it by name, and
	// Agora's routes accept nothing else.
	TokenPrefix = "iag_"
	// CodePrefix marks a one-time approval code.
	CodePrefix = "iagc_"
	// ProofKind binds a row's proof stamp to a device token.
	ProofKind = "agora_device"
	// GrantTTL is how long an approval code waits for its exchange.
	GrantTTL = 5 * time.Minute
	// MaxTTLEnv names the setting of a token's lifetime.
	MaxTTLEnv = "ITERION_AGORA_TOKEN_MAX_TTL"
)

var (
	ErrNotFound = errors.New("agora device: not found")
	// ErrRevoked refuses the renewal of a revoked device.
	ErrRevoked = errors.New("agora device: the device is revoked")
	// ErrDuplicate refuses a row whose identifier or hash is already taken.
	ErrDuplicate = errors.New("agora device: already exists")
)

// Proof is what a token keeps of the approval it was given by: the proofs of
// identity presented, the organisation membership it was given under
// (identity.OrgMembership.ID), and the account's two token floors. A floor
// raised since — "sign out everywhere", a disabled account, a second factor
// enrolled — ends the token whatever its row says, and so does the end of
// that membership, even if the account comes back.
type Proof struct {
	Assurance            *mfa.Assurance            `bson:"assurance,omitempty" json:"-"`
	ProofStamp           *identity.ProvenanceStamp `bson:"proof_stamp,omitempty" json:"-"`
	Membership           string                    `bson:"membership,omitempty" json:"-"`
	TokenFloor           int64                     `bson:"token_floor,omitempty" json:"-"`
	TokenRevocationFloor int64                     `bson:"token_revocation_floor,omitempty" json:"-"`
}

func (p Proof) snapshot() Proof {
	if p.Assurance != nil {
		a := p.Assurance.Clone()
		p.Assurance = &a
	}
	p.ProofStamp = p.ProofStamp.Clone()
	return p
}

// Device is one device at rest. The token's plaintext is never stored.
type Device struct {
	Proof `bson:",inline"`

	ID        string `bson:"_id" json:"id"`
	UserID    string `bson:"user_id" json:"user_id"`
	OrgID     string `bson:"org_id" json:"org_id"`
	Label     string `bson:"label" json:"label"`
	TokenHash string `bson:"token_hash" json:"-"`
	// CreatedAt dates the device, IssuedAt its current token.
	CreatedAt  time.Time  `bson:"created_at" json:"created_at"`
	IssuedAt   time.Time  `bson:"issued_at" json:"issued_at"`
	LastUsedAt *time.Time `bson:"last_used_at,omitempty" json:"last_used_at,omitempty"`
	RevokedAt  *time.Time `bson:"revoked_at,omitempty" json:"revoked_at,omitempty"`
}

func (d Device) snapshot() Device {
	d.Proof = d.Proof.snapshot()
	return d
}

// token is the device's current token as pkg/pat judges a lifetime: one
// predicate reads both kinds.
func (d Device) token() pat.Token {
	return pat.Token{CreatedAt: d.IssuedAt, RevokedAt: d.RevokedAt}
}

// Usable reports whether the token authenticates at now: neither revoked nor
// past maxTTL since it was issued. maxTTL reads as pat.Ceiling does: zero is
// the 90-day default, pat.NoMaxTTL is none.
func (d Device) Usable(now time.Time, maxTTL time.Duration) bool {
	return d.token().Usable(now, maxTTL)
}

// ExpiresAt is the instant the token stops authenticating, nil for never.
func (d Device) ExpiresAt(maxTTL time.Duration) *time.Time {
	return d.token().EffectiveExpiry(maxTTL)
}

// Grant is one approval waiting for its exchange.
type Grant struct {
	Proof `bson:",inline"`

	CodeHash string `bson:"_id"`
	// DeviceID is the device the exchange creates or, with Replaces, the one
	// it renews. Replaces is the hash of the token that device had when the
	// renewal was approved: once another exchange has replaced it, this
	// approval gives nothing.
	DeviceID string `bson:"device_id"`
	Replaces string `bson:"replaces,omitempty"`
	UserID   string `bson:"user_id"`
	OrgID    string `bson:"org_id"`
	Label    string `bson:"label"`
	// Challenge is the client's PKCE S256 challenge.
	Challenge string `bson:"challenge"`
	// SessionLineage and SessionGeneration name the session that approved.
	SessionLineage    string    `bson:"session_lineage,omitempty"`
	SessionGeneration int64     `bson:"session_generation,omitempty"`
	CreatedAt         time.Time `bson:"created_at"`
	ExpiresAt         time.Time `bson:"expires_at"`
}

// Renews tells a renewal from the approval of a new device.
func (g Grant) Renews() bool { return g.Replaces != "" }

func (g Grant) snapshot() Grant {
	g.Proof = g.Proof.snapshot()
	return g
}

// Store persists devices and pending approvals. MongoStore (production) and
// MemoryStore (tests, local) keep the same semantics.
type Store interface {
	auth.DeviceRevoker

	PutGrant(ctx context.Context, g Grant) error
	// TakeGrant removes the approval and answers it, in one atomic step: of
	// two exchanges of one code, one gets it. ErrNotFound for a code that is
	// unknown, already taken or expired at now.
	TakeGrant(ctx context.Context, codeHash string, now time.Time) (Grant, error)

	Create(ctx context.Context, d Device) error
	// Renew replaces the token r.Replaces on a live row of the same account
	// and organisation. ErrNotFound when no such row holds that token: the
	// device is revoked, or was renewed since. ErrDuplicate for a hash another
	// device holds.
	Renew(ctx context.Context, r Renewal) error
	Get(ctx context.Context, id string) (Device, error)
	GetByTokenHash(ctx context.Context, hash string) (Device, error)
	ListByUser(ctx context.Context, userID string) ([]Device, error)
	// Revoke ends the account's device id and reports whether this call did:
	// a device already revoked keeps its first instant. ErrNotFound for a
	// device that is not the account's.
	Revoke(ctx context.Context, id, userID string, at time.Time) (bool, error)
	// Discard removes the row that holds a token nobody received. Removing
	// nothing is not an error.
	Discard(ctx context.Context, tokenHash string) error
	// DeleteByUser removes every row of an erased account, revoked devices
	// and pending approvals included, and answers how many devices went.
	DeleteByUser(ctx context.Context, userID string) (int64, error)
	// MarkUsed dates the last use. A device that is gone has none to date,
	// which is not an error.
	MarkUsed(ctx context.Context, id string, at time.Time) error
}

// Renewal is what a renewal writes on the device's row.
type Renewal struct {
	Proof
	ID, UserID, OrgID string
	// Replaces is the hash of the token this one takes the place of.
	Replaces, TokenHash string
	IssuedAt            time.Time
}

// NewID draws a device identifier: 16 random bytes in 32 lower-case
// hexadecimal digits, the form the relay's contract gives.
func NewID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("agora device: draw an identifier: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// MintToken draws a device token and answers it with its storage hash.
func MintToken() (plaintext, hash string, err error) { return mint(TokenPrefix) }

// MintCode draws an approval code and answers it with its storage hash.
func MintCode() (plaintext, hash string, err error) { return mint(CodePrefix) }

func mint(prefix string) (plaintext, hash string, err error) {
	raw, _, err := auth.GenerateRandomToken(32)
	if err != nil {
		return "", "", err
	}
	plaintext = prefix + raw
	return plaintext, Hash(plaintext), nil
}

// Hash maps a presented token or code to its storage hash (ADR-156).
func Hash(presented string) string { return auth.HashRefreshToken(presented) }

// VerifyToken compares a presented token with a stored hash in constant time.
func VerifyToken(presented, storedHash string) bool {
	return presented != "" && storedHash != "" &&
		subtle.ConstantTimeCompare([]byte(Hash(presented)), []byte(storedHash)) == 1
}

// ValidChallenge reports whether c is an S256 challenge: the unpadded
// base64url of 32 bytes, in its one spelling.
func ValidChallenge(c string) bool {
	b, err := base64.RawURLEncoding.Strict().DecodeString(c)
	return err == nil && len(b) == sha256.Size
}

// VerifyChallenge reports whether verifier is what challenge was computed
// from. A verifier outside RFC 7636's form (43 to 128 unreserved characters)
// proves nothing.
func VerifyChallenge(verifier, challenge string) bool {
	if len(verifier) < 43 || len(verifier) > 128 || !ValidChallenge(challenge) {
		return false
	}
	for _, c := range []byte(verifier) {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '.', c == '_', c == '~':
		default:
			return false
		}
	}
	sum := sha256.Sum256([]byte(verifier))
	return subtle.ConstantTimeCompare([]byte(base64.RawURLEncoding.EncodeToString(sum[:])), []byte(challenge)) == 1
}

// MaxTTLFromEnv reads MaxTTLEnv in the manner of pat.MaxTTLFromEnv: 90 days
// unless set, "none" to lift it, an error for a value that is no duration.
func MaxTTLFromEnv(getenv func(string) string) (time.Duration, error) {
	return pat.ParseMaxTTL(MaxTTLEnv, getenv(MaxTTLEnv))
}
