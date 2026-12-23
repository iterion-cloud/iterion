package commands

import (
	"strings"
	"unicode/utf8"
)

// stripFrontmatter splits an optional leading YAML frontmatter block
// (--- … ---) from the body and returns (body, description, keys,
// allowedTools). The description is the frontmatter `description:` when it
// is non-empty, else the first non-empty body line; past 120 runes it keeps
// its first 117 and ends in "..." (WorkspaceCommand.Description). The third
// return names every `key:` the block declared, in source order, so a
// caller can report what this parser understood and DISCARDED rather than
// let it vanish. The fourth is the `allowed-tools:` list, parsed rather than
// discarded: a command that narrows itself means the same thing on every
// backend, and the embedder enforcing it needs the names (iterion#1717).
// An ABSENT `allowed-tools:` is nil — "no restriction declared" — while a
// DECLARED one is non-nil even when empty: `allowed-tools: []` narrows to
// nothing, and conflating the two would let a file that says "no tools"
// silently mean "all tools".
//
// A leading UTF-8 byte order mark and CRLF line endings are folded first:
// they are the file's encoding, not its text, and an editor that writes
// them still saves a file that opens with a frontmatter block. Read as
// body, that block would lose its `allowed-tools:` narrowing and reach the
// model as prompt text.
//
// The opening `---` must be closed by a line that is exactly `---`, and the
// block between must carry at least one `key:` line. Without both checks a
// Markdown horizontal rule reads as frontmatter and the text under it is
// silently dropped from the prompt the body becomes.
func stripFrontmatter(content string) (body, description string, keys []string, allowedTools []string) {
	content = strings.ReplaceAll(strings.TrimPrefix(content, "\ufeff"), "\r\n", "\n")
	body = content
	if fm, rest, ok := splitFrontmatter(content); ok {
		body = rest
		lines := strings.Split(fm, "\n")
		for li := 0; li < len(lines); li++ {
			line := strings.TrimSpace(lines[li])
			i := strings.IndexByte(line, ':')
			if i <= 0 {
				continue
			}
			key := line[:i]
			if strings.ContainsAny(key, " \t") {
				continue
			}
			keys = append(keys, key)
			switch key {
			case "description":
				description = unquoteScalar(strings.TrimSpace(line[i+1:]))
			case "allowed-tools":
				allowedTools = parseAllowedTools(line[i+1:])
				if allowedTools == nil {
					// The YAML block-list shape the reference also accepts:
					// the value sits on the FOLLOWING lines as indented
					// `- entry` items. Without the lookahead the shape read
					// as a declared EMPTY list — fail-closed, but wrong.
					allowedTools, li = parseAllowedToolsBlock(lines, li)
				}
				if allowedTools == nil {
					// The key is DECLARED: an empty list is a narrowing to
					// nothing, not an absent restriction — keep it non-nil.
					allowedTools = []string{}
				}
			}
		}
	}
	if description == "" {
		for _, line := range strings.Split(body, "\n") {
			if s := strings.TrimSpace(line); s != "" {
				description = s
				break
			}
		}
	}
	return body, capRunes(description, 117), keys, allowedTools
}

// parseAllowedTools reads an `allowed-tools:` value: the YAML inline list
// (`[Read, Grep]`) or a comma-separated string (`Read, Grep`), the two
// shapes the Claude Code docs publish. A value that is one quoted scalar
// is the comma-separated string with its quotes as syntax, so
// `"Read, Grep"` names two tools. Inside the inline list a comma within a
// quoted entry belongs to the entry (`["Bash(git add, commit)"]` is one
// tool pattern), as in a YAML flow sequence. Entries are trimmed of
// whitespace and of one matching pair of quotes (unquoteScalar); empties
// are dropped.
func parseAllowedTools(raw string) []string {
	raw = strings.TrimSpace(raw)
	var parts []string
	if inner, quoted := cutQuotes(raw); quoted {
		parts = strings.Split(inner, ",")
	} else {
		raw = strings.TrimPrefix(raw, "[")
		raw = strings.TrimSuffix(raw, "]")
		parts = splitFlowEntries(raw)
	}
	var out []string
	for _, part := range parts {
		if t := unquoteScalar(strings.TrimSpace(part)); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// splitFlowEntries splits the inside of a YAML inline list on its commas,
// keeping a comma inside a quoted entry. A quote opens a quoted entry only
// as the entry's first non-blank character — `Bash(echo 'x')` is a plain
// entry whose quotes are text — and the entry closes at the matching quote,
// past the escapes that do not close it: a backslash escape in double
// quotes, a doubled single quote in single quotes. An unclosed quote runs
// to the end of the list.
func splitFlowEntries(s string) []string {
	var parts []string
	start := 0
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c == ',':
			parts = append(parts, s[start:i])
			start = i + 1
		case (c == '"' || c == '\'') && strings.TrimSpace(s[start:i]) == "":
			i = closingQuote(s, i)
		}
	}
	return append(parts, s[start:])
}

