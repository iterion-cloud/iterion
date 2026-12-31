package mdcode

import (
	"sort"
	"strconv"
	"strings"
)

// GitHub renders a page with cmark-gfm, whose parser reads the page line by
// line in two phases. The first, the block structure, decides alone which
// lines are a table's and which are so much text: it matches every open
// container against the start of the line, opens new blocks on what remains,
// and hands the rest to the block that stands. The second reads inlines
// inside the blocks the first drew. This file is a port of that first phase
// from github/cmark-gfm — src/blocks.c and extensions/table.c, the tree as
// it stood in 2023-07 —, under the parser's own names, so that a rule can be
// read against its source: checkOpenBlocks, openNewBlocks, addTextToContainer.
//
// Why a port and not a reading of our own. A line is a row of a table when
// the paragraph it stands in turned into a table on the line under it; and
// when that paragraph stands, ends, or is continued below its container's
// margin is the parser's whole algorithm — containers matched from the page
// down, a line that matches none and still joins their paragraph, a table
// extension tried on a line that matched them all. A reading that holds a
// flag per rule diverges from it a shape at a time (#4690, six rounds); the
// port diverges only where GitHub does from its published source, and each
// of those is measured on GitHub's markdown endpoint and marked at its rule:
//
//   - a `script`, `pre`, `style` or `textarea` block opens on its name in
//     any case, followed by the line's end as by a space, and ends on the
//     close of any of the four in any case — where the source reads lower
//     case and a space alone;
//   - so do a `<![CDATA[` block and a block-level tag: `<![cdata[` and
//     `<TABLE>` open one, where the source reads the upper and the lower
//     case alone;
//   - the sanitizer's reading of the rendered page, which the source does
//     not have: a comment an HTML block's lines leave open — one the
//     closing line opened again, one a block of another type carries in its
//     text, a script's or a pre's included — holds the rest of the page from
//     its opener until a line whose rendering carries a `-->`: an HTML
//     block's raw line, or a raw inline construct — a tag's attribute, a
//     comment, a processing instruction, a declaration (a line's end
//     separates its name as a space does), a CDATA section —, on a
//     paragraph's lines read together, a heading's, a row cell's. A code
//     span's content, an autolink's address, a character a backslash escapes
//     and text render escaped, and close nothing. An opener the sanitizer
//     reads inside a tag, a processing instruction, a declaration or a CDATA
//     section opens no comment, and `<!-->` and `<!--->` are whole comments.
//     A tag the block leaves open holds the page after it: until the first
//     block that renders a `>` — a table there swallowed, a container's end
//     closing it —; where a quoted value stands open the reading goes on
//     inside it until a raw quote of what the page renders closes it: an HTML
//     block's raw line, the raw inline constructs of a paragraph's lines read
//     together, a heading's, each of a row's cells, and the quotes of the
//     markup cmark-gfm itself renders — an aligned cell's style, a fence's
//     info string, an ordered list's start. Escaped content — a code block's,
//     a code span's — and a task item's checkbox are the value's text. Each
//     measured on the endpoint;
//     So does a processing instruction, a declaration, a CDATA section or a
//     closing tag no name follows that the block leaves without its `>`. The
//     port reads each HTML block's lines alone and composes the readings in
//     the page's order, each block from where the page's reading stands: an
//     opener inside a hold not yet released, or inside a tag not yet closed,
//     was their text, and holds nothing. Each measured on the endpoint;
//   - footnote definitions are read: GitHub runs the extension.
//
// Kept as the source keeps them, in the integer it holds each: a fence's
// length in a byte — a fence longer than 255 is closed by 255 —, a row's
// cells in sixteen bits — the row that reaches 65536 is refused, and ends
// its table —, a list's depth at a hundred and a table's added cells at
// 524288. Each measured on the endpoint.
//
// Not ported, because no table hangs on it: the link, reference and footnote
// machinery — reference definitions (a paragraph of them alone, followed by
// `===`, is a heading here where GitHub renders none; a definition's lines
// are read as a paragraph's text), links and images (a link's destination and
// title and an image's description are read as text, where cmark consumes
// them), a footnote definition no reference names (nothing of it renders on
// GitHub; its tables are read here) and the place of a referenced one's
// content, which GitHub renders at the page's end —, the tightness of a
// list, and the rest of the second phase. Where one of these carries a
// `-->` in a raw construct, a hold is released here that GitHub keeps: the
// guarantee test holds each such page to differ. Front matter is the page's
// own, read before the parser: a block the first line opens and a line
// closes is held, as GitHub's file view holds a valid one — the markdown
// endpoint reads none as front matter, so the two disagree on a table
// written inside one.

// LineKind is what the parser made of one line of a page.
type LineKind uint8

const (
	KindHeld      LineKind = iota + 1 // no block of the line stands on GitHub: front matter, a page an unclosed HTML comment holds — which renders nothing —, or the lines a tag an HTML block leaves open holds — a table there renders as its text
	KindBlank                         // nothing renders of the line
	KindParagraph                     // a paragraph's text
	KindHeading                       // a heading's text
	KindCode                          // a code block's line, fenced or indented
	KindHTML                          // an HTML block's line
	KindRow                           // a row of a table — the header's is the first
	KindDelimiter                     // the delimiter row a table opens on: nothing renders of it
	KindOther                         // a block that carries no text: a thematic break, a quote or a list item its marker opens alone
)

// String names the kind, for what a failure shows.
func (k LineKind) String() string {
	switch k {
	case KindHeld:
		return "front matter"
	case KindBlank:
		return "blank"
	case KindParagraph:
		return "paragraph"
	case KindHeading:
		return "heading"
	case KindCode:
		return "code"
	case KindHTML:
		return "html"
	case KindRow:
		return "row"
	case KindDelimiter:
		return "delimiter"
	case KindOther:
		return "block"
	}
	return "none"
}

// The containers a line's block stands in, as LineBlock.In holds them.
const (
	InItem uint8 = 1 << iota
	InQuote
	InFootnote
)

