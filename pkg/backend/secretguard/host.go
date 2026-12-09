package secretguard

import (
	"math"
	"strings"

	"github.com/SocialGouv/iterion/pkg/dsl/secrethost"
	"github.com/SocialGouv/iterion/pkg/dsl/secretsink"
)

// MaterializeForHost is MaterializeForHostWithin unbounded: the
// convenience for callers that do not hold the result in memory. The proxy,
// which holds every substitution, uses the bounded call.
func (g *Guard) MaterializeForHost(s, host string) string {
	out, _ := g.MaterializeForHostWithin(s, host, math.MaxInt)
	return out
}

// MaterializeForHostWithin swaps secret placeholders for their real values,
// but ONLY for secrets whose Hosts permit `host` (empty Hosts = any host)
// and whose Sinks grant `egress` (empty Sinks = every sink). This is the
// egress-substitution half of Layer 2 (Deno-style host scoping): a
// placeholder destined for a host the secret isn't scoped to, or of a secret
// its declaration keeps off the wire, is left untouched, so it never
// resolves there.
//
// The caller holds the result in memory, so it is bounded: a result longer
// than limit bytes is refused (s returned as given, false). A placeholder
// expands to its value, so a short input can stand for a long result — the
// length is computed before each substitution allocates it. Nil-safe.
func (g *Guard) MaterializeForHostWithin(s, host string, limit int) (string, bool) {
	if len(s) > limit {
		return s, false
	}
	st := g.load()
	if st == nil || s == "" {
		return s, true
	}
	in := s
	host = secrethost.Canonical(host)
	// The secrets that shrink go first, so the room they free is available
	// to the ones that grow: the verdict is the result's length, never the
	// order two substitutions happen to be declared in.
	for _, grows := range [2]bool{false, true} {
		for _, sec := range st.secrets {
			if sec.RedactOnly || grows != (len(sec.Value) > len(sec.Placeholder)) || !hostAllowed(sec.Hosts, host) || !secretsink.Grants(sec.Sinks, secretsink.Egress) {
				continue
			}
			// A value may carry another secret's placeholder, so the count
			// is taken on the current text, right before its substitution.
			n := strings.Count(s, sec.Placeholder)
			if n == 0 {
				continue
			}
			if grow := len(sec.Value) - len(sec.Placeholder); grow > 0 && n > (limit-len(s))/grow {
				return in, false
			}
			s = strings.ReplaceAll(s, sec.Placeholder, sec.Value)
		}
	}
	return s, true
}

// ExfiltratesTo reports whether s carries a real secret value (in any
// encoding) whose Hosts do NOT permit `host` — a secret leaving toward
// an unapproved destination. This is the deterministic egress DLP gate
// (Layer 2): it fires only on values we are certain about and only when
// the destination is out of scope, so legitimate use toward an approved
// host is never blocked. Nil-safe.
func (g *Guard) ExfiltratesTo(s, host string) bool {
	st := g.load()
	if st == nil || s == "" {
		return false
	}
	// Fast path: the precompiled matcher spans every encoding of every
	// known secret. No match → no secret value is present at all, so
	// nothing can be exfiltrating — skip the per-secret/per-encoding scan
	// (this is the common case on the proxy hot path).
	if st.matcher == nil || !st.matcher.MatchString(s) {
		return false
	}
	host = secrethost.Canonical(host)
	for i, sec := range st.secrets {
		if hostAllowed(sec.Hosts, host) {
			continue // this destination is approved for this secret
		}
		for _, enc := range st.encodings[i] {
			if strings.Contains(s, enc) {
				return true
			}
		}
	}
	return false
}

// HostAllowed reports whether host (any case, with or without a port) is
// permitted by the egress host list hosts, under the rule the guard applies
// to every secret (secrethost.Match): an empty list permits every host, a
// plain pattern matches the host exactly, and only an explicit wildcard
// reaches a subdomain.
func HostAllowed(hosts []string, host string) bool {
	return hostAllowed(hosts, secrethost.Canonical(host))
}

// hostAllowed reports whether host is permitted by a secret's Hosts
// list. An empty list means "no restriction" (allowed everywhere). Each
// entry names hosts exactly (secrethost.Match): "github.com" does not
// permit "api.github.com"; "*.github.com" does, and not "github.com".
func hostAllowed(hosts []string, host string) bool {
	if len(hosts) == 0 {
		return true
	}
	for _, h := range hosts {
		if secrethost.Match(h, host) {
			return true
		}
	}
	return false
}
