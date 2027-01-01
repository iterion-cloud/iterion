// Package pat implements personal access tokens — long-lived bearer
// credentials for programmatic API access (CI jobs, SDKs, curl)
// where the 15-minute JWT + refresh-cookie dance is impractical.
//
// Security model (v1): a PAT authenticates AS its owning user — it
// inherits the user's role (including super-admin) within the
// resolved team. Gateway provisioning PATs reach only the provisioning
// route for their pinned team. General mitigations
// are the optional team pin — which BOUNDS the token to one team and to
// that team's org, at every authorization gate, not just at the team it
// authenticates with — the optional expiry, the ITERION_PAT_MAX_TTL
// ceiling (90 days unless set, read at every use against created_at —
// Token.Usable), instant revocation — of one token, or of every token of
// the account by "sign out everywhere" and an admin disable — and audit rows
// on create/revoke/use. A token can also be disabled — suspended, reversibly —
// and regenerated (a new plaintext replacing a revoked one, same name, pin
// and expiry). A PAT mints no credential of its own account but a
// WebSocket ticket: it never switches team or org, never mints another PAT,
// links no SSO identity and resets no password of its own account
// (auth.Service.CheckDerivation, which also reads its row at every route it
// gates), so the pin and the expiry bound every credential it derives. A
// super-admin's token keeps the platform-admin routes, whose acts on other
// accounts — a temporary password included — outlive it.
package pat

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/secrets"
)

// TokenPrefix marks an iterion personal access token. The middleware
// branches on it to pick PAT verification over JWT parsing.
const TokenPrefix = "iap_"

// Token is one personal access token at rest. The plaintext is shown
// exactly once at mint; only the hash is persisted.
type Token struct {
	// DisabledByFloor is a read-time view of the owner's enrollment or
	// reset suspension. Enabling the token clears this condition.
	DisabledByFloor      bool                      `bson:"-" json:"disabled_by_floor,omitempty"`
	Assurance            *mfa.Assurance            `bson:"assurance,omitempty" json:"-"`
	ProofStamp           *identity.ProvenanceStamp `bson:"proof_stamp,omitempty" json:"-"`
	TokenFloor           int64                     `bson:"token_floor,omitempty" json:"-"`
	TokenRevocationFloor int64                     `bson:"token_revocation_floor,omitempty" json:"-"`
	Touch                int64                     `bson:"touch,omitempty" json:"-"`

	ID          string `bson:"_id" json:"id"`
	UserID      string `bson:"user_id" json:"user_id"`
	Name        string `bson:"name" json:"name"`
	TokenHash   string `bson:"token_hash" json:"-"`
	TokenLast4  string `bson:"token_last4" json:"token_last4"`
	Fingerprint string `bson:"fingerprint,omitempty" json:"fingerprint,omitempty"`
	// GatewayProvision binds this credential to the team provisioning route.
	GatewayProvision bool `bson:"gateway_provision,omitempty" json:"gateway_provision,omitempty"`
	// TeamID optionally pins the token to one team: requests authenticate
	// with that team active (membership re-checked at every use) AND reach
	// no other team — nor any organization but that team's. The pin is
	// carried on the identity the middleware reads (auth.Identity.TeamPin /
	// OrgPin) and every authorization gate refuses what it excludes, so a
	// leak of a pinned token stays inside its team even where its owner is
	// a member elsewhere. Empty → the user's default team and NO bound, a
	// row only a super-admin's mint produces: handleCreatePAT fills the
	// minter's active team in for everyone else, so an ordinary account's
	// token always reaches exactly one team, and a client needing several
	// mints one token per team.
	TeamID     string     `bson:"team_id,omitempty" json:"team_id,omitempty"`
	CreatedAt  time.Time  `bson:"created_at" json:"created_at"`
	ExpiresAt  *time.Time `bson:"expires_at,omitempty" json:"expires_at,omitempty"`
	LastUsedAt *time.Time `bson:"last_used_at,omitempty" json:"last_used_at,omitempty"`
	RevokedAt  *time.Time `bson:"revoked_at,omitempty" json:"revoked_at,omitempty"`
	// DisabledAt suspends the token while it is set: it authenticates
	// nothing, derives nothing, and what it minted (an emailed invitation)
	// does not stand — exactly as when revoked — until Enable clears it. A
	// revoked token is never enabled again.
	DisabledAt *time.Time `bson:"disabled_at,omitempty" json:"disabled_at,omitempty"`
}

// Usable reports whether the token can authenticate right now: not revoked,
// not disabled, not expired (Expired, which reads the platform ceiling
// maxTTL). It is the one predicate every reader of a token's standing asks —
// the bearer resolution and the chokepoint's reader (auth.PATState) alike.
func (t Token) Usable(now time.Time, maxTTL time.Duration) bool {
	if t.RevokedAt != nil || t.DisabledAt != nil {
		return false
	}
	return !t.Expired(now, maxTTL)
}