// LineBlock is the parser's reading of one line of the page: its number on
// the page is its index plus one.
type LineBlock struct {
	Kind LineKind
	// Text is the line as its block read it: the containers' prefixes — a
	// quote's marker, an item's margin — and the leading whitespace left
	// behind. Empty where the kind holds no text.
	Text string
	// Lazy says a paragraph's line matched none of the open containers: it
	// joins their paragraph below their margin, and no table opens from it.
	Lazy bool
	// Indent is the columns between the margin of the containers the line
	// matched and the line's text: the extension is not tried on a line four
	// or more stand under an open paragraph.
	Indent int
	// In is the open containers the line's block stands in — a list item's, a
	// blockquote's, a footnote definition's —, a lazy line's among them: the
	// paragraph it joined is theirs.
	In uint8
	// Para is the first line of the paragraph the line is part of, zero
	// where it is none's.
	Para int
	// Cells is how many cells the table extension's row scanner cuts in
	// Text. Any line cuts one at the least; a row's past its header's count
	// are not rendered.
	Cells int
	// Table is the table's number, one-based, for a row and for the
	// delimiter row.
	Table int
	// Fenced says a code line's block is fenced; false, it is an indented
	// code block.
	Fenced bool
	// HTML is the type of the HTML block the line is in, as the spec numbers
	// them, one to seven; zero where the line is none's. Nothing of any type
	// renders as markdown — a row among a block's lines is its text —, and a
	// blank line ends the sixth and seventh alone.
	HTML int
}

// Table is a table GitHub renders: the line of its header row, that of the
// delimiter row which made its paragraph a table, and those of its data rows.
type Table struct {
	Header    int
	Delimiter int
	Width     int
	Rows      []int
}

// ReadBlocks reads the page as GitHub's parser does: one LineBlock per line
// of Lines — front matter as KindHeld, which FrontMatterScanner skips as the
// page's own, where the block it opens on the first line closes; and as
// KindHeld too the lines an unclosed HTML comment holds, from its opener to
// the line whose rendering closes it, or the page's end, and those a tag an
// HTML block leaves open holds —, and the tables GitHub renders, in the
// order of the page. A byte-order mark standing first
// on the page is passed over, as cmark-gfm does on its first line; one
// anywhere else is a character of its line.
func ReadBlocks(doc string) ([]LineBlock, []Table) {
	raw := Lines(strings.TrimPrefix(doc, "\uFEFF"))
	p := &blockParser{root: &block{kind: bDocument, open: true}}
	p.cur = p.root
	lines := make([]LineBlock, len(raw))
	p.lines = lines
	p.homes = make([]*block, len(raw))
	p.markup = make([]string, len(raw))
	var front FrontMatterScanner
	closes := frontMatterCloses(raw)
	for i, line := range raw {
		if closes && front.Skip(line) {
			lines[i] = LineBlock{Kind: KindHeld}
			p.lineNumber++ // the page's line numbers are kept, front matter or not
			continue
		}
		p.processLine(line, &lines[i])
	}
	held := heldLines(lines, p.htmlBlocks, p.homes, p.tables, p.markup)
	rendered := p.tables[:0]
	for _, t := range p.tables {
		if !held[t.Header-1] { // nothing of a table the sanitizer drops renders
			rendered = append(rendered, t)
		}
	}
	for i := range lines {
		if held[i] {
			lines[i] = LineBlock{Kind: KindHeld, Text: lines[i].Text}
			continue
		}
		if text := lines[i].Text; text != "" {
			lines[i].Cells, _, _ = rowFromString(text + "\n")
		}
	}
	return lines, rendered
}

// frontMatterCloses says whether the page opens a front matter block on its
// first line and a line of it closes the block. FrontMatterScanner alone
// holds the rest of a page whose block never closes; GitHub reads no front
// matter there — the first line is a thematic break, and the page is
// markdown —, as its markdown endpoint renders it.
func frontMatterCloses(raw []string) bool {
	var front FrontMatterScanner
	if !front.Skip(raw[0]) { // Lines gives a page at least one line
		return false
	}
	for _, line := range raw[1:] {
		if frontMatterEnd.MatchString(line) {
			return true
		}
	}
	return false
}

const (
	codeIndent     = 4
	tabStop        = 4
	maxListDepth   = 100     // the parser's MAX_LIST_DEPTH
	maxSparedCells = 524288  // the table extension's MAX_AUTOCOMPLETED_CELLS
	maxFenceLength = 255     // the source keeps a fence's length in a byte
	maxRowCells    = 1 << 16 // … and a row's column count in sixteen bits: the row that reaches them is refused
)

type blockKind uint8

const (
	bDocument blockKind = iota
	bQuote
	bList
	bItem
	bParagraph
	bHeading
	bCode
	bHTML
	bThematic
	bFootnote
	bTable
	bRow
)

// block is a node of the structure. A parent's last child is the way down:
// the walk of the open containers goes through it while it stands open, and
// a block that ended is a parent's no more.
type block struct {
	kind     blockKind
	parent   *block
	last     *block
	hasChild bool
	open     bool

	list        listData // a list's, and an item's
	fenced      bool     // a code block's: fenced, or indented
	fenceChar   byte
	fenceLength int
	fenceOffset int
	setext      bool     // a heading's: a paragraph that a line of `=` or `-` made one
	htmlType    int      // an HTML block's type, one to seven
	lines       []string // a paragraph's, each as its block read it and its newline included
	numbers     []int
	visited     bool // … and whether a delimiter row failed to make it a table: none after will
	width       int  // a table's: the cells its header holds
	id          int  // … and its number in the page
	spared      int  // … and the cells it added to rows shorter than its header, which it stops at half a million
}

type blockParser struct {
	root   *block
	cur    *block // the block the last line ended in
	tables []Table
	lines  []LineBlock

	lineNumber int
	line       string // the line, a newline appended: the parser's input
	offset     int    // a byte of it, and the column that byte stands at
	column     int

	firstNonspace       int
	firstNonspaceColumn int
	indent              int // the whitespace before the first non-space, in columns
	blank               bool
	partialTab          bool // advancing columns stopped inside a tab
	killPos             int  // where the thematic break scan last stopped on the line

	htmlBlocks []*block // the HTML blocks, their lines kept: the sanitizer's reading is made of them once the page is read
	homes      []*block // each line's: the container its content stands in, after the line opened its own
	markup     []string // each line's: the start tags the parser's own rendering puts before its text where they carry quotes — an ordered list's start, a fenced block's info string —, which are raw on the page
	out        *LineBlock
}

// noteMarkup notes what the parser's own rendering puts before the current
// line's text where it carries quotes (markup). Read off the page — no line
// stands —, there is nothing to note it on.
func (p *blockParser) noteMarkup(s string) {
	if p.lineNumber > 0 {
		p.markup[p.lineNumber-1] = s
	}
}

// containerOf is the container a block stands in — a quote's, an item's, a
// footnote definition's, the page —, the leaf it is put back.
func containerOf(b *block) *block {
	for {
		switch b.kind {
		case bParagraph, bHeading, bCode, bHTML, bThematic, bTable, bRow:
			b = b.parent
			continue
		}
		return b
	}
}

// holdStart is where GitHub's sanitizer reads an opener on the page — a
// comment's, a tag's, a construct read to the first `>`'s —: its line, and the
// byte of the opener in the line.
type holdStart struct{ line, col int }

