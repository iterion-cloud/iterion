package docsguard

import (
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/iterion-cloud/iterion/internal/mdcode"
)

// A markdown table is read the way GitHub renders it — cmark-gfm. The
// reading of the page is mdcode.ReadBlocks, a port of the parser's block
// structure: which lines are a table's, which a paragraph's text, which a
// block holds, each decided as GitHub's parser decides it — the open
// containers matched against the start of a line, a line that matches none
// joining their paragraph below their margin, a table opening where a
// paragraph's last line meets its delimiter row. This file adds what that
// reading does not know, the shape a page holds its rows to, and
// TableShapeProblems names, at its line, what makes a row other than a row
// of its table — and what GitHub makes of a row that is none.
//
// What is named, each a statement the reading makes true:
//
//   - of a table GitHub renders: a header or a row that is not whole (it
//     starts or ends without a pipe), a row holding a cell count other than
//     its table's — on GitHub the cells past the header's count are dropped,
//     and the missing ones render empty —, a line of prose the table reads
//     as a row, a row that does not head as the page's rows do (Rows), and a
//     header repeated as a row with a delimiter row under it: a second table
//     written where the first has not ended, which GitHub renders as rows
//     of the first;
//   - of a row GitHub renders as text: a header whose delimiter row does
//     not follow it, a delimiter row holding another cell count than its
//     header — no table renders at all —, a row under a header that is no
//     table's or under a delimiter row without a header of its own, a row
//     of the page's shape outside every table that lost its opening pipe, a
//     row below a list item's or a blockquote's margin — a paragraph's lazy
//     line, from which no table opens —, and a row indented as code under a
//     table, which cuts the table;
//   - of a line GitHub renders as an HTML block's text: a row written under
//     a tag with no blank line between — a block-level one, or a complete
//     tag alone on its line: the sixth and seventh types, which a blank line
//     ends —; a run of pipe-led lines is named once, at its first. The first
//     five types are not named: no table renders in any of them, and none is
//     written to hold one — a comment renders nothing at all, a pre shows its
//     lines as they stand, a script is shown as text;
//   - a byte-order mark on a line a row can stand on — a paragraph's line, a
//     row, a delimiter row —: GitHub reads it as a character of its line, so
//     a marked header or delimiter row opens no table. In code, in an HTML
//     block, in a heading, the mark is a character like any other, and is
//     not named.
//
// Known limits: a table inside a footnote definition no reference names is
// judged although GitHub renders nothing of the definition; a paragraph of
// reference definitions alone, followed by `===`, is read as a heading where
// GitHub renders none; the lines an unclosed comment holds render nothing on
// GitHub, and a table an open tag holds is no table there — its cells render
// as the tag's text —: nothing of them is judged here; and a block a page
// leaves open in ending on no blank line is never taken by that reading: an
// unclosed comment under a tag at such an end holds nothing here, and the
// rows it swallows on GitHub are named; and where the link,
// reference or footnote machinery
// carries the release (a link's destination or title, an image's description,
// a definition's line), a hold is released that GitHub keeps, and lines
// GitHub swallows are judged; front matter is held, as GitHub's file view
// holds a valid block, so a table written inside one is judged nowhere; the
// cells are the parser's, cut before inlines are read — a pipe inside a code
// span splits a cell on GitHub as here.

// Rows is the shape a page holds its data rows to, beyond what cmark-gfm
// needs to read a table. The zero value asks the shape of the tables alone.
type Rows struct {
	// Head is matched at the start of every data row, its opening pipe
	// included (`^\| \*\*C[0-9]{3}\*\* \|` in the diagnostics catalogue). A
	// row that does not match is named — and so is a line outside every
	// table that matches it once a pipe and a space are set before it: a row
	// that lost its opening pipe with its table.
	Head *regexp.Regexp
}

