package oidc

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/golang-jwt/jwt/v5"
)

func ecJWK(t *testing.T, kid string, key *ecdsa.PrivateKey) jwk {
	t.Helper()
	pub, err := key.PublicKey.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	size := (key.Curve.Params().BitSize + 7) / 8
	crv := map[int]string{256: "P-256", 384: "P-384", 521: "P-521"}[key.Curve.Params().BitSize]
	return jwk{Kty: "EC", Kid: kid, Crv: crv,
		X: base64.RawURLEncoding.EncodeToString(pub[1 : 1+size]), Y: base64.RawURLEncoding.EncodeToString(pub[1+size:])}
}

func testECKey(t *testing.T, curve elliptic.Curve) *ecdsa.PrivateKey {
	t.Helper()
	k, err := ecdsa.GenerateKey(curve, rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func signWith(t *testing.T, method jwt.SigningMethod, key any, kid string, claims jwt.Claims) string {
	t.Helper()
	tok := jwt.NewWithClaims(method, claims)
	if kid != "" {
		tok.Header["kid"] = kid
	}
	s, err := tok.SignedString(key)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	return s
}

// TestKeyFor: a key verifies a token only if it is for signatures, of a
// supported type, declares the token's algorithm when it declares one, and
// fits that algorithm; a kid-less token never widens; the answer does not
// depend on the document's order.
func TestKeyFor(t *testing.T) {
	ctx := context.Background()
	rsaKey := testRSAKey(t)
	base := rsaJWK("k1", &rsaKey.PublicKey)
	with := func(edit func(*jwk)) jwk {
		k := base
		edit(&k)
		return k
	}
	refused := func(t *testing.T, want error, alg string, keys ...jwk) {
		t.Helper()
		_, err := jwksTestServer(t, keys...).keyFor(ctx, "k1", alg)
		if !errors.Is(err, want) {
			t.Fatalf("keyFor = %v, want %v", err, want)
		}
	}
	t.Run("UseNotSig", func(t *testing.T) { refused(t, ErrKeyNotForSignature, "RS256", with(func(k *jwk) { k.Use = "enc" })) })
	t.Run("UseIsCaseSensitive", func(t *testing.T) { refused(t, ErrKeyNotForSignature, "RS256", with(func(k *jwk) { k.Use = "Sig" })) })
	t.Run("KeyOpsWithoutVerify", func(t *testing.T) {
		refused(t, ErrKeyNotForSignature, "RS256", with(func(k *jwk) { k.KeyOps = []string{"sign"} }))
		empty, _ := rawJWKSServer(t, `{"keys":[{"kty":"RSA","kid":"k1","n":"`+base.N+`","e":"`+base.E+`","key_ops":[]}]}`)
		if _, err := empty.keyFor(ctx, "k1", "RS256"); !errors.Is(err, ErrKeyNotForSignature) {
			t.Fatalf("an empty key_ops: %v", err)
		}
	})
	t.Run("UnsupportedKey", func(t *testing.T) {
		refused(t, ErrUnsupportedKey, "RS256", jwk{Kty: "OKP", Kid: "k1", Crv: "Ed25519", X: "AAAA"}, rsaJWK("other", &rsaKey.PublicKey))
	})
	t.Run("DeclaredAlgMismatch", func(t *testing.T) { refused(t, ErrAlgMismatch, "RS256", with(func(k *jwk) { k.Alg = "RS384" })) })
	t.Run("KeyTypeMismatch", func(t *testing.T) {
		refused(t, ErrKeyTypeMismatch, "ES256", base)
		refused(t, ErrKeyTypeMismatch, "ES384", ecJWK(t, "k1", testECKey(t, elliptic.P256())))
	})
	t.Run("Accepted", func(t *testing.T) {
		for _, k := range []jwk{base, with(func(k *jwk) { k.Use, k.Alg, k.KeyOps = "sig", "RS256", []string{"verify"} })} {
			e, err := jwksTestServer(t, k).keyFor(ctx, "k1", "RS256")
			if err != nil || e.pub == nil || e.rsaBits != 2048 {
				t.Fatalf("keyFor = %+v, %v", e, err)
			}
		}
	})
	t.Run("KidLessSoleSupported", func(t *testing.T) {
		unsupported := jwk{Kty: "OKP", Kid: "x", Crv: "Ed25519", X: "AAAA"}
		e, err := jwksTestServer(t, unsupported, base).keyFor(ctx, "", "RS256")
		if err != nil || e.kid != "k1" {
			t.Fatalf("kid-less with one supported key: %+v, %v", e, err)
		}
		other := rsaJWK("k2", &testRSAKey(t).PublicKey)
		if _, err := jwksTestServer(t, base, other).keyFor(ctx, "", "RS256"); !errors.Is(err, errNoKeyForKID) {
			t.Fatalf("kid-less with two supported keys: %v", err)
		}
	})
	t.Run("OrderIndependent", func(t *testing.T) {
		enc := with(func(k *jwk) { k.Use = "enc" })
		for _, keys := range [][]jwk{{base, enc}, {enc, base}} {
			e, err := jwksTestServer(t, keys...).keyFor(ctx, "k1", "RS256")
			if err != nil || e.use != "" {
				t.Fatalf("duplicate kid, one for encryption, order %v: %+v, %v", keys[0].Use, e, err)
			}
		}
		twin := rsaJWK("k1", &testRSAKey(t).PublicKey)
		for _, keys := range [][]jwk{{base, twin}, {twin, base}} {
			if _, err := jwksTestServer(t, keys...).keyFor(ctx, "k1", "RS256"); !errors.Is(err, ErrAmbiguousKey) {
				t.Fatalf("two keys accept the kid: %v", err)
			}
		}
	})
	t.Run("RefusalsJoined", func(t *testing.T) {
		_, err := jwksTestServer(t, with(func(k *jwk) { k.Use = "enc" }), with(func(k *jwk) { k.Alg = "PS256" })).keyFor(ctx, "k1", "RS256")
		if !errors.Is(err, ErrKeyNotForSignature) || !errors.Is(err, ErrAlgMismatch) {
			t.Fatalf("each candidate's refusal is not named: %v", err)
		}
	})
}

// TestVerifyIDTokenKeyFacts: the facts come from the key that verified the
// token (V4); a key without use verifies with Use empty; a class the policy
// would not accept never refuses the sign-in (V2); every refusal reaches
// the caller wrapped in its sentinel and names no token.
func TestVerifyIDTokenKeyFacts(t *testing.T) {
	ctx := context.Background()
	const iss, aud = "https://iss.example", "client-1"
	claims := idClaims(iss, aud, "sub-1", time.Now().Add(time.Hour))
	t.Run("RSA", func(t *testing.T) {
		key := testRSAKey(t)
		decoy := rsaJWK("k0", &testRSAKey(t).PublicKey)
		decoy.Use = "sig"
		cache := jwksTestServer(t, decoy, rsaJWK("k1", &key.PublicKey))
		_, got, err := verifyIDToken(ctx, cache, signRS256(t, key, "k1", claims), iss, aud)
		want := VerifiedKey{KeyID: "k1", KeyType: "RSA", Alg: "RS256", RSABits: 2048, JWKSURL: cache.url}
		if err != nil || got != want {
			t.Fatalf("key facts %+v, %v; want %+v", got, err, want)
		}
	})
	t.Run("KeyIDBounded", func(t *testing.T) {
		key := testRSAKey(t)
		longest := strings.Repeat("k", maxAsserted)
		for kid, want := range map[string]string{longest: longest, longest + "k": longest[:clipLen] + "\u2026"} {
			_, got, err := verifyIDToken(ctx, jwksTestServer(t, rsaJWK(kid, &key.PublicKey)), signRS256(t, key, kid, claims), iss, aud)
			if err != nil || got.KeyID != want {
				t.Errorf("a kid of %d bytes is kept as %d bytes, %v; want %d", len(kid), len(got.KeyID), err, len(want))
			}
		}
	})
	t.Run("ES256ClassNeverRefuses", func(t *testing.T) {
		key := testECKey(t, elliptic.P256())
		k := ecJWK(t, "k1", key)
		k.Use, k.Alg = "sig", "ES256"
		_, got, err := verifyIDToken(ctx, jwksTestServer(t, k), signWith(t, jwt.SigningMethodES256, key, "k1", claims), iss, aud)
		if err != nil || got.Curve != "P-256" || got.Use != "sig" || got.DeclaredAlg != "ES256" || got.Alg != "ES256" {
			t.Fatalf("ES256 on P-256: %+v, %v", got, err)
		}
	})
	t.Run("RefusalsWrapped", func(t *testing.T) {
		key := testRSAKey(t)
		for want, edit := range map[error]func(*jwk){
			ErrKeyNotForSignature: func(k *jwk) { k.Use = "enc" },
			ErrAlgMismatch:        func(k *jwk) { k.Alg = "RS512" },
		} {
			k := rsaJWK("k1", &key.PublicKey)
			edit(&k)
			token := signRS256(t, key, "k1", claims)
			_, _, err := verifyIDToken(ctx, jwksTestServer(t, k), token, iss, aud)
			if !errors.Is(err, want) || !errors.Is(err, jwt.ErrTokenUnverifiable) {
				t.Fatalf("refusal %v, want %v", err, want)
			}
			for _, part := range strings.Split(token, ".") {
				if strings.Contains(err.Error(), part) {
					t.Fatal("the refusal names the token")
				}
			}
		}
	})
}

func TestParseAMRAndACR(t *testing.T) {
	// methods is an amr of n distinct methods of fill+3 bytes.
	methods := func(n, fill int) string {
		values := make([]string, n)
		for i := range values {
			values[i] = fmt.Sprintf("m%s%02d", strings.Repeat("x", fill), i)
		}
		raw, err := json.Marshal(values)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	for raw, want := range map[string]struct {
		amr       []string
		malformed bool
	}{
		``:                          {nil, false},
		`null`:                      {nil, true},
		`[]`:                        {nil, false},
		`["hwk",null]`:              {nil, true},
		`["pwd","mfa","pwd","hwk"]`: {[]string{"hwk", "mfa", "pwd"}, false},
		`"mfa"`:                     {nil, true},
		`[1]`:                       {nil, true},
		methods(maxMethods, 1):      {strings.Split(strings.Trim(methods(maxMethods, 1), `[]"`), `","`), false},
		methods(maxMethods+1, 1):    {nil, true},
		methods(1, maxAsserted-3):   {[]string{"m" + strings.Repeat("x", maxAsserted-3) + "00"}, false},
		methods(1, maxAsserted-2):   {nil, true},
		methods(maxMethods+1, 0):    {nil, true},
	} {
		amr, malformed := parseAMR(json.RawMessage(raw))
		if malformed != want.malformed || !slices.Equal(amr, want.amr) {
			t.Errorf("parseAMR(%s) = %v, %v; want %v, %v", raw, amr, malformed, want.amr, want.malformed)
		}
	}
	if acr, malformed := parseACR(json.RawMessage(`"urn:mace:incommon:iap:silver"`)); acr != "urn:mace:incommon:iap:silver" || malformed {
		t.Fatalf("acr %q %v", acr, malformed)
	}
	longest := strings.Repeat("a", maxAsserted)
	if acr, malformed := parseACR(json.RawMessage(`"` + longest + `"`)); acr != longest || malformed {
		t.Fatalf("an acr of %d bytes reads %d bytes, malformed %t", len(longest), len(acr), malformed)
	}
	for _, raw := range []string{`{"x":1}`, `null`, `7`, `"` + longest + `a"`} {
		if acr, malformed := parseACR(json.RawMessage(raw)); acr != "" || !malformed {
			t.Fatalf("the acr %s reads %q %v", raw, acr, malformed)
		}
	}
}

// rawJWKSServer serves a literal JWKS document and counts its fetches.
func rawJWKSServer(t *testing.T, doc string) (*jwksCache, *int) {
	t.Helper()
	fetches := 0
	mux := http.NewServeMux()
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, _ *http.Request) {
		fetches++
		_, _ = w.Write([]byte(doc))
	})
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return newJWKSCache(ts.URL+"/jwks", ts.Client()), &fetches
}

// TestKeyForMembersAsSent: a member present with the wrong type restricts
// as much as a refusing value, never as little as an absent one; a set of
// unsupported keys is cached like any other; a refusal's text does not
// depend on the document's order.
func TestKeyForMembersAsSent(t *testing.T) {
	ctx := context.Background()
	key := testRSAKey(t)
	k := rsaJWK("k1", &key.PublicKey)
	modulus, exponent := k.N, k.E
	rsa := func(extra string) string {
		return `{"keys":[{"kty":"RSA","kid":"k1","n":"` + modulus + `","e":"` + exponent + `"` + extra + `}]}`
	}
	for name, extra := range map[string]string{
		"UseNull":    `,"use":null`,
		"KeyOpsNull": `,"key_ops":null`,
		"AlgNull":    `,"alg":null`,
		"UseNumber":  `,"use":1`,
		"KeyOpsItem": `,"key_ops":["verify",null]`,
		"KeyOpsWord": `,"key_ops":"verify"`,
		"KidNumber":  `,"kid2":1`,
	} {
		t.Run(name, func(t *testing.T) {
			doc := rsa(extra)
			if name == "KidNumber" {
				doc = `{"keys":[{"kty":"RSA","kid":7,"n":"` + modulus + `","e":"` + exponent + `"}]}`
			}
			cache, _ := rawJWKSServer(t, doc)
			kid := "k1"
			if name == "KidNumber" {
				kid = ""
			}
			e, err := cache.keyFor(ctx, kid, "RS256")
			if err == nil {
				t.Fatalf("a key with %s verifies: %+v", extra, e)
			}
		})
	}
	t.Run("UnsupportedOnlySetCached", func(t *testing.T) {
		cache, fetches := rawJWKSServer(t, `{"keys":[{"kty":"OKP","kid":"k1","crv":"Ed25519","x":"AAAA"}]}`)
		for range 2 {
			if _, err := cache.keyFor(ctx, "k1", "RS256"); !errors.Is(err, ErrUnsupportedKey) {
				t.Fatalf("an unsupported key: %v", err)
			}
		}
		if *fetches != 1 {
			t.Fatalf("the set was fetched %d times", *fetches)
		}
	})
	t.Run("RefusalTextOrderIndependent", func(t *testing.T) {
		enc, alg := rsa(`,"use":"enc"`), rsa(`,"alg":"PS256"`)
		pair := func(a, b string) string {
			return `{"keys":[` + strings.TrimSuffix(strings.TrimPrefix(a, `{"keys":[`), `]}`) + `,` + strings.TrimSuffix(strings.TrimPrefix(b, `{"keys":[`), `]}`) + `]}`
		}
		var texts []string
		for _, doc := range []string{pair(enc, alg), pair(alg, enc)} {
			cache, _ := rawJWKSServer(t, doc)
			_, err := cache.keyFor(ctx, "k1", "RS256")
			if err == nil {
				t.Fatal("two refused keys verified")
			}
			texts = append(texts, err.Error())
		}
		if texts[0] != texts[1] {
			t.Fatalf("the refusal depends on the order:\n%s\n---\n%s", texts[0], texts[1])
		}
	})
	t.Run("NonStringHeaderKidRefused", func(t *testing.T) {
		cache, _ := rawJWKSServer(t, rsa(""))
		tok := jwt.NewWithClaims(jwt.SigningMethodRS256, idClaims("https://iss.example", "client-1", "s", time.Now().Add(time.Hour)))
		tok.Header["kid"] = 42
		s, err := tok.SignedString(key)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := verifyIDToken(ctx, cache, s, "https://iss.example", "client-1"); err == nil {
			t.Fatal("a token with a numeric kid verified as kid-less")
		}
	})
}

// TestKeyForRestrictionsAsWritten: an empty use or alg restricts as
// written, a restricting member is matched by its exact name and only
// once, an identical key listed twice is one key, and the key's type must
// be the algorithm's family.
func TestKeyForRestrictionsAsWritten(t *testing.T) {
	ctx := context.Background()
	key := testRSAKey(t)
	k := rsaJWK("k1", &key.PublicKey)
	one := func(members string) string {
		return `{"keys":[{"kty":"RSA","kid":"k1","n":"` + k.N + `","e":"` + k.E + `"` + members + `}]}`
	}
	for name, members := range map[string]string{
		"EmptyUse":         `,"use":""`,
		"EmptyAlg":         `,"alg":""`,
		"UseCaseVariant":   `,"use":"enc","USE":"sig"`,
		"UseDuplicated":    `,"use":"enc","use":"sig"`,
		"AlgCaseVariant":   `,"Alg":"RS256"`,
		"KeyOpsDuplicated": `,"key_ops":["sign"],"key_ops":["verify"]`,
	} {
		t.Run(name, func(t *testing.T) {
			cache, _ := rawJWKSServer(t, one(members))
			if e, err := cache.keyFor(ctx, "k1", "RS256"); err == nil {
				t.Fatalf("a key with %s verifies: %+v", members, e)
			}
		})
	}
	t.Run("IdenticalDuplicateIsOneKey", func(t *testing.T) {
		entry := strings.TrimSuffix(strings.TrimPrefix(one(""), `{"keys":[`), `]}`)
		cache, _ := rawJWKSServer(t, `{"keys":[`+entry+`,`+entry+`]}`)
		if _, err := cache.keyFor(ctx, "k1", "RS256"); err != nil {
			t.Fatalf("an identical key listed twice: %v", err)
		}
	})
	t.Run("KeyTypeIsTheAlgorithmFamily", func(t *testing.T) {
		cache, _ := rawJWKSServer(t, `{"keys":[{"kty":"RSA","kid":"k1","crv":"P-256","n":"","e":"AQAB"}]}`)
		if e, err := cache.keyFor(ctx, "k1", "ES256"); err == nil {
			t.Fatalf("an RSA key accepted for ES256: %+v", e)
		}
	})
}

// mutableJWKS serves a document the test may replace and counts fetches;
// the cache it returns reads the test's clock.
type mutableJWKS struct {
	mu      sync.Mutex
	doc     string
	fetches int
	clock   time.Time
}

func newMutableJWKS(t *testing.T, doc string) (*jwksCache, *mutableJWKS) {
	t.Helper()
	m := &mutableJWKS{doc: doc, clock: time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)}
	mux := http.NewServeMux()
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, _ *http.Request) {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.fetches++
		_, _ = w.Write([]byte(m.doc))
	})
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	c := newJWKSCache(ts.URL+"/jwks", ts.Client())
	c.now = func() time.Time { m.mu.Lock(); defer m.mu.Unlock(); return m.clock }
	return c, m
}