// openTag is a tag an HTML block's lines leave open at their end — no `>`
// stands after it, outside its quotes —, or a processing instruction, a
// declaration, a CDATA section, a closing tag no name follows that the lines
// leave without their `>`: both read the same, until the first `>` rendered
// after the block. And where the block ends.
type openTag struct {
	at    holdStart // the opener
	after int       // the line after the block's last, zero-based
	in    tagReader // the sanitizer where the block's lines ended: inside a quoted value it goes on, in a name or before an attribute a `>` closes it
	home  *block    // the container the block stands in
}

func (p *blockParser) at(i int) byte { return at(p.line, i) }

// processLine is S_process_line: one line of the page.
func (p *blockParser) processLine(raw string, out *LineBlock) {
	p.lineNumber++
	p.out = out
	p.line = raw + "\n"
	p.offset = 0
	p.column, p.firstNonspace, p.firstNonspaceColumn = 0, 0, 0
	p.killPos, p.indent, p.blank, p.partialTab = 0, 0, false, false

	container, allMatched, goon := p.checkOpenBlocks()
	if !goon { // a closing fence: the line is the code block's last
		out.Kind, out.Fenced, out.Text = KindCode, true, strings.TrimSpace(raw)
		return
	}
	lastMatched := container
	p.openNewBlocks(&container, allMatched)
	p.homes[p.lineNumber-1] = containerOf(container)
	p.addTextToContainer(container, lastMatched)
}

// whole is where a hold ends on a line that is not an HTML block's: the line
// is held whole, and no reading resumes in it.
const whole = 1 << 30

// fenceMarkup stands for what a fenced block's first line renders before its
// content — `<pre><code class="language-INFO">`, the info string escaped, so
// that no quote of it is raw —: its quotes are the reading's, the info's own.
const fenceMarkup = `<pre><code class="language-">`

// heldLines marks the lines GitHub's sanitizer leaves unrendered. The
// sanitizer reads the rendered page once, from its first byte, and is inside
// one thing at a time. A comment an HTML block's lines leave open holds the
// page from its opener until a line whose rendering carries a `-->`: an HTML
// block's raw line, or a raw inline construct — a comment, a processing
// instruction, a declaration, a CDATA section, an open or a closing tag — on a
// paragraph's lines read together, a heading's, each of a row's cells. A code
// span's content, an autolink's address, a character a backslash escapes and
// text render escaped, and close nothing. A tag the block leaves open holds
// the page after it until the first block that renders a `>` — a table there
// swallowed, a block of HTML that renders none read through, a container's
// end closing it —; where a quoted value stands open the reading goes on
// inside it — its lines are the value's text, whatever block they are —,
// until a raw quote of what the page renders closes it: an HTML block's raw
// line, the raw inline constructs of a paragraph's lines read together, a
// heading's, each of a row's cells, and the quotes of the markup cmark-gfm
// renders itself (markup) — an aligned cell's style, a fence's info string,
// an ordered list's start —; the `>` after it closing the tag; none closing
// it, the page ends inside it.
//
// The port reads each HTML block's lines alone (sanitizerReads), and reads a
// block from where the page's reading stands when the block begins: its first
// byte, or just past the `-->` of a hold that reached into it, the `>` that
// closed a tag in it. An opener that stands before that — a tag inside a hold
// not yet released, a comment inside a tag not yet closed — was the hold's
// text, and holds nothing. Each read measured on the endpoint.
func heldLines(lines []LineBlock, blocks []*block, homes []*block, tables []Table, markup []string) []bool {
	held := make([]bool, len(lines))
	ordered := append([]*block(nil), blocks...)
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].numbers[0] < ordered[j].numbers[0] })
	reachLine, reachCol := 0, 0 // where what it is inside of ends: the line, and the byte the reading resumes at
	for _, b := range ordered {
		first, last := b.numbers[0], b.numbers[len(b.numbers)-1]
		fromLine, fromCol := first, 0
		if first < reachLine || first == reachLine && reachCol > 0 { // the block begins inside what the sanitizer is in
			if last < reachLine {
				continue // nothing of it is read: the hold runs past the block
			}
			fromLine, fromCol = reachLine, reachCol
		}
		reachLine, reachCol = 0, 0
		comment, tag, tagOpen := sanitizerReads(b.numbers, b.lines, fromLine, fromCol)
		if tagOpen {
			tag.home = homes[min(tag.after, len(homes))-1]
			reachLine, reachCol = holdTag(lines, &tag, homes, tables, markup, held)
			continue
		}
		if comment.line > 0 {
			reachLine, reachCol = holdComment(lines, comment, held)
		}
	}
	return held
}

// holdComment holds a comment's lines — from its opener to the line whose
// rendering carries the `-->` that closes it, that line too, or to the page's
// last — and says where the sanitizer reads on: that line, and the byte past
// the `-->` where the line is an HTML block's raw one; a line of any other
// kind is held whole, and nothing resumes in it.
func holdComment(lines []LineBlock, s holdStart, held []bool) (line, col int) {
	end, col := len(lines), whole
	for i := s.line - 1; i < end; i++ {
		text := lines[i].Text
		cut := 0
		if i == s.line-1 {
			cut = s.col + 4 // past the opener: a `-->` before it on this line is the hold before's close, and the opener's own last dash is no close
			text = text[cut:]
		}
		switch lines[i].Kind {
		case KindHTML:
			if at := strings.Index(text, "-->"); at >= 0 {
				end, col = i+1, cut+at+3
			}
		case KindHeading:
			if rawCloseLine([]string{text}) > 0 {
				end, col = i+1, whole
			}
		case KindRow:
			for _, cell := range rowCellsText(text) {
				if rawCloseLine([]string{cell}) > 0 {
					end, col = i+1, whole
				}
			}
		case KindParagraph:
			j := i + 1
			for j < end && lines[j].Kind == KindParagraph && lines[j].Para == lines[i].Para {
				j++
			}
			texts := make([]string, j-i)
			texts[0] = text
			for k := 1; k < len(texts); k++ {
				texts[k] = lines[i+k].Text
			}
			if at := rawCloseLine(texts); at > 0 {
				end, col = i+at, whole
			}
			i = j - 1
		}
	}
	for n := s.line - 1; n < end; n++ {
		held[n] = true
	}
	if end == len(lines) && col == whole {
		return end + 1, 0 // released on the page's last line, or never: no reading resumes on the page
	}
	return end, col
}

