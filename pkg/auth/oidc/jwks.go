package oidc

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/iterion-cloud/iterion/pkg/auth/sigclass"
)

// jwksVerifyAlgs is the allowlist of asymmetric signing algorithms accepted for
// ID-token verification. Critically, this EXCLUDES "none" and the HMAC family:
// without an allowlist an attacker could present an HS256 token signed with the
// (public) JWKS key as the HMAC secret, or an alg=none token — the classic
// JWS algorithm-confusion attacks.
var jwksVerifyAlgs = []string{"RS256", "RS384", "RS512", "PS256", "PS384", "PS512", "ES256", "ES384", "ES512"}

// jwksTTL bounds how long a fetched key set is reused before a refresh. A kid
// miss forces an immediate refetch regardless (handles key rotation between
// refreshes), throttled by jwksMinRefetch so a bogus kid can't hammer the IdP.
const (
	jwksTTL        = time.Hour
	jwksMinRefetch = time.Minute
	jwksMaxBytes   = 512 << 10 // 512 KiB cap on a JWKS document
)

// idTokenClaims is the subset of the OIDC ID token we consume. Audience/expiry
// are validated by the jwt parser via RegisteredClaims; the rest are read after
// the signature + standard-claim checks pass.
type idTokenClaims struct {
	AuthTime json.RawMessage `json:"auth_time,omitempty"`
	// AMR and ACR are read after verification (parseAMR, parseACR): a
	// malformed value never refuses the sign-in.
	AMR           json.RawMessage `json:"amr,omitempty"`
	ACR           json.RawMessage `json:"acr,omitempty"`
	Subject       string          `json:"sub"`
	Email         string          `json:"email"`
	EmailVerified bool            `json:"email_verified"`
	Name          string          `json:"name"`
	jwt.RegisteredClaims
}

// jwkSet / jwk mirror the RFC 7517 JSON Web Key Set wire shape (only the fields
// we need to reconstruct RSA + EC public keys).
type jwkSet struct {
	Keys []jwk `json:"keys"`
}

type jwk struct {
	Kty string `json:"kty"`
	Kid string `json:"kid"`
	Crv string `json:"crv"`
	N   string `json:"n"`
	E   string `json:"e"`
	X   string `json:"x"`
	Y   string `json:"y"`
	// Use, Alg and KeyOps restrict what the key may verify (RFC 7517
	// §4.2-4.4). KeyOps is nil when the member is absent.
	Use    string   `json:"use,omitempty"`
	Alg    string   `json:"alg,omitempty"`
	KeyOps []string `json:"key_ops"`
	// Pub is an AKP (ML-DSA) public key, which this binary does not verify.
	Pub string `json:"pub,omitempty"`
}

// Refusals of a JWKS key for an ID token, each wrapped in the verification
// error a callback answers with sso_error=exchange_failed.
var (
	ErrKeyNotForSignature = errors.New("oidc/jwks: the key is not for signature verification")
	ErrUnsupportedKey     = errors.New("oidc/jwks: the key's type is not supported")
	ErrAlgMismatch        = errors.New("oidc/jwks: the token's algorithm differs from the key's declared algorithm")
	ErrKeyTypeMismatch    = errors.New("oidc/jwks: the token's algorithm does not fit the key's type, curve or size")
	ErrAmbiguousKey       = errors.New("oidc/jwks: more than one key accepts the token")
)

// errNoKeyForKID is a token naming no key of the set, after the throttled
// refetch a rotation calls for.
var errNoKeyForKID = errors.New("oidc/jwks: no key for kid")

// jwkEntry is one key of the set as fetched, unsupported ones included, so a
// refusal names what the key is. pub is nil for an unsupported key, why says
// why.
type jwkEntry struct {
	kid, kty, crv, use, alg string
	keyOps                  []string
	pub                     crypto.PublicKey
	rsaBits                 int
	why                     string
}

// refuse judges the entry for a token signed under alg, in order: a key
// not for signatures, an unsupported key, a declared algorithm that is not
// the token's, an algorithm that does not fit the key's type, curve or size
// (the signing library checks the key type only, never an EC curve).
func (e jwkEntry) refuse(alg string) error {
	switch {
	case e.use != "" && e.use != "sig":
		return fmt.Errorf("kid %q: use %q: %w", e.kid, e.use, ErrKeyNotForSignature)
	case e.keyOps != nil && !slices.Contains(e.keyOps, "verify"):
		return fmt.Errorf("kid %q: key_ops without verify: %w", e.kid, ErrKeyNotForSignature)
	case e.pub == nil:
		return fmt.Errorf("kid %q: kty %q (%s): %w", e.kid, e.kty, e.why, ErrUnsupportedKey)
	case e.alg != "" && e.alg != alg:
		return fmt.Errorf("kid %q: declared %q, token %q: %w", e.kid, e.alg, alg, ErrAlgMismatch)
	}
	if _, ok := sigclass.Classes(alg, e.crv, e.rsaBits); !ok {
		return fmt.Errorf("kid %q: %q on kty %q crv %q (%d bits): %w", e.kid, alg, e.kty, e.crv, e.rsaBits, ErrKeyTypeMismatch)
	}
	return nil
}

