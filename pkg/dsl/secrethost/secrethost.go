// Package secrethost judges a destination against the host lists that scope a secret's egress.
//
// The `hosts:` of a `.bot` secret declaration, a stored secret's or a
// bot-secret binding's `allowed_hosts`, and the egress table of a crossing
// LLM credential all name the hosts a value may be sent to, and every reader
// judges a destination with Match.
//
// A pattern names hosts exactly:
//
//	example.org      — example.org only; never api.example.org
//	*.example.org    — exactly one label under example.org (api.example.org,
//	                   not example.org, not a.b.example.org)
//	**.example.org   — one or more labels under example.org (api.example.org,
//	                   a.b.example.org), never example.org itself
//	192.0.2.1, ::1   — an IP literal, exactly
//
// A subdomain is not the parent domain's owner: user pages, review apps and
// tenant subdomains live under domains whose apex a credential trusts. The
// wildcard is the explicit, greppable opt-in for the subdomains a vendor
// does control; list the apex beside it when both are wanted. The `*.` and
// `**.` forms mirror the sandbox network allowlist's notation
// (pkg/sandbox/netproxy), so one spelling means one thing in both lists.
//
// It is a leaf on purpose: the DSL compiler, the secret stores, the secret
// guard and the sandbox's credential crossing read one rule, and none of
// them may import the others.
package secrethost

import (
	"fmt"
	"net/netip"
	"strings"
)

// Validate reports why pattern is not a usable host pattern, or nil. The
// writers of a host list call it and refuse the entry loudly; Match answers
// false for any pattern it refuses, so an entry that slipped past a writer
// matches nothing rather than something wider than it says.
//
// Refused: an empty entry, a scheme, a path, a port, a wildcard that is not
// a whole leading label (`*`, `**`, `*.`, `a*.example.org`,
// `api.*.example.org`), and a wildcard over a single label (`*.com`,
// `**.org`) — a top-level domain is shared by unrelated owners. There is no
// public-suffix list in this tree, so a two-label public suffix such as
// `*.co.uk` is not detected.
func Validate(pattern string) error {
	p := strings.ToLower(strings.TrimSpace(pattern))
	if p == "" {
		return fmt.Errorf("empty host")
	}
	if strings.Contains(p, "://") || strings.ContainsAny(p, "/?#@\\ \t\n\r\x00%") {
		return fmt.Errorf("%q is not a bare host: drop the scheme, path, credentials and spaces", pattern)
	}
	if _, err := netip.ParseAddr(p); err == nil {
		return nil
	}
	if strings.Contains(p, ":") {
		return fmt.Errorf("%q names a port: a hosts entry names a host, and the port is not part of the match", pattern)
	}
	name, wildcard := splitWildcard(p)
	if strings.Contains(name, "*") {
		return fmt.Errorf("%q: a wildcard is a whole leading label — *.example.org (one label) or **.example.org (any depth)", pattern)
	}
	if err := validHostname(name); err != nil {
		return fmt.Errorf("%q: %w", pattern, err)
	}
	if wildcard != "" {
		if _, err := netip.ParseAddr(name); err == nil {
			return fmt.Errorf("%q: a wildcard covers DNS names, not an IP address", pattern)
		}
		if !strings.Contains(name, ".") {
			return fmt.Errorf("%q covers every host under the top-level domain %q, owned by unrelated parties: name the domain (%s.example.%s)", pattern, name, wildcard, name)
		}
	}
	return nil
}

// ValidateAll checks every entry of a host list and names the first entry it
// refuses, with its index, so the writer's error points at the line to fix.
func ValidateAll(patterns []string) error {
	for i, p := range patterns {
		if err := Validate(p); err != nil {
			return fmt.Errorf("hosts[%d]: %w", i, err)
		}
	}
	return nil
}

// Match reports whether host is one pattern names. Both sides are compared
// in their Canonical form; a pattern Validate refuses matches nothing.
func Match(pattern, host string) bool {
	p := Canonical(pattern)
	h := Canonical(host)
	if p == "" || h == "" || Validate(p) != nil {
		return false
	}
	name, wildcard := splitWildcard(p)
	switch wildcard {
	case "":
		return h == name
	case "*":
		head, ok := strings.CutSuffix(h, "."+name)
		return ok && head != "" && !strings.Contains(head, ".")
	default: // "**"
		head, ok := strings.CutSuffix(h, "."+name)
		return ok && head != "" && !strings.HasPrefix(head, ".") && !strings.HasSuffix(head, ".")
	}
}

