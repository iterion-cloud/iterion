package permission

import "strings"

// ScopeInertness is why a rule's scope meets no candidate the gate offers a
// call of its tool on the side the predicate reads: the OPENING side of an
// allow (#4660 — the spelling reads as a grant and opens nothing, silently,
// under whatever arms the gate), the closing side of a deny or an ask
// (#4687 — it reads as a bound and bites nothing). Each value names one
// misspelling of a dimension; the compiler's C363 and C364 carry the hint
// that spells it right.
type ScopeInertness int

const (
	// ScopeOpens claims nothing: some call can meet the scope — or the row
	// names no single family to judge (a tool glob, a class), or its
	// family's scope is read as text, where anything can be met.
	ScopeOpens ScopeInertness = iota
	// ScopeQuoted: the scope begins or ends with a quote, on a tool whose
	// candidates are paths, hosts, URLs or `k=v` arguments. A rule's text is
	// matched as written, and no such candidate begins or ends with a quote:
	// the quotes are part of the pattern. A quote INSIDE the scope is a
	// name's character — `Read(say'hi.md)` opens the file so named — and
	// names nothing.
	ScopeQuoted
	// ScopeAlienDimension: `path:` — a search's root — on a tool that
	// offers no such dimension, `domain:` — a fetched URL's host — off
	// WebFetch, or naming no host on it.
	ScopeAlienDimension
	// ScopeHostWithPath: a WebFetch scope naming a host and spelling a
	// path, a query or a fragment after it. A host has none.
	ScopeHostWithPath
	// ScopeHostSpelledOtherwise: a WebFetch host spelled otherwise than the
	// fetcher reads it — in upper case, in Unicode, as an address in a
	// spelling the URL serialises another way, with a userinfo before it or
	// a percent-encoding net/url decodes or refuses. The opening side offers
	// a host as the fetcher reads it, and never this spelling; the closing side offers
	// it besides as the URL spells it — where net/url keeps the spelling as
	// the URL's host, which RuleScopeBitesNothing reads.
	ScopeHostSpelledOtherwise
	// ScopeHostRefused: a WebFetch host the fetcher refuses — a port that is
	// no number, a character no domain may hold. No call's host reads as it.
	ScopeHostRefused
	// ScopeBareOnJoinedArguments: a scope naming no `name=value` on a tool
	// the gate reads through its joined arguments.
	ScopeBareOnJoinedArguments
)

// InertScope is what RuleScopeOpensNothing or RuleScopeBitesNothing found in
// one rule: why the scope opens nothing, or bites nothing, the scope as its
// author spelled it, and — where one spelling is the fix — that spelling, as
// the gate reads it. Tool is the row's tool as the gate names it,
// lower-cased, and Joined says its call is read through the joined
// `name=value` arguments (an MCP row): the words that remedy the scope are
// the family's.
type InertScope struct {
	Why    ScopeInertness
	Scope  string
	Fix    string
	Tool   string
	Joined bool
	// Climbs: the path the scope names spells a climb. No fix is handed
	// back then — the fix of one misspelling is never another's — and the
	// compiler carries the climb's remedy itself (C362 does not read a climb
	// behind a `path:` it does not read as a path). Set by the opening
	// predicate alone: the closing side reads a path as sent, climb
	// included, so there the scope without its `path:` is the fix.
	Climbs bool
	// HostInPart: the scope without the quotes at its ends spells a WebFetch
	// host only in part — a wildcard in it. No fix is handed back then
	// either: a partial host is never read whole, honoured or dead, so no
	// spelling of it is vouched for — and C363 and C364 offer the scope
	// without its quotes nowhere but as a fix or a climb.
	HostInPart bool
	// HostRefused: the scope without its quotes names a WebFetch host the
	// fetcher refuses — a port that is no number, a character no domain may
	// hold. Set by the closing predicate alone: there such a host is not
	// named again (every unread URL meets it), so no spelling of it is
	// handed back either, and the words name the refusal.
	HostRefused bool
	// Listing: the scope names a tree behind a `path:` on an MCP tool, and a
	// call rooted at or above the tree is bitten all the same, through the
	// containment of #3086 — a path under the tree is not. Set by the closing
	// predicate alone, so that its words say what the row still bites.
	Listing bool
}