// holdTag marks what a tag an HTML block left open holds — or a construct the
// block leaves without its `>`, which reads the same (openTag) — and says
// where the sanitizer reads on. It reads the page from the tag as the tag's
// own, until a `>` closes it — the start tag of the first block after it that
// renders one. The table that stands first after the block is swallowed, its
// cells rendering as text, a block of HTML that renders no `>` is read
// through, and anything else renders as the tag's own text. A container that
// ends first closes it, by its own end tag. Inside a quoted value none of
// these is read: its lines are the value's text — a blank line, a code
// block's, a table's —, and a raw quote alone closes it: an HTML block's raw
// line; a paragraph's lines read together, a heading's, each cell of a row's,
// for their raw inline constructs; the markup the parser itself renders of
// the line (markup). Then the tag closes as above, the table the value closed
// in swallowed with its start tag; none closing it, the page ends inside it.
// Each measured on the endpoint.
func holdTag(lines []LineBlock, o *openTag, homes []*block, tables []Table, markup []string, held []bool) (line, col int) {
	reader := o.in // the tag where its block ended: inside the value it left open, if it did
	for i := o.after; i < len(lines); {
		where := i + 1                               // the line's number on the page: where the reading resumes where the tag closes on it — at its first byte, or past the `>` that closed it
		if homes[i] != o.home && reader.quote == 0 { // a container ended since the block: its end tag closed the open one — inside a quoted value it is the value's text
			return where, 0
		}
		if reader.quote != 0 && markup[i] != "" {
			if closed, _ := reader.feed(markup[i]); closed {
				return where, 0
			}
		}
		switch lines[i].Kind {
		case KindBlank:
			if reader.quote != 0 {
				held[i] = true // the value's text
			}
			i++
		case KindHTML:
			closed, at := reader.feed(lines[i].Text) // the line is read as the tag's own: a quote in it is the value's
			if closed {
				return where, at + 1
			}
			held[i] = true
			i++
		case KindRow:
			for _, t := range tables {
				if t.Header == i+1 { // the table's first line: the tag closes on the table's own start tag
					last := t.Delimiter
					if len(t.Rows) > 0 {
						last = t.Rows[len(t.Rows)-1]
					}
					for n := t.Header - 1; n < last; n++ {
						held[n] = true
					}
				}
			}
			if reader.quote == 0 {
				return where, 0
			}
			if rowCloses(&reader, lines, i, tables) { // the table's start tags were the value's text: it is swallowed, and the reading resumes
				return where, 0
			}
			held[i] = true // a quoted value stands open: the row's rendering is its text, and the reading goes on
			i++
		case KindCode:
			if reader.quote == 0 {
				return where, 0
			}
			held[i] = true // the line's content renders escaped: it is the value's text, and closes nothing
			i++
		case KindParagraph, KindHeading:
			if reader.quote == 0 {
				return where, 0
			}
			j := i + 1 // the paragraph's lines render together: a raw construct, a code span, runs through their ends
			for j < len(lines) && lines[j].Kind == KindParagraph && lines[j].Para == lines[i].Para {
				j++
			}
			texts := make([]string, j-i)
			for k := range texts {
				texts[k] = lines[i+k].Text
			}
			text := strings.Join(texts, "\n")
			if closed, at := reader.feedRaw(text); closed {
				end := i + strings.Count(text[:at], "\n") // the line the tag closed in: its rendering stands
				for n := i; n < end; n++ {
					held[n] = true
				}
				return end + 1, 0
			}
			for n := i; n < j; n++ {
				held[n] = true
			}
			i = j
		default:
			if reader.quote == 0 { // the block's start tag closes the tag
				return where, 0
			}
			held[i] = true // the delimiter row, a block that carries no text: the value's text
			i++
		}
	}
	return len(lines) + 1, 0
}

// rowCloses reads a row's rendering as the open value's text — each cell
// GitHub renders of it, as many as the header's, for its raw inline
// constructs, and before a cell of a column the delimiter row aligns the
// style its tag carries, whose quotes are raw — and says whether the tag
// closed in it.
func rowCloses(r *tagReader, lines []LineBlock, i int, tables []Table) bool {
	t := tables[lines[i].Table-1]
	cells, marks := rowCellsText(lines[i].Text), rowCellsText(lines[t.Delimiter-1].Text)
	for k := 0; k < t.Width; k++ {
		if k < len(marks) && strings.Contains(marks[k], ":") {
			closed, _ := r.feed(`<td style="text-align: left">`) // every alignment renders a quoted style
			return closed
		}
		if k < len(cells) {
			if closed, _ := r.feedRaw(cells[k]); closed {
				return true
			}
		}
	}
	return false
}

// sanitizerReads is what GitHub's sanitizer finds open at the end of an HTML
// block's lines, read from a line of them and a byte of that line: the first comment left open — its line, and the byte of
// its opener —, and a tag left open, no `>` standing after it outside its
// quotes. An opener inside a tag, a processing instruction, a declaration or
// a CDATA section is the construct's own, and opens no comment. A processing
// instruction, a declaration, a CDATA section or a closing tag no name
// follows that the lines leave without their `>` stays open as a tag does:
// the sanitizer is inside it until the first `>` after the block, whatever
// stands between. Each read measured on the endpoint.
func sanitizerReads(numbers []int, lines []string, fromLine, fromCol int) (comment holdStart, open openTag, tagOpen bool) {
	text := strings.Join(lines, "\n")
	starts := make([]int, len(lines))
	for i := 1; i < len(lines); i++ {
		starts[i] = starts[i-1] + len(lines[i-1]) + 1
	}
	where := func(at int) holdStart {
		k := 0
		for k+1 < len(starts) && starts[k+1] <= at {
			k++
		}
		return holdStart{numbers[k], at - starts[k]}
	}
	inComment := false
	for i := starts[fromLine-numbers[0]] + fromCol; i < len(text); {
		switch {
		case inComment:
			if strings.HasPrefix(text[i:], "-->") {
				inComment = false
				i += 3
				continue
			}
			i++
		case text[i] != '<':
			i++
		case strings.HasPrefix(text[i:], "<!--"):
			if strings.HasPrefix(text[i+4:], ">") || strings.HasPrefix(text[i+4:], "->") {
				i += len("<!-->") // a comment nothing is in, closed as it opens: whole
				continue
			}
			comment, inComment = where(i), true
			i += 4
		case tagStarts(text[i:]):
			n, r := tagEnd(text[i:])
			if n < 0 {
				return holdStart{}, openTag{at: where(i), after: numbers[len(numbers)-1], in: r}, true // as below: no comment stands open
			}
			i += n
		case strings.HasPrefix(text[i:], "<?"), strings.HasPrefix(text[i:], "<!"), strings.HasPrefix(text[i:], "</"):
			// a processing instruction, a declaration, a CDATA section, a closing tag no name follows: read to the first `>`
			n := strings.IndexByte(text[i+2:], '>')
			if n < 0 {
				// … and the lines hold none: the construct stays open past the block, as a tag does
				return holdStart{}, openTag{at: where(i), after: numbers[len(numbers)-1]}, true // inside a comment no tag is read: none stands open here
			}
			i += 2 + n + 1
		default:
			i++
		}
	}
	if inComment {
		return comment, openTag{}, false
	}
	return holdStart{}, openTag{}, false
}

