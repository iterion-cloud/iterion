package permission

import (
	"net/url"
	"strings"
	"unicode"
)

// RuleScopeBitesNothing reports whether a deny or an ask rule's argument
// scope is a spelling the closing side offers no candidate of its tool but
// one that repeats the misspelling: the row reads as a bound and bites
// nothing an author means to refuse or to pause (#4687). It is
// RuleScopeOpensNothing's twin — that one reads the opening side for an
// allow, this one the closing side for the two closing kinds — and shares
// its contract:
//
//   - the verdict is the gate's own: it parses with the rule grammar
//     Evaluate matches with and reads each family the way denyCandidates
//     offers its candidates — every path of the call, folded spellings, the
//     tree a listing walks (searchTreeContainment, read here off the rule's
//     own treeRoot) — and a host through the fetcher's own reader
//     (readFetchURL), so it has no semantics of its own to keep in step.
//     TestRuleScopeBitesNothingAgreesWithTheGate runs the real gate under
//     every row, on the deny verdict and on the ask verdict;
//   - a rule the gate BITES is never named, and a Fix is a spelling the gate
//     bites — or one that is named again, one misspelling at a time. A climb
//     is no bar on this side — the closing side reads a path as sent, so
//     `Read(../shared/**)` refuses `../shared/secret.md` — and the scope
//     without its `path:` is handed back, climb and all: Climbs is never set
//     here. HostInPart keeps its meaning: a partial host is never read
//     whole, honoured or dead, and no spelling of it is vouched for. Nor is
//     one for a host the fetcher refuses, said as HostRefused: such a host
//     is not named again on this side, so the scope without its quotes would
//     be a second dead spelling;
//   - the closing side is not the opening one read twice: it reads more, and
//     a row the opening predicate names is often one the gate bites here.
//     None of these is named: a bare scope on an MCP tool that spells a
//     path (`notes.md`, `sub/shared/**`, a climb bare) meets the plain
//     spellings of a path key — and a bare tree bites through the
//     containment every call that names no path, whose root is the agent's
//     directory; `path:` naming a tree on the listing tool or on a search
//     (`LS(path:sub/shared/**)`) bites the listing rooted at or above the
//     tree through the containment; a WebFetch host spelled otherwise than
//     the fetcher reads it (`WebFetch(domain:E.com)`) bites the URL that
//     spells it so, for the closing side offers the URL as sent, where
//     net/url keeps the spelling as the URL's host; a host it never keeps
//     so — a userinfo before it, a percent-encoding it decodes or refuses
//     (`WebFetch(domain:user@e.com)`) — bites no readable call, and is
//     named, as on the opening side; one the fetcher refuses
//     (`WebFetch(domain:e.com:port)`) bites every unread URL, as every
//     scoped closing rule does; a host with a wildcard in it is judged on
//     its case alone here too, so `WebFetch(domain:user@e.com*)` bites no
//     readable call and is named nowhere;
//   - the limits, stated, each pinned by TestTheClosingSideStatedLimits — a
//     row is named although a call that repeats its own misspelling meets
//     it, as on the opening side (a file whose path opens and closes on a
//     quote, one whose path begins as the scope does, a value carrying its
//     own quotes, an argument named `git push`); on an MCP tool a bare
//     scope whose literal holds whitespace is read as a command's text and
//     is named although a path spelled as its prefix meets it
//     (`git push:*`) — the closing side offers a path's spellings plainly,
//     and whitespace is what tells a command's words from a path an author
//     writes —, and `path:` naming a tree there (`path:sub/shared/**`) is
//     named although a call rooted at or above the tree is bitten — a path
//     under the tree is not —, and Listing says so;
//   - never total on WebFetch: a URL the gate cannot read is met by every
//     scoped closing rule, a named one included. The claim of a named
//     WebFetch row is that it bites no READABLE call, and the compiler's
//     words say so;
//   - a scope read as TEXT is never named — a shell command, a search's
//     whole scope, PATTERN and `domain:` alike: a search's candidates carry
//     its root under `path:` too, so `path:` is no alien dimension there;
//     nor one the gate meets as sent — a URL, whatever its case; nor a bare
//     tool row, a class row, a tool glob that names no single family, an
//     unbounded scope (`Read(**)`, `WebFetch(:*)`) or the prefix idiom with
//     no prefix.
//
// The opening verdicts are not read here: they are RuleScopeOpensNothing's.
// The compiler feeds this predicate the deny and the ask rows alone.
func RuleScopeBitesNothing(rawRule string) (InertScope, bool) {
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
	// A quote at an end of the scope is a quoting mark, and the scope without
	// the quotes is the fix — a climb included, for the closing side reads a
	// path as sent — unless it spells a host only in part or one the fetcher
	// refuses: no spelling of either is vouched for, said as HostInPart and
	// HostRefused.
	quoted := func() (InertScope, bool) {
		unquoted := unquoteScope(scope)
		if canon == "webfetch" {
			if hostInPart(unquoted) {
				inert, _ := found(ScopeQuoted, "")
				inert.HostInPart = true
				return inert, true
			}
			if refused, ok := webFetchScopeInert(unquoted, r.literalArg, whyAlone); ok && refused.Why == ScopeHostRefused {
				inert, _ := found(ScopeQuoted, "")
				inert.HostRefused = true
				return inert, true
			}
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
		if rest, ok := strings.CutPrefix(scope, "path:"); ok {
			// `path:` names a search's root, the prefix idiom spelled over it
			// or not: `path:cmd_:*` means the values of `path` that begin
			// with `cmd_`, and names no `name=value` the gate reads.
			value := strings.TrimSuffix(rest, ":*") // the idiom's value, its tail over the author's own glob cut
			switch {
			case prefixIdiom && strings.TrimSuffix(scope, ":*") == "path":
				return InertScope{}, false // `path:*` compiles to `^path`, and meets every `path=…` join
			case !prefixIdiom && rest == "":
				return found(ScopeAlienDimension, "") // `path:` names no path, and no argument
			case prefixIdiom && strings.Contains(value, "*"):
				rest = value // the idiom's tail over the author's own glob is no idiom
			}
			inert, _ := found(ScopeAlienDimension, "path="+rest)
			inert.Listing = r.treeRoot != "" // a call rooted at or above the tree is bitten all the same
			return inert, true
		}
		if _, isDomain := strings.CutPrefix(scope, "domain:"); isDomain {
			if prefixIdiom && strings.TrimSuffix(scope, ":*") == "domain" {
				return InertScope{}, false // `domain:*` compiles to `^domain`, and meets a `domain=…` join
			}
			return found(ScopeAlienDimension, "")
		}
		if scopeNamesNoArgument(scope) && scopeNamesACommand(scope) && r.treeRoot == "" {
			// A bare tree on a tree-reading tool bites through the containment
			// — the call that names no path included, whose root is the
			// agent's directory —, whitespace or not.
			return found(ScopeBareOnJoinedArguments, "")
		}
		return InertScope{}, false
	}
	// rootedRead: the path tools and WebFetch.
	if quotingQuote(scope) {
		return quoted()
	}
	// An exact scope, and the prefix idiom, name no dimension on a path
	// tool: a file's name may carry a colon (`Read(path:notes:today.md)`).
	idiomNamesDimension := !prefixIdiom || strings.ContainsAny(strings.TrimSuffix(scope, ":*"), `:/`)
	if idiomNamesDimension && (canon == "webfetch" || !r.literalArg) {
		switch {
		case strings.HasPrefix(scope, "domain:") && canon != "webfetch":
			return found(ScopeAlienDimension, "")
		case strings.HasPrefix(scope, "path:"):
			if canon == "webfetch" {
				return found(ScopeAlienDimension, "")
			}
			if readsADirectoryTree(canon) && r.treeRoot != "" {
				return InertScope{}, false // a listing rooted at or above the tree is bitten through the containment
			}
			path := strings.TrimPrefix(scope, "path:")
			if prefixIdiom && strings.Contains(strings.TrimSuffix(path, ":*"), "*") {
				path = strings.TrimSuffix(path, ":*") // the idiom's tail over the author's own glob is no idiom
			}
			return found(ScopeAlienDimension, path)
		}
	}
	if canon != "webfetch" {
		return InertScope{}, false
	}
	inert, named := webFetchScopeInert(scope, r.literalArg, found)
	switch {
	case inert.Why == ScopeHostRefused:
		// A URL the fetcher refuses is met by every scoped closing rule, this
		// one included: the calls that spell the host are bitten.
		return InertScope{}, false
	case inert.Why == ScopeHostSpelledOtherwise && offeredAsSent(strings.TrimPrefix(inert.Scope, "domain:")):
		// The closing side offers the URL as sent, the host as its author
		// spelled it: the calls that spell it so are bitten.
		return InertScope{}, false
	}
	return inert, named
}

// whyAlone is the `found` of a reading that keeps the verdict alone.
func whyAlone(why ScopeInertness, _ string) (InertScope, bool) {
	return InertScope{Why: why}, true
}

// offeredAsSent reports whether the closing side offers a host as an author
// may spell it in a rule: fetchLandings offers `u.Host` of the URL as sent,
// and net/url keeps a host's text whole — case, Unicode, an address as
// spelled — but moves a userinfo before it out of the host, and decodes or
// refuses a percent-encoding in it. A wildcard's tail is cut first: the
// calls that spell the host's first literal are met as sent.
func offeredAsSent(host string) bool {
	if i := strings.IndexByte(host, '*'); i >= 0 {
		host = host[:i]
	}
	u, err := url.Parse("https://" + host)
	return err == nil && u.User == nil && u.Host == host
}

// scopeNamesACommand reports whether a bare scope on the k=v family reads as
// a command's text rather than a path's: its literal — the scope without the
// prefix idiom's `:*` — holds whitespace. The closing side offers every
// spelling of a path plainly (closingPaths reads an MCP tool's path keys),
// and any text can be a path's but for the whitespace that separates a
// command's words: `notes.md` and `sub/shared/**` bite a call that carries
// them as paths, `git push:*` bites none an author writes.
func scopeNamesACommand(scope string) bool {
	return strings.ContainsFunc(strings.TrimSuffix(scope, ":*"), unicode.IsSpace)
}
