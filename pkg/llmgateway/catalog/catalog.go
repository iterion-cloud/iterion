package catalog

import (
	"crypto/rand"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/iterion-cloud/iterion/pkg/llmgateway/ledger"
	"github.com/iterion-cloud/iterion/pkg/secure/seal"
)

// Rates returns the prices, and false when one is unknown.
func (p Prices) Rates() (Rates, bool) {
	if p.Input == nil || p.Cached == nil || p.Output == nil {
		return Rates{}, false
	}
	return Rates{Input: *p.Input, Cached: *p.Cached, Output: *p.Output}, true
}

// Valid reports whether a call can have used u.
func (u Usage) Valid() bool {
	return 0 <= u.Cached && u.Cached <= u.Input && u.Input <= MaxCount && 0 <= u.Output && u.Output <= MaxCount
}

// Cost is what u costs, rounded up to the next micro-euro. For a Valid u and
// prices a Put accepted, it is at most ledger.MaxHeld.
func (r Rates) Cost(u Usage) ledger.Micros {
	const million = 1_000_000
	n := ledger.Micros(u.Input-u.Cached)*r.Input + ledger.Micros(u.Cached)*r.Cached + ledger.Micros(u.Output)*r.Output
	return (n + million - 1) / million
}

// Digest identifies what a certification depends on: where the target is and
// how its calls are bounded, its prices aside. It is "" for what is not a base
// URL.
func (t Target) Digest(baseURL string) string {
	at := endpoint(baseURL)
	if at == "" {
		return ""
	}
	// %q delimits each text, so no two targets write the same line.
	return digest(fmt.Sprintf("iterion/llm-gateway/target/v1 %q %q %d %d %q %q %d %d %q",
		at, t.Upstream, t.Window, t.MaxOutput, t.Output, t.Images, t.Allowance.Base, t.Allowance.PerItem, t.Efforts))
}

// Serves reports whether calls may go to t at baseURL: every price is known,
// and the certification ran on this very target.
func (t Target) Serves(baseURL string) bool {
	_, priced := t.Prices.Rates()
	return priced && t.Certified != "" && t.Certified == t.Digest(baseURL)
}

func digest(s string) string {
	sum := sha512.Sum384([]byte(s))
	return hex.EncodeToString(sum[:])
}

// Why a key is refused.
const (
	KeyDisabled      = "disabled"
	KeyExpired       = "expired"
	KeySecretExpired = "secret_expired"
)

// Refuses says why the secret with this digest does not open a call at now, or
// "". A secret k does not have, or no longer has, is an expired one.
func (k Key) Refuses(sum string, now time.Time) string {
	over := func(end time.Time) bool { return !end.IsZero() && !now.Before(end) }
	switch {
	case k.Disabled != nil || k.Revoked != nil:
		return KeyDisabled
	case over(k.Expires):
		return KeyExpired
	case !slices.ContainsFunc(k.Digests, func(d Digest) bool { return d.Sum == sum && !over(d.Until) }):
		return KeySecretExpired
	}
	return ""
}

// Holders are the budgets a call with k counts against.
func (k Key) Holders() []ledger.HolderID {
	h := []ledger.HolderID{ledger.Global, ledger.Org(k.Org), ledger.Team(k.Team)}
	if k.Member != "" {
		h = append(h, ledger.Member(k.Team, k.Member))
	}
	return append(h, ledger.Key(k.ID))
}

const (
	secretPrefix = "itgw_"
	secretBytes  = 32
)

// NewSecret draws the secret of a gateway key: 256 random bits.
func NewSecret() string {
	var b [secretBytes]byte
	_, _ = rand.Read(b[:]) // never fails: the process ends instead
	return secretPrefix + base64.RawURLEncoding.EncodeToString(b[:])
}

// SecretDigest is what the catalog knows a secret by. Without a salt, one read
// finds the key; 256 random bits need none. It is false for what NewSecret
// cannot have drawn, which needs no read.
func SecretDigest(secret string) (sum string, ok bool) {
	body, ok := strings.CutPrefix(secret, secretPrefix)
	if !ok || len(body) != base64.RawURLEncoding.EncodedLen(secretBytes) {
		return "", false
	}
	// The decoder skips line breaks, so the length is checked on both sides.
	if b, err := base64.RawURLEncoding.Strict().DecodeString(body); err != nil || len(b) != secretBytes {
		return "", false
	}
	return digest(secret), true
}

// sealedFor binds the sealed key to the provider and to its address: moved to
// another record, or its record to another address, it does not open.
func (p Provider) sealedFor() ([]byte, error) {
	if err := checkShape("provider id", p.ID, idShape); err != nil {
		return nil, err
	}
	if _, err := parseBase(p.BaseURL); err != nil {
		return nil, err
	}
	return fmt.Appendf(nil, "llm_gateway_provider:%s:%s", p.ID, p.Endpoint()), nil
}

// Seal keeps the provider's key, for the ID and the BaseURL p has now.
func (p *Provider) Seal(s seal.Sealer, key string) error {
	if s == nil {
		return seal.ErrNilSealer
	}
	if key == "" || strings.ContainsFunc(key, func(r rune) bool { return r <= ' ' || r > '~' }) {
		return errors.New("catalog: provider key: empty, or not printable ASCII without spaces")
	}
	bound, err := p.sealedFor()
	if err != nil {
		return err
	}
	sealed, err := s.Seal([]byte(key), bound)
	if err != nil {
		return fmt.Errorf("catalog: seal the key of provider %s: %w", p.ID, err)
	}
	p.Sealed, p.Last4 = sealed, seal.Last4(key)
	return nil
}

// Open returns the provider's key.
func (p Provider) Open(s seal.Sealer) (string, error) {
	if s == nil {
		return "", seal.ErrNilSealer
	}
	bound, err := p.sealedFor()
	if err != nil {
		return "", err
	}
	key, err := s.Open(p.Sealed, bound)
	if err != nil {
		return "", fmt.Errorf("catalog: open the key of provider %s: %w", p.ID, err)
	}
	return string(key), nil
}

// has reports whether o selects k.
func (o Owner) has(k Key) bool {
	is := func(want, have string) bool { return want == "" || want == have }
	return is(o.Org, k.Org) && is(o.Team, k.Team) && is(o.Member, k.Member) && is(o.Bot, k.Bot)
}
