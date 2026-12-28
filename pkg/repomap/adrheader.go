package repomap

import (
	"fmt"
	"path"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// The ADR header grammar (docs/adr/README.md, "Header grammar").
//
// A record's header is everything above its first `## ` section. It carries
// exactly one status line, `- **Status**: <Word>`, where Word is one of
// adrStatuses, written as listed and followed by nothing or by a non-letter
// (a date, a dash, a parenthesis). It may carry relation lines,
// `- **<Relation>**: [ADR-NNN](NNN-slug.md)`, whose targets open the line as
// links to a record's FILE: eight ADR numbers are used twice, so a number
// alone names no record, and every relation is keyed on the file name.
// Several targets are joined by `, `, ` and ` or `, and `, and a link after
// one of them is read as a target. An inline link to a record's file anywhere
// else in the bullet's paragraph — by file name, or by a path or a URL of
// this repository through an `adr/` directory, its dot segments resolved
// (recordDestination); markdown, HTML or a bare URL — is refused, so a record
// the line names is a record it checks. Reference-style links, and a later
// paragraph or block of the bullet, are not read.
//
// Prose is read as CommonMark renders it, a paragraph at a time
// (maskParagraph): a backtick run opens a code span closed by the next run of
// the same width, on the same line or a later one of the same paragraph, and
// raw HTML, an autolink or a link that opens first is skipped, so a backtick
// inside one opens nothing. What a code span quotes is text — not a link,
// not a field, not a backtick (#3991). A paragraph ends where CommonMark ends
// one (adrParagraph.starts): a blank line, a list item, a heading, a thematic
// break, a blockquote, an HTML block or a fence. Brackets are read as
// CommonMark's stack reads them, so that `](` names a link exactly where
// CommonMark renders one: a `]` no `[` of the paragraph opened, or one that
// opens no link, is literal; a link holds no link, the inner one wins; and a
// bracket inside raw HTML or inside a link's destination or title is literal.
//
// A status or a relation in any other spelling — another key spelling, a key
// with words inside it (`Superseded in part by`), another marker or several,
// emphasis (`**Status:**`, `_Status_`, `<b>Status</b>`), inside a sentence or
// the status's note — is refused; the page's `# ` title, its first `# ` line,
// is not a field. A `-` or `*` bullet opening with a relation's verb is read
// as a relation; other prose that merely opens with the verb is not a field,
// nor is a code span after an emphasised key (`**Amends** `pkg/runtime`` is
// prose about the code, not the punctuation a field is read on).
//
// Relations come in reciprocal pairs (Supersedes ↔ Superseded by, Amends ↔
// Amended by): each side names the other, so a reader standing on either
// record finds the link. A record is Superseded exactly when it carries a
// Superseded by line; a record that stays in force in part is Amended by.
//
// A header the grammar cannot read is refused with the file and line, and the
// map is not generated: a status column that silently shows a dash for a
// record whose status line is misspelled is the defect this grammar exists to
// close.

// adrStatuses is the closed set of status words, in the order the refusal
// lists them.
var adrStatuses = []string{"Proposed", "Accepted", "Deprecated", "Superseded"}

// adrRelation is the key of a relation line.
type adrRelation string

const (
	adrSupersedes   adrRelation = "Supersedes"
	adrSupersededBy adrRelation = "Superseded by"
	adrAmends       adrRelation = "Amends"
	adrAmendedBy    adrRelation = "Amended by"
)

// adrRelations lists the relation keys in the order checks report them.
var adrRelations = []adrRelation{adrSupersedes, adrSupersededBy, adrAmends, adrAmendedBy}

// inverse is the key the target of a relation carries back.
func (r adrRelation) inverse() adrRelation {
	switch r {
	case adrSupersedes:
		return adrSupersededBy
	case adrSupersededBy:
		return adrSupersedes
	case adrAmends:
		return adrAmendedBy
	case adrAmendedBy:
		return adrAmends
	}
	panic(fmt.Sprintf("repomap: unknown ADR relation %q", string(r)))
}

func (r adrRelation) prefix() string { return "- **" + string(r) + "**:" }

const adrStatusPrefix = "- **Status**:"

var (
	// adrFileRe names a decision record: a numbered file directly under
	// docs/adr/. The directory's README is a page, not a record.
	adrFileRe = regexp.MustCompile(`^docs/adr/[0-9]{3,}-[^/]+\.md$`)

	// adrTargetFileRe is a relation target: a record's file name, in the
	// same directory.
	adrTargetFileRe = regexp.MustCompile(`^[0-9]{3,}-[^/]+\.md$`)

	// adrLinkRe is one link at the start of a relation value.
	adrLinkRe = regexp.MustCompile(`^\[[^\]]*\]\(([^)\s#]*)(#[^)\s]*)?\)`)

	// adrLinkSepRe joins the links of a relation value that names several.
	adrLinkSepRe = regexp.MustCompile(`^(, and |, | and )`)

	// adrStatusWordRe reads the status word at the start of a status value.
	adrStatusWordRe = regexp.MustCompile(`^[A-Za-z]+`)

	// adrStatusLikeRe is any other spelling of a status declaration:
	// `Status: x`, `- Status: x`, `**Status:** x`, `_Status_: x`,
	// `<b>Status</b>: x`, an inline `Status: x`. An identifier ending in
	// `status` (`job_status:`) is not one.
	adrStatusLikeRe = regexp.MustCompile(`(?i)(?:^|[^a-z0-9_])` + adrEmphOpenRe + `status` + adrEmphCloseRe + `\s*:`)

	// adrStatusLeadRe is a status declaration that opens its line, after
	// list or blockquote markers or none.
	adrStatusLeadRe = regexp.MustCompile(`(?i)^(?:` + adrMarkerRe + `)*` + adrEmphOpenRe + `\s*status` + adrEmphCloseRe + `\s*:`)

	// adrRelationLikeRe is any other spelling of a relation line that opens
	// its line, alone or after list or blockquote markers, stacked or not
	// (`> - x`, `1. x`, `>x`): the key on a `-` or `*` bullet, where header
	// fields live (`- Supersedes: x`, `- _Amends_ [x](y)`), or a key shaped
	// as a field — an emphasised key followed by anything but a letter, by
	// a record number or by nothing (`**Amends:** x`, `*Amends*: x`,
	// `_Superseded by_ [x](y)`, `**Supersedes** — [x](y)`,
	// `**Amended by** ADR-9`, `**Superseded by** → [x](y)`,
	// `**Superseded by**` alone, `<b>Superseded by</b>: x`), a bare key
	// followed by a colon (`Amends: x`), or a `Superseded … by` or
	// `Amended … by` key with words inside it, followed by a colon, bare or
	// emphasised (`Superseded in part by: x`, `**Superseded in part by**: x`).
	// An `Amended` key without `by` is free metadata, a code span after an
	// emphasised key is prose (`**Amends** `pkg/runtime`.`), and prose
	// that merely opens with the verb, emphasised, in a quote or a numbered
	// item, is not a field.
	adrRelationLikeRe = regexp.MustCompile(`(?i)^(?:` + adrMarkerRe + `)*(?:[-*]\s+[*_]*\s*` + adrRelationKeyRe +
		`|` + adrEmphSomeRe + `\s*` + adrRelationKeyRe + adrEmphCloseRe + `\s*(?:[^\s\p{L}*_]|adr-?[0-9]|$)` +
		`|` + adrRelationKeyRe + `[*_]*\s*:` +
		`|(?:` + adrEmphSomeRe + `[^*_:\[]*\b)?(?:superseded|amended)\b[^*_:\[]*\bby[*_]*\s*:)`)

	// adrRelationInlineRe is a relation declared inside a line, the key
	// followed by a colon: `Date: 2026-10-06. Supersedes: [x](y).`,
	// `Accepted — superseded in part by: [x](y)`.
	adrRelationInlineRe = regexp.MustCompile(`(?i)(?:^|[^a-z0-9_])[*_]*(?:` + adrRelationKeyRe + `|(?:superseded|amended)\b[^*_:\[]*\bby)[*_]*\s*:`)

	// adrAngleRe is raw HTML or an autolink as CommonMark reads it, at the
	// start of the text — across lines, for a tag, a comment, a processing
	// instruction or a CDATA section may run from one to the next: an open
	// tag — a tag name, attributes whose unquoted values hold no quote, `=`,
	// `<`, `>` or backtick and whose quoted ones hold anything but their
	// quote (`<a title="x>y`">`) —, an optional `/`, a closing tag, a URI or
	// an email autolink (whose local part may hold a backtick, as
	// CommonMark's grammar has it), an HTML comment — `<!-->` and `<!--->`
	// included, its text holding no `--`: the specification's rule, which
	// cmark and GitHub keep and micromark reads laxer —, a processing
	// instruction, a declaration or a CDATA section. Text that is none of
	// these (`<n `x>`, where the backtick is no attribute) is literal, and
	// its backticks open code spans (#3991).
	adrAngleRe = regexp.MustCompile(`(?s)^(?:` + adrOpenTagRe + `|` + adrCloseTagRe + `|<[A-Za-z][A-Za-z0-9+.-]{1,31}:[^\s<>]*>|<[A-Za-z0-9.!#$%&'*+/=?^_` + "`" + `{|}~-]+@[A-Za-z0-9][A-Za-z0-9.-]*>|<!-->|<!--->|<!--(?:(?:[^>-]|-[^>-])(?:[^-]|-[^-])*)?--+>|<\?.*?\?>|<![A-Za-z][^>]*>|<!\[CDATA\[.*?\]\]>)`)

	// adrDestRe reads the destinations a text links through, anywhere in
	// the text: a markdown link's (`](dest`, bare or in angle brackets —
	// cut at the space a title follows, at `)`, at `>` and at a bracket) or
	// an HTML `href`'s, quoted or not. It runs on masked text, where a `]`
	// shows exactly where a link opens (maskParagraph), and a link inside a
	// would-be destination of another is read as its own. Whether each names
	// a record is recordDestination's.
	adrDestRe = regexp.MustCompile(`\]\(\s*<?([^\s)>\[(]+)|(?i:href)\s*=\s*["']?([^\s"'>]+)`)

	// adrBareURLRe is a URL written bare in prose, which GitHub renders as a
	// link: a scheme, `www.` or two slashes, to the first whitespace, angle or
	// square bracket, quote or backtick.
	adrBareURLRe = regexp.MustCompile(`(?i:https?://|www\.|//)[^\s)<>"` + "`" + `\[\]]+`)

	// adrBareRecordRe is a link destination that is a record's file name
	// alone.
	adrBareRecordRe = regexp.MustCompile(`^` + adrRecordNameRe + `$`)

	// adrThroughADRRe is a path to a record's file through any `adr/`
	// directory, a relative one (`docs/adr/`, `../adr/`) or the path a URL of
	// this repository serves its tree under (`/blob/main/docs/adr/`).
	adrThroughADRRe = regexp.MustCompile(`^(?:.*/)?adr/` + adrRecordNameRe + `$`)

	// adrListItemRe is a list item marker opening a line: `-`, `*` or `+`, or
	// one to nine digits and `.` or `)`, then whitespace or the line's end
	// (`-x` and `1.x` are prose). The marker is captured; what follows it is
	// the item's content, empty when nothing does.
	adrListItemRe = regexp.MustCompile(`^([-*+]|\d{1,9}[.)])(\s|$)`)

	// adrThematicBreakRe is a thematic break: three or more of `-`, `_` or
	// `*`, spaces between them allowed, one character throughout (`***`,
	// `___`, `* * *`; `*-` is none).
	adrThematicBreakRe = regexp.MustCompile(`^(?:(?:\* *){3,}|(?:_ *){3,}|(?:- *){3,})$`)

	// adrSetextRe is a setext heading's underline: a line of `=` or of `-`,
	// which ends the paragraph above it where the line continues a container
	// (on a lazy line, `-` opens an empty item and `=` is text).
	adrSetextRe = regexp.MustCompile(`^(?:=+|-+)$`)

	// adrHTMLBlockRe is a line opening an HTML block that interrupts a
	// paragraph, as CommonMark reads one: `<script`, `<pre`, `<style` or
	// `<textarea`, a comment, a processing instruction, a declaration, a CDATA
	// section, or a tag from the specification's list of block elements.
	adrHTMLBlockRe = regexp.MustCompile(`(?i)^(?:<(?:script|pre|style|textarea)(?:[\s>]|$)|<!--|<\?|<![a-z]|<!\[CDATA\[|</?(?:address|article|aside|base|basefont|blockquote|body|caption|center|col|colgroup|dd|details|dialog|dir|div|dl|dt|fieldset|figcaption|figure|footer|form|frame|frameset|h[1-6]|head|header|hr|html|iframe|legend|li|link|main|menu|menuitem|nav|noframes|ol|optgroup|option|p|param|search|section|summary|table|tbody|td|tfoot|th|thead|title|tr|track|ul)(?:[\s/>]|$))`)

	// adrHTMLTagLineRe is an HTML block of the seventh type: a complete tag
	// of any other name, alone on its line. It interrupts a paragraph only
	// where the line continues no container (adrParagraph.starts).
	adrHTMLTagLineRe = regexp.MustCompile(`^(?:` + adrOpenTagRe + `|` + adrCloseTagRe + `)\s*$`)
)

const (
	// adrMarkerRe is a list item marker opening a line, or a blockquote
	// marker, which needs no space after it (`>x`, `>> x`).
	adrMarkerRe = `(?:(?:[-*+]|[0-9]+[.)])\s+|>\s*)`

	// adrEmphOpenRe and adrEmphCloseRe are the emphasis a key may carry, or
	// none: a run of `*` or `_`, or an HTML `<strong>`, `<b>`, `<em>` or
	// `<i>` element (`<b>Status</b>: x`). adrEmphSomeRe is the same with
	// the emphasis required — a key shaped as a field.
	adrEmphOpenRe, adrEmphCloseRe = `(?:[*_]*|<strong>|<b>|<em>|<i>)`, `(?:[*_]*|</strong>|</b>|</em>|</i>)`
	adrEmphSomeRe                 = `(?:[*_]+|<strong>|<b>|<em>|<i>)`

	// adrOpenTagRe and adrCloseTagRe are an HTML tag as CommonMark reads one:
	// an open tag — a name, then attributes whose unquoted values hold no
	// quote, `=`, `<`, `>` or backtick and whose quoted ones hold anything but
	// their own quote (`<a title="x>y`">`) —, an optional `/`, or a closing tag.
	adrOpenTagRe, adrCloseTagRe = `<[A-Za-z][A-Za-z0-9-]*(?:\s+[A-Za-z_:][A-Za-z0-9_.:-]*(?:\s*=\s*(?:[^\s"'=<>` + "`" + `]+|'[^']*'|"[^"]*"))?)*\s*/?>`, `</[A-Za-z][A-Za-z0-9-]*\s*>`

	// adrRelationKeyRe is a relation key as a word, in any spelling of the
	// two-word keys (`Superseded by`, `Superseded-by`, `superseded_by`,
	// `SupersededBy`): `_` ends it too, so an emphasised key (`_Amends_`)
	// is one.
	adrRelationKeyRe = `(?:supersedes|superseded[\s_-]*by|amends|amended[\s_-]*by)(?:\b|_)`

	// adrRecordNameRe is a record's file name, `.md` in any case: digits, a
	// dash, then anything but a parenthesis, whitespace, a path separator or a
	// quote. A markdown destination is read up to its first bracket (adrDestRe)
	// and a `:` in its first segment makes it a scheme's, so one that ends
	// where either stands (`009-[y].md`, `004-d:notes.md`) names no record —
	// none of the tree is named so; an HTML `href` is read whole.
	adrRecordNameRe = `[0-9]{3,}-[^)\s/>?#"']*\.(?i:md)`
)

// isADRFile reports whether a docs path is a decision record.
func isADRFile(rel string) bool { return adrFileRe.MatchString(rel) }

// adrTarget is one record a relation line names, by file name.
type adrTarget struct {
	file string
	line int
}

// adrLine is one line of a record, with its number.
type adrLine struct {
	n   int
	raw string

	// metadata: a top-level header bullet was read above and no blank line
	// followed — the line is the header's prose, never the page's opening
	// sentence, and a field is misspelled in it only where it opens the line.
	metadata bool
}

// adrParagraph is a run of lines the grammar reads as one: what CommonMark
// reads whole, a code span, raw HTML or a link running from one of its lines
// to the next.
type adrParagraph struct {
	lines []adrLine

	// col is the column CommonMark measures the paragraph's blocks from: past
	// the list marker or the blockquote marker its first line opened with, 0
	// for the page's own prose.
	col int

	quote  bool // the paragraph opened as a blockquote's line
	bullet bool // … as a top-level header bullet
}

// newADRParagraph is the paragraph a line opens, as its first line.
func newADRParagraph(raw, line string) adrParagraph {
	p := adrParagraph{}
	switch {
	case strings.HasPrefix(line, ">"):
		p.quote = true
		p.col = indentCol(raw) + len(line) - len(strings.TrimLeft(line[1:], " "))
	case adrListItemRe.MatchString(line):
		p.col = indentCol(raw) + len(adrListItemRe.FindString(line))
		// A header bullet is a `-` or `*` one at the page's margin; `* * *`,
		// a thematic break, is none.
		p.bullet = !adrThematicBreakRe.MatchString(line) && (strings.HasPrefix(raw, "- ") || strings.HasPrefix(raw, "* "))
	}
	return p
}

// starts reports whether a line of the given indentation opens a block after
// the paragraph, ending it — as a line ends a paragraph in CommonMark: a
// list item, a heading, a thematic break, a blockquote's marker (unless the
// paragraph is that blockquote's) or an HTML block. Each is recognised up to
// three columns past the paragraph's container's content, as is a setext
// heading's underline, and a block opening in the content of a blockquote's
// line ends the blockquote's paragraph. Three of them interrupt a paragraph
// only on a lazy line, one that continues no container (indent < p.col, or a
// line without the blockquote's marker): a numbered item that does not start
// at 1, an empty item, and an HTML block made of one tag — indented under
// the bullet, `2.`, `*` and `<span>` are text of the paragraph; at the
// margin, each ends it.
func (p adrParagraph) starts(line string, indent int) bool {
	if indent > p.col+3 {
		return false
	}
	lazy := indent < p.col || p.quote
	if !lazy && adrSetextRe.MatchString(line) {
		return true
	}
	if m := adrListItemRe.FindStringSubmatch(line); m != nil {
		numbered := m[1][0] >= '0' && strings.TrimRight(m[1], ".)") != "1"
		held := numbered || line[len(m[0]):] == ""
		return !held || lazy
	}
	if adrThematicBreakRe.MatchString(line) || adrHTMLBlockRe.MatchString(line) || isHeading(line) {
		return true
	}
	if strings.HasPrefix(line, ">") {
		// The rest of the line is the blockquote's content, where a block opens
		// as at the top level — from the content's own column, three past the
		// paragraph's included — and ends the quote's paragraph; the marker
		// alone is the quote's blank line.
		if !p.quote || strings.TrimSpace(line[1:]) == "" {
			return true
		}
		rest, content := line[1:], strings.TrimLeft(line[1:], " \t")
		return (adrParagraph{}).starts(content, max(0, indent+1+len(rest)-len(content)-p.col))
	}
	return lazy && adrHTMLTagLineRe.MatchString(line)
}

// adrHeader is what the grammar read from one record's header.
type adrHeader struct {
	file       string // the record's file name, its key
	rel        string // the record's path, for messages
	status     string
	statusLine int
	relations  map[adrRelation][]adrTarget
	problems   []string

	done        bool // the first `## ` section has been reached
	afterBullet bool // a top-level header bullet has been read and no blank line followed
	inRelation  bool // the paragraph being read is a relation line's
	titleSeen   bool // the page's `# ` title has been read

	pending adrParagraph // the lines being collected, read whole once their paragraph ends
}

func newADRHeader(rel string) *adrHeader {
	return &adrHeader{file: path.Base(rel), rel: rel, relations: map[adrRelation][]adrTarget{}}
}

func (h *adrHeader) refuse(line int, format string, args ...any) {
	h.problems = append(h.problems, fmt.Sprintf("%s:%d: ", h.rel, line)+fmt.Sprintf(format, args...))
}

// consume takes one line of the record outside front matter and fences — a
// fence ends the paragraph (readDocRowFrom flushes there) — and reports
// whether it is header metadata, which is never the page's opening sentence:
// a top-level header bullet, or a line following one before a blank line.
// The line joins its paragraph and is read when the paragraph ends (flush).
// A paragraph ends where CommonMark ends one (adrParagraph.starts), and at a
// blank line; a section closes the header.
func (h *adrHeader) consume(n int, raw string) bool {
	if h.done {
		return false
	}
	line := strings.TrimSpace(raw)
	if strings.HasPrefix(line, "## ") {
		h.finish(n)
		return false
	}
	if line == "" {
		h.flush()
		h.afterBullet = false
		return false
	}
	heading := isHeading(line)
	if len(h.pending.lines) > 0 && h.pending.starts(line, indentCol(raw)) {
		h.flush()
	}
	if len(h.pending.lines) == 0 {
		h.pending = newADRParagraph(raw, line)
		h.afterBullet = h.afterBullet || h.pending.bullet
	}
	// A line below a top-level header bullet that opens none of its own is
	// that bullet's prose — in its paragraph, or in a block of its own below.
	metadata := h.afterBullet && !h.pending.bullet
	h.pending.lines = append(h.pending.lines, adrLine{n, raw, metadata})
	if heading {
		h.flush() // a heading is a paragraph of its own
	}
	return h.afterBullet
}

// flush reads the paragraph collected so far: masked whole (maskParagraph),
// then line by line.
func (h *adrHeader) flush() {
	if len(h.pending.lines) == 0 {
		return
	}
	p := h.pending
	h.pending, h.inRelation = adrParagraph{}, false
	raws := make([]string, len(p.lines))
	for i, l := range p.lines {
		raws[i] = l.raw
	}
	masked := strings.Split(maskParagraph(strings.Join(raws, "\n")), "\n")
	for i, l := range p.lines {
		h.readLine(l.n, l.raw, masked[i], i > 0 || l.metadata)
	}
}

// readLine reads one line of a paragraph against its masked text: the
// status, a relation line, or prose where a field written outside the
// grammar is refused. A line continuing a paragraph, or a block below a
// top-level header bullet, is that bullet's prose: there, only a field
// opening the line is misspelled, and a record link is refused in the
// paragraph of a relation line alone.
func (h *adrHeader) readLine(n int, raw, text string, continues bool) {
	line := strings.TrimSpace(raw)
	lead := len(raw) - len(strings.TrimLeftFunc(raw, unicode.IsSpace))
	tail := len(strings.TrimRightFunc(raw, unicode.IsSpace))
	if tail < lead {
		tail = lead
	}
	prose := text[lead:tail]
	if continues {
		// Where "status:" may be quoted; only a line that OPENS as a field is
		// a misspelled one.
		h.refuseMisspelled(n, line, prose, false)
		if h.inRelation && recordLinkIn(prose) {
			h.refuse(n, "a record link on a line continuing a relation — every target opens the relation line, joined by `, `, ` and ` or `, and `")
		}
		return
	}
	switch {
	case strings.HasPrefix(raw, adrStatusPrefix):
		h.readStatus(n, raw, text)
	case h.readRelation(n, raw, text):
		h.inRelation = true
	default:
		// The page's `# ` title — its first `# ` line — is not a field: only
		// a field opening it is read there. A later `# ` line is header prose.
		title := !h.titleSeen && strings.HasPrefix(raw, "# ")
		h.titleSeen = h.titleSeen || title
		h.refuseMisspelled(n, line, prose, !title)
	}
}

// isHeading reports whether a trimmed line opens an ATX heading: one to six
// `#`, then a space, a tab or the line's end (`##x` and `####### x` are
// prose).
func isHeading(line string) bool {
	i := 0
	for i < len(line) && line[i] == '#' {
		i++
	}
	return i >= 1 && i <= 6 && (i == len(line) || line[i] == ' ' || line[i] == '\t')
}

// indentCol is the column a line's content starts at: a space counts one, a
// tab reaches the next multiple of four.
func indentCol(raw string) int {
	col := 0
	for i := 0; i < len(raw); i++ {
		switch raw[i] {
		case ' ':
			col++
		case '\t':
			col += 4 - col%4
		default:
			return col
		}
	}
	return col
}

// refuseMisspelled refuses a header line that declares a status or a
// relation outside the grammar: anywhere in the line when inline is set,
// only as the line's opening field otherwise — a line continuing a bullet
// is that bullet's prose, where "status:" may be quoted. The line is judged
// on its masked text: what a code span quotes is not a declaration.
func (h *adrHeader) refuseMisspelled(n int, line, text string, inline bool) {
	status, relation := adrStatusLeadRe.MatchString(text), adrRelationLikeRe.MatchString(text)
	if inline {
		status = adrStatusLikeRe.MatchString(text)
		relation = relation || adrRelationInlineRe.MatchString(text)
	}
	switch {
	case status:
		h.refuse(n, "a status written outside the grammar (%q) — the one form is `%s <Word>`, Word one of %s",
			clip(line), adrStatusPrefix, strings.Join(adrStatuses, ", "))
	case relation:
		h.refuse(n, "a relation written outside the grammar (%q) — the one form is `- **<Relation>**: [ADR-NNN](NNN-slug.md)`, Relation one of %s",
			clip(line), relationList())
	}
}

// finish closes the header: at the first section, or at the end of a record
// that has none.
func (h *adrHeader) finish(n int) {
	h.flush()
	if h.done {
		return
	}
	h.done = true
	if h.statusLine == 0 {
		h.refuse(n, "no `%s <Word>` line above the first section — every record states its status, one of %s",
			adrStatusPrefix, strings.Join(adrStatuses, ", "))
	}
}

// readStatus reads the status line; text is its masked form, byte for byte.
func (h *adrHeader) readStatus(n int, raw, text string) {
	value := strings.TrimPrefix(raw, adrStatusPrefix)
	if h.statusLine != 0 {
		h.refuse(n, "a second status line (the first is line %d) — a record has one status", h.statusLine)
		return
	}
	h.statusLine = n
	if !afterOneSpace(value) {
		h.refuse(n, "the status word must follow `%s` after one space", adrStatusPrefix)
		return
	}
	word := adrStatusWordRe.FindString(value[1:])
	if !isADRStatus(word) {
		h.refuse(n, "status %q is not one of %s (written exactly so)", firstWord(value[1:]), strings.Join(adrStatuses, ", "))
		return
	}
	h.status = word
	// The status's note is prose, where a relation declared with a colon or
	// a second status is a field written outside the grammar.
	h.refuseMisspelled(n, value[1:], text[len(raw)-len(value)+1:], true)
}

// readRelation parses a canonical relation line and reports whether the
// line was one; text is its masked form, byte for byte.
func (h *adrHeader) readRelation(n int, raw, text string) bool {
	for _, rel := range adrRelations {
		if !strings.HasPrefix(raw, rel.prefix()) {
			continue
		}
		value := strings.TrimPrefix(raw, rel.prefix())
		if !afterOneSpace(value) {
			h.refuse(n, "the targets of %q must follow its colon after one space", string(rel))
			return true
		}
		rest := value[1:]
		var targets []adrTarget
		for {
			m := adrLinkRe.FindStringSubmatch(rest)
			if m == nil {
				break
			}
			if !adrTargetFileRe.MatchString(m[1]) {
				h.refuse(n, "%s target %q is not a record's file name in docs/adr — a link opening the value or following `, `, ` and ` or `, and ` is a target, and numbers are used twice, so a relation names the FILE (`NNN-slug.md`)",
					string(rel), m[1])
				return true
			}
			targets = append(targets, adrTarget{file: m[1], line: n})
			rest = rest[len(m[0]):]
			sep := adrLinkSepRe.FindString(rest)
			if sep == "" || !adrLinkRe.MatchString(rest[len(sep):]) {
				break
			}
			rest = rest[len(sep):]
		}
		if len(targets) == 0 {
			h.refuse(n, "%s names no record — its value opens with `[ADR-NNN](NNN-slug.md)` (numbers are used twice, the file name is the key)",
				string(rel))
			return true
		}
		if recordLinkIn(text[len(text)-len(rest):]) {
			h.refuse(n, "%s names a record after its targets (%q) — every target opens the line, joined by `, `, ` and ` or `, and `",
				string(rel), clip(rest))
			return true
		}
		h.relations[rel] = append(h.relations[rel], targets...)
		return true
	}
	return false
}

// afterOneSpace reports whether a field's value opens with exactly one
// space: none, two, a tab or any other space (a no-break space) before the
// word is outside the grammar.
func afterOneSpace(value string) bool {
	if !strings.HasPrefix(value, " ") {
		return false
	}
	r, _ := utf8.DecodeRuneInString(value[1:])
	return !unicode.IsSpace(r)
}

// recordLinkIn reports whether a masked header text links a record's file:
// through a markdown destination (`](` — maskParagraph leaves a `]` visible
// exactly where a link opens: one no `[` opened, one that opens no link, one
// inside raw HTML or inside a link's destination or title is made literal),
// an HTML `href`, or a URL of this repository written bare, which GitHub
// renders as a link — its closing punctuation, an unbalanced parenthesis
// included, is not CommonMark's autolink's.
func recordLinkIn(text string) bool {
	for _, m := range adrDestRe.FindAllStringSubmatch(text, -1) {
		if dest := m[1] + m[2]; dest != "" && recordDestination(dest) {
			return true
		}
	}
	for _, url := range adrBareURLRe.FindAllString(text, -1) {
		if recordDestination(strings.TrimRight(url, ".,:;!?)")) {
			return true
		}
	}
	return false
}

// recordDestination reports whether a link's destination names a record's
// file: its dot segments resolved (`path.Clean` — `././004-d.md` and
// `adr/../004-d.md` are the file name, `docs/adr/./004-d.md` and
// `docs/x/../adr/004-d.md` the path through the directory, while
// `../004-d.md` and `docs/adr/../004-d.md` leave it, #3991), a relative or a
// root-relative path being the file name or going through an `adr/`
// directory, and a URL — any scheme, `www.` or two slashes — going through
// one behind `iterion-cloud/iterion/`, its path resolved from the host's
// root as a browser resolves it (`..` above it stops there) and its owner
// and name read case-insensitively, as every host serving the repository
// reads them. Another repository's `docs/adr/` is not this tree's.
func recordDestination(dest string) bool {
	if k := strings.IndexAny(dest, "?#"); k >= 0 {
		dest = dest[:k]
	}
	url := strings.HasPrefix(strings.ToLower(dest), "www.") || strings.HasPrefix(dest, "//")
	if i := strings.IndexByte(dest, ':'); i >= 0 && !strings.Contains(dest[:i], "/") {
		dest, url = dest[i+1:], true // a scheme: what follows it is the URL's
	}
	if !url {
		p := strings.TrimPrefix(path.Clean(dest), "/") // a leading `/` is the repository's root; a leading `..` stays
		return adrBareRecordRe.MatchString(p) || adrThroughADRRe.MatchString(p)
	}
	_, p, _ := strings.Cut(strings.TrimPrefix(dest, "//"), "/") // the host ends at the first slash
	const repo = "iterion-cloud/iterion/"
	p = strings.TrimPrefix(path.Clean("/"+p), "/")
	if len(p) <= len(repo) || !strings.EqualFold(p[:len(repo)], repo) {
		return false
	}
	return adrThroughADRRe.MatchString(p[len(repo):])
}

// maskParagraph fills a header paragraph's inline code spans with `x`, byte
// for byte — a line ending kept, so the lines stay the lines: a link a span
// quotes is text, not a link the header makes, and a span after an
// emphasised key is prose, not the punctuation a field is read on
// (`**Amends** `pkg/runtime`.`). Spans are read as CommonMark reads them, the
// paragraph whole: a backtick run opens a span closed by the next run of the
// same width, on the same line or a later one, a run with no closer in the
// paragraph is literal, and a backslash escapes ASCII punctuation alone —
// so an escaped backtick opens nothing, and an escaped pair around a link
// hides no link. Inside a span a backslash is literal. Read left to right,
// raw HTML (angleSpan), an autolink or a link that opens before a backtick
// binds tighter than the span: a backtick inside one opens nothing (#3991).
//
// Brackets are read as CommonMark's delimiter stack reads them, so that a
// `](` the text shows is a link's and only a link's: a `]` no `[` opened is
// literal, and so is a `]` that opens no link (`(see x)`, a destination
// never closed); a `[` is consumed by the `]` that closes it, link or no
// link; a link may hold no link — when one forms, the `[`s before its opener
// open no link after it (an image's may: an image holds links). What a
// parsed link's destination and title hold is an `href` and an attribute,
// not markdown: its brackets are made literal, and its backticks open no
// span.
func maskParagraph(text string) string {
	b := []byte(text)
	var openers []bool // the `[`s not yet closed, oldest first; true for an image's (`![`)
	for i := 0; i < len(text); {
		w := 0 // what the case consumed past its first byte
		switch text[i] {
		case '\\':
			if escaped(text, i) {
				i += 2
			} else {
				i++
			}
			continue
		case '<':
			w = max(1, angleSpan(text, i)) - 1
			fillBrackets(b, text, i, i+w+1)
		case '[':
			// `![` opens an image unless the `!` is escaped — by a backslash no
			// backslash of a run before it escapes (`\\!` is an escaped backslash, then an image).
			image := i > 0 && text[i-1] == '!'
			if image {
				k := i - 2
				for k >= 0 && text[k] == '\\' {
					k--
				}
				image = (i-2-k)%2 == 0
			}
			openers = append(openers, image)
		case ']':
			if len(openers) == 0 {
				b[i] = 'x' // no `[` opened it: literal, as in CommonMark
			} else {
				image := openers[len(openers)-1]
				openers = openers[:len(openers)-1]
				if to := linkSpan(text, i+1); to >= 0 {
					fillBrackets(b, text, i+2, to-1)
					w = to - (i + 1)
				} else {
					b[i] = 'x' // it opens no link: literal
				}
				if !image && w > 0 {
					// A link formed: no link opener below it opens another.
					kept := openers[:0]
					for _, img := range openers {
						if img {
							kept = append(kept, img)
						}
					}
					openers = kept
				}
			}
		case '`':
			width := backtickRun(text, i)
			end := closingRun(text, i+width, width)
			if end < 0 {
				i += width
				continue
			}
			for k := i; k < end; k++ {
				if b[k] != '\n' {
					b[k] = 'x'
				}
			}
			i = end
			continue
		default:
		}
		i += 1 + w
	}
	return string(b)
}

// closingRun is the index right after the next backtick run of the given
// width at or after i, or -1 when the text holds none.
func closingRun(text string, i, width int) int {
	for j := i; j < len(text); {
		if text[j] != '`' {
			j++
			continue
		}
		if w := backtickRun(text, j); w == width {
			return j + w
		} else {
			j += w
		}
	}
	return -1
}

// fillBrackets makes the brackets of a run of raw HTML, of an autolink or of
// a parsed link's destination and title literal: none opens or closes a link
// inside one, so a `](` there — an attribute's value quoting a link, a link
// cited in a title, a bracket of a destination — names no record.
func fillBrackets(b []byte, text string, from, to int) {
	for k := from; k < to && k < len(text); k++ {
		if text[k] == '[' || text[k] == ']' {
			b[k] = 'x'
		}
	}
}

// angleSpan is the width of the raw HTML or the autolink opening at i, as
// CommonMark reads it (adrAngleRe), or 0 when none opens there.
func angleSpan(text string, i int) int {
	return len(adrAngleRe.FindString(text[i:]))
}

// linkDestinationSpan is the width of the inline link opening at i, right
// after a `]`, as CommonMark reads it (linkSpan): 0 when none opens there.
func linkDestinationSpan(text string, i int) int {
	to := linkSpan(text, i)
	if to < 0 {
		return 0
	}
	return to - i
}

// linkSpan is the inline link opening at i, right after a `]`, as CommonMark
// reads it: `(`, then a destination, a title and `)`, each optional and
// separated by whitespace — a line ending included. It reports the index
// right after the `)`, or -1 when no link opens there: text in parentheses
// that is no link (`(see `x`)`) holds code spans of its own (#3991). A bare
// destination holds no whitespace and balanced parentheses, a backslash
// escaping ASCII punctuation alone — before anything else the destination
// ends there; one in angle brackets may hold whitespace and an unbalanced
// parenthesis, its `>` and `<` escaped by a backslash, and ends at a `<`, a
// line ending or the text's end.
func linkSpan(text string, i int) int {
	if i >= len(text) || text[i] != '(' {
		return -1
	}
	j := skipSpaces(text, i+1)
	if j < len(text) && text[j] == '<' {
		j++
		for j < len(text) && text[j] != '>' && text[j] != '<' && text[j] != '\n' {
			if escaped(text, j) {
				j++
			}
			j++
		}
		if j >= len(text) || text[j] != '>' {
			return -1
		}
		j++
	} else {
		depth := 0
		for j < len(text) {
			c := text[j]
			if isSpace(c) || (c == ')' && depth == 0) {
				break
			}
			switch c {
			case '\\':
				if escaped(text, j) {
					j++
				}
			case '(':
				depth++
			case ')':
				depth--
			}
			j++
		}
		if depth != 0 {
			return -1
		}
	}
	j = skipSpaces(text, j)
	if j < len(text) && text[j] != ')' {
		if j = linkTitleEnd(text, j); j < 0 {
			return -1
		}
		j = skipSpaces(text, j)
	}
	if j >= len(text) || text[j] != ')' {
		return -1
	}
	return j + 1
}

// linkTitleEnd is the index right after the link title opening at i, in
// double quotes, single quotes or parentheses — it ends at the first closer
// and may span lines — or -1 when none opens there. A backslash in a title
// escapes the title's own closer and a backslash, as micromark reads it;
// before anything else it is a literal backslash and the title goes on
// (`"x\ y"`, a backslash before a line ending).
func linkTitleEnd(text string, i int) int {
	var close byte
	switch text[i] {
	case '"':
		close = '"'
	case '\'':
		close = '\''
	case '(':
		close = ')'
	default:
		return -1
	}
	for j := i + 1; j < len(text); j++ {
		switch text[j] {
		case '\\':
			if j+1 >= len(text) {
				return -1
			}
			if text[j+1] == close || text[j+1] == '\\' {
				j++
			}
		case close:
			return j + 1
		}
	}
	return -1
}

// skipSpaces is the index of the first byte at or after i that is no space,
// tab or line ending.
func skipSpaces(text string, i int) int {
	for i < len(text) && isSpace(text[i]) {
		i++
	}
	return i
}

// escaped reports whether the backslash at i escapes the byte after it:
// ASCII punctuation alone is escapable, as CommonMark reads a backslash.
func escaped(text string, i int) bool {
	return text[i] == '\\' && i+1 < len(text) && asciiPunct(text[i+1])
}

// asciiPunct reports whether b is ASCII punctuation: `!` to `/`, `:` to
// `@`, `[` to backtick, `{` to `~`.
func asciiPunct(b byte) bool {
	return (b >= '!' && b <= '/') || (b >= ':' && b <= '@') || (b >= '[' && b <= '`') || (b >= '{' && b <= '~')
}

func isSpace(b byte) bool { return b == ' ' || b == '\t' || b == '\n' }

// backtickRun is the width of the backtick run starting at i.
func backtickRun(text string, i int) int {
	j := i
	for j < len(text) && text[j] == '`' {
		j++
	}
	return j - i
}

func isADRStatus(word string) bool {
	for _, s := range adrStatuses {
		if word == s {
			return true
		}
	}
	return false
}

func relationList() string {
	names := make([]string, len(adrRelations))
	for i, r := range adrRelations {
		names[i] = string(r)
	}
	return strings.Join(names, ", ")
}

func firstWord(s string) string {
	if f := strings.Fields(s); len(f) > 0 {
		return f[0]
	}
	return ""
}

func clip(s string) string {
	const max = 80
	if r := []rune(s); len(r) > max {
		return string(r[:max]) + "…"
	}
	return s
}

// checkADRCorpus runs the checks that span records — a relation's target
// exists, it names the record back, and Superseded agrees with Superseded
// by — after every record's own problems. Headers come in path order, so the
// report is stable.
func checkADRCorpus(headers []*adrHeader) []string {
	byFile := make(map[string]*adrHeader, len(headers))
	for _, h := range headers {
		byFile[h.file] = h
	}
	var problems []string
	for _, h := range headers {
		problems = append(problems, h.problems...)
	}
	for _, h := range headers {
		refuse := func(line int, format string, args ...any) {
			problems = append(problems, fmt.Sprintf("%s:%d: ", h.rel, line)+fmt.Sprintf(format, args...))
		}
		for _, rel := range adrRelations {
			for _, t := range h.relations[rel] {
				target, ok := byFile[t.file]
				if !ok {
					refuse(t.line, "%s %s, which is not a record in docs/adr", string(rel), t.file)
					continue
				}
				if !names(target.relations[rel.inverse()], h.file) {
					refuse(t.line, "%s %s, but %s has no `%s [ADR-NNN](%s)` line — relations are reciprocal",
						string(rel), t.file, target.rel, rel.inverse().prefix(), h.file)
				}
			}
		}
		superseded := len(h.relations[adrSupersededBy]) > 0
		switch {
		case h.status == "Superseded" && !superseded:
			refuse(h.statusLine, "status Superseded with no `%s` line naming the record that replaces it", adrSupersededBy.prefix())
		case superseded && h.status != "" && h.status != "Superseded":
			refuse(h.relations[adrSupersededBy][0].line, "Superseded by a record while the status says %s — a record replaced whole is Superseded, one that stays in force in part is Amended by",
				h.status)
		}
	}
	return problems
}

func names(targets []adrTarget, file string) bool {
	for _, t := range targets {
		if t.file == file {
			return true
		}
	}
	return false
}