// VerifiedKey is what the connector knows of the key that verified an ID
// token, read from that key's entry after the signature checked.
type VerifiedKey struct {
	KeyID       string
	KeyType     string
	Curve       string
	Use         string
	DeclaredAlg string
	Alg         string
	RSABits     int
	JWKSURL     string
}

// jwksCache caches the keys for one jwks_uri with a TTL and a kid-miss
// refetch (throttled). Safe for concurrent use.
type jwksCache struct {
	url    string
	client *http.Client

	mu          sync.Mutex
	entries     []jwkEntry
	fetchedAt   time.Time
	lastRefetch time.Time
}

func newJWKSCache(url string, client *http.Client) *jwksCache {
	return &jwksCache{url: url, client: client}
}

// keyFor returns a copy of the one entry that accepts a token signed under
// alg with header kid, fetching or refreshing the set when it is empty,
// stale, or misses the kid (rotation). A kid-less token is only ever
// verified by the set's sole supported key. No accepted entry answers the
// joined refusals; two answer ErrAmbiguousKey. The answer does not depend
// on the document's order.
func (c *jwksCache) keyFor(ctx context.Context, kid, alg string) (jwkEntry, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	now := time.Now()
	if c.entries != nil && now.Sub(c.fetchedAt) < jwksTTL {
		if candidates := c.candidatesLocked(kid); len(candidates) > 0 {
			return choose(candidates, alg)
		}
		// kid miss on a fresh set: maybe a rotation; refetch (throttled).
		if now.Sub(c.lastRefetch) < jwksMinRefetch {
			return jwkEntry{}, errNoKeyForKID
		}
	}
	if err := c.refetchLocked(ctx); err != nil {
		return jwkEntry{}, err
	}
	if candidates := c.candidatesLocked(kid); len(candidates) > 0 {
		return choose(candidates, alg)
	}
	return jwkEntry{}, errNoKeyForKID
}

// candidatesLocked are the entries with kid, or, for a kid-less token, the
// set's sole supported entry when there is exactly one.
func (c *jwksCache) candidatesLocked(kid string) []jwkEntry {
	var out []jwkEntry
	for _, e := range c.entries {
		if kid != "" && e.kid == kid || kid == "" && e.pub != nil {
			out = append(out, e)
		}
	}
	if kid == "" && len(out) != 1 {
		return nil
	}
	return out
}

func choose(candidates []jwkEntry, alg string) (jwkEntry, error) {
	var accepted []jwkEntry
	var refusals []error
	for _, e := range candidates {
		if err := e.refuse(alg); err != nil {
			refusals = append(refusals, err)
			continue
		}
		accepted = append(accepted, e)
	}
	switch len(accepted) {
	case 0:
		return jwkEntry{}, errors.Join(refusals...)
	case 1:
		e := accepted[0]
		e.keyOps = slices.Clone(e.keyOps)
		return e, nil
	}
	return jwkEntry{}, ErrAmbiguousKey
}