func (m *mutableJWKS) set(doc string)          { m.mu.Lock(); m.doc = doc; m.mu.Unlock() }
func (m *mutableJWKS) advance(d time.Duration) { m.mu.Lock(); m.clock = m.clock.Add(d); m.mu.Unlock() }
func (m *mutableJWKS) count() int              { m.mu.Lock(); defer m.mu.Unlock(); return m.fetches }
func rsaDoc(t *testing.T, kid, members string) string {
	t.Helper()
	k := rsaJWK(kid, &testRSAKey(t).PublicKey)
	return `{"keys":[{"kty":"RSA","kid":"` + kid + `","n":"` + k.N + `","e":"` + k.E + `"` + members + `}]}`
}

// TestJWKSCacheRefresh: a kid miss refetches, a refusal on a cached set
// refetches, both at most once a minute; a set older than its TTL is
// fetched again; one mistyped key spoils no other.
func TestJWKSCacheRefresh(t *testing.T) {
	ctx := context.Background()
	t.Run("KidMissRefetchesThrottled", func(t *testing.T) {
		cache, m := newMutableJWKS(t, rsaDoc(t, "k1", ""))
		if _, err := cache.keyFor(ctx, "k1", "RS256"); err != nil || m.count() != 1 {
			t.Fatalf("first key: %v after %d fetches", err, m.count())
		}
		m.set(rsaDoc(t, "k2", ""))
		if _, err := cache.keyFor(ctx, "k2", "RS256"); !errors.Is(err, errNoKeyForKID) || m.count() != 1 {
			t.Fatalf("a rotated kid within the minute of the fetch: %v after %d fetches", err, m.count())
		}
		m.advance(jwksMinRefetch + time.Second)
		if _, err := cache.keyFor(ctx, "k2", "RS256"); err != nil || m.count() != 2 {
			t.Fatalf("a rotated kid after the minute: %v after %d fetches", err, m.count())
		}
		if _, err := cache.keyFor(ctx, "k3", "RS256"); !errors.Is(err, errNoKeyForKID) || m.count() != 2 {
			t.Fatalf("a second miss within the minute: %v after %d fetches", err, m.count())
		}
		m.advance(jwksMinRefetch + time.Second)
		if _, err := cache.keyFor(ctx, "k3", "RS256"); !errors.Is(err, errNoKeyForKID) || m.count() != 3 {
			t.Fatalf("a miss after the minute: %v after %d fetches", err, m.count())
		}
	})
	t.Run("TTLRefreshes", func(t *testing.T) {
		cache, m := newMutableJWKS(t, rsaDoc(t, "k1", ""))
		_, _ = cache.keyFor(ctx, "k1", "RS256")
		m.advance(jwksTTL - time.Second)
		_, _ = cache.keyFor(ctx, "k1", "RS256")
		if m.count() != 1 {
			t.Fatalf("a fresh set was fetched again: %d", m.count())
		}
		m.advance(2 * time.Second)
		if _, err := cache.keyFor(ctx, "k1", "RS256"); err != nil || m.count() != 2 {
			t.Fatalf("a stale set: %v after %d fetches", err, m.count())
		}
	})
	t.Run("RefusalRefetchesThrottled", func(t *testing.T) {
		key := testRSAKey(t)
		k := rsaJWK("k1", &key.PublicKey)
		doc := func(use string) string {
			return `{"keys":[{"kty":"RSA","kid":"k1","n":"` + k.N + `","e":"` + k.E + `","use":"` + use + `"}]}`
		}
		cache, m := newMutableJWKS(t, doc("enc"))
		if _, err := cache.keyFor(ctx, "k1", "RS256"); !errors.Is(err, ErrKeyNotForSignature) {
			t.Fatalf("a key for encryption: %v", err)
		}
		m.set(doc("sig"))
		if _, err := cache.keyFor(ctx, "k1", "RS256"); !errors.Is(err, ErrKeyNotForSignature) || m.count() != 1 {
			t.Fatalf("within the minute: %v after %d fetches", err, m.count())
		}
		m.advance(jwksMinRefetch + time.Second)
		if _, err := cache.keyFor(ctx, "k1", "RS256"); err != nil || m.count() != 2 {
			t.Fatalf("a corrected key after the minute: %v after %d fetches", err, m.count())
		}
	})
	t.Run("UnrelatedMistypedKeySpoilsNothing", func(t *testing.T) {
		good := strings.TrimSuffix(strings.TrimPrefix(rsaDoc(t, "k1", ""), `{"keys":[`), `]}`)
		cache, _ := newMutableJWKS(t, `{"keys":[{"kty":"OKP","kid":"x","key_ops":"verify","pub":{}},`+good+`]}`)
		if _, err := cache.keyFor(ctx, "k1", "RS256"); err != nil {
			t.Fatalf("a mistyped unrelated key: %v", err)
		}
		if _, err := cache.keyFor(ctx, "x", "RS256"); !errors.Is(err, ErrUnsupportedKey) {
			t.Fatalf("the mistyped key itself: %v", err)
		}
	})
	t.Run("ManyRefusalsBoundedText", func(t *testing.T) {
		key := testRSAKey(t)
		k := rsaJWK("k1", &key.PublicKey)
		entry := `{"kty":"RSA","kid":"k1","n":"` + k.N + `","e":"` + k.E + `","use":"enc"}`
		cache, _ := newMutableJWKS(t, `{"keys":[`+strings.TrimSuffix(strings.Repeat(entry+",", 100), ",")+`]}`)
		_, err := cache.keyFor(ctx, "k1", "RS256")
		if !errors.Is(err, ErrKeyNotForSignature) || strings.Count(err.Error(), "\n") > listedRefusals || !strings.Contains(err.Error(), "and 92 more keys refused") {
			t.Fatalf("a hundred refusals read %d lines: %.200s", strings.Count(err.Error(), "\n")+1, err)
		}
	})
}

