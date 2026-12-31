package oidc

import (
	"bytes"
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
	"strings"
	"sync"
	"time"
	"unicode/utf8"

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
// miss, or a signature the cached key refuses, forces an immediate refetch
// regardless (handles key rotation between refreshes), throttled by
// jwksMinRefetch so a bogus token can't hammer the IdP.
const (
	jwksTTL        = time.Hour
	jwksMinRefetch = time.Minute
	jwksMaxBytes   = 512 << 10 // 512 KiB cap on a JWKS document
	// maxRSABits bounds an RSA key's modulus: no issuer signs with more.
	maxRSABits = 16384
)

// idTokenClaims is the subset of the OIDC ID token we consume. Audience/expiry
// are validated by the jwt parser via RegisteredClaims; the rest are read after
// the signature + standard-claim checks pass. The profile (email,
// email_verified, name) comes from the userinfo endpoint: naming those claims
// here would refuse a token over the type of a value nothing reads.
type idTokenClaims struct {
	AuthTime json.RawMessage `json:"auth_time,omitempty"`
	// AMR and ACR are read after verification (parseAMR, parseACR): a
	// malformed value never refuses the sign-in.
	AMR     json.RawMessage `json:"amr,omitempty"`
	ACR     json.RawMessage `json:"acr,omitempty"`
	Subject string          `json:"sub"`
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
	KeyOps []string `json:"key_ops,omitempty"`
	// malformed says which restricting member was present with a value
	// that is not of its type: a null restricts as much as a refusal,
	// never as little as an absent member.
	malformed string
	// usePresent and algPresent hold when the member was sent, empty or
	// not: an empty value restricts as written.
	usePresent, algPresent bool
}

// jwkMembers are the members a key is read by; each must be spelt exactly
// and sent at most once (encoding/json matches names case-insensitively,
// the last duplicate winning).
var jwkMembers = []string{"kty", "kid", "crv", "n", "e", "x", "y", "use", "alg", "key_ops"}

// UnmarshalJSON decodes a key and records a restricting member (use, alg,
// key_ops) present as null or with an element of the wrong type.
func (k *jwk) UnmarshalJSON(b []byte) error {
	type plain jwk
	var p plain
	if err := json.Unmarshal(b, &p); err != nil {
		return err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	*k = jwk(p)
	_, k.usePresent = raw["use"]
	_, k.algPresent = raw["alg"]
	if why := memberSpelling(b); why != "" {
		k.malformed = why
	}
	for _, member := range []string{"use", "alg"} {
		if v, ok := raw[member]; ok && !jsonString(v) {
			k.malformed = member + " is not a string"
		}
	}
	if v, ok := raw["key_ops"]; ok {
		var ops []json.RawMessage
		if json.Unmarshal(v, &ops) != nil || ops == nil || slices.ContainsFunc(ops, func(op json.RawMessage) bool { return !jsonString(op) }) {
			k.malformed = "key_ops is not an array of strings"
		}
	}
	return nil
}

// memberSpelling names a member of jwkMembers sent twice, or spelt with
// another case, in the object b.
func memberSpelling(b []byte) string {
	for _, m := range jwkMembers {
		if why := memberSpellings(b, jwkMembers)[m]; why {
			return m + " is sent twice or spelt with another case"
		}
	}
	return ""
}

// memberSpellings reports, for each of members, whether the object b sends
// it twice or spells it with another case.
func memberSpellings(b []byte, members []string) map[string]bool {
	bad := map[string]bool{}
	dec := json.NewDecoder(bytes.NewReader(b))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return bad
	}
	seen := map[string]bool{}
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return bad
		}
		name, _ := t.(string)
		for _, m := range members {
			switch {
			case name == m && seen[m]:
				bad[m] = true
			case name == m:
				seen[m] = true
			case strings.EqualFold(name, m):
				bad[m] = true
			}
		}
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			return bad
		}
	}
	return bad
}

// jsonString reports whether v is a JSON string.
func jsonString(v json.RawMessage) bool {
	var s string
	return len(v) > 0 && v[0] == '"' && json.Unmarshal(v, &s) == nil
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
	usePresent, algPresent  bool
	keyOps                  []string
	pub                     crypto.PublicKey
	rsaBits                 int
	why                     string
}

// algFamily is the key type an algorithm verifies with.
func algFamily(alg string) string {
	switch {
	case strings.HasPrefix(alg, "RS"), strings.HasPrefix(alg, "PS"):
		return "RSA"
	case strings.HasPrefix(alg, "ES"):
		return "EC"
	case alg == "EdDSA", alg == "Ed25519", alg == "Ed448":
		return "OKP"
	case strings.HasPrefix(alg, "ML-DSA-"):
		return "AKP"
	}
	return ""
}