// RuleScopeOpensNothing reports whether an allow rule's argument scope is a
// spelling the opening side offers no candidate of its tool but one that
// repeats the misspelling: it reads as a grant and opens nothing an author
// means to open (#4660). It is C362's twin — that one names a scope spelled
// with a climb, this one a scope that opens nothing with or without one —
// and shares its contract:
//
//   - the verdict is the gate's own: it parses with the rule grammar
//     Evaluate matches with and reads each family the way summarize offers
//     its candidates (openingRead), a host through the fetcher's own reader
//     (readFetchURL), so it has no semantics of its own to keep in step.
//     TestRuleScopeOpensNothingAgreesWithTheGate runs the real gate under
//     every row;
//   - a rule the gate HONOURS is never named, and a Fix is a spelling the
//     gate honours — or one that is named again, one misspelling at a time.
//     A Fix is never a climb: Climbs says when the path the scope names
//     spells one, and none is handed back then. Where no spelling is the
//     fix, none is handed back, and the compiler's words offer the scope
//     without its quotes nowhere but as a fix or a climb: HostInPart says
//     when that scope spells a WebFetch host only in part — a partial host
//     is never read whole, honoured or dead —, and an empty scope is the
//     other;
//   - the limits, stated, each pinned by TestTheStatedLimits — a row is
//     named although a call that repeats its own misspelling meets it: a
//     quote at an END of the scope is read as a quoting mark (a file named
//     `'notes`, a value `"b"`); a scope naming a dimension on a path tool is
//     read as one (a file whose path begins as the scope does: `path:…`,
//     `domain:…`); a bare scope on a k=v tool whose literal is no
//     identifier (an argument named `git push`); a bare prefix idiom on
//     WebFetch whose prefix is a readable scheme's in another case
//     (`WebFetch(H:*)`, met by the URL `HTTP://example.com/x` as sent). No path,
//     host, URL or argument an author means to open is named;
//   - a scope read as TEXT is never named — a shell command, a search's
//     whole scope, PATTERN and `domain:` alike: whatever it holds can be
//     met; nor is a scope that names no dimension and no host: a URL
//     (`https://e.com/**`, the URL as sent is a candidate), a text with
//     another scheme (`ftp://e.com/f`, exact: met as sent by a call that
//     carries it — the same text as a pattern is named, for no list carries
//     it but the exact one), an exact scope on a path tool
//     (`Read(path:notes:today.md)` may
//     name a file), a quote inside a value (`Read(say'hi.md)` is the file so
//     named), a prefix idiom whose prefix names no dimension
//     (`WebFetch(path:*)` compiles to `^path`, and opens path.to);
//   - a host with a wildcard in it is judged on its case alone — a partial
//     host is never read whole, so `WebFetch(domain:e.com:port*)` opens
//     nothing and is not named; quoted, it is named for its quote alone,
//     and nothing is handed back as its fix;
//   - a bare tool row, a class row and a tool glob that names no single
//     family are not this predicate's; an unbounded scope (`Read(**)`,
//     `WebFetch(:*)`) and the prefix idiom with no prefix name no literal,
//     so none is named.
//
// The closing verdicts are not read here: a deny or an ask meets more
// candidates than an allow (every path of the call, folded spellings, a tree
// a search rooted above walks), so a scope inert on the opening side can
// still bite on the closing one. They are RuleScopeBitesNothing's; the
// compiler feeds this predicate allow rows alone.
func RuleScopeOpensNothing(rawRule string) (InertScope, bool) {
	r, err := parseRule(rawRule)
	if err != nil || r.argRe == nil || r.class != "" {
		return InertScope{}, false
	}
	canon, read, ok := openingFamily(r)
	if !ok {
		return InertScope{}, false
	}
	scope := r.scope
	found := func(why ScopeInertness, fix string) (InertScope, bool) {
		return InertScope{Why: why, Scope: scope, Fix: fix, Tool: canon, Joined: read == joinedRead}, true
	}
	climbs := func(why ScopeInertness) (InertScope, bool) {
		inert, _ := found(why, "")
		inert.Climbs = true
		return inert, true
	}
	// A quote at an end of the scope is a quoting mark: the scope without
	// the quotes is the fix — unless it spells a climb, as the gate reads
	// one on the family (a token of a join that carries no `=` continues the
	// value before it), or a host only in part: no spelling of that is
	// vouched for — said as HostInPart, so that the compiler's words do not
	// offer it. (An MCP tool glob names no canonical tool; the gate reads its
	// scope as the join all the same, which is what an empty name reads as.)
	quoted := func() (InertScope, bool) {
		unquoted := unquoteScope(scope)
		if scopeClimbsOn(canon, unquoted) {
			return climbs(ScopeQuoted)
		}
		if canon == "webfetch" && hostInPart(unquoted) {
			inert, _ := found(ScopeQuoted, "")
			inert.HostInPart = true
			return inert, true
		}
		return found(ScopeQuoted, unquoted)
	}
	prefixIdiom := strings.HasSuffix(scope, ":*")
	switch read {
	case opaqueRead, searchRead:
		// A search's bare scope is its PATTERN, read as text — `domain:`
		// spelled or not: whatever it holds can be met.
		return InertScope{}, false
	case joinedRead:
		if quotingQuote(scope) {
			return quoted()
		}
		if !prefixIdiom {
			if rest, ok := strings.CutPrefix(scope, "path:"); ok {
				switch {
				case rest == "": // `path:` names no path, and no argument
					return found(ScopeAlienDimension, "")
				case pathClimbs(rest):
					return climbs(ScopeAlienDimension)
				}
				return found(ScopeAlienDimension, "path="+rest)
			}
			if strings.HasPrefix(scope, "domain:") {
				return found(ScopeAlienDimension, "")
			}
		}
		if scopeNamesNoArgument(scope) {
			return found(ScopeBareOnJoinedArguments, "")
		}
		return InertScope{}, false
	}
	// rootedRead: the path tools and WebFetch.
	if quotingQuote(scope) {
		return quoted()
	}
	// An exact scope, and the prefix idiom, name no dimension on a path
	// tool: a file's name may carry a colon (`Read(path:notes:today.md)`),
	// and the idiom compiles to `^X`, a prefix of a path. A fetched URL has
	// no file names: an exact scope is read there, and its idiom is read as
	// a dimension only when the prefix itself carries one — `WebFetch(path:*)`
	// compiles to `^path`, and opens path.to.
	idiomNamesDimension := !prefixIdiom || strings.ContainsAny(strings.TrimSuffix(scope, ":*"), `:/`)
	if idiomNamesDimension && (canon == "webfetch" || !r.literalArg) {
		switch {
		case strings.HasPrefix(scope, "domain:") && canon != "webfetch":
			return found(ScopeAlienDimension, "")
		case strings.HasPrefix(scope, "path:"):
			if canon == "webfetch" {
				return found(ScopeAlienDimension, "")
			}
			path := strings.TrimPrefix(scope, "path:")
			if prefixIdiom && strings.Contains(strings.TrimSuffix(path, ":*"), "*") {
				path = strings.TrimSuffix(path, ":*") // the idiom's tail over the author's own glob is no idiom
			}
			if pathClimbs(path) {
				return climbs(ScopeAlienDimension)
			}
			return found(ScopeAlienDimension, path)
		}
	}
	if canon != "webfetch" {
		return InertScope{}, false
	}
	return webFetchScopeInert(scope, r.literalArg, found)
}