// TestVerifyIDTokenReplacedKey: a key replaced without a new kid is read again
// on the first signature it refuses, at most once a minute; the token is then
// judged in full under the new key.
func TestVerifyIDTokenReplacedKey(t *testing.T) {
	ctx := context.Background()
	const iss, aud = "https://iss.example", "client-1"
	claims := idClaims(iss, aud, "sub-1", time.Now().Add(time.Hour))
	doc := func(kid string, key *rsa.PrivateKey) string {
		k := rsaJWK(kid, &key.PublicKey)
		return `{"keys":[{"kty":"RSA",` + map[bool]string{true: `"kid":"` + kid + `",`}[kid != ""] + `"n":"` + k.N + `","e":"` + k.E + `"}]}`
	}
	first, second := testRSAKey(t), testRSAKey(t)
	verify := func(cache *jwksCache, kid string, key *rsa.PrivateKey, c idTokenClaims) (VerifiedKey, error) {
		_, got, err := verifyIDToken(ctx, cache, signWith(t, jwt.SigningMethodRS256, key, kid, c), iss, aud)
		return got, err
	}
	for name, kid := range map[string]string{"NoKid": "", "SameKid": "k1"} {
		t.Run(name, func(t *testing.T) {
			cache, m := newMutableJWKS(t, doc(kid, first))
			if _, err := verify(cache, kid, first, claims); err != nil || m.count() != 1 {
				t.Fatalf("the first key: %v after %d fetches", err, m.count())
			}
			m.set(doc(kid, second))
			if _, err := verify(cache, kid, second, claims); !errors.Is(err, jwt.ErrTokenSignatureInvalid) || m.count() != 1 {
				t.Fatalf("within the minute of the fetch: %v after %d fetches", err, m.count())
			}
			m.advance(jwksMinRefetch + time.Second)
			got, err := verify(cache, kid, second, claims)
			if err != nil || m.count() != 2 || got.KeyID != kid || got.Alg != "RS256" || got.RSABits != 2048 {
				t.Fatalf("the replaced key: %+v, %v after %d fetches", got, err, m.count())
			}
			if _, err := verify(cache, kid, first, claims); !errors.Is(err, jwt.ErrTokenSignatureInvalid) || m.count() != 2 {
				t.Fatalf("the withdrawn key: %v after %d fetches", err, m.count())
			}
		})
	}
	t.Run("ForgedSignatureRefetchesThrottled", func(t *testing.T) {
		cache, m := newMutableJWKS(t, doc("k1", first))
		_, _ = verify(cache, "k1", first, claims)
		for want := 2; want < 4; want++ {
			m.advance(jwksMinRefetch + time.Second)
			for range 3 {
				if _, err := verify(cache, "k1", second, claims); !errors.Is(err, jwt.ErrTokenSignatureInvalid) || m.count() != want {
					t.Fatalf("a forged signature: %v after %d fetches, want %d", err, m.count(), want)
				}
			}
		}
	})
	t.Run("NewKeyStillJudgesTheClaims", func(t *testing.T) {
		cache, m := newMutableJWKS(t, doc("", first))
		_, _ = verify(cache, "", first, claims)
		m.set(doc("", second))
		m.advance(jwksMinRefetch + time.Second)
		if _, err := verify(cache, "", second, idClaims(iss, "another-client", "sub-1", time.Now().Add(time.Hour))); !errors.Is(err, jwt.ErrTokenInvalidAudience) {
			t.Fatalf("another client's token under the new key: %v", err)
		}
	})
	t.Run("ReadByAnotherSignIn", func(t *testing.T) {
		cache, m := newMutableJWKS(t, doc("", first))
		_, _ = verify(cache, "", first, claims)
		tried, err := cache.keyFor(ctx, "", "RS256")
		if err != nil {
			t.Fatal(err)
		}
		m.set(doc("", second))
		m.advance(jwksMinRefetch + time.Second)
		if _, err := verify(cache, "", second, claims); err != nil || m.count() != 2 {
			t.Fatalf("the sign-in that reads the new set: %v after %d fetches", err, m.count())
		}
		// However long it took: the key it needs is already here.
		m.advance(jwksMinRefetch + time.Second)
		e, ok, err := cache.replacementFor(ctx, "", "RS256", tried)
		if err != nil || !ok || sameKey(e, tried) || m.count() != 2 {
			t.Fatalf("the sign-in that tried the old key: %v, %v after %d fetches", ok, err, m.count())
		}
	})
	t.Run("UnreadableSetIsNamed", func(t *testing.T) {
		cache, m := newMutableJWKS(t, doc("", first))
		_, _ = verify(cache, "", first, claims)
		m.set(`{"keys":`)
		m.advance(jwksMinRefetch + time.Second)
		_, err := verify(cache, "", second, claims)
		if !errors.Is(err, jwt.ErrTokenSignatureInvalid) || !strings.Contains(err.Error(), "oidc/jwks: decode") {
			t.Fatalf("a set that cannot be read: %v", err)
		}
		if _, err := verify(cache, "", first, claims); err != nil {
			t.Fatalf("the known key after a failed read: %v", err)
		}
	})
	t.Run("RefusedReplacementSaysWhy", func(t *testing.T) {
		k := rsaJWK("k1", &second.PublicKey)
		entry := func(more string) string {
			return `{"kty":"RSA","kid":"k1","n":"` + k.N + `","e":"` + k.E + `"` + more + `}`
		}
		for want, keys := range map[error]string{
			ErrKeyNotForSignature: entry(`,"use":"enc"`),
			ErrAmbiguousKey:       entry(`,"use":"sig"`) + "," + entry(`,"alg":"RS256"`),
			errNoKeyForKID:        strings.Replace(entry(""), "k1", "k2", 1),
		} {
			cache, m := newMutableJWKS(t, doc("k1", first))
			_, _ = verify(cache, "k1", first, claims)
			tried, err := cache.keyFor(ctx, "k1", "RS256")
			if err != nil {
				t.Fatal(err)
			}
			m.set(`{"keys":[` + keys + `]}`)
			m.advance(jwksMinRefetch + time.Second)
			if _, err := verify(cache, "k1", second, claims); !errors.Is(err, want) || !errors.Is(err, jwt.ErrTokenSignatureInvalid) || m.count() != 2 {
				t.Errorf("a replacement refused as %v: %v after %d fetches", want, err, m.count())
			}
			// The sign-in that tried the old key while another read the new set.
			if _, replaced, err := cache.replacementFor(ctx, "k1", "RS256", tried); replaced || !errors.Is(err, want) || m.count() != 2 {
				t.Errorf("a replacement another sign-in read, refused as %v: %v, %v after %d fetches", want, replaced, err, m.count())
			}
		}
	})
	t.Run("AlgorithmOffTheListReadsNothing", func(t *testing.T) {
		cache, m := newMutableJWKS(t, doc("", first))
		tok := signWith(t, jwt.SigningMethodHS256, []byte("a shared secret of enough bytes!"), "", claims)
		if _, _, err := verifyIDToken(ctx, cache, tok, iss, aud); err == nil || m.count() != 0 {
			t.Fatalf("an HMAC token: %v after %d fetches", err, m.count())
		}
	})
}

