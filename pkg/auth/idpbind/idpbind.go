// Package idpbind holds the identity-provider binding a flagged provider's
// trust stands on (ADR-191 §6): the five components a discovery or the
// provider's configuration names, whether a discovery document supplied the
// JWKS component, and the digest that names the whole.
//
// It imports the standard library only. pkg/auth/mfa carries a binding on
// every trust record and every proof, and the OIDC connector, which observes
// bindings, would drag its network and store dependencies into everything
// that imports mfa (TestIdPBindIsALeaf).
package idpbind

import (
	"crypto/sha512"
	"encoding/binary"
	"encoding/hex"
	"strings"
)

// Binding is what a provider's trust is bound to. The zero value is
// unbound. Issuer is always in the Issuer form; the other URL components are
// in the Canonical form.
type Binding struct {
	Issuer    string `bson:"issuer,omitempty" json:"issuer,omitempty"`
	Discovery string `bson:"discovery,omitempty" json:"discovery,omitempty"`
	JWKS      string `bson:"jwks,omitempty" json:"jwks,omitempty"`
	ClientID  string `bson:"client_id,omitempty" json:"client_id,omitempty"`
	// Claims names the claim mapping the connector applies to the token.
	Claims string `bson:"claims,omitempty" json:"claims,omitempty"`
	// JWKSObserved holds only when a discovery document supplied the JWKS
	// component. A document without a jwks_uri is observed as "" with the
	// bit set, which differs from a JWKS never observed.
	JWKSObserved bool `bson:"jwks_observed,omitempty" json:"jwks_observed,omitempty"`
}

// Bound reports whether b names anything.
func (b Binding) Bound() bool { return b != Binding{} }

// Config is the part of b the provider's configuration names, without what
// only a discovery observes: the JWKS component blanked and the bit cleared.
func (b Binding) Config() Binding {
	b.JWKS = ""
	b.JWKSObserved = false
	return b
}

// digestLabel separates this digest from any other SHA-384 of the same
// components.
const digestLabel = "iterion/idp-binding/v1"

// Digest names b: "sha384:" and the hex SHA-384 of the label, the five
// components each prefixed by its length, and the observed bit. The length
// prefixes keep ("ab", "c") apart from ("a", "bc"). An unbound binding has no
// digest.
func (b Binding) Digest() string {
	if !b.Bound() {
		return ""
	}
	h := sha512.New384()
	var n [8]byte
	for _, part := range []string{digestLabel, b.Issuer, b.Discovery, b.JWKS, b.ClientID, b.Claims} {
		binary.BigEndian.PutUint64(n[:], uint64(len(part)))
		h.Write(n[:])
		h.Write([]byte(part))
	}
	if b.JWKSObserved {
		h.Write([]byte{1})
	} else {
		h.Write([]byte{0})
	}
	return "sha384:" + hex.EncodeToString(h.Sum(nil))
}

// Canonical lowercases raw's scheme and host and drops the scheme's default
// port; userinfo, the path, the query and the fragment stay byte for byte.
// Only ASCII letters are lowercased: a Unicode case mapping folds distinct
// hosts into one (U+0130 lowers to "i", while an HTTP client dials the
// IDNA form), so two places would share one binding. A value without a
// scheme is returned unchanged.
func Canonical(raw string) string {
	scheme, rest, ok := strings.Cut(raw, "://")
	if !ok || scheme == "" {
		return raw
	}
	authority, tail := rest, ""
	if i := strings.IndexAny(rest, "/?#"); i >= 0 {
		authority, tail = rest[:i], rest[i:]
	}
	userinfo, host := "", authority
	if i := strings.LastIndexByte(authority, '@'); i >= 0 {
		userinfo, host = authority[:i+1], authority[i+1:]
	}
	// An IPv6 zone identifier ("[fe80::1%25lo]") names an interface, whose
	// name is case-sensitive: it stays byte for byte.
	zone := ""
	if strings.HasPrefix(host, "[") {
		if i := strings.Index(host, "%"); i >= 0 {
			if j := strings.LastIndexByte(host, ']'); j > i {
				host, zone = host[:i]+host[j:], host[i:j]
			}
		}
	}
	scheme, host = LowerASCII(scheme), LowerASCII(host)
	if zone != "" {
		j := strings.LastIndexByte(host, ']')
		host = host[:j] + zone + host[j:]
	}
	switch scheme {
	case "https":
		host = strings.TrimSuffix(host, ":443")
	case "http":
		host = strings.TrimSuffix(host, ":80")
	}
	return scheme + "://" + userinfo + host + tail
}

// LowerASCII lowercases the ASCII letters of s and leaves every other byte
// as it is.
func LowerASCII(s string) string {
	b := []byte(s)
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + ('a' - 'A')
		}
	}
	return string(b)
}

// Issuer is the one bound form of an issuer: Canonical with every trailing
// "/" trimmed, as the frozen model compares issuers (rstrip("/")).
func Issuer(raw string) string { return strings.TrimRight(Canonical(raw), "/") }