// tagStarts says whether a tag opens at s's `<`: a letter follows it, or a
// slash and a letter.
func tagStarts(s string) bool {
	return len(s) > 1 && (isASCIILetter(s[1]) || s[1] == '/' && len(s) > 2 && isASCIILetter(s[2]))
}

// tagReader is the sanitizer inside a tag it has not finished reading, as the
// tokenizer's states are: the quote of the attribute value it is in; the
// tag's name, where every character is the name's own — an `=` or a quote
// among them —; an attribute's name, read and going on, where an `=` says its
// value follows; a value's place, an `=` read with nothing but whitespace
// since — a quote there opens a value —; an unquoted value, every character
// of which is the value's. An `=` before an attribute's name is a name
// itself. A `>` outside a value closes the tag. Each rule measured on the
// endpoint.
type tagReader struct {
	quote    byte
	value    bool
	name     bool
	attr     bool
	unquoted bool
}

// feed reads text as the tag's own — an HTML block's raw line, the raw
// constructs of another line — and says whether the tag closed in it, and at
// which byte; the reader stays where the text ends.
func (r *tagReader) feed(s string) (closed bool, at int) {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if r.quote != 0 {
			if c == r.quote {
				r.quote = 0
			}
			continue
		}
		if c == '>' {
			return true, i
		}
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' {
			r.name, r.unquoted = false, false // a name's end, an unquoted value's; before a value, nothing
			continue
		}
		if c == '/' {
			*r = tagReader{unquoted: r.value || r.unquoted} // the self-closing mark: a `>` closes, anything else is an attribute's
			continue
		}
		if c == '=' {
			switch {
			case r.name, r.unquoted:
			case r.value: // in a value's place: the value is unquoted, and starts here
				r.value, r.unquoted = false, true
			case r.attr: // an attribute's name ends: its value follows
				r.value, r.attr = true, false
			default: // before an attribute's name: an attribute named `=`
				r.attr = true
			}
			continue
		}
		if (c == '"' || c == '\'') && r.value {
			r.quote, r.value = c, false
			continue
		}
		if r.value { // a value's first character: unquoted
			r.value, r.unquoted = false, true
		}
		if !r.name && !r.unquoted {
			r.attr = true // an attribute's name, or a character of it
		}
	}
	return false, len(s)
}

// feedRaw reads a text's rendering as the tag's own: its raw inline
// constructs alone — a code span's content, a character a backslash escapes
// and text render escaped, and are a value's text —, an autolink's markup
// among them, and says whether the tag closed in them, and at which byte of
// the text: that of the `>` that closed it, of an autolink's `<`.
func (r *tagReader) feedRaw(text string) (closed bool, at int) {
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
			i += run
		case '<':
			if n := autolinkLen(text[i:]); n > 0 {
				// a link renders as `<a href="ADDRESS">ADDRESS</a>`: its quotes are raw, and the `>` of each tag — the address's own brackets and ampersands are not
				address := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(text[i+1 : i+n-1])
				if closed, _ := r.feed(`<a href="` + address + `">` + address + `</a>`); closed {
					return true, i
				}
				i += n
				continue
			}
			if n := rawInlineLen(text[i:]); n > 0 {
				if closed, at := r.feed(text[i : i+n]); closed {
					return true, i + at
				}
				i += n
				continue
			}
			i++
		default:
			if text[i] == '\\' && i+1 < len(text) && (text[i+1] == '\n' || isASCIIPunct(text[i+1])) {
				i += 2
				continue
			}
			i++
		}
	}
	return false, 0
}

// tagEnd is where the tag that starts at s's `<` ends — past its `>` —, and
// the sanitizer where the text ends inside the tag, where it does: inside a
// quoted value, or in the tag's name, before an attribute's.
func tagEnd(s string) (int, tagReader) {
	rest := s[1:]
	if len(rest) > 0 && rest[0] == '/' {
		rest = rest[1:] // a closing tag: its name follows the slash, as an opening tag's follows the bracket
	}
	r := tagReader{name: true}
	if closed, at := r.feed(rest); closed {
		return at + len(s) - len(rest) + 1, tagReader{}
	}
	return -1, r
}

// findFirstNonspace is S_find_first_nonspace: where the line's text starts,
// the columns of whitespace before it, and whether none follows.
func (p *blockParser) findFirstNonspace() {
	if p.firstNonspace <= p.offset {
		p.firstNonspace, p.firstNonspaceColumn = p.offset, p.column
	loop:
		for p.firstNonspace < len(p.line) {
			switch c := p.line[p.firstNonspace]; c {
			case ' ':
				p.firstNonspace++
				p.firstNonspaceColumn++
			case '\t':
				p.firstNonspace++
				p.firstNonspaceColumn += tabStop - p.firstNonspaceColumn%tabStop
			default:
				break loop
			}
		}
	}
	p.indent = p.firstNonspaceColumn - p.column
	p.blank = isLineEnd(p.at(p.firstNonspace))
}

// advanceOffset is S_advance_offset: count bytes, or count columns where
// columns says so — and a tab those stop inside is left to the text.
func (p *blockParser) advanceOffset(count int, columns bool) {
	for count > 0 {
		c := p.at(p.offset)
		if c == 0 {
			return
		}
		if c != '\t' {
			p.partialTab = false
			p.offset++
			p.column++
			count--
			continue
		}
		toTab := tabStop - p.column%tabStop
		if !columns {
			p.partialTab = false
			p.column += toTab
			p.offset++
			count--
			continue
		}
		step := toTab
		if step > count {
			step = count
		}
		p.partialTab = toTab > count
		p.column += step
		if !p.partialTab {
			p.offset++
		}
		count -= step
	}
}

// rest is the text addLine gives a block: the line from the offset, a tab
// the offset stopped inside written as the spaces it stands for.
func (p *blockParser) rest() string {
	if p.partialTab {
		return strings.Repeat(" ", tabStop-p.column%tabStop) + p.line[p.offset+1:]
	}
	return p.line[p.offset:]
}