// TestVerifyIDTokenUnreadClaims: the profile is read from the userinfo
// endpoint, so the ID token's own copy of it never refuses a sign-in.
func TestVerifyIDTokenUnreadClaims(t *testing.T) {
	const iss, aud = "https://iss.example", "client-1"
	key := testRSAKey(t)
	cache := jwksTestServer(t, rsaJWK("k1", &key.PublicKey))
	for claim, values := range map[string][]any{
		"email_verified": {"true", 1, nil},
		"email":          {[]string{"u@acme.example"}, 7},
		"name":           {map[string]string{"given": "U"}, 7},
	} {
		for _, v := range values {
			tok := signWith(t, jwt.SigningMethodRS256, key, "k1", jwt.MapClaims{
				"iss": iss, "aud": aud, "sub": "sub-1", "exp": time.Now().Add(time.Hour).Unix(), claim: v,
			})
			if got, _, err := verifyIDToken(context.Background(), cache, tok, iss, aud); err != nil || got.Subject != "sub-1" {
				t.Errorf("%s sent as %T: %q, %v", claim, v, got.Subject, err)
			}
		}
	}
}

// TestExactClaimNames: the amr and acr are read by their exact names; a
// claim spelt with another case counts no method.
func TestExactClaimNames(t *testing.T) {
	ctx := context.Background()
	key := testRSAKey(t)
	cache := jwksTestServer(t, rsaJWK("k1", &key.PublicKey))
	claims := jwt.MapClaims{"iss": "https://iss.example", "aud": "client-1", "sub": "s", "exp": time.Now().Add(time.Hour).Unix(), "AMR": []string{"hwk"}, "Acr": "silver"}
	got, _, err := verifyIDToken(ctx, cache, signRS256(t, key, "k1", claims), "https://iss.example", "client-1")
	if err != nil {
		t.Fatal(err)
	}
	if amr, malformed := parseAMR(got.AMR); amr != nil || !malformed {
		t.Fatalf("an amr spelt AMR reads %v, malformed %v", amr, malformed)
	}
	if acr, malformed := parseACR(got.ACR); acr != "" || !malformed {
		t.Fatalf("an acr spelt Acr reads %q, malformed %v", acr, malformed)
	}
}

