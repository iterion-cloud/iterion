package mdcode

import "strings"

// The scanners the block parser asks of a line (blocks.go), ported as they
// stand in github/cmark-gfm — src/scanners.re, extensions/ext_scanners.re
// and the C functions beside them. Each takes the line from the position the
// parser asks of, its newline included, and returns what it matched: zero
// where it matched nothing.

// at is the line's byte at i, and the line's end past it: what peek_at reads.
func at(s string, i int) byte {
	if i < len(s) {
		return s[i]
	}
	return 0
}

func isLineEnd(c byte) bool { return c == '\n' || c == '\r' || c == 0 }

// isSpace is cmark_isspace — cmark_ctype.c's table: a space, a tab, a newline
// or a carriage return. A form feed and a vertical tab are the scanners' alone.
func isSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r'
}

func isSpaceOrTab(c byte) bool { return c == ' ' || c == '\t' }

// isSpaceChar is the scanners' spacechar within a line: [ \t\v\f].
func isSpaceChar(c byte) bool { return c == ' ' || c == '\t' || c == '\v' || c == '\f' }

func isDigit(c byte) bool { return '0' <= c && c <= '9' }

func isASCIILetter(c byte) bool { return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' }

// isASCIIPunct is cmark_ispunct: the character a backslash escapes.
func isASCIIPunct(c byte) bool {
	return strings.IndexByte("!\"#$%&'()*+,-./:;<=>?@[\\]^_`{|}~", c) >= 0
}

func skipSpaceChars(s string, i int) int {
	for i < len(s) && isSpaceChar(s[i]) {
		i++
	}
	return i
}

func skipNewline(s string, i int) bool {
	return i < len(s) && (s[i] == '\n' || s[i] == '\r' && i+1 < len(s) && s[i+1] == '\n')
}

// scanATXHeadingStart matches `[#]{1,6} ([ \t]+|[\r\n])`, and returns what it
// matched.
func scanATXHeadingStart(s string) int {
	n := 0
	for n < len(s) && s[n] == '#' {
		n++
	}
	if n < 1 || n > 6 {
		return 0
	}
	if i := skipSpaces(s, n); i > n {
		return i
	}
	if skipNewline(s, n) {
		return n + 1
	}
	return 0
}

// scanOpenCodeFence matches three or more backticks or tildes — the rest of
// the line an info string, which for backticks holds no backtick —, and
// returns the length of the run.
func scanOpenCodeFence(s string) int {
	if len(s) < 4 || s[0] != '`' && s[0] != '~' {
		return 0
	}
	n := 0
	for n < len(s) && s[n] == s[0] {
		n++
	}
	if n < 3 || s[0] == '`' && strings.ContainsRune(s[n:], '`') {
		return 0
	}
	return n
}

// scanCloseCodeFence matches a run of c that spaces or tabs and the line's
// end follow, and returns the length of the run: a closing fence, long enough
// where the parser finds it so.
func scanCloseCodeFence(s string, c byte) int {
	n := 0
	for n < len(s) && s[n] == c {
		n++
	}
	if n < 3 {
		return 0
	}
	i := skipSpaceChars(s, n)
	if skipNewline(s, i) {
		return n
	}
	return 0
}

// rawTextNames are the elements whose block holds every line, blank ones
// included, until the line that closes one of the four — whichever of them
// opened it.
var rawTextNames = [...]string{"script", "pre", "textarea", "style"}

// scanHTMLBlockStart matches the start of an HTML block of CommonMark's types
// one to six, and returns the type. The type one's names are read in any
// case, and the line's end ends them as a space does: GitHub's parser does
// both, where the published scanner reads lower case and a space alone. So
// is the type five's `<![CDATA[`, where the published scanner reads upper
// case alone.
func scanHTMLBlockStart(s string) int {
	if len(s) < 2 || s[0] != '<' {
		return 0
	}
	for _, name := range rawTextNames {
		if len(s) > 1+len(name) && strings.EqualFold(s[1:1+len(name)], name) {
			if c := s[1+len(name)]; isSpaceChar(c) || c == '>' {
				return 1
			}
			if skipNewline(s, 1+len(name)) {
				return 1
			}
		}
	}
	switch {
	case strings.HasPrefix(s, "<!--"):
		return 2
	case strings.HasPrefix(s, "<?"):
		return 3
	case len(s) > 2 && s[1] == '!' && 'A' <= s[2] && s[2] <= 'Z':
		return 4
	case len(s) >= 9 && strings.EqualFold(s[:9], "<![CDATA["):
		return 5
	}
	rest := s[1:]
	if rest[0] == '/' {
		rest = rest[1:]
	}
	n := 0
	for n < len(rest) && (isASCIILetter(rest[n]) || isDigit(rest[n]) && n > 0 || rest[n] == '-' && n > 0) {
		n++
	}
	if n == 0 || n >= len(rest) || !blockLevelTags[strings.ToLower(rest[:n])] {
		return 0
	}
	switch c := rest[n]; {
	case isSpaceChar(c) || c == '>' || skipNewline(rest, n):
		return 6
	case c == '/' && n+1 < len(rest) && rest[n+1] == '>':
		return 6
	}
	return 0
}

// blockLevelTags are the scanner's block tag names, lower case: a line that
// opens or closes one opens an HTML block of type six, wherever it stands in
// the line's rest — the name read in any case, as the scanner reads it.
var blockLevelTags = map[string]bool{
	"address": true, "article": true, "aside": true, "base": true, "basefont": true,
	"blockquote": true, "body": true, "caption": true, "center": true, "col": true,
	"colgroup": true, "dd": true, "details": true, "dialog": true, "dir": true,
	"div": true, "dl": true, "dt": true, "fieldset": true, "figcaption": true,
	"figure": true, "footer": true, "form": true, "frame": true, "frameset": true,
	"h1": true, "h2": true, "h3": true, "h4": true, "h5": true, "h6": true,
	"head": true, "header": true, "hr": true, "html": true, "iframe": true,
	"legend": true, "li": true, "link": true, "main": true, "menu": true,
	"menuitem": true, "nav": true, "noframes": true, "ol": true, "optgroup": true,
	"option": true, "p": true, "param": true, "section": true, "source": true,
	"title": true, "summary": true, "table": true, "tbody": true, "td": true,
	"tfoot": true, "th": true, "thead": true, "tr": true, "track": true, "ul": true,
}

// scanHTMLBlockStart7 matches a complete open or closing tag alone on the
// line — `<` (opentag | closetag) `[\t\n\f ]*` newline —, the start of an
// HTML block of type seven.
func scanHTMLBlockStart7(s string) bool {
	if len(s) < 2 || s[0] != '<' {
		return false
	}
	n := scanHTMLTag(s[1:])
	if n == 0 {
		return false
	}
	i := 1 + n
	for i < len(s) && (s[i] == '\t' || s[i] == '\f' || s[i] == ' ') {
		i++
	}
	return skipNewline(s, i)
}

func attrNameStart(c byte) bool { return isASCIILetter(c) || c == '_' || c == ':' }

func attrNameChar(c byte) bool {
	return attrNameStart(c) || isDigit(c) || c == '.' || c == '-'
}

// scanHTMLTag matches the scanners' opentag or closetag at the start of s —
// the text after the `<` —, and returns its length. An attribute list is read
// as far as it leads to the tag's end: whitespace alone does not part two
// attributes, a value is unquoted, or quoted in single or double quotes that
// close, and `<x=y>`, `<x_a>`, `<x / >`, `</x y>` and a text after the tag
// match no tag.
func scanHTMLTag(s string) int {
	closing := len(s) > 0 && s[0] == '/'
	if closing {
		s = s[1:]
	}
	if len(s) == 0 || !isASCIILetter(s[0]) {
		return 0
	}
	i := 1
	for i < len(s) && (isASCIILetter(s[i]) || isDigit(s[i]) || s[i] == '-') {
		i++
	}
	if closing {
		i = skipSpaceChars(s, i)
		if i < len(s) && s[i] == '>' {
			return i + 2
		}
		return 0
	}
	for {
		j := skipSpaceChars(s, i)
		if j == i || j >= len(s) || s[j] == '>' || s[j] == '/' || !attrNameStart(s[j]) {
			break // the whitespace before the tag's end, or a text that makes no attribute
		}
		i = j
		for i < len(s) && attrNameChar(s[i]) {
			i++
		}
		if j = skipSpaceChars(s, i); j < len(s) && s[j] == '=' {
			j = skipSpaceChars(s, j+1)
			if v := scanAttributeValue(s[j:]); v > 0 {
				i = j + v
			}
		}
	}
	i = skipSpaceChars(s, i)
	if i < len(s) && s[i] == '/' {
		i++
	}
	if i < len(s) && s[i] == '>' {
		return i + 1
	}
	return 0
}

// scanAttributeValue matches the scanners' attributevalue — unquoted, single
// or double quoted —, and returns its length.
func scanAttributeValue(s string) int {
	if len(s) == 0 || s[0] == '\'' || s[0] == '"' {
		if len(s) < 2 {
			return 0
		}
		i := 1
		for i < len(s) && s[i] != s[0] {
			i++
		}
		if i < len(s) {
			return i + 1
		}
		return 0
	}
	i := 0
	for i < len(s) && !strings.ContainsRune(" \t\r\n\v\f\"'=<>`", rune(s[i])) {
		i++
	}
	return i
}

// scanSetextHeadingLine matches a setext heading's underline, `[=]+ [ \t]*`
// newline or the same of `-`, and returns the heading's level.
func scanSetextHeadingLine(s string) int {
	if len(s) == 0 || s[0] != '=' && s[0] != '-' {
		return 0
	}
	i := 0
	for i < len(s) && s[i] == s[0] {
		i++
	}
	if skipNewline(s, skipSpaces(s, i)) {
		if s[0] == '=' {
			return 1
		}
		return 2
	}
	return 0
}

// scanFootnoteDefinition matches a footnote definition's opening — `[^`
// label `]:` and spaces or tabs —, and returns what it matched.
func scanFootnoteDefinition(s string) int {
	if !strings.HasPrefix(s, "[^") {
		return 0
	}
	i := 2
	for i < len(s) && !strings.ContainsRune("] \r\n\x00\t", rune(s[i])) {
		i++
	}
	if i == 2 || !strings.HasPrefix(s[i:], "]:") {
		return 0
	}
	return skipSpaces(s, i+2)
}

// skipSpaces skips the spaces and tabs at i — the scanners' `[ \t]*`.
func skipSpaces(s string, i int) int {
	for i < len(s) && isSpaceOrTab(s[i]) {
		i++
	}
	return i
}

// listData is what a list is matched on, and where its items' text starts.
type listData struct {
	bullet  byte // zero where ordered; and whether a parenthesis closes an ordered marker
	paren   bool
	offset  int // the columns of indent before the marker
	padding int // those from the marker's start to the text: an item's lines are indented to both
	start   int // an ordered item's number: the first item's is the list's, which its start tag renders where it is not one
}

func (l listData) sameList(o listData) bool {
	return l.bullet == o.bullet && l.paren == o.paren
}

// parseListMarker matches a list item's marker at pos — a bullet, or one to
// nine digits and a dot or a parenthesis, that whitespace follows —, and
// returns where it ended and the list's data, an ordered marker's number
// among it. Interrupts says a paragraph
// stands open above: there only a bullet, or an ordered marker that starts at
// one, takes the paragraph, and each needs a text after it.
func parseListMarker(s string, pos int, interrupts bool) (int, listData, bool) {
	start := pos
	var data listData
	c := at(s, pos)
	switch {
	case c == '*' || c == '-' || c == '+':
		pos++
		if !isSpace(at(s, pos)) {
			return 0, data, false
		}
		if interrupts {
			i := pos
			for isSpaceOrTab(at(s, i)) {
				i++
			}
			if at(s, i) == '\n' {
				return 0, data, false
			}
		}
		data.bullet = c
	case isDigit(c):
		number, digits := 0, 0
		for {
			number = 10*number + int(at(s, pos)-'0')
			pos++
			digits++
			if digits >= 9 || !isDigit(at(s, pos)) { // !(digits < 9 && isdigit(...)) in the source
				break
			}
		}
		if interrupts && number != 1 {
			return 0, data, false
		}
		c = at(s, pos)
		if c != '.' && c != ')' {
			return 0, data, false
		}
		pos++
		if !isSpace(at(s, pos)) {
			return 0, data, false
		}
		if interrupts {
			i := pos
			for isSpaceOrTab(at(s, i)) {
				i++
			}
			if isLineEnd(at(s, i)) {
				return 0, data, false
			}
		}
		data.paren = c == ')'
		data.start = number
	default:
		return 0, data, false
	}
	return pos - start, data, true
}

// scanTableStart matches a table's delimiter row: `[|]? table_marker ([|]
// table_marker)* [|]? spacechar* newline`, a marker being spaces, an optional
// colon, dashes, an optional colon and spaces.
func scanTableStart(s string) bool {
	i := 0
	if i < len(s) && s[i] == '|' {
		i++
	}
	for {
		i = skipSpaceChars(s, i)
		if i < len(s) && s[i] == ':' {
			i++
		}
		dashes := i
		for i < len(s) && s[i] == '-' {
			i++
		}
		if i == dashes {
			return false
		}
		if i < len(s) && s[i] == ':' {
			i++
		}
		i = skipSpaceChars(s, i)
		if i >= len(s) || s[i] != '|' {
			break
		}
		i++
		if !tableMarkerFollows(s, i) {
			i = skipSpaceChars(s, i)
			break
		}
	}
	return skipNewline(s, skipSpaceChars(s, i))
}

func tableMarkerFollows(s string, i int) bool {
	i = skipSpaceChars(s, i)
	if i < len(s) && s[i] == ':' {
		i++
	}
	return i < len(s) && s[i] == '-'
}

// scanTableCellEnd matches `[|] spacechar*`, and returns what it matched.
func scanTableCellEnd(s string, i int) int {
	if i >= len(s) || s[i] != '|' {
		return 0
	}
	return skipSpaceChars(s, i+1) - i
}

// scanTableRowEnd matches `spacechar* newline`, and returns what it matched.
func scanTableRowEnd(s string, i int) int {
	j := skipSpaceChars(s, i)
	if !skipNewline(s, j) {
		return 0
	}
	if s[j] == '\r' {
		return j + 2 - i
	}
	return j + 1 - i
}

// scanTableCell matches the extension's table_cell — (escaped_char |
// [^|\r\n])+ — as its scanner's automaton reads it, by the longest match
// any reading gives: a pipe a backslash stands before never ends a cell,
// whatever stands before the backslash (measured on the endpoint: `x \\| y`
// is one cell). Zero where the cell is empty.
func scanTableCell(s string, i int) int {
	start := i
	for i < len(s) && s[i] != '\r' && s[i] != '\n' {
		if s[i] == '|' && (i == start || s[i-1] != '\\') {
			break
		}
		i++
	}
	return i - start
}

// rowFromString is the table extension's row_from_string: how many cells the
// row scanner cuts in s — a cell is closed by a pipe no backslash stands
// before, and the row by its line's end —, and where its last line starts
// where s holds more than one: a paragraph's lines end with a row, and the
// rows above it are the text a table is glued under. The outer pipes are
// optional, and a line cuts one cell at the least: a line of prose is a row
// of one cell, which is why a begun table reads it as a row. It reports false
// where the row scanner reads no row — a blank line, or a line a stray
// carriage return cuts.
func rowFromString(s string) (cells, offset int, ok bool) {
	i := scanTableCellEnd(s, 0) // the leading pipe, and the spaces after it
	for i < len(s) {
		content := scanTableCell(s, i)
		pipe := scanTableCellEnd(s, i+content)
		if content > 0 || pipe > 0 {
			cells++
			if cells >= maxRowCells { // the source keeps the count in sixteen bits, and refuses the row that passes them
				return cells, offset, false
			}
		}
		i += content + pipe
		if pipe > 0 {
			continue
		}
		end := scanTableRowEnd(s, i)
		i += end
		if end == 0 || i == len(s) {
			break
		}
		// The row ended before the input does: it is part of the paragraph above the table.
		offset, cells = i, 0
		i += scanTableCellEnd(s, i)
	}
	return cells, offset, i == len(s) && cells > 0
}

// IsDelimiterRow reports whether the line is a table's delimiter row as the
// table extension's scanner reads it: pipes and markers of dashes, each
// marker with an optional colon at either end. Whether the line is one on
// the page — a setext underline or a thematic break takes it first — is the
// parser's to say (ReadBlocks).
func IsDelimiterRow(text string) bool {
	return scanTableStart(strings.TrimRight(text, "\r\n") + "\n")
}

// RowShape reads one line as the table extension reads a row: how many cells
// it cuts, and whether it opens and closes with a pipe. A row that omits its
// outer pipes is a row all the same; whether a page writes both is the
// caller's to hold it to.
func RowShape(text string) (cells int, opens, closes bool) {
	text = strings.TrimSpace(text)
	cells, _, _ = rowFromString(text + "\n")
	first, last := -1, -1
	for i := 0; i < len(text); i++ {
		if text[i] == '|' && (i == 0 || text[i-1] != '\\') {
			if first < 0 {
				first = i
			}
			last = i
		}
	}
	return cells, first == 0, last == len(text)-1 && last >= 0
}

// rawCloseLine reads the lines of one inline container — a paragraph's, a
// heading's, a row cell's — as the inline parser reads them, in order, a
// line's end a character of the text, and says which of them, first, carries
// a `-->` to the page's rendering inside a raw inline HTML construct: one
// in texts, zero where none does. A construct a line's end runs through is
// read on to its end, and the line the `-->` stands on is answered, not the
// construct's last. A code span's content, an autolink's address, a
// character a backslash escapes and the text around are escaped by the
// renderer, and carry nothing. A link's destination and title, an image's
// description, a reference definition's line and an unreferenced footnote
// definition's lines are read as text here, where cmark consumes them: a
// raw construct of theirs is a release the port reads and GitHub does not
// (the file doc's limits).
func rawCloseLine(texts []string) int {
	text := strings.Join(texts, "\n")
	for i := 0; i < len(text); {
		switch text[i] {
		case '`':
			run := 1
			for i+run < len(text) && text[i+run] == '`' {
				run++
			}
			if end := codeSpanClose(text[i+run:], run); end >= 0 {
				i += run + end + run
				continue
			}
			i += run // a backtick string nothing of its length closes is text
		case '<':
			if n := autolinkLen(text[i:]); n > 0 {
				i += n
				continue
			}
			n := rawInlineLen(text[i:])
			if n == 0 { // no construct, or one the container never ends: text
				i++
				continue
			}
			if c := strings.Index(text[i:i+n], "-->"); c >= 0 {
				return lineOf(texts, i+c)
			}
			i += n
		default:
			if text[i] == '\\' && i+1 < len(text) && (text[i+1] == '\n' || isASCIIPunct(text[i+1])) {
				i += 2 // an escaped character, or a line's end: the renderer escapes both
				continue
			}
			i++
		}
	}
	return 0
}

// lineOf is the line, one in texts, the text's index stands on.
func lineOf(texts []string, index int) int {
	start := 0
	for i, t := range texts {
		if index <= start+len(t) {
			return i + 1
		}
		start += len(t) + 1
	}
	return len(texts)
}

// codeSpanClose is where, in s, the backtick string that closes a code span
// opened by `run` backticks starts — the first run of exactly that length —,
// negative where none does.
func codeSpanClose(s string, run int) int {
	for i := 0; i < len(s); {
		if s[i] != '`' {
			i++
			continue
		}
		n := 1
		for i+n < len(s) && s[i+n] == '`' {
			n++
		}
		if n == run {
			return i
		}
		i += n
	}
	return -1
}

// autolinkLen is the length of the autolink that starts at s's `<` — an
// address its scheme names, or a mailbox —, zero where none does: a link,
// whose address the renderer escapes.
func autolinkLen(s string) int {
	end := 1 // the address runs to the bracket, over anything but a control character, a space and a bracket
	for end < len(s) && s[end] > 0x20 && s[end] != '<' && s[end] != '>' {
		end++
	}
	if end < 3 || end == len(s) || s[end] != '>' {
		return 0
	}
	inner := s[1:end]
	if c := strings.IndexByte(inner, ':'); c > 0 && isASCIILetter(inner[0]) {
		scheme := inner[1:c]
		if len(scheme) >= 1 && len(scheme) <= 31 && strings.Trim(scheme, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789.+-") == "" {
			return end + 1
		}
	}
	return mailboxLen(inner)
}

func mailboxLen(inner string) int {
	at := strings.IndexByte(inner, '@')
	if at <= 0 || at == len(inner)-1 {
		return 0
	}
	if strings.Trim(inner[:at], "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789.!#$%&'*+/=?^_`{|}~-") != "" {
		return 0
	}
	for _, label := range strings.Split(inner[at+1:], ".") {
		if len(label) == 0 || len(label) > 63 {
			return 0
		}
		if strings.Trim(label, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-") != "" || label[0] == '-' || label[len(label)-1] == '-' {
			return 0
		}
	}
	return len(inner) + 2
}

// rawInlineLen is the length of the raw inline HTML construct that starts at
// text's `<` — the scanners' comment, processing instruction, declaration,
// CDATA section, open tag, closing tag —, zero where none does or where text
// ends before it does. Whitespace a tag counts as a line's end does.
func rawInlineLen(text string) int {
	switch {
	case strings.HasPrefix(text, "<!--"):
		for at := 4; ; at += 1 { // the comment ends at the first `-->` a dash of its text does not run on into
			end := strings.Index(text[at:], "-->")
			if end < 0 {
				return 0
			}
			if !strings.HasSuffix(text[4:at+end], "-") {
				return at + end + 3
			}
		}
	case strings.HasPrefix(text, "<?"):
		return closeAt(text, 2, "?>")
	case strings.HasPrefix(text, "<![CDATA["):
		return closeAt(text, 9, "]]>")
	case len(text) > 2 && text[1] == '!' && 'A' <= text[2] && text[2] <= 'Z': // a declaration: upper-case letters, a space, then anything but the bracket
		i := 3
		for i < len(text) && 'A' <= text[i] && text[i] <= 'Z' {
			i++
		}
		if i == len(text) || !isSpaceChar(text[i]) && !isLineEnd(text[i]) { // the scanners' spacechar, a line's end included
			return 0
		}
		return closeAt(text, i, ">")
	case len(text) > 1 && (isASCIILetter(text[1]) || text[1] == '/' && len(text) > 2 && isASCIILetter(text[2])):
		if n := scanHTMLTag(strings.ReplaceAll(text[1:], "\n", " ")); n > 0 {
			return n + 1
		}
	}
	return 0
}

// closeAt is where the construct ends in text: its end mark's first stand
// from index on, zero where text ends before it.
func closeAt(text string, from int, mark string) int {
	if i := strings.Index(text[from:], mark); i >= 0 {
		return from + i + len(mark)
	}
	return 0
}

// rowCellsText cuts a row's cells as the table extension does, before the
// inlines are read: its own scanners, a pipe a backslash stands before no
// separator.
func rowCellsText(row string) []string {
	var cells []string
	i := scanTableCellEnd(row, 0) // the leading pipe, and the spaces after it
	for i < len(row) {
		content := scanTableCell(row, i)
		pipe := scanTableCellEnd(row, i+content)
		if content > 0 || pipe > 0 {
			cells = append(cells, row[i:i+content])
		}
		i += content + pipe
		if pipe == 0 {
			break
		}
	}
	return cells
}