// addLine is the parser's: the rest of the line to the block's content.
func (p *blockParser) addLine(b *block) {
	b.lines = append(b.lines, p.rest())
	b.numbers = append(b.numbers, p.lineNumber)
}

func acceptsLines(kind blockKind) bool {
	return kind == bParagraph || kind == bHeading || kind == bCode
}

// canContain is cmark_node_can_contain_type: the document, a quote, a
// footnote definition and an item hold blocks — an item under a list alone —,
// a list holds items, a table holds rows, and a paragraph or a heading holds
// inlines alone, so that a block opened on their line ends them.
func canContain(parent, child blockKind) bool {
	switch parent {
	case bDocument, bQuote, bItem, bFootnote:
		return child != bItem && child != bRow && child != bDocument
	case bList:
		return child == bItem
	case bTable:
		return child == bRow
	}
	return false
}

// finalize closes a block: its parent is what stands. An HTML block is kept,
// its lines with it: once the page is read, heldLines finds in them what
// GitHub's sanitizer reads open — a comment, a tag —, and what it holds.
func (p *blockParser) finalize(b *block) *block {
	if b.open && b.kind == bHTML {
		p.htmlBlocks = append(p.htmlBlocks, b)
	}
	b.open = false
	return b.parent
}

// addChild is the parser's add_child: the parents that cannot hold the child
// end, from the one given up.
func (p *blockParser) addChild(parent *block, kind blockKind) *block {
	for !canContain(parent.kind, kind) {
		parent = p.finalize(parent)
	}
	child := &block{kind: kind, parent: parent, open: true}
	parent.last, parent.hasChild = child, true
	return child
}

// checkOpenBlocks is the parser's: every open container and open leaf, from
// the page down, is asked whether the line continues it. It closes nothing —
// the line may be a lazy continuation —, and returns the last that matched,
// whether all did, and whether the line is done: a closing fence is.
func (p *blockParser) checkOpenBlocks() (container *block, allMatched, goon bool) {
	container, allMatched, goon = p.root, true, true
	for container.last != nil && container.last.open {
		container = container.last
		p.findFirstNonspace()
		if !p.continues(container, &goon) {
			allMatched = false
			break
		}
	}
	if !allMatched {
		container = container.parent // back up to the last matching node
	}
	if !goon {
		container = nil
	}
	return container, allMatched, goon
}

// continues is the parser's switch on the open block's type, and the
// prefix parsers it calls.
func (p *blockParser) continues(c *block, goon *bool) bool {
	switch c.kind {
	case bTable: // the extension's match: a line the row scanner reads as a table's
		cells, _, ok := rowFromString(p.line[p.firstNonspace:])
		return ok && cells > 0
	case bRow: // the extension's match reads a table alone
		return false
	case bQuote:
		return p.parseBlockQuotePrefix()
	case bItem:
		return p.parseItemPrefix(c)
	case bCode:
		return p.parseCodeBlockPrefix(c, goon)
	case bHeading: // a heading can never contain more than one line
		return false
	case bHTML: // types one to five accept blank lines
		return c.htmlType < 6 || !p.blank
	case bParagraph:
		return !p.blank
	case bFootnote:
		return p.parseFootnotePrefix()
	}
	return true
}

// parseBlockQuotePrefix: up to three columns of indent and the marker, and
// a space or a tab after it.
func (p *blockParser) parseBlockQuotePrefix() bool {
	if p.indent > 3 || p.at(p.firstNonspace) != '>' {
		return false
	}
	p.advanceOffset(p.indent+1, true)
	if isSpaceOrTab(p.at(p.offset)) {
		p.advanceOffset(1, true)
	}
	return true
}

// parseItemPrefix: the line is indented to the item's text, or is blank and
// the item has content. An item whose first line was blank after its marker
// is done: no blank line continues it.
func (p *blockParser) parseItemPrefix(item *block) bool {
	margin := item.list.offset + item.list.padding
	if p.indent >= margin {
		p.advanceOffset(margin, true)
		return true
	}
	if p.blank && item.hasChild {
		p.advanceOffset(p.firstNonspace-p.offset, false)
		return true
	}
	return false
}

// parseCodeBlockPrefix: four columns of indent to an indented code block, a
// blank line to both, and to a fenced one its fence's indentation — unless
// the line is its closing fence, which ends the block and the line.
func (p *blockParser) parseCodeBlockPrefix(code *block, goon *bool) bool {
	if !code.fenced {
		if p.indent >= codeIndent {
			p.advanceOffset(codeIndent, true)
			return true
		}
		if p.blank {
			p.advanceOffset(p.firstNonspace-p.offset, false)
			return true
		}
		return false
	}
	run := 0
	if p.indent <= 3 && p.at(p.firstNonspace) == code.fenceChar {
		run = scanCloseCodeFence(p.line[p.firstNonspace:], code.fenceChar)
	}
	if run >= code.fenceLength && run > 0 {
		p.advanceOffset(run, false)
		p.cur = p.finalize(code)
		*goon = false
		return false
	}
	for i := code.fenceOffset; i > 0 && isSpaceOrTab(p.at(p.offset)); i-- {
		p.advanceOffset(1, true)
	}
	return true
}

// parseFootnotePrefix: four columns of indent, or a line that is nothing —
// its end alone, a line of spaces is not blank to it. Lines strips a line's
// terminator, a CR LF as a lone CR, so the nothing is the line's first byte.
func (p *blockParser) parseFootnotePrefix() bool {
	if p.indent >= codeIndent {
		p.advanceOffset(codeIndent, true)
		return true
	}
	return p.line[0] == '\n'
}

