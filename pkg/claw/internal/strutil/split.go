package strutil

import "strings"

// SplitComma splits a comma-separated value into trimmed non-empty items.
// Returns nil for an empty input.
func SplitComma(value string) []string {
	if value == "" {
		return nil
	}
	var items []string
	for _, item := range strings.Split(value, ",") {
		if item = strings.TrimSpace(item); item != "" {
			items = append(items, item)
		}
	}
	return items
}

// SplitToolEntries splits an allowed-tools scalar on commas and blanks.
// `Read, Grep` and `Read Grep` each name two tools. `Bash(git add *)` is one
// tool pattern. Empty entries are dropped.
func SplitToolEntries(s string) []string {
	return splitToolEntries(s, true)
}

// SplitFlowToolEntries splits the inside of a YAML inline list. Only
// commas separate items here, so `[Read Grep]` names a single entry.
func SplitFlowToolEntries(s string) []string {
	return splitToolEntries(s, false)
}

// Separators inside parentheses or a quoted entry are text. A quote
// opens an entry or a pattern argument at its start, so the apostrophe
// in Bash(echo it's) leaves the closing parenthesis visible. An unclosed
// parenthesis or quote keeps the rest of the input in the same entry.
func splitToolEntries(s string, blanks bool) []string {
	var out []string
	start, depth := 0, 0
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case depth > 0 && (c == '"' || c == '\'') && strings.ContainsRune("(=, \t\r\n", rune(s[i-1])):
			// A quoted argument may contain a literal parenthesis.
			i = ClosingQuote(s, i)
		case c == '(':
			depth++
		case c == ')' && depth > 0:
			depth--
		case depth == 0 && (c == ',' || blanks && (c == ' ' || c == '\t' || c == '\n' || c == '\r')):
			if start < i {
				out = append(out, s[start:i])
			}
			start = i + 1
		case (c == '"' || c == '\'') && strings.TrimSpace(s[start:i]) == "":
			i = ClosingQuote(s, i)
		}
	}
	if start < len(s) {
		out = append(out, s[start:])
	}
	return out
}

// ClosingQuote returns the index of the quote that closes the quoted
// scalar opened at s[open], or len(s) when nothing closes it. In double
// quotes a backslash escapes the next byte. In single quotes a doubled
// single quote is an escaped quote. Neither closes the scalar.
func ClosingQuote(s string, open int) int {
	q := s[open]
	for i := open + 1; i < len(s); i++ {
		if q == '"' && s[i] == '\\' {
			i++
			continue
		}
		if s[i] != q {
			continue
		}
		if q == '\'' && i+1 < len(s) && s[i+1] == '\'' {
			i++
			continue
		}
		return i
	}
	return len(s)
}