// quotingQuote reports whether a quote stands at an end of the scope, where
// a quoting mark stands: first — the backslashes the DSL's string keeps
// before it aside — or last. One inside the scope belongs to a name.
func quotingQuote(scope string) bool {
	first := strings.TrimLeft(scope, `\`)
	return strings.HasPrefix(first, `"`) || strings.HasPrefix(first, "'") ||
		strings.HasSuffix(scope, `"`) || strings.HasSuffix(scope, "'")
}

// unquoteScope takes the quotes off a scope — and the backslashes the DSL's
// string keeps before them, so a rule written `Read(\"shared/**\")` is
// handed back the scope the gate reads: `shared/**`.
func unquoteScope(scope string) string {
	return strings.NewReplacer(`\"`, "", `\'`, "", `"`, "", `'`, "").Replace(scope)
}

// webFetchScopeInert reads a WebFetch scope against what fetchCandidates
// offers a pattern: a host — `domain:<host>` and bare — as the fetcher reads
// it, and an http(s) URL as sent. A scope that is a URL is not this
// predicate's, whatever its case. A text carrying another scheme is met as
// sent by a call that carries it — exact, it is not named; as a pattern it
// opens nothing, for the exact list alone carries a text the fetcher does
// not read. A URL written inside `domain:`, a `domain:` naming no host, and a
// host scope that spells what no host carries — a path, a query, a
// fragment —, that the fetcher reads under another spelling, or that the
// fetcher refuses, opens nothing. A host with a wildcard in it is judged on
// its case alone: a partial host is never read whole.
func webFetchScopeInert(scope string, exact bool, found func(ScopeInertness, string) (InertScope, bool)) (InertScope, bool) {
	prefix, rest := "", scope
	if h, ok := strings.CutPrefix(scope, "domain:"); ok {
		prefix, rest = "domain:", h
	} else if _, reads := readFetchURL(strings.ReplaceAll(scope, "*", "x")); reads {
		return InertScope{}, false
	}
	if prefix != "" && rest == "" {
		return found(ScopeAlienDimension, "") // `domain:` names no host, and no candidate equals it
	}
	host, tail := rest, ""
	if i := strings.IndexAny(rest, `/\?#`); i >= 0 {
		host, tail = rest[:i], rest[i:]
	}
	if namesAScheme(host, tail) {
		switch aURL := strings.HasSuffix(host, ":") && strings.HasPrefix(tail, "//"); {
		case prefix == "" && exact:
			return InertScope{}, false // a URL or a text of a scheme the gate does not read, met as sent
		case aURL:
			return found(ScopeHostWithPath, "") // a URL written inside the host's dimension — or a pattern over a URL: the exact list alone carries its text
		}
		// Otherwise a host whose port is no number: read below as one.
	}
	switch {
	case host == "":
		if tail == "" || strings.HasPrefix(tail, "//") && exact {
			return InertScope{}, false // nothing to read, or a URL written without its scheme, met as sent
		}
		return found(ScopeHostWithPath, "") // a path alone
	case tail != "":
		fix := ""
		if h := hostAsRead(host); prefix != "" && h != "" {
			fix = prefix + h
		}
		return found(ScopeHostWithPath, fix)
	case strings.Contains(host, "*"):
		return wildHostInert(prefix, host, found)
	}
	asRead := hostAsRead(host)
	switch {
	case asRead == "":
		return found(ScopeHostRefused, "")
	case asRead != host:
		return found(ScopeHostSpelledOtherwise, prefix+asRead)
	}
	return InertScope{}, false
}

// wildHostInert reads a host scope with a wildcard in it. Only the case of
// the text before the wildcard is judged: a partial host cannot be read
// whole, and a fetcher folds a host's case before it maps it. The fix
// lower-cases that text when case is all the fetcher would change in it.
func wildHostInert(prefix, host string, found func(ScopeInertness, string) (InertScope, bool)) (InertScope, bool) {
	literal, wild := host, ""
	if i := strings.IndexByte(host, '*'); i >= 0 {
		literal, wild = host[:i], host[i:] // the wildcard and all it stands for
	}
	lower := strings.ToLower(literal)
	if lower == literal {
		return InertScope{}, false
	}
	// The wildcard may extend a port the text leaves empty (`E.com:*`
	// opens `e.com:8443`): the reading without it is still the fix.
	if read := hostAsRead(lower); read == lower || read == strings.TrimSuffix(lower, ":") {
		return found(ScopeHostSpelledOtherwise, prefix+read+wild)
	}
	return found(ScopeHostSpelledOtherwise, "")
}

// hostAsRead is a host spelled as the gate offers it — the reading
// readFetchURL gives the host of a URL made of it: lower-cased, mapped
// through IDNA, an address serialised the way the URL standard does. "" when
// the fetcher refuses it.
func hostAsRead(host string) string {
	if host == "" {
		return ""
	}
	f, ok := readFetchURL("https://" + host)
	if !ok {
		return ""
	}
	return f.host()
}

// hostInPart reports whether a WebFetch scope spells a host only in part: a
// wildcard inside the host, before any path, query or fragment. The gate
// offers a host as the fetcher reads it, and a partial host is never read
// whole — no one spelling of such a scope is the gate's.
func hostInPart(scope string) bool {
	host := strings.TrimPrefix(scope, "domain:")
	if i := strings.IndexAny(host, `/\?#`); i >= 0 {
		host = host[:i]
	}
	return strings.Contains(host, "*")
}

// namesAScheme reports whether a WebFetch scope's host text reads as a URL's
// scheme rather than as a host: `ftp:` before `//e.com/f`, `data:` before
// `text/plain`. A host keeps at most one colon, its port's: `e.com:8443`,
// `e.com:` (no port).
func namesAScheme(host, tail string) bool {
	colon := strings.IndexByte(host, ':')
	if colon <= 0 || host[0] == '[' || !validURLScheme(host[:colon]) {
		return false
	}
	after := host[colon+1:]
	if after == "" {
		return strings.HasPrefix(tail, "//") // `https://e.com/x`: a scheme, not a host with no port
	}
	for i := 0; i < len(after); i++ {
		if after[i] < '0' || after[i] > '9' {
			return true
		}
	}
	return false
}

// scopeNamesNoArgument reports whether a scope on the k=v family names no
// `name=value`. The join is `name=value` tokens, so a scope that can meet
// one starts with a NAME (an exact scope: equals one), and a name is an
// identifier — letters, digits, `_` and `-`. A scope holding `=` names one; a
// literal that is no identifier names none (`sub/shared/**`, `git push:*`);
// a wildcard-led scope (`**/*.md`) needs no name to match. The empty scope
// names the empty join, which a call with no argument offers.
func scopeNamesNoArgument(scope string) bool {
	if scope == "" {
		return false
	}
	if strings.Contains(scope, "=") {
		return false
	}
	var literal string
	switch {
	case strings.HasSuffix(scope, ":*"):
		literal = strings.TrimSuffix(scope, ":*") // the prefix idiom: `^name`, met by `name=…`
	case strings.Contains(scope, "*"):
		literal, _, _ = strings.Cut(scope, "*")
	default:
		return true // an exact scope is compared whole, and every join holds `=`
	}
	// An empty literal (a wildcard-led scope) holds no such character.
	return strings.ContainsFunc(literal, func(r rune) bool {
		return !isIdentifierByte(r)
	})
}

// isIdentifierByte reports whether a rune may stand in an argument's NAME:
// a letter, a digit, `_` or `-`.
func isIdentifierByte(r rune) bool {
	return 'a' <= r && r <= 'z' || 'A' <= r && r <= 'Z' || '0' <= r && r <= '9' || r == '_' || r == '-'
}

// openingFamily names the family a rule's tool is read as on the opening
// side, and how its scope is read. A tool glob names no single family —
// except an MCP one, which the opening side reads through the generic join
// whichever tool it is (the limit TestScopeClimbsLeftUnnamed pins for the
// others).
func openingFamily(r rule) (canon string, read openingRead, ok bool) {
	if r.toolRe != nil {
		if _, mcp := mcpMatchKey(r.tool); !mcp {
			return "", 0, false
		}
		return "", joinedRead, true
	}
	return r.tool, openingReadOf(r.tool), true
}