// openNewBlocks is the parser's: on what the matched containers left of the
// line, blocks open in the parser's order — a quote, a heading, a fence, an
// HTML block, a setext underline, a thematic break, a footnote definition, a
// list item, an indented code block, and the extensions last —, until none
// opens or the one that did takes the line's text.
//
// allMatched says every container matched: where one did not and a paragraph
// is the container, a thematic break is not read — the line may yet be the
// paragraph's, lazily. maybeLazy is the parser's: no indented code opens on
// the line a paragraph stands open above, there it is the paragraph's text.
func (p *blockParser) openNewBlocks(container **block, allMatched bool) {
	maybeLazy := p.cur.kind == bParagraph
	cont := (*container).kind
	for depth := 1; cont != bCode && cont != bHTML; depth++ {
		p.findFirstNonspace()
		indented := p.indent >= codeIndent
		c := *container
		rest := p.line[p.firstNonspace:]
		opened := true
		if !indented && p.at(p.firstNonspace) == '>' {
			p.advanceOffset(p.firstNonspace+1-p.offset, false)
			if isSpaceOrTab(p.at(p.offset)) { // the character after the marker
				p.advanceOffset(1, true)
			}
			*container = p.addChild(c, bQuote)
		} else if matched := scanATXHeadingStart(rest); !indented && matched > 0 {
			p.advanceOffset(p.firstNonspace+matched-p.offset, false)
			*container = p.addChild(c, bHeading)
		} else if run := scanOpenCodeFence(rest); !indented && run > 0 {
			code := p.addChild(c, bCode)
			code.fenced, code.fenceChar, code.fenceLength, code.fenceOffset = true, rest[0], min(run, maxFenceLength), p.firstNonspace-p.offset
			p.advanceOffset(p.firstNonspace+run-p.offset, false)
			if fenceNamesLanguage(p.rest()) { // the block's first line renders its info string as a class, whose quotes are raw
				p.noteMarkup(fenceMarkup)
			}
			*container = code
		} else if html := scanHTMLBlockStart(rest); !indented && (html > 0 || c.kind != bParagraph && scanHTMLBlockStart7(rest)) {
			h := p.addChild(c, bHTML)
			h.htmlType = html
			if html == 0 {
				h.htmlType = 7 // a complete tag alone, which opens no block under a paragraph
			}
			*container = h // the offset stays: the tag is the block's text
		} else if level := scanSetextHeadingLine(rest); !indented && cont == bParagraph && level > 0 {
			c.kind, c.setext = bHeading, true // the paragraph is the heading; the level is inline's
			p.advanceOffset(len(p.line)-1-p.offset, false)
		} else if !indented && (cont != bParagraph || allMatched) && p.killPos <= p.firstNonspace && p.scanThematicBreak(p.firstNonspace) > 0 {
			// !(cont_type == PARAGRAPH && !all_matched) in the source: under a paragraph a container did not match, no break.
			*container = p.addChild(c, bThematic)
			p.advanceOffset(len(p.line)-1-p.offset, false)
		} else if matched := scanFootnoteDefinition(rest); !indented && depth < maxListDepth && matched > 0 {
			p.advanceOffset(p.firstNonspace+matched-p.offset, false)
			*container = p.addChild(c, bFootnote)
		} else if (!indented || cont == bList) && p.indent < codeIndent && depth < maxListDepth {
			if matched, data, ok := parseListMarker(p.line, p.firstNonspace, c.kind == bParagraph); ok {
				p.openListItem(container, matched, data)
			} else {
				opened = false
			}
		} else {
			opened = false
		}
		if !opened && indented && !maybeLazy && !p.blank {
			p.advanceOffset(codeIndent, true)
			*container = p.addChild(*container, bCode)
			opened = true
		}
		if !opened {
			// The extensions: the table's. A paragraph stays the container where no table opens on the line.
			if indented {
				break
			}
			switch c.kind {
			case bParagraph:
				p.tryOpeningTableHeader(c)
			case bTable:
				row := p.tryOpeningTableRow(c)
				if row == nil {
					return
				}
				*container = row
			default:
				return
			}
		}
		if acceptsLines((*container).kind) { // a block that takes lines holds no other
			break
		}
		cont = (*container).kind
		maybeLazy = false
	}
}

// openListItem is the rest of the parser's list branch: the columns from the
// marker to the item's text — one where five or more follow, or none, for
// then the text is an indented code block —, the list the item joins or
// opens, and the item.
func (p *blockParser) openListItem(container **block, matched int, data listData) {
	c := *container
	p.advanceOffset(p.firstNonspace+matched-p.offset, false)
	saveOffset, saveColumn, saveTab := p.offset, p.column, p.partialTab
	for p.column-saveColumn <= 5 && isSpaceOrTab(p.at(p.offset)) {
		p.advanceOffset(1, true)
	}
	i := p.column - saveColumn
	if i >= 5 || i < 1 || isLineEnd(p.at(p.offset)) {
		data.padding = matched + 1
		p.offset, p.column, p.partialTab = saveOffset, saveColumn, saveTab
		if i > 0 {
			p.advanceOffset(1, true)
		}
	} else {
		data.padding = matched + i
	}
	data.offset = p.indent

	list := c
	if c.kind != bList || !c.list.sameList(data) {
		list = p.addChild(c, bList)
		list.list = data
		if data.bullet == 0 && data.start != 1 { // an ordered list that does not start at one renders its start on this line: the quotes are raw
			p.noteMarkup(`<ol start="` + strconv.Itoa(data.start) + `">`)
		}
	}
	item := p.addChild(list, bItem)
	item.list = data
	*container = item
}

// scanThematicBreak is S_scan_thematic_break: three or more of `-`, `*` or
// `_`, spaces or tabs apart, and the line's end. Where it fails, it leaves
// the position it stopped at: the parser reads no break again before it.
func (p *blockParser) scanThematicBreak(offset int) int {
	i := offset
	c := p.at(i)
	if c != '*' && c != '_' && c != '-' {
		p.killPos = i
		return 0
	}
	count, next := 1, byte(0)
	for {
		i++
		next = p.at(i)
		if next == c {
			count++
		} else if next != ' ' && next != '\t' {
			break
		}
	}
	if count >= 3 && (next == '\r' || next == '\n') {
		return i - offset + 1
	}
	p.killPos = i
	return 0
}

// tryOpeningTableHeader is the table extension's: a delimiter row under a
// paragraph whose last line cuts the same number of cells makes the
// paragraph a table — its last line the header row, the lines above a
// paragraph of their own. A delimiter row that fails marks the paragraph:
// none after it opens a table there.
func (p *blockParser) tryOpeningTableHeader(c *block) {
	if c.visited {
		return
	}
	rest := p.line[p.firstNonspace:]
	if !scanTableStart(rest) {
		return
	}
	delim, _, ok := rowFromString(rest)
	if !ok {
		return
	}
	width, _, ok := rowFromString(strings.Join(c.lines, ""))
	if !ok || width != delim {
		c.visited = true
		return
	}
	c.kind, c.width, c.id = bTable, width, len(p.tables)+1
	header := c.numbers[len(c.numbers)-1]
	p.tables = append(p.tables, Table{Header: header, Delimiter: p.lineNumber, Width: width})
	p.addChild(c, bRow)
	p.lines[header-1].Kind, p.lines[header-1].Table, p.lines[header-1].In = KindRow, c.id, p.in(c)
	p.out.Kind, p.out.Table, p.out.In, p.out.Text = KindDelimiter, c.id, p.in(c), strings.TrimRight(rest, "\r\n")
	p.advanceOffset(len(p.line)-1-p.offset, false)
}