// TableShapeProblems names every defect of the page's tables, each as
// "line N: …" — what is wrong with the line and, where it matters, what
// GitHub makes of it —, in the order of the lines.
func TableShapeProblems(doc string, rows Rows) []string {
	lines, tables := mdcode.ReadBlocks(doc) // the parser's: a byte-order mark first on the page is passed over there
	raw := mdcode.Lines(doc)
	marks := make([]bool, len(raw)) // … and one anywhere else is a character of its line
	for i := range raw {
		if i > 0 {
			marks[i] = marked(raw[i])
		} else {
			marks[i] = marked(strings.TrimPrefix(raw[i], "\uFEFF")) // the first is the page's
		}
	}
	var problems []named
	name := func(line int, format string, args ...any) {
		problems = append(problems, named{line, fmt.Sprintf(format, args...)})
	}
	heads := func(text string) bool { return rows.Head == nil || rows.Head.MatchString(text) }
	whole := func(text string) bool {
		_, opens, closes := mdcode.RowShape(text)
		return opens && closes
	}
	isRow := func(i int, kind mdcode.LineKind) bool { // line i, zero-based, is of the kind, and no lazy line
		return i >= 0 && i < len(lines) && lines[i].Kind == kind && !lines[i].Lazy
	}
	rowStands := func(kind mdcode.LineKind) bool { // a line a row can stand on: the mark's story is the tables' alone
		return kind == mdcode.KindParagraph || kind == mdcode.KindRow || kind == mdcode.KindDelimiter
	}
	pipeLed := func(i int) bool { return strings.HasPrefix(lines[i].Text, "|") }
	inHTML := func(i int) bool { // line i, zero-based: a pipe-led line of two cells or more, in an HTML block a blank line ends
		return isRow(i, mdcode.KindHTML) && lines[i].HTML >= 6 && pipeLed(i) && lines[i].Cells >= 2
	}

	for i := range raw { // the mark's story first, as the line is read
		if marks[i] && rowStands(lines[i].Kind) {
			name(i+1, "a byte-order mark stands inside the page — GitHub reads it as a character of its line, not as a mark: it belongs at the page's start alone")
		}
	}

	// The tables GitHub renders: their rows are rows, and are judged.
	for _, t := range tables {
		header := lines[t.Header-1].Text
		if !marks[t.Header-1] { // the mark's story is said of a marked line; its shape is not judged
			if _, opens, closes := mdcode.RowShape(header); !opens {
				name(t.Header, "a table's header is not a whole row — it starts without a pipe: %.60s", header)
			} else if !closes {
				name(t.Header, "a table's header is not a whole row: %.60s", header)
			}
		}
		if delimiter := lines[t.Delimiter-1].Text; !marks[t.Delimiter-1] && !whole(delimiter) {
			name(t.Delimiter, "a row that is not whole — it starts or ends without a pipe: %.60s", delimiter)
		}
		twin := false // the row before was a header repeated, a delimiter row under it: its rows are the second table's
		for i, r := range t.Rows {
			text := lines[r-1].Text
			if twin && mdcode.IsDelimiterRow(text) {
				twin = false
				continue // the second table's delimiter row: nothing more to say of it
			}
			twin = false
			if marks[r-1] {
				continue // the mark's story, and no other: the row's shift is its doing
			}
			switch {
			case !strings.HasPrefix(text, "|") && lines[r-1].Cells != t.Width:
				name(r, "a line that is no row stands inside the table — GitHub makes it a row of it: end the table with a blank line before it: %.60s", text)
			case !whole(text):
				name(r, "a row that is not whole — it starts or ends without a pipe: %.60s", text)
			case i+1 < len(t.Rows) && lines[r-1].Cells == t.Width && sameCells(text, header) && mdcode.IsDelimiterRow(lines[t.Rows[i+1]-1].Text):
				// The header's cells again, a row, a delimiter row under it: the second table's first lines, rows of the first on GitHub.
				name(r, "a table begins where the one above has not ended — separate the two with a blank line: %.60s", header)
				twin = true
			case lines[r-1].Cells != t.Width:
				name(r, "%d cells where the table holds %d — two rows on one line, or a cell missing: %.60s", lines[r-1].Cells, t.Width, text)
			case !heads(text):
				name(r, "a row that does not head as the page's rows do: %.60s", text)
			}
		}
	}

	// The lines GitHub renders as text — a marked one was named above, and is no more judged.
	for i, l := range lines {
		n := i + 1
		if marks[i] {
			continue
		}
		switch l.Kind {
		case mdcode.KindHeld:
			continue
		case mdcode.KindCode:
			// Four columns of indent under a table's row open a code block, and end the table.
			if text := strings.TrimLeft(l.Text, " \t"); !l.Fenced && strings.HasPrefix(text, "|") && (isRow(i-1, mdcode.KindRow) || isRow(i-1, mdcode.KindDelimiter)) { // the text as its block read it: a quote's marker, an item's margin, the code's indent left behind
				name(n, "a row indented as a code block — four spaces, or a tab, make one of it on GitHub, and cut its table: %.60s", text)
			}
			continue
		case mdcode.KindHTML:
			// A table written under a tag with no blank line between — a block-level one, or a
			// complete tag alone on its line — is the HTML block's on GitHub: its lines are the
			// block's text, and no table is read there. The sixth and seventh types end at a
			// blank line — the repair. The first five types: no table renders in any of them,
			// and none is written to hold one. A run of pipe-led lines is named once, at its
			// first.
			if inHTML(i) && !inHTML(i-1) {
				run := 1
				for inHTML(i + run) {
					run++
				}
				if run == 1 {
					name(n, "a row stands inside an HTML block — GitHub renders it as the block's text, not as a table: a blank line ends the block, write one before the table: %.60s", l.Text)
				} else {
					name(n, "rows stand inside an HTML block — GitHub renders these %d lines as the block's text, not as a table: a blank line ends the block, write one before the table: %.60s", run, l.Text)
				}
			}
			continue
		case mdcode.KindParagraph:
		default:
			continue
		}
		if l.Lazy { // it joins a paragraph below its container's margin: no table opens from it
			if pipeLed(i) && l.Cells >= 2 && !mdcode.IsDelimiterRow(l.Text) || rows.Head != nil && rows.Head.MatchString(l.Text) {
				// A row that begins with a pipe, and a row of the page's shape: one cell, and the line is prose that begins with a pipe.
				name(n, "a row stands alone — GitHub renders it as text: it stands below %s, in that paragraph: %.60s", margin(l.In), l.Text)
			}
			continue
		}
		if !pipeLed(i) {
			// A row of the page's shape outside every table, the pipe it opens with lost with its table. Four columns into the page is code, and no paragraph line.
			if rows.Head != nil && rows.Head.MatchString("| "+l.Text) {
				name(n, "a row outside every table, without the pipe it opens with: %.60s", l.Text)
			}
			continue
		}
		// A line that begins with a pipe is text: either the paragraph it stands in never met a
		// delimiter row of its own, or a delimiter row failed to make it a table. A run of such
		// lines, a delimiter row without its opening pipe among them, is named at its first two —
		// a header alone, and the row under it —, and no further.
		above := i - 1
		if isRow(above, mdcode.KindParagraph) && lines[above].Para == l.Para && (pipeLed(above) || mdcode.IsDelimiterRow(lines[above].Text)) {
			if l.Cells >= 2 && (!isRow(above-1, mdcode.KindParagraph) || lines[above-1].Para != l.Para || !pipeLed(above-1)) {
				switch {
				case l.Indent >= 4:
					// Four columns under the paragraph's margin are its text: the extension is not tried on an indented line.
					name(n, "a row stands where a table's delimiter row belongs, indented as code — GitHub reads a paragraph here, and no table begins: %.60s", l.Text)
				case mdcode.IsDelimiterRow(lines[above].Text):
					name(n, "a row stands under a delimiter row that has no header of its own — the header was lost above it, or glued to the line before: %.60s", l.Text)
				case mdcode.IsDelimiterRow(l.Text):
					name(n, "the delimiter row holds %d cells where the header holds %d — GitHub renders no table at all", l.Cells, lines[above].Cells)
				default:
					name(n, "a row stands where a table's delimiter row belongs — the table above was cut, or its header lost: %.60s", l.Text)
				}
			}
			continue
		}
		below := i + 1
		if mdcode.IsDelimiterRow(l.Text) && isRow(below, mdcode.KindParagraph) && lines[below].Para == l.Para && pipeLed(below) {
			continue // a delimiter row without a header: the row under it is named
		}
		if l.Cells >= 2 { // one cell, and the line is prose that begins with a pipe, not a row
			name(n, "a row stands alone — no delimiter row follows it, so GitHub renders it as text: a line that is no row cut it from its table, or the delimiter row is missing")
		}
	}

	sort.SliceStable(problems, func(a, b int) bool { return problems[a].line < problems[b].line })
	out := make([]string, len(problems))
	for i, p := range problems {
		out[i] = fmt.Sprintf("line %d: %s", p.line, p.text)
	}
	return out
}