func (c *jwksCache) refetchLocked(ctx context.Context) error {
	c.lastRefetch = time.Now()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.url, nil)
	if err != nil {
		return fmt.Errorf("oidc/jwks: build req: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.client.Do(req)
	if err != nil {
		return fmt.Errorf("oidc/jwks: fetch: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("oidc/jwks: fetch %d", resp.StatusCode)
	}
	var set jwkSet
	if err := json.NewDecoder(io.LimitReader(resp.Body, jwksMaxBytes)).Decode(&set); err != nil {
		return fmt.Errorf("oidc/jwks: decode: %w", err)
	}
	entries := make([]jwkEntry, 0, len(set.Keys))
	usable := 0
	for _, k := range set.Keys {
		e := jwkEntry{kid: k.Kid, kty: k.Kty, crv: k.Crv, use: k.Use, alg: k.Alg, keyOps: k.KeyOps}
		pub, err := parseJWK(k)
		switch {
		case err != nil:
			// Kept, so a refusal names the key; never a verifier.
			e.why = err.Error()
		default:
			e.pub = pub
			usable++
			if r, ok := pub.(*rsa.PublicKey); ok {
				e.rsaBits = r.N.BitLen()
			}
		}
		entries = append(entries, e)
	}
	if usable == 0 {
		return fmt.Errorf("oidc/jwks: no usable keys")
	}
	c.entries = entries
	c.fetchedAt = time.Now()
	return nil
}

// parseJWK reconstructs an RSA or EC public key from a JWK.
func parseJWK(k jwk) (crypto.PublicKey, error) {
	switch k.Kty {
	case "RSA":
		nb, err := base64.RawURLEncoding.DecodeString(k.N)
		if err != nil {
			return nil, fmt.Errorf("rsa n: %w", err)
		}
		eb, err := base64.RawURLEncoding.DecodeString(k.E)
		if err != nil {
			return nil, fmt.Errorf("rsa e: %w", err)
		}
		// Exponent is a big-endian integer (commonly AQAB = 65537). Left-pad
		// to 8 bytes for binary.BigEndian.Uint64.
		if len(eb) == 0 || len(eb) > 8 {
			return nil, fmt.Errorf("rsa e size")
		}
		padded := make([]byte, 8)
		copy(padded[8-len(eb):], eb)
		e := binary.BigEndian.Uint64(padded)
		if e < 2 {
			return nil, fmt.Errorf("rsa e too small")
		}
		return &rsa.PublicKey{N: new(big.Int).SetBytes(nb), E: int(e)}, nil
	case "EC":
		var curve elliptic.Curve
		switch k.Crv {
		case "P-256":
			curve = elliptic.P256()
		case "P-384":
			curve = elliptic.P384()
		case "P-521":
			curve = elliptic.P521()
		default:
			return nil, fmt.Errorf("ec curve %q", k.Crv)
		}
		xb, err := base64.RawURLEncoding.DecodeString(k.X)
		if err != nil {
			return nil, fmt.Errorf("ec x: %w", err)
		}
		yb, err := base64.RawURLEncoding.DecodeString(k.Y)
		if err != nil {
			return nil, fmt.Errorf("ec y: %w", err)
		}
		return &ecdsa.PublicKey{Curve: curve, X: new(big.Int).SetBytes(xb), Y: new(big.Int).SetBytes(yb)}, nil
	default:
		return nil, fmt.Errorf("unsupported kty %q", k.Kty)
	}
}

// verifyIDToken verifies the ID token's signature against the JWKS, and the
// iss / aud / exp standard claims (RFC 9700 §4.1), returning the parsed claims
// and the facts of the key that verified them. The signing algorithm is
// restricted to the asymmetric allowlist to defeat alg-confusion (none /
// HMAC-with-public-key); the key must be for signatures, declare the
// token's algorithm if it declares one, and fit it (keyFor). The class of
// the key never refuses a sign-in.
func verifyIDToken(ctx context.Context, cache *jwksCache, idToken, issuer, audience string) (idTokenClaims, VerifiedKey, error) {
	var claims idTokenClaims
	var chosen jwkEntry
	var alg string
	keyfunc := func(t *jwt.Token) (any, error) {
		kid, _ := t.Header["kid"].(string)
		e, err := cache.keyFor(ctx, kid, t.Method.Alg())
		if err != nil {
			return nil, err
		}
		chosen, alg = e, t.Method.Alg()
		return e.pub, nil
	}
	_, err := jwt.ParseWithClaims(idToken, &claims, keyfunc,
		jwt.WithValidMethods(jwksVerifyAlgs),
		jwt.WithIssuer(issuer),
		jwt.WithAudience(audience),
		jwt.WithExpirationRequired(),
	)
	if err != nil {
		return idTokenClaims{}, VerifiedKey{}, fmt.Errorf("oidc/jwks: verify id token: %w", err)
	}
	if claims.Subject == "" {
		return idTokenClaims{}, VerifiedKey{}, fmt.Errorf("oidc/jwks: id token missing sub")
	}
	return claims, VerifiedKey{KeyID: chosen.kid, KeyType: chosen.kty, Curve: chosen.crv, Use: chosen.use, DeclaredAlg: chosen.alg, Alg: alg, RSABits: chosen.rsaBits, JWKSURL: cache.url}, nil
}

// parseAMR reads a verified token's amr: deduplicated and sorted. A value
// that is not an array of strings is malformed: no method, and the sign-in
// proceeds.
func parseAMR(raw json.RawMessage) (amr []string, malformed bool) {
	if len(raw) == 0 {
		return nil, false
	}
	if err := json.Unmarshal(raw, &amr); err != nil {
		return nil, true
	}
	slices.Sort(amr)
	return slices.Compact(amr), false
}

// parseACR reads a verified token's acr, a string.
func parseACR(raw json.RawMessage) (acr string, malformed bool) {
	if len(raw) == 0 {
		return "", false
	}
	if err := json.Unmarshal(raw, &acr); err != nil {
		return "", true
	}
	return acr, false
}