// tryOpeningTableRow is the table extension's: any line the row scanner
// reads is a row of the table, until the cells it added to short rows pass
// the extension's bound.
func (p *blockParser) tryOpeningTableRow(t *block) *block {
	if p.blank || t.spared > maxSparedCells {
		return nil
	}
	cells, _, ok := rowFromString(p.line[p.firstNonspace:])
	if !ok {
		return nil
	}
	row := p.addChild(t, bRow)
	if spare := t.width - cells; spare > 0 {
		t.spared += spare
	}
	p.tables[t.id-1].Rows = append(p.tables[t.id-1].Rows, p.lineNumber)
	p.out.Kind, p.out.Table, p.out.In, p.out.Text = KindRow, t.id, p.in(t), strings.TrimRight(p.line[p.firstNonspace:], "\r\n")
	p.advanceOffset(len(p.line)-1-p.offset, false)
	return row
}

// addTextToContainer is the parser's: what remains of the line is text, and
// goes to the block that stands. Where a container did not match, no block
// opened, the line is not blank and a paragraph is open, the line is a lazy
// continuation: it joins the paragraph, and nothing is closed. Else the
// blocks that did not match end, and the line goes to the container — a code
// block or an HTML block keeps it, a heading's or a paragraph's is their
// text —, or opens a paragraph.
func (p *blockParser) addTextToContainer(container, lastMatched *block) {
	p.findFirstNonspace()
	o := p.out
	o.Indent = p.firstNonspaceColumn - p.column // the matched containers' prefixes stand behind p.column
	text := strings.TrimRight(p.line[p.firstNonspace:], "\r\n")
	if p.cur != lastMatched && container == lastMatched && !p.blank && p.cur.kind == bParagraph {
		p.addLine(p.cur)
		o.Kind, o.Lazy, o.Para, o.In, o.Text = KindParagraph, true, p.cur.numbers[0], p.in(p.cur), text
		return
	}
	for p.cur != lastMatched {
		p.cur = p.finalize(p.cur)
	}
	switch {
	case container.kind == bRow:
		// The line was the table's, a row of it: the extension took it whole.
	case container.kind == bCode:
		o.Kind, o.Fenced, o.In, o.Text = KindCode, container.fenced, p.in(container), strings.TrimRight(p.rest(), "\n")
		p.addLine(container)
	case container.kind == bHTML:
		o.Kind, o.In, o.HTML, o.Text = KindHTML, p.in(container), container.htmlType, strings.TrimRight(p.rest(), "\n")
		p.addLine(container)
		if p.htmlBlockEnds(container) {
			container = p.finalize(container)
		}
	case p.blank:
		if o.Kind == 0 { // the delimiter row's line was the extension's too, taken whole: the kind it gave stands
			o.Kind = KindBlank
			if container != lastMatched {
				o.Kind = KindOther // a quote or an item its marker opened alone
			}
		}
	case acceptsLines(container.kind):
		p.advanceOffset(p.firstNonspace-p.offset, false)
		p.addLine(container)
		if container.kind == bHeading {
			o.Kind, o.In, o.Text = KindHeading, p.in(container), strings.TrimSpace(text)
		} else {
			o.Kind, o.Para, o.In, o.Text = KindParagraph, container.numbers[0], p.in(container), text
		}
	default:
		container = p.addChild(container, bParagraph)
		p.advanceOffset(p.firstNonspace-p.offset, false)
		p.addLine(container)
		o.Kind, o.Para, o.In, o.Text = KindParagraph, container.numbers[0], p.in(container), text
	}
	p.cur = container
}

// in names the containers a block stands in, from its parent up to the page.
func (p *blockParser) in(b *block) uint8 {
	var in uint8
	for ; b != nil; b = b.parent {
		switch b.kind {
		case bItem:
			in |= InItem
		case bQuote:
			in |= InQuote
		case bFootnote:
			in |= InFootnote
		}
	}
	return in
}

// htmlBlockEnds is the parser's end conditions of types one to five, read on
// the line the block took. A comment the line opens again, past the close
// that ends the block, holds the rest of the page (the file's note).
func (p *blockParser) htmlBlockEnds(h *block) bool {
	s := p.line[p.firstNonspace:]
	switch h.htmlType {
	case 1:
		lower := strings.ToLower(s)
		return strings.Contains(lower, "</script>") || strings.Contains(lower, "</pre>") ||
			strings.Contains(lower, "</style>") || strings.Contains(lower, "</textarea>")
	case 2:
		return strings.Contains(s, "-->") // the comment the rest of the line opens is finalize's to read
	case 3:
		return strings.Contains(s, "?>")
	case 4:
		return strings.Contains(s, ">")
	case 5:
		return strings.Contains(s, "]]>")
	}
	return false
}

// fenceNamesLanguage says whether a fenced block's info string stands as
// cmark-gfm keeps it at the block's end: its character references decoded,
// the parser's whitespace (isSpace) trimmed at both ends — a form feed and a
// vertical tab are the scanners' alone, and stay —; its backslash escapes
// unfold after, and a backslash is no whitespace: one stands, escaped or not.
// Where nothing stands, the block renders `<pre><code>`, and no quote of it
// is the page's. Each read measured on the endpoint.
func fenceNamesLanguage(rest string) bool {
	for i := 0; i < len(rest); {
		if rest[i] == '&' {
			n := spaceReference(rest[i:])
			if n == 0 {
				return true // the ampersand's own, or a reference of a character that stands
			}
			i += n
			continue
		}
		if !isSpace(rest[i]) {
			return true
		}
		i++
	}
	return false
}

// spaceReference returns the length of the character reference s opens with
// where it decodes to a space, a tab, a newline or a carriage return —
// &#NNN;, &#xHH; (the x in either case), &Tab; or &NewLine;; a reference
// without its semicolon is not decoded —; zero where it decodes to another
// character, or where none opens.
func spaceReference(s string) int {
	for _, name := range []string{"&Tab;", "&NewLine;"} {
		if strings.HasPrefix(s, name) {
			return len(name)
		}
	}
	if !strings.HasPrefix(s, "&#") {
		return 0
	}
	digits, base := s[2:], 10
	if len(digits) > 0 && (digits[0] == 'x' || digits[0] == 'X') {
		digits, base = digits[1:], 16
	}
	end := 0
	for end < len(digits) && (isDigit(digits[end]) || base == 16 && 'a' <= digits[end]|0x20 && digits[end]|0x20 <= 'f') {
		end++
	}
	if end == 0 || end == len(digits) || digits[end] != ';' {
		return 0
	}
	value, err := strconv.ParseUint(digits[:end], base, 32)
	if err != nil || value != ' ' && value != '\t' && value != '\n' && value != '\r' {
		return 0
	}
	return len(s) - len(digits) + end + 1
}