// sameKey reports whether two accepted entries are one key listed twice.
func sameKey(a, b jwkEntry) bool {
	eq, ok := a.pub.(interface{ Equal(crypto.PublicKey) bool })
	return ok && eq.Equal(b.pub) && a.kid == b.kid && a.kty == b.kty && a.crv == b.crv && a.use == b.use && a.alg == b.alg &&
		a.usePresent == b.usePresent && a.algPresent == b.algPresent && slices.Equal(a.keyOps, b.keyOps)
}

// refuse judges the entry for a token signed under alg, in order: a key
// not for signatures, an unsupported key, a declared algorithm that is not
// the token's, an algorithm that does not fit the key's type, curve or size
// (the signing library checks the key type only, never an EC curve).
func (e jwkEntry) refuse(alg string) error {
	kid := clip(e.kid)
	switch {
	case e.usePresent && e.use != "sig":
		return fmt.Errorf("kid %q: use %q: %w", kid, clip(e.use), ErrKeyNotForSignature)
	case e.keyOps != nil && !slices.Contains(e.keyOps, "verify"):
		return fmt.Errorf("kid %q: key_ops without verify: %w", kid, ErrKeyNotForSignature)
	case e.pub == nil:
		return fmt.Errorf("kid %q: kty %q (%s): %w", kid, clip(e.kty), clip(e.why), ErrUnsupportedKey)
	case e.algPresent && e.alg != alg:
		return fmt.Errorf("kid %q: declared %q, token %q: %w", kid, clip(e.alg), clip(alg), ErrAlgMismatch)
	case e.kty != algFamily(alg):
		return fmt.Errorf("kid %q: %q on kty %q: %w", kid, clip(alg), clip(e.kty), ErrKeyTypeMismatch)
	}
	if _, ok := sigclass.Classes(alg, e.crv, e.rsaBits); !ok {
		return fmt.Errorf("kid %q: %q on kty %q crv %q (%d bits): %w", kid, clip(alg), clip(e.kty), clip(e.crv), e.rsaBits, ErrKeyTypeMismatch)
	}
	return nil
}

// clipLen bounds a key's value quoted in a refusal, which the callback
// logs: the document's author writes it.
const clipLen = 64

// clip shortens s to clipLen bytes on a rune boundary, marking the cut.
func clip(s string) string {
	if len(s) <= clipLen {
		return s
	}
	cut := clipLen
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

// VerifiedKey is what the connector knows of the key that verified an ID
// token, read from that key's entry after the signature checked. KeyID names
// the key to a reader; one past maxAsserted bytes is clipped.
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

	// now is the cache's clock; tests move it.
	now func() time.Time

	mu          sync.Mutex
	entries     []jwkEntry
	fetchedAt   time.Time
	lastRefetch time.Time
}