// TestParseJWKModulusBound: an RSA modulus beyond any issuer's is refused
// before it costs a verification.
func TestParseJWKModulusBound(t *testing.T) {
	huge := base64.RawURLEncoding.EncodeToString(append([]byte{0xff}, make([]byte, maxRSABits/8)...))
	if _, err := parseJWK(jwk{Kty: "RSA", Kid: "k1", N: huge, E: "AQAB"}); err == nil {
		t.Fatalf("a modulus over %d bits was accepted", maxRSABits)
	}
}

// TestJWKSDocumentAsSent: a key set whose keys member is sent twice, or
// spelt with another case, is refused rather than merged; a claim value of
// the wrong type is never quoted in the refusal.
func TestJWKSDocumentAsSent(t *testing.T) {
	ctx := context.Background()
	key := testRSAKey(t)
	k := rsaJWK("k1", &key.PublicKey)
	entry := `{"kty":"RSA","kid":"k1","n":"` + k.N + `","e":"` + k.E + `","use":"enc"}`
	for name, doc := range map[string]string{
		"KeysTwice":   `{"keys":[` + entry + `],"keys":[{"use":"sig"}]}`,
		"KeysSpelled": `{"Keys":[` + strings.Replace(entry, `"use":"enc"`, `"use":"sig"`, 1) + `]}`,
	} {
		t.Run(name, func(t *testing.T) {
			cache, _ := rawJWKSServer(t, doc)
			if e, err := cache.keyFor(ctx, "k1", "RS256"); err == nil {
				t.Fatalf("a set with %s verifies: %+v", name, e)
			}
		})
	}
	t.Run("MalformedClaimNotQuoted", func(t *testing.T) {
		cache := jwksTestServer(t, rsaJWK("k1", &key.PublicKey))
		claims := jwt.MapClaims{"iss": "https://iss.example", "aud": "client-1", "sub": "s", "exp": "canary-exp"}
		_, _, err := verifyIDToken(ctx, cache, signRS256(t, key, "k1", claims), "https://iss.example", "client-1")
		if err == nil || strings.Contains(err.Error(), "canary") || !errors.Is(err, jwt.ErrTokenMalformed) {
			t.Fatalf("a malformed claim: %v", err)
		}
	})
}