// Expired reports whether the token is past its effective expiry
// (EffectiveExpiry). Under a ceiling (Ceiling) a row whose creation instant
// cannot date it (CreationReadable) is expired too: a created_at in the
// future would push the ceiling out by as much, so the ceiling cannot be
// shown to hold.
func (t Token) Expired(now time.Time, maxTTL time.Duration) bool {
	if _, capped := Ceiling(maxTTL); capped && !t.CreationReadable(now) {
		return true
	}
	exp := t.EffectiveExpiry(maxTTL)
	return exp != nil && now.After(*exp)
}

// MaxClockSkew is how far in the future a token's created_at may lie and
// still date it: the clock drift tolerated between the replica that minted
// the row and the replica that reads it.
const MaxClockSkew = time.Minute

// CreationReadable reports whether created_at dates the token at now: set,
// and no later than now + MaxClockSkew. It is the one future check of the
// ceiling: Expired and the regenerate route's refusal both ask it.
func (t Token) CreationReadable(now time.Time) bool {
	return !t.CreatedAt.IsZero() && !t.CreatedAt.After(now.Add(MaxClockSkew))
}

// EffectiveExpiry is the instant the token stops authenticating: the earlier
// of its own expires_at and created_at + maxTTL, the platform ceiling. The
// ceiling binds every row, those minted before it was set or lowered
// included. A row with no created_at (the zero time) is dated at year 1, so
// under a ceiling its effective expiry is long past: an age that cannot be
// read is refused, never taken for a young token. maxTTL is resolved by
// Ceiling; with no ceiling (NoMaxTTL) it is the row's own expiry, nil for
// none.
func (t Token) EffectiveExpiry(maxTTL time.Duration) *time.Time {
	var out *time.Time
	if t.ExpiresAt != nil {
		e := *t.ExpiresAt
		out = &e
	}
	if ttl, capped := Ceiling(maxTTL); capped {
		ceiling := t.CreatedAt.Add(ttl)
		if out == nil || ceiling.Before(*out) {
			out = &ceiling
		}
	}
	return out
}

// MaxTTLEnv names the platform ceiling on a token's lifetime.
const MaxTTLEnv = "ITERION_PAT_MAX_TTL"

// DefaultMaxTTL is the ceiling when MaxTTLEnv is unset: 90 days.
const DefaultMaxTTL = 2160 * time.Hour

// MaxTTLNone is the MaxTTLEnv value that sets no ceiling.
const MaxTTLNone = "none"

// NoMaxTTL is the maxTTL that sets no ceiling, the value MaxTTLFromEnv answers
// for MaxTTLNone. It is distinct from zero, which is unset and reads as
// DefaultMaxTTL (Ceiling): a server built by a caller that never read
// MaxTTLEnv still runs under the default, and only an explicit choice lifts
// it.
const NoMaxTTL time.Duration = -1

// Ceiling resolves a configured maxTTL to the ceiling in force: zero (unset)
// is DefaultMaxTTL, NoMaxTTL is none (capped false), a positive value is
// itself. Any other negative value is no choice MaxTTLFromEnv makes, so it
// keeps DefaultMaxTTL rather than lift the ceiling. Every reader of the
// ceiling (Expired, EffectiveExpiry, the server's mint clamp) resolves it
// here.
func Ceiling(maxTTL time.Duration) (ttl time.Duration, capped bool) {
	switch {
	case maxTTL == NoMaxTTL:
		return 0, false
	case maxTTL > 0:
		return maxTTL, true
	}
	return DefaultMaxTTL, true
}

// MaxTTLFromEnv reads MaxTTLEnv through getenv (ParseMaxTTL).
func MaxTTLFromEnv(getenv func(string) string) (time.Duration, error) {
	return ParseMaxTTL(MaxTTLEnv, getenv(MaxTTLEnv))
}