func newJWKSCache(url string, client *http.Client) *jwksCache {
	return &jwksCache{url: url, client: client, now: time.Now}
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

	now := c.now()
	if c.entries != nil && now.Sub(c.fetchedAt) < jwksTTL {
		candidates := c.candidatesLocked(kid)
		if len(candidates) > 0 {
			e, err := choose(candidates, alg)
			// Every candidate refused: the provider may have corrected the
			// key since; refetch, throttled as a miss is.
			if err == nil || errors.Is(err, ErrAmbiguousKey) || now.Sub(c.lastRefetch) < jwksMinRefetch {
				return e, err
			}
		} else if now.Sub(c.lastRefetch) < jwksMinRefetch {
			// kid miss on a fresh set: maybe a rotation; refetch (throttled).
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

// replacementFor is the key to try after a token's signature failed under
// tried: a provider that names no kid, or keeps one, replaces its key without
// a miss saying so. It answers false when the set still holds tried, and the
// refusal when the set holds no key the token accepts. The set is read again
// at most once a minute, as for a miss.
func (c *jwksCache) replacementFor(ctx context.Context, kid, alg string, tried jwkEntry) (jwkEntry, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	pick := func() (jwkEntry, bool, error) {
		candidates := c.candidatesLocked(kid)
		if len(candidates) == 0 {
			return jwkEntry{}, false, errNoKeyForKID
		}
		e, err := choose(candidates, alg)
		return e, err == nil && !sameKey(e, tried), err
	}
	// Another sign-in may have read the new set already.
	e, replaced, err := pick()
	if replaced || c.now().Sub(c.lastRefetch) < jwksMinRefetch {
		return e, replaced, err
	}
	if err := c.refetchLocked(ctx); err != nil {
		return jwkEntry{}, false, err
	}
	return pick()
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
		if !slices.ContainsFunc(accepted, func(a jwkEntry) bool { return sameKey(a, e) }) {
			accepted = append(accepted, e)
		}
	}
	switch len(accepted) {
	case 0:
		// The refusals in a stable order, whatever the document's.
		slices.SortFunc(refusals, func(a, b error) int { return strings.Compare(a.Error(), b.Error()) })
		return jwkEntry{}, refusalsError(refusals)
	case 1:
		e := accepted[0]
		e.keyOps = slices.Clone(e.keyOps)
		return e, nil
	}
	return jwkEntry{}, ErrAmbiguousKey
}

// listedRefusals bounds how many refusals a refusal's text lists; every
// one still answers errors.Is.
const listedRefusals = 8

// refusalsError is each candidate's refusal, its text bounded.
type refusalsError []error

func (r refusalsError) Error() string {
	lines := make([]string, 0, listedRefusals+1)
	for i, err := range r {
		if i == listedRefusals {
			lines = append(lines, fmt.Sprintf("and %d more keys refused", len(r)-listedRefusals))
			break
		}
		lines = append(lines, err.Error())
	}
	return strings.Join(lines, "\n")
}

func (r refusalsError) Unwrap() []error { return r }

func (c *jwksCache) refetchLocked(ctx context.Context) error {
	c.lastRefetch = c.now()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.url, nil)
	if err != nil {
		return fmt.Errorf("oidc/jwks: build req: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	resp, err := send(c.client, req)
	if err != nil {
		return fmt.Errorf("oidc/jwks: fetch: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("oidc/jwks: fetch %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, jwksMaxBytes+1))
	if err != nil {
		return fmt.Errorf("oidc/jwks: read: %w", err)
	}
	if len(body) > jwksMaxBytes {
		// A truncated document could still parse as a smaller set.
		return fmt.Errorf("oidc/jwks: the document exceeds %d bytes", jwksMaxBytes)
	}
	// The keys member is read by its exact name, once: encoding/json would
	// fold its case and keep the last of two.
	if memberSpellings(body, []string{"keys"})["keys"] {
		return fmt.Errorf("oidc/jwks: decode: the keys member is sent twice or spelt with another case")
	}
	var set struct {
		Keys []json.RawMessage `json:"keys"`
	}
	if err := json.Unmarshal(body, &set); err != nil {
		return fmt.Errorf("oidc/jwks: decode: %w", err)
	}
	entries := make([]jwkEntry, 0, len(set.Keys))
	for _, raw := range set.Keys {
		// Each key decodes on its own: a mistyped key is kept unusable and
		// spoils no other key of the set.
		var k jwk
		if err := json.Unmarshal(raw, &k); err != nil {
			var named struct {
				Kid any `json:"kid"`
			}
			_ = json.Unmarshal(raw, &named)
			kid, _ := named.Kid.(string)
			entries = append(entries, jwkEntry{kid: kid, why: "malformed key: " + err.Error()})
			continue
		}
		e := jwkEntry{kid: k.Kid, kty: k.Kty, crv: k.Crv, use: k.Use, alg: k.Alg, usePresent: k.usePresent, algPresent: k.algPresent, keyOps: k.KeyOps}
		pub, err := parseJWK(k)
		switch {
		case k.malformed != "":
			e.why = k.malformed
		case err != nil:
			// Kept, so a refusal names the key; never a verifier.
			e.why = err.Error()
		default:
			e.pub = pub
			if r, ok := pub.(*rsa.PublicKey); ok {
				e.rsaBits = r.N.BitLen()
			}
		}
		entries = append(entries, e)
	}
	// A set without a usable key is cached like any other: each token's
	// refusal names its keys, and the set is not fetched again per sign-in.
	c.entries = entries
	c.fetchedAt = c.now()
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
		if len(nb) == 0 {
			return nil, fmt.Errorf("rsa n empty")
		}
		if len(nb) > maxRSABits/8 {
			// Verifying under a modulus this large costs seconds of CPU.
			return nil, fmt.Errorf("rsa n over %d bits", maxRSABits)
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
// token's algorithm if it declares one, and fit it (keyFor). A signature the
// cached key refuses is judged once more under the key that replaced it, if
// any (replacementFor). The class of the key never refuses a sign-in.
func verifyIDToken(ctx context.Context, cache *jwksCache, idToken, issuer, audience string) (idTokenClaims, VerifiedKey, error) {
	var claims idTokenClaims
	var chosen jwkEntry
	var headerKID, alg string
	parse := func(pick func() (jwkEntry, error)) error {
		claims = idTokenClaims{}
		_, err := jwt.ParseWithClaims(idToken, &claims, func(t *jwt.Token) (any, error) {
			var ok bool
			headerKID, ok = t.Header["kid"].(string)
			if _, present := t.Header["kid"]; present && !ok {
				// A kid of another type is no kid-less token.
				return nil, errors.New("oidc/jwks: the token's kid is not a string")
			}
			alg = t.Method.Alg()
			e, err := pick()
			if err != nil {
				return nil, err
			}
			chosen = e
			return e.pub, nil
		},
			jwt.WithValidMethods(jwksVerifyAlgs),
			jwt.WithIssuer(issuer),
			jwt.WithAudience(audience),
			jwt.WithExpirationRequired(),
		)
		return err
	}
	err := parse(func() (jwkEntry, error) { return cache.keyFor(ctx, headerKID, alg) })
	// The library answers the same error for an algorithm off the allowlist,
	// before any key is chosen.
	if errors.Is(err, jwt.ErrTokenSignatureInvalid) && chosen.pub != nil {
		e, replaced, rerr := cache.replacementFor(ctx, headerKID, alg, chosen)
		switch {
		case rerr != nil:
			err = errors.Join(err, rerr)
		case replaced:
			err = parse(func() (jwkEntry, error) { return e, nil })
		}
	}
	if errors.Is(err, jwt.ErrTokenMalformed) {
		// The decoder's message quotes the offending claim value; the
		// refusal names its kind only.
		return idTokenClaims{}, VerifiedKey{}, fmt.Errorf("oidc/jwks: verify id token: %w", jwt.ErrTokenMalformed)
	}
	if err != nil {
		return idTokenClaims{}, VerifiedKey{}, fmt.Errorf("oidc/jwks: verify id token: %w", err)
	}
	if claims.Subject == "" {
		return idTokenClaims{}, VerifiedKey{}, fmt.Errorf("oidc/jwks: id token missing sub")
	}
	claims.AMR, claims.ACR = exactClaims(idToken)
	kid := chosen.kid
	if len(kid) > maxAsserted {
		kid = clip(kid)
	}
	return claims, VerifiedKey{KeyID: kid, KeyType: chosen.kty, Curve: chosen.crv, Use: chosen.use, DeclaredAlg: chosen.alg, Alg: alg, RSABits: chosen.rsaBits, JWKSURL: cache.url}, nil
}

// exactClaims reads a verified token's amr and acr by their exact names:
// encoding/json matches claim names case-insensitively, the last
// duplicate winning. A claim sent twice or spelt with another case reads
// as null, which parseAMR and parseACR answer malformed.
func exactClaims(idToken string) (amr, acr json.RawMessage) {
	parts := strings.Split(idToken, ".")
	if len(parts) != 3 {
		return nil, nil
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, nil
	}
	var raw map[string]json.RawMessage
	if json.Unmarshal(payload, &raw) != nil {
		return nil, nil
	}
	amr, acr = raw["amr"], raw["acr"]
	null := json.RawMessage("null")
	for name, bad := range memberSpellings(payload, []string{"amr", "acr"}) {
		if bad && name == "amr" {
			amr = null
		}
		if bad && name == "acr" {
			acr = null
		}
	}
	return amr, acr
}

// What a provider asserts is copied into every session, token and device of
// the link, and each request of the account reads those rows: maxMethods
// bounds the methods of an amr, maxAsserted the bytes of each method, of the
// acr and of the verifying key's id.
const (
	maxMethods  = 32
	maxAsserted = 256
)

// parseAMR reads a verified token's amr: deduplicated and sorted. A value
// that is not an array of strings (null, or one element of another type), or
// past a bound, is malformed: no method, and the sign-in proceeds.
func parseAMR(raw json.RawMessage) (amr []string, malformed bool) {
	if len(raw) == 0 {
		return nil, false
	}
	var elems []json.RawMessage
	if err := json.Unmarshal(raw, &elems); err != nil || elems == nil || len(elems) > maxMethods {
		return nil, true
	}
	for _, e := range elems {
		var m string
		if !jsonString(e) || json.Unmarshal(e, &m) != nil || len(m) > maxAsserted {
			return nil, true
		}
		amr = append(amr, m)
	}
	slices.Sort(amr)
	return slices.Compact(amr), false
}

// parseACR reads a verified token's acr, a string of at most maxAsserted
// bytes; any other value, null included, is malformed.
func parseACR(raw json.RawMessage) (acr string, malformed bool) {
	if len(raw) == 0 {
		return "", false
	}
	if !jsonString(raw) || json.Unmarshal(raw, &acr) != nil || len(acr) > maxAsserted {
		return "", true
	}
	return acr, false
}