// TestJWKSDocumentBounds: a document over the size bound is refused, never
// read as its truncated prefix; a refusal quotes no key value at length.
func TestJWKSDocumentBounds(t *testing.T) {
	ctx := context.Background()
	key := testRSAKey(t)
	k := rsaJWK("k1", &key.PublicKey)
	entry := `{"kty":"RSA","kid":"k1","n":"` + k.N + `","e":"` + k.E + `"}`
	t.Run("OversizeRefused", func(t *testing.T) {
		doc := `{"keys":[` + entry + `]}` + strings.Repeat(" ", jwksMaxBytes)
		cache, _ := rawJWKSServer(t, doc)
		if _, err := cache.keyFor(ctx, "k1", "RS256"); err == nil {
			t.Fatal("a document over the bound was read")
		}
	})
	t.Run("RefusalValuesClipped", func(t *testing.T) {
		// Each value fills the refusal alone, with a rune across the cut.
		long := strings.Repeat("u", clipLen-1) + "\u00e9" + strings.Repeat("u", 120000)
		cut := strings.Repeat("u", clipLen-1) + "\u2026"
		for name, c := range map[string]struct {
			kid, from, to string
			want          error
		}{
			"Use":         {"k1", `"kty":"RSA"`, `"kty":"RSA","use":"` + long + `"`, ErrKeyNotForSignature},
			"KeyType":     {"k1", `"kty":"RSA"`, `"kty":"` + long + `"`, ErrUnsupportedKey},
			"DeclaredAlg": {"k1", `"kty":"RSA"`, `"kty":"RSA","alg":"` + long + `"`, ErrAlgMismatch},
			"KeyID":       {long, `"kid":"k1"`, `"kid":"` + long + `","use":"enc"`, ErrKeyNotForSignature},
		} {
			if !strings.Contains(entry, c.from) {
				t.Fatalf("%s: the fixture holds no %s", name, c.from)
			}
			cache, _ := rawJWKSServer(t, `{"keys":[`+strings.Replace(entry, c.from, c.to, 1)+`]}`)
			_, err := cache.keyFor(ctx, c.kid, "RS256")
			if !errors.Is(err, c.want) || len(err.Error()) > 512 || !strings.Contains(err.Error(), cut) || !utf8.ValidString(err.Error()) {
				t.Errorf("a long %s: %d bytes, %.200q; want %v quoting %q", name, len(err.Error()), err, c.want, cut)
			}
		}
	})
}
