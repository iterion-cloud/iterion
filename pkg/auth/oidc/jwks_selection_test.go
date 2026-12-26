package oidc

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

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
		refused(t, ErrKeyNotForSignature, "RS256", with(func(k *jwk) { k.KeyOps = []string{} }))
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
	for raw, want := range map[string]struct {
		amr       []string
		malformed bool
	}{
		``:                          {nil, false},
		`null`:                      {nil, false},
		`["pwd","mfa","pwd","hwk"]`: {[]string{"hwk", "mfa", "pwd"}, false},
		`"mfa"`:                     {nil, true},
		`[1]`:                       {nil, true},
	} {
		amr, malformed := parseAMR(json.RawMessage(raw))
		if malformed != want.malformed || !slices.Equal(amr, want.amr) {
			t.Errorf("parseAMR(%s) = %v, %v; want %v, %v", raw, amr, malformed, want.amr, want.malformed)
		}
	}
	if acr, malformed := parseACR(json.RawMessage(`"urn:mace:incommon:iap:silver"`)); acr != "urn:mace:incommon:iap:silver" || malformed {
		t.Fatalf("acr %q %v", acr, malformed)
	}
	if acr, malformed := parseACR(json.RawMessage(`{"x":1}`)); acr != "" || !malformed {
		t.Fatalf("a malformed acr reads %q %v", acr, malformed)
	}
}
