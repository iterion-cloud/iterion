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
// Only the block's top-level keys are read (topLevelKey): a `key:` line
// indented deeper than the first key line is text of a block scalar or a
// key of a nested map, and YAML reads neither as a header key. Read as one,
// an example `allowed-tools: "*"` inside a `description: |` would replace
// the narrowing the header declares.
//
// The block opens on a first line that is `---` and closes on the next line
// that is `---`, each delimiter line allowed trailing blanks, and the block
// between must carry at least one `key:` line. Without the closing and key
// checks a Markdown horizontal rule reads as frontmatter and the text under
// it is silently dropped from the prompt the body becomes.
func stripFrontmatter(content string) (body, description string, keys []string, allowedTools []string) {
	content = strings.ReplaceAll(strings.TrimPrefix(content, "\ufeff"), "\r\n", "\n")
	body = content
	if fm, rest, ok := splitFrontmatter(content); ok {
		body = rest
		lines := strings.Split(fm, "\n")
		top := -1
		for li := 0; li < len(lines); li++ {
			key, value, ok := topLevelKey(lines[li], &top)
			if !ok {
				continue
			}
			keys = append(keys, key)
			switch key {
			case "description":
				description = unquoteScalar(strings.TrimSpace(value))
			case "allowed-tools":
				allowedTools = parseAllowedTools(value)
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
// shapes the Claude Code docs publish. A trailing YAML comment is cut off
// first (cutYAMLComment): `Read # never Bash, Write` names Read alone. A
// value that is one quoted scalar is the comma-separated string with its
// quotes as syntax, so `"Read, Grep"` names two tools; the inline list is a
// value enclosed in one pair of brackets (cutBrackets). Every shape splits
// on the commas outside parentheses and outside a quoted entry
// (splitFlowEntries): `Bash(echo a, b)` and `["Bash(git add, commit)"]` are
// one tool pattern each. Entries are trimmed of whitespace and of one
// matching pair of quotes (unquoteScalar); empties are dropped.
func parseAllowedTools(raw string) []string {
	raw = cutYAMLComment(strings.TrimSpace(raw))
	var parts []string
	if inner, quoted := cutQuotes(raw); quoted {
		parts = splitFlowEntries(inner)
	} else if inner, flow := cutBrackets(raw); flow {
		parts = splitFlowEntries(inner)
	} else {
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

// cutBrackets reports whether s is an inline list — `[` at its start and
// `]` at its end — and returns what the brackets enclose. A bracket at one
// end only is text, as in a YAML plain scalar: `Read, Bash]` names `Bash]`,
// no tool.
func cutBrackets(s string) (inner string, flow bool) {
	if len(s) >= 2 && s[0] == '[' && s[len(s)-1] == ']' {
		return s[1 : len(s)-1], true
	}
	return s, false
}

// cutYAMLComment drops a YAML comment from a trimmed value: from the first
// `#` that opens the value, follows a blank, or directly follows the end of
// a quoted scalar or the `]` of an inline list (yaml.v3 reads a comment
// there too), outside a quoted scalar, to the end, the blanks before it
// included. A quote opens a quoted scalar at the start of the value and, in
// an inline list (a value opening with `[`), at the start of an entry;
// anywhere else it is text, as in a YAML plain scalar, where ` #` starts a
// comment even after a quote. An unclosed quote runs to the end: nothing
// is cut.
func cutYAMLComment(s string) string {
	flow := strings.HasPrefix(s, "[")
	entryStart := true
	tokenEnd := -1 // the closing quote or `]` a comment may directly follow
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c == '#' && (i == 0 || s[i-1] == ' ' || s[i-1] == '\t' || tokenEnd == i-1):
			return strings.TrimRight(s[:i], " \t")
		case (c == '"' || c == '\'') && entryStart:
			i = closingQuote(s, i)
			tokenEnd, entryStart = i, false
		case flow && (c == '[' || c == ','):
			entryStart = true
		case flow && c == ']':
			tokenEnd, entryStart = i, false
		case c != ' ' && c != '\t':
			entryStart = false
		}
	}
	return s
}

// splitFlowEntries splits a list of entries on its commas, keeping a comma
// inside parentheses — `Bash(echo a, b)` is one tool pattern, never a `b)`
// entry beside it — and a comma inside a quoted entry. A quote opens a
// quoted entry only as the entry's first non-blank character —
// `Bash(echo 'x')` is a plain entry whose quotes are text — and the entry
// closes at the matching quote, past the escapes that do not close it: a
// backslash escape in double quotes, a doubled single quote in single
// quotes. An unclosed quote or parenthesis runs to the end of the list; a
// `)` with no open parenthesis is text.
func splitFlowEntries(s string) []string {
	var parts []string
	start, depth := 0, 0
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c == ',' && depth == 0:
			parts = append(parts, s[start:i])
			start = i + 1
		case c == '(':
			depth++
		case c == ')' && depth > 0:
			depth--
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
// each an indented `- entry`, its YAML comment cut off (cutYAMLComment). It
// returns the entries and the index of the last line consumed, so the
// caller's loop resumes past them. A first line that is not a block item
// ends the list immediately (nil, from) — the key then reads as a declared
// empty list.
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
		if t := unquoteScalar(cutYAMLComment(strings.TrimSpace(entry[1:]))); t != "" {
			out = append(out, t)
		}
	}
	return out, from
}

// splitFrontmatter returns the frontmatter block and the body that follows
// it, and whether content opened with a real frontmatter block. Both
// delimiter lines are `---` followed by optional blanks (restOfLineIsBlank):
// an editor that leaves a trailing space after the opening `---` still saves
// a file that opens with a frontmatter block.
func splitFrontmatter(content string) (fm, rest string, ok bool) {
	opening, found := strings.CutPrefix(content, "---")
	if !found {
		return "", content, false
	}
	after, blank := restOfLineIsBlank(opening)
	after, found = strings.CutPrefix(after, "\n")
	if !blank || !found {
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

// hasYAMLKey reports whether block carries at least one top-level `key:`
// line (topLevelKey), which is what separates a frontmatter block from a
// horizontal rule.
func hasYAMLKey(block string) bool {
	top := -1
	for _, line := range strings.Split(block, "\n") {
		if _, _, ok := topLevelKey(line, &top); ok {
			return true
		}
	}
	return false
}

// topLevelKey reads line as a top-level key line of a frontmatter block: a
// `key:` line (yamlKey) indented no deeper than the block's first key line.
// *top carries that first key line's indentation across the block's lines;
// -1 before it, the first key line sets it. A key line indented deeper is
// the text of a block scalar (`description: |`) or a key of a nested map,
// and reports false.
func topLevelKey(line string, top *int) (key, value string, ok bool) {
	key, value, ok = yamlKey(line)
	if !ok {
		return "", "", false
	}
	indent := len(line) - len(strings.TrimLeft(line, " \t"))
	if *top < 0 {
		*top = indent
	} else if indent > *top {
		return "", "", false
	}
	return key, value, true
}

// yamlKey reads a `key: value` line and returns its key and the raw value
// after the colon. The key is a plain one without blanks or one quoted
// scalar (`"allowed-tools":`, `'allowed-tools':`), its pair of quotes
// removed, and blanks between the key and its colon are YAML's own
// (`allowed-tools :`): the three spellings name the same key for a YAML
// reader, and a key this parser missed would leave its narrowing unread.
func yamlKey(line string) (key, value string, ok bool) {
	line = strings.TrimSpace(line)
	if line != "" && (line[0] == '"' || line[0] == '\'') {
		end := closingQuote(line, 0)
		if end == len(line) {
			return "", "", false
		}
		value, ok = strings.CutPrefix(strings.TrimLeft(line[end+1:], " \t"), ":")
		return line[1:end], value, ok && end > 1
	}
	i := strings.IndexByte(line, ':')
	if i <= 0 {
		return "", "", false
	}
	key = strings.TrimRight(line[:i], " \t")
	if strings.ContainsAny(key, " \t") {
		return "", "", false
	}
	return key, line[i+1:], true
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