// ParseMaxTTL reads raw, the value of the lifetime setting called name: unset
// or empty is DefaultMaxTTL, "none" is NoMaxTTL, any other value is a Go
// duration greater than zero. A value that does not parse, or is not
// positive, is an error: the operator stated a bound, and the server refuses
// to start rather than run with none.
func ParseMaxTTL(name, raw string) (time.Duration, error) {
	raw = strings.TrimSpace(raw)
	switch raw {
	case "":
		return DefaultMaxTTL, nil
	case MaxTTLNone:
		return NoMaxTTL, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("%s=%q is not a Go duration (e.g. 2160h) nor %q: %w", name, raw, MaxTTLNone, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("%s=%q must be greater than zero; set %q for no ceiling", name, raw, MaxTTLNone)
	}
	return d, nil
}

// Sentinel errors.
var (
	ErrNotFound = errors.New("pat: not found")
	// ErrRevoked refuses a change a revoked token does not take back:
	// disabling or enabling it.
	ErrRevoked = errors.New("pat: the token is revoked")
	// ErrNotRevoked refuses the purge of a token that is not revoked: a
	// live or disabled token's row is removed only once it is revoked.
	ErrNotRevoked = errors.New("pat: the token is not revoked")
)

// Store persists tokens. Implementations: MongoStore (production)
// and MemoryStore (tests/local). Keep semantics in lock-step.
type Store interface {
	auth.PATRemover
	Touch(ctx context.Context, id, userID string) error
	Create(ctx context.Context, t Token) error
	// GetByTokenHash is the auth-path lookup (no user scoping — the
	// hash IS the credential).
	GetByTokenHash(ctx context.Context, hash string) (Token, error)
	Get(ctx context.Context, id string) (Token, error)
	ListByUser(ctx context.Context, userID string) ([]Token, error)
	// Revoke marks the token unusable; rows are kept for audit. On a token
	// already revoked it changes nothing and succeeds: the first instant
	// stands. ErrNotFound for a token that does not exist.
	Revoke(ctx context.Context, id string, at time.Time) error
	// RevokeIfLive is Revoke as a compare-and-set: it reports whether THIS
	// call revoked the token — false, with no error, for a token already
	// revoked (by a concurrent call or before) — so two acts racing to retire
	// one token can tell which of them did. ErrNotFound for a token that does
	// not exist (never minted, or purged).
	RevokeIfLive(ctx context.Context, id string, at time.Time) (revoked bool, err error)
	// RevokeAllByUser revokes every token of userID not revoked yet — "sign
	// out everywhere" and an admin disable — and returns how many it
	// revoked. A token already revoked keeps its first revocation instant.
	RevokeAllByUser(ctx context.Context, userID string, at time.Time) (int64, error)
	// EraseProofs clears MFA proofs on the account's revoked rows while
	// preserving each original revocation time.
	EraseProofs(ctx context.Context, userID string) error
	// Disable suspends the token (DisabledAt). On a token already disabled
	// it changes nothing and succeeds: the first instant stands. ErrRevoked
	// for a revoked token, ErrNotFound for one that does not exist.
	Disable(ctx context.Context, id string, at time.Time) error
	// Enable clears DisabledAt. On a token not disabled it changes nothing
	// and succeeds. ErrRevoked for a revoked token, ErrNotFound for one that
	// does not exist.
	Enable(ctx context.Context, id string) error
	// EnableAtFloor keeps the proofs frozen at mint and acknowledges the
	// disable floor. It must never lift a revocation.
	EnableAtFloor(ctx context.Context, id, owner string, floor, revocation int64) error
	// Purge removes the row of a REVOKED token. ErrNotRevoked for a token
	// that is not revoked (live, disabled or expired), ErrNotFound for one
	// that does not exist.
	Purge(ctx context.Context, id string) error
	MarkUsed(ctx context.Context, id string, at time.Time) error
}

// MintToken returns a fresh PAT plaintext (shown once) plus the
// at-rest fields. Same primitives as webhook tokens.
func MintToken() (plaintext, hash, last4, fingerprint string, err error) {
	return mintToken(TokenPrefix)
}

const provisionPrefix = TokenPrefix + "gp_"
const tokenBytes = 32

// MintGatewayProvisionToken uses a distinct wire shape and storage namespace.
// A replica that knows only ordinary PATs cannot find this row on rollback.
func MintGatewayProvisionToken() (plaintext, hash, last4, fingerprint string, err error) {
	return mintToken(provisionPrefix)
}

func mintToken(prefix string) (plaintext, hash, last4, fingerprint string, err error) {
	tok, _, err := auth.GenerateRandomToken(tokenBytes)
	if err != nil {
		return "", "", "", "", err
	}
	plaintext = prefix + tok
	return plaintext, HashToken(plaintext), secrets.Last4(plaintext), secrets.FingerprintSHA256(plaintext), nil
}

// HashToken maps a presented plaintext to its storage hash.
func HashToken(presented string) string {
	hash := auth.HashRefreshToken(presented)
	if IsGatewayProvisionToken(presented) {
		return "gateway_provision:" + hash
	}
	return hash
}

// IsGatewayProvisionToken also checks length: an ordinary 32-byte random
// payload may itself start with gp_. Its unpadded base64url form is 43 bytes.
func IsGatewayProvisionToken(presented string) bool {
	return len(presented) == len(provisionPrefix)+base64.RawURLEncoding.EncodedLen(tokenBytes) && strings.HasPrefix(presented, provisionPrefix)
}

// VerifyToken constant-time compares a presented token against a
// stored hash.
func VerifyToken(presented, storedHash string) bool {
	if presented == "" || storedHash == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(HashToken(presented)), []byte(storedHash)) == 1
}

func (r Token) snapshot() Token {
	if r.Assurance != nil {
		a := r.Assurance.Clone()
		r.Assurance = &a
	}
	r.ProofStamp = r.ProofStamp.Clone()
	return r
}