// closingQuote returns the index of the quote that closes the quoted
// scalar opened at s[open], or len(s) when nothing closes it. In double
// quotes a backslash escapes the next byte; in single quotes a doubled
// single quote is an escaped quote. Neither closes the scalar.
func closingQuote(s string, open int) int {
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

// unquoteScalar removes ONE matching pair of quotes around s — `"…"` or
// `'…'`, the YAML quoted-scalar syntax — and nothing else: a quote inside
// the pair, or at one end only, is text. `"Say 'hi'"` reads `Say 'hi'` and
// `Ship 'it'` stays whole, as YAML reads them. The escapes inside the pair
// (a backslash escape, a doubled single quote) are left as written, not
// decoded.
func unquoteScalar(s string) string {
	if inner, quoted := cutQuotes(s); quoted {
		return inner
	}
	return s
}

// cutQuotes reports whether s is ONE quoted scalar — a double or single
// quote at s[0] whose closing quote is the last byte — and returns what the
// pair encloses. `"a" and "b"` opens and ends with a quote and is not one:
// its first quote closes after `a`.
func cutQuotes(s string) (inner string, quoted bool) {
	if len(s) >= 2 && (s[0] == '"' || s[0] == '\'') && closingQuote(s, 0) == len(s)-1 {
		return s[1 : len(s)-1], true
	}
	return s, false
}

// parseAllowedToolsBlock reads the YAML block-list shape of an
// `allowed-tools:` key whose own line carried no value: the FOLLOWING lines,
// each an indented `- entry`. It returns the entries and the index of the
// last line consumed, so the caller's loop resumes past them. A first line
// that is not a block item ends the list immediately (nil, from) — the key
// then reads as a declared empty list.
func parseAllowedToolsBlock(lines []string, from int) ([]string, int) {
	var out []string
	for from+1 < len(lines) {
		next := lines[from+1]
		if !strings.HasPrefix(next, " ") && !strings.HasPrefix(next, "\t") {
			break
		}
		entry := strings.TrimSpace(next)
		if !strings.HasPrefix(entry, "-") {
			break
		}
		from++
		if t := unquoteScalar(strings.TrimSpace(entry[1:])); t != "" {
			out = append(out, t)
		}
	}
	return out, from
}

// splitFrontmatter returns the frontmatter block and the body that follows
// it, and whether content opened with a real frontmatter block.
func splitFrontmatter(content string) (fm, rest string, ok bool) {
	after, found := strings.CutPrefix(content, "---\n")
	if !found {
		return "", content, false
	}
	for offset := 0; ; {
		idx := strings.Index(after[offset:], "\n---")
		if idx < 0 {
			return "", content, false
		}
		at := offset + idx
		tail := after[at+len("\n---"):]
		// The closing delimiter owns its whole line: what follows it is
		// whitespace then a newline or the end of the file, never "-" (a
		// `----` rule). Trailing spaces after `---` are common and must not
		// leave a whole YAML block sitting in the body.
		if rest, blank := restOfLineIsBlank(tail); blank {
			tail = rest
			block := after[:at]
			if !hasYAMLKey(block) {
				return "", content, false
			}
			return block, strings.TrimPrefix(tail, "\n"), true
		}
		offset = at + 1
	}
}

// restOfLineIsBlank reports whether the rest of s's first line is blank,
// returning what follows that line. It is true at a newline (rest starts
// after it) and at end of input.
func restOfLineIsBlank(s string) (rest string, blank bool) {
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case ' ', '\t', '\r', '\f', '\v':
			continue
		case '\n':
			return s[i:], true
		default:
			return s, false
		}
	}
	return "", true
}

// hasYAMLKey reports whether block carries at least one `key:` line, which
// is what separates a frontmatter block from a horizontal rule.
func hasYAMLKey(block string) bool {
	for _, line := range strings.Split(block, "\n") {
		line = strings.TrimSpace(line)
		i := strings.IndexByte(line, ':')
		if i <= 0 {
			continue
		}
		key := line[:i]
		if key == strings.TrimSpace(key) && !strings.ContainsAny(key, " \t") {
			return true
		}
	}
	return false
}

// capRunes truncates s to at most n runes, on a rune boundary, appending an
// ellipsis. Slicing by byte splits a multi-byte rune and yields a string
// that is not valid UTF-8 — visible on a public API field.
func capRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n+3 {
		return s
	}
	count := 0
	for i := range s {
		if count == n {
			return s[:i] + "..."
		}
		count++
	}
	return s
}