// marked says whether a byte-order mark stands at the line's start.
func marked(line string) bool { return strings.HasPrefix(line, "\uFEFF") }

// sameCells says whether two rows render the same cells, pipe for pipe: the
// spacing around the pipes is not a cell's, so a header repeated as `|a|b|`
// under `| a | b |` is the same text.
func sameCells(a, b string) bool {
	x, y := cellsOf(a), cellsOf(b)
	if len(x) != len(y) {
		return false
	}
	for i := range x {
		if x[i] != y[i] {
			return false
		}
	}
	return true
}

// cellsOf is a row's cells as GitHub renders them: cut on the pipes a
// backslash does not escape, each cell's whitespace off, and the empty cells
// the outer pipes stand for dropped.
func cellsOf(text string) []string {
	text = strings.TrimSpace(text)
	var cells []string
	start := 0
	for i := 0; i < len(text); i++ {
		if text[i] == '\\' && i+1 < len(text) && text[i+1] == '|' {
			i++ // a backslash and the pipe it escapes are the cell's
			continue
		}
		if text[i] == '|' {
			cells = append(cells, strings.TrimSpace(text[start:i]))
			start = i + 1
		}
	}
	cells = append(cells, strings.TrimSpace(text[start:]))
	if len(cells) > 1 && cells[0] == "" && text[0] == '|' { // the pipe the row opens with stands for a cell of its own
		cells = cells[1:]
	}
	if n := len(cells); n > 1 && cells[n-1] == "" && text[len(text)-1] == '|' {
		cells = cells[:n-1]
	}
	return cells
}

// named is a problem with its line, before the lines are put in order.
type named struct {
	line int
	text string
}

// margin names the container a lazy line fell below.
func margin(below uint8) string {
	switch {
	case below&mdcode.InItem != 0:
		return "a list item's margin"
	case below&mdcode.InQuote != 0:
		return "a blockquote's margin"
	case below&mdcode.InFootnote != 0:
		return "a footnote definition's margin"
	}
	return "its container's margin"
}