// Canonical lowercases a host, strips IPv6 brackets, a trailing :port and a
// trailing dot, so `API.Example.org.:443` and `api.example.org` compare
// equal. The port is not part of a secret's scope.
func Canonical(h string) string {
	h = strings.TrimSpace(strings.ToLower(h))
	if h == "" {
		return ""
	}
	if strings.HasPrefix(h, "[") {
		if i := strings.Index(h, "]"); i >= 0 {
			return h[1:i]
		}
	}
	if i := strings.LastIndexByte(h, ':'); i >= 0 && !strings.Contains(h[:i], ":") {
		h = h[:i]
	}
	return strings.TrimSuffix(h, ".")
}

// splitWildcard separates a leading `*.` or `**.` label from the name it
// covers; a pattern with no leading wildcard answers itself and "".
func splitWildcard(p string) (name, wildcard string) {
	if rest, ok := strings.CutPrefix(p, "**."); ok {
		return rest, "**"
	}
	if rest, ok := strings.CutPrefix(p, "*."); ok {
		return rest, "*"
	}
	return p, ""
}

func validHostname(name string) error {
	if name == "" {
		return fmt.Errorf("a wildcard needs a domain after it")
	}
	if len(name) > 253 {
		return fmt.Errorf("the host exceeds 253 bytes")
	}
	if strings.HasPrefix(name, ".") || strings.HasSuffix(name, ".") || strings.Contains(name, "..") {
		return fmt.Errorf("a host has no empty label")
	}
	for _, label := range strings.Split(name, ".") {
		if len(label) > 63 || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
			return fmt.Errorf("label %q is not a DNS label", label)
		}
		for _, r := range label {
			if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
				return fmt.Errorf("label %q is not a DNS label", label)
			}
		}
	}
	return nil
}

// DenyAll is the host list that admits no destination: its one entry is
// empty, and Match answers false for an empty pattern. It is distinct from
// an empty list, which every reader of a host list takes as "no
// restriction". A narrowing whose result names no host answers DenyAll.
func DenyAll() []string { return []string{""} }

// Intersect answers the host list naming exactly the hosts both lists name:
// a destination matches the result if and only if it matches an entry of a
// AND an entry of b. Entries are compared in their Canonical form, so a
// difference of case, a trailing dot or a port does not separate two
// spellings of one host, and a wildcard keeps the hosts of the other list
// it covers: {forge.example.org} ∩ {*.example.org} is {forge.example.org}.
// An entry Validate refuses matches nothing and contributes nothing.
//
// Both lists are taken as written, an empty one included — it names no
// host, so the result is empty. The caller that reads an empty list as
// "no restriction" decides that BEFORE calling, and answers DenyAll for an
// empty result; Intersect itself never widens either side.
func Intersect(a, b []string) []string {
	var out []string
	seen := map[string]bool{}
	add := func(p string) {
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	for _, ra := range a {
		pa := Canonical(ra)
		if Validate(pa) != nil {
			continue
		}
		for _, rb := range b {
			pb := Canonical(rb)
			if Validate(pb) != nil {
				continue
			}
			switch {
			case covers(pb, pa):
				add(pa)
			case covers(pa, pb):
				add(pb)
			}
		}
	}
	return out
}

// covers reports whether every host pattern p names is also named by q;
// both are valid Canonical patterns. Two patterns of this grammar either
// nest or share no host, so the narrower of a nesting pair is their whole
// intersection.
func covers(q, p string) bool {
	if q == p {
		return true
	}
	pName, pWild := splitWildcard(p)
	if pWild == "" {
		return Match(q, p)
	}
	if _, qWild := splitWildcard(q); qWild == "" {
		return false // a single host never names every host under a wildcard
	}
	// p's hosts are one label under pName (`*.`) or any depth under it
	// (`**.`): q names them all when it names a one-label and — for `**.` —
	// a two-label representative. q's grammar cannot single out a label's
	// spelling, so one representative per depth decides.
	if !Match(q, "x."+pName) {
		return false
	}
	return pWild == "*" || Match(q, "x.x."+pName)
}
