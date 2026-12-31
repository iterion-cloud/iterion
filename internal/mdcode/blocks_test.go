package mdcode

import (
	"encoding/json"
	"fmt"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"
)

// oracleTable is a table as GitHub's markdown endpoint rendered it when the
// corpus was measured: its header's cells, and each row's — a row's cells
// past the header's count dropped, the missing ones empty, as the renderer
// keeps them.
type oracleTable struct {
	Head []string   `json:"head"`
	Rows [][]string `json:"rows"`
}

// TestReadBlocksAgreesWithGitHub is the test of the port's guarantee, and the
// exit from a loop of readings that had stopped converging (#4690, six
// rounds): on every page of the corpus, the tables ReadBlocks opens are the
// tables GitHub rendered — as many, each at its header's cells and each
// row's.
//
// The corpus (testdata/blocks/) was built hostile, and measured once on
// GitHub's own markdown endpoint: the pages six adversarial rounds and their
// reviewers wrote against the readings that preceded the port — a table
// re-indented to its item's margin after a lazy line, two delimiter-looking
// lazy lines, a delimiter row a cell short —, every line of the block-start
// grammar as a page of its own, under a paragraph and bare, every opener and
// closer of an HTML block in each position a table can stand to it, every
// line a held page's comment can be released by and every line that releases
// nothing, what the sanitizer reads as an opener and what an open tag holds,
// the shapes the seventh and eighth rounds named (the bounds, a tab's advance
// inside a quote in an item, a second table at another spacing, two
// backslashes before a pipe), the constructs the sanitizer's walk reads to the
// first `>` and a block leaves without it, the walk's own ends, and a hold or
// an open tag reaching into the block after it (the closing round), the pages
// a full mutation pass named — a row without its closing pipe, a line of
// prose a begun table reads as a row, a vertical tab in a cell's end, what
// is no declaration and where a declaration's first letter may be `A` or
// `Z` —, a quoted value a tag leaves open and each line that closes it or
// does not: a raw tag on a paragraph's line — through the lines of a
// paragraph, a lazy one's, a quote's —, in a cell of the swallowed table,
// an autolink's markup, the style of an aligned cell, the class of a
// fence's info string in each container, the start of an ordered list that
// does not start at one; and no quote of a cell's text, a code block's
// content, a code span's, a checkbox, a plain heading —; a tag left open
// where the tokenizer's states part its characters — a name's, an
// attribute's, a value's: an `=` before an attribute's name is a name, a `/`
// first in a value's place is the value's own —, a closing tag no name
// follows that a quote stands after, an address the autolink's grammar
// refuses — `</a:>`, a label a dash or an underscore is in — or its bound
// cuts — a scheme of thirty-three characters, a label of sixty-four —, a
// list marker a form feed or a vertical tab follows — no item on GitHub —,
// a fence whose info is one, or a character reference of a space — no class
// on GitHub —, and pages generated from a vocabulary of line kinds with the
// indentation a dimension of its own: a container's state against every
// event that can follow it, and random pages — 3701 pages, 2782 tables:
// 2233 hold a table, 3410 lines match none of their open containers (a
// paragraph's lazy line; 14 with a table's header on the line after), 845 a
// row a list item holds, 4121 are held: front matter; the lines an unclosed
// comment holds, which render nothing on GitHub; the lines an open tag or an
// open value holds, where a table's cells render as its text and no table
// stands. The same differential, run outside the test once the port was
// last changed, on the repository's own markdown pages — 967 rendered,
// 1218 tables; two pages were refused for their size —, found no
// divergence outside the limits.
//
// A page the reading and the endpoint disagree on by design carries the limit
// it shows (`limit` in pages.json, and the file doc's): the test holds each
// to differ — a limit that stops showing is one to drop. Twenty-two do: two
// of front matter the file view holds and the endpoint reads as markdown,
// two of a footnote definition no reference names, eighteen of the link,
// reference, footnote and linkify machinery, which the port does not read
// — a link's markup among them, whose quotes close a value a tag left open.
func TestReadBlocksAgreesWithGitHub(t *testing.T) {
	t.Parallel()
	var pages []struct{ Name, Text, Limit string }
	load(t, "testdata/blocks/pages.json", &pages)
	var oracle map[string][]oracleTable
	load(t, "testdata/blocks/oracle.json", &oracle)
	if len(pages) != len(oracle) {
		t.Fatalf("the corpus and its oracle disagree on their size: %d pages, %d measured", len(pages), len(oracle))
	}
	var withTables, lazy, inItems, limits int
	for _, pg := range pages {
		lines, tables := readOnce(t, pg.Name, pg.Text)
		want := oracle[pg.Name]
		if len(want) > 0 {
			withTables++
		}
		for _, l := range lines {
			if l.Lazy {
				lazy++
			}
			if l.Kind == KindRow && l.In&InItem != 0 {
				inItems++
			}
		}
		disagrees := disagreement(pg.Name, lines, tables, want)
		if pg.Limit != "" {
			limits++
			if disagrees == "" {
				t.Errorf("%s: the limit no longer shows — GitHub renders as the reading does; drop the flag: %s", pg.Name, pg.Limit)
			}
			continue
		}
		if disagrees != "" {
			t.Errorf("%s: %s\n%s", pg.Name, disagrees, described(pg.Text, lines, tables, want))
		}

	}
	// The corpus bites: it holds tables, lazy lines, tables a list item holds, and the two limits.
	if withTables < 1400 || lazy < 2500 || inItems < 600 || limits < 14 {
		t.Fatalf("the corpus lost its teeth: %d pages with tables, %d lazy lines, %d rows inside items, %d limits", withTables, lazy, inItems, limits)
	}
}

// readOnce reads one page, and fails it where the reading does not return:
// a loop a page does not end is the page's defect to name, not a hang to
// wait the binary's timeout out on — nor a growth to wait the machine's
// daemon out on.
func readOnce(t *testing.T, name, page string) ([]LineBlock, []Table) {
	t.Helper()
	type read struct {
		lines  []LineBlock
		tables []Table
	}
	done := make(chan read, 1)
	go func() {
		lines, tables := ReadBlocks(page)
		done <- read{lines, tables}
	}()
	watchdog := time.NewTicker(20 * time.Millisecond)
	defer watchdog.Stop()
	deadline := time.NewTimer(30 * time.Second)
	defer deadline.Stop()
	var heap runtime.MemStats
	for {
		select {
		case r := <-done:
			return r.lines, r.tables
		case <-deadline.C:
			t.Fatalf("%s: the reading did not return in 30 s — a loop the page does not end", name)
			return nil, nil
		case <-watchdog.C:
			runtime.ReadMemStats(&heap) // the pages are read one at a time: the heap is this reading's
			if heap.HeapAlloc > 512<<20 {
				t.Fatalf("%s: the reading's heap passed 512 MiB — it allocates without end", name)
				return nil, nil
			}
		}
	}
}

// disagreement says how the reading's tables differ from GitHub's: empty
// where they agree. The page's tables are held to GitHub's in the page's
// order; a footnote definition's render after them, in the page's footnotes,
// and are held to the rest as a set. A cell is compared once its source
// holds no inline markup — a marked cell's rendered text is the second
// phase's, which the port does not read; its count is the first phase's, and
// is compared.
func disagreement(name string, lines []LineBlock, tables []Table, want []oracleTable) string {
	if len(tables) != len(want) {
		return fmt.Sprintf("%d tables, GitHub rendered %d", len(tables), len(want))
	}
	var footnotes []Table
	page := 0
	for _, tb := range tables {
		if lines[tb.Header-1].In&InFootnote != 0 {
			footnotes = append(footnotes, tb)
			continue
		}
		if d := tableDiffers(lines, tb, want[page]); d != "" {
			return d
		}
		page++
	}
	rest := append([]oracleTable(nil), want[page:]...)
	for _, tb := range footnotes {
		if len(rest) == 0 {
			return fmt.Sprintf("line %d: a table in a footnote where GitHub renders %d", tb.Header, len(want[page:]))
		}
		at := 0
		for at < len(rest) && tableDiffers(lines, tb, rest[at]) != "" {
			at++
		}
		if at == len(rest) {
			return tableDiffers(lines, tb, rest[0])
		}
		rest = append(rest[:at], rest[at+1:]...)
	}
	return ""
}

// tableDiffers says where a table the reading opens differs from the one
// GitHub rendered; empty where they agree.
func tableDiffers(lines []LineBlock, tb Table, want oracleTable) string {
	if head := compared(rowCells(lines[tb.Header-1].Text), tb.Width, want.Head); head != "" {
		return fmt.Sprintf("line %d: header %s", tb.Header, head)
	}
	if len(tb.Rows) != len(want.Rows) {
		return fmt.Sprintf("table at line %d: rows at %v, GitHub rendered %d rows", tb.Header, tb.Rows, len(want.Rows))
	}
	for j, r := range tb.Rows {
		if row := compared(rowCells(lines[r-1].Text), tb.Width, want.Rows[j]); row != "" {
			return fmt.Sprintf("line %d: row %s", r, row)
		}
	}
	return ""
}

// compared is where a read row differs from GitHub's, cell by cell, the
// cells the row does not hold empty on GitHub's side; empty where they agree.
func compared(cells []string, width int, rendered []string) string {
	cells = padded(cells, width)
	if len(cells) != len(rendered) {
		return fmt.Sprintf("holds %d cells, GitHub's %d", len(cells), len(rendered))
	}
	for i, c := range cells {
		if !plain(c) {
			continue
		}
		if got := strings.Join(strings.Fields(c), " "); got != rendered[i] {
			return fmt.Sprintf("cell %d %q where GitHub renders %q", i+1, got, rendered[i])
		}
	}
	return ""
}

// plain says whether the cell's source holds a character inline markup is
// written with.
func plain(cell string) bool { return !strings.ContainsAny(cell, "_*`<[\\&~!") }

// TestTheCommentHoldHoldsItsLines pins what the sanitizer's hold covers, as
// GitHub's endpoint rendered these pages: from the comment's line to the
// line whose rendering carries a `-->` — that line too: an HTML block's, a
// raw inline construct's, a comment's, a tag's attribute's, on a paragraph's
// lines read together, a heading's, a row's —, and to the page's last line
// where nothing does; none of those lines is a table's. A `-->` the renderer
// escapes — plain text, a fence's, a code span's, an autolink's address, a
// link's — closes nothing, and a comment closed inside its own block holds
// nothing. A comment opened on the closing line after its `-->` holds the
// rest; an opener inside a tag, a processing instruction, a declaration or a
// CDATA section opens none; a tag a block leaves open holds the page after
// it — to its end where a quoted value stands open, otherwise until the
// first block that renders a `>`, a table there swallowed —, and so does a
// processing instruction, a declaration, a CDATA section or a closing tag
// no name follows that the block leaves without its `>`. The sanitizer reads
// the page once: a block that begins inside a hold, or inside an open tag, is
// read from where that ends, and an opener that stands before is their text.
func TestTheCommentHoldHoldsItsLines(t *testing.T) {
	t.Parallel()
	const table = "| a | b |\n| - | - |\n| c | d |\n"
	for name, tc := range map[string]struct {
		page   string
		kinds  string
		tables int
	}{
		"the line that closes the hold is held too":                                       {"<div>\n<!-- x\n</div>\n\n<!-- closes it -->\n\n" + table, "html front-matter front-matter front-matter front-matter blank row delimiter row blank", 1},
		"a hold nothing closes holds the page's last line, a page with no final newline":  {"<div>\n<!-- x\n</div>\n\n| a | b |\n| - | - |", "html front-matter front-matter front-matter front-matter front-matter", 0},
		"a comment closed inside its own block holds nothing":                             {"<!-- x\n-->\n\n" + table, "html html blank row delimiter row blank", 1},
		"a comment an item holds, closed by a line of the item":                           {"- <!-- x\n  -->\n\n" + table, "html html blank row delimiter row blank", 1},
		"a comment block holds the lines under it until its own close, and nothing after": {"<!-- x\n\n| a | b |\n| - | - |\n| c <!-- z --> | d |\n\n| e | f |\n| - | - |\n", "html html html html html blank row delimiter blank", 1},
		"a row's inline comment closes the hold":                                          {"<div>\n<!-- x\n</div>\n\n| a | b |\n| - | - |\n| c <!-- z --> | d |\n\n| e | f |\n| - | - |\n", "html front-matter front-matter front-matter front-matter front-matter front-matter blank row delimiter blank", 1},
		"a heading's inline comment closes the hold":                                      {"<div>\n<!-- x\n</div>\n\n# h <!-- z -->\n\n" + table, "html front-matter front-matter front-matter front-matter blank row delimiter row blank", 1},
		"a paragraph's inline comment closes the hold":                                    {"<div>\n<!-- x\n</div>\n\ntext <!-- y --> more\n\n" + table, "html front-matter front-matter front-matter front-matter blank row delimiter row blank", 1},
		"a `-->` the renderer escapes closes nothing":                                     {"<div>\n<!-- x\n</div>\n\ntext --> more\n\n" + table, "html front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"a `-->` in a fence closes nothing":                                               {"<div>\n<!-- x\n</div>\n\n```\n-->\n```\n\n" + table, "html front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"a `-->` in a tag's block closes the hold":                                        {"<div>\n<!-- x\n</div>\n\n<div>\n-->\n</div>\n\n" + table, "html front-matter front-matter front-matter front-matter front-matter html blank row delimiter row blank", 1},
		// What carries a `-->` to the rendering closes it (measured on the endpoint, #4690's seventh round):
		// the raw inline HTML of a paragraph's lines read together, of a heading's, of each of a row's cells.
		"a `-->` a tag's attribute carries closes the hold, on a paragraph's line": {"<div>\n<!-- x\n</div>\n\nx <b title=\"-->\"> y\n\n| a | b |\n| - | - |\n| c | d |\n", "html front-matter front-matter front-matter front-matter blank row delimiter row blank", 1},
		"…on a heading's line":        {"<div>\n<!-- x\n</div>\n\n## <b title=\"-->\"> y\n\n| a | b |\n| - | - |\n| c | d |\n", "html front-matter front-matter front-matter front-matter blank row delimiter row blank", 1},
		"…on a setext heading's line": {"<div>\n<!-- x\n</div>\n\nx <b title=\"-->\"> y\n===\n\n| a | b |\n| - | - |\n| c | d |\n", "html front-matter front-matter front-matter front-matter blank blank row delimiter row blank", 1},
		"…on an item's lazy line":     {"<div>\n<!-- x\n</div>\n\n- a\n<b title=\"-->\"> b\n\n| a | b |\n| - | - |\n| c | d |\n", "html front-matter front-matter front-matter front-matter front-matter blank row delimiter row blank", 1},
		"…a comment a line's end runs through closes: the line the `-->` stands on, and no line after it": {"<div>\n<!-- x\n</div>\n\ntext <!-- y\n--> text\n\n| a | b |\n| - | - |\n| c | d |\n", "html front-matter front-matter front-matter front-matter front-matter blank row delimiter row blank", 1},
		"…a tag a line's end runs through closes, the same way":                                           {"<div>\n<!-- x\n</div>\n\nx <b\n title=\"-->\"> y\n\n| a | b |\n| - | - |\n| c | d |\n", "html front-matter front-matter front-matter front-matter front-matter blank row delimiter row blank", 1},
		"a processing instruction's `-->` closes the hold":                                                {"<div>\n<!-- x\n</div>\n\nx <?p --> ?> y\n\n| a | b |\n| - | - |\n| c | d |\n", "html front-matter front-matter front-matter front-matter blank row delimiter row blank", 1},
		"a declaration's `-->` closes the hold; a lower-case one is text":                                 {"<div>\n<!-- x\n</div>\n\nx <!DOCTYPE --> > y\n\n| a | b |\n| - | - |\n| c | d |\n", "html front-matter front-matter front-matter front-matter blank row delimiter row blank", 1},
		"a CDATA section's `-->` closes the hold":                                                         {"<div>\n<!-- x\n</div>\n\nx <![CDATA[ --> ]]> y\n\n| a | b |\n| - | - |\n| c | d |\n", "html front-matter front-matter front-matter front-matter blank row delimiter row blank", 1},
		"an autolink's address is escaped: it closes nothing":                                             {"<div>\n<!-- x\n</div>\n\nx <http://a-->b> y\n\n| a | b |\n| - | - |\n| c | d |\n", "html front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"a code span's content a line's end runs through closes nothing":                                  {"<div>\n<!-- x\n</div>\n\nx `<!--\n-->` y\n\n| a | b |\n| - | - |\n| c | d |\n", "html front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"a comment's opener in a code span, a `-->` in the text: nothing closes":                          {"<div>\n<!-- x\n</div>\n\ntext `<!--` y --> more\n\n| a | b |\n| - | - |\n| c | d |\n", "html front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"a backtick string no code span closes is text: the tag after it is raw":                          {"<div>\n<!-- x\n</div>\n\nx ` <b title=\"-->\"> y\n\n| a | b |\n| - | - |\n| c | d |\n", "html front-matter front-matter front-matter front-matter blank row delimiter row blank", 1},
		"a comment's text a dash ends is no comment: it closes nothing":                                   {"<div>\n<!-- x\n</div>\n\ntext <!-- x ---> y\n\n| a | b |\n| - | - |\n| c | d |\n", "html front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"a tag the line's end never ends is text: it closes nothing":                                      {"<div>\n<!-- x\n</div>\n\nx <b title=\"--> y\n\n| a | b |\n| - | - |\n| c | d |\n", "html front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"a closing tag an attribute follows is text: it closes nothing":                                   {"<div>\n<!-- x\n</div>\n\nx <b></b title=\"-->\"> y\n\n| a | b |\n| - | - |\n| c | d |\n", "html front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"a row's tag closes the hold: the table it stood in is held, the one after it renders":            {"<div>\n<!-- x\n</div>\n\n| a | b |\n| - | - |\n| <b title=\"-->\"> | d |\n\n| e | f |\n| - | - |\n| g | h |\n", "html front-matter front-matter front-matter front-matter front-matter front-matter blank row delimiter row blank", 1},
		"a tag a cell's end runs through is no tag of a cell: it closes nothing":                          {"<div>\n<!-- x\n</div>\n\n| a | b |\n| - | - |\n| <b title=\" | -->x\"> | d |\n\n| e | f |\n| - | - |\n| g | h |\n", "html front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"a start inside a hold is the hold's own text":                                                    {"<div>\n<!-- x\n</div>\n\n<div>\n<!-- y\n</div>\n\ntext <b title=\"-->\"> w\n\n| a | b |\n| - | - |\n| c | d |\n", "html front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter blank row delimiter row blank", 1},
		"a link's title and address are escaped: they close nothing":                                      {"<div>\n<!-- x\n</div>\n\nx [a](b \"-->\") y\n\n| a | b |\n| - | - |\n| c | d |\n", "html front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		// What the sanitizer reads as an opener, and what a tag left open holds (measured on the endpoint, #4690's eighth round).
		"a comment opened on the line that closes the hold, after its `-->`, holds the rest of the page":                        {"<!-- a --> <!-- b\n| x | y |\n| - | - |\n<div title=\"-->\"> <!-- q\nz\n\n| c | d |\n| - | - |\n| e | f |\n", "front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"…in a raw-text element's line, the same way":                                                                           {"<!-- a --> <!-- b\n| x | y |\n| - | - |\n<pre>p --> <!-- q\n| c | d |\n| - | - |\n</pre>\n| g | h |\n| - | - |\n| i | j |\n", "front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"…closed again on that line: the table after it renders":                                                                {"<!-- a --> <!-- b\n| x | y |\n| - | - |\n<div title=\"-->\"> <!-- q --> w\nz\n\n| c | d |\n| - | - |\n| e | f |\n", "front-matter front-matter front-matter front-matter html blank row delimiter row blank", 1},
		"…closed by a paragraph's tag on a later line: the table past that line renders":                                        {"<!-- a --> <!-- b\n| x | y |\n| - | - |\n<div title=\"-->\"> <!-- q\nz\n\n| c | d |\n| - | - |\n<p title=\"-->\"> w\n\n| g | h |\n| - | - |\n| i | j |\n", "front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter blank row delimiter row blank", 1},
		"a comment's opener inside a tag's attribute opens no comment":                                                          {"<div a=\"<!--\"> x\nz\n\n| c | d |\n| - | - |\n| e | f |\n", "html html blank row delimiter row blank", 1},
		"…in an attribute's unquoted value":                                                                                     {"<div a=b<!--c>\nz\n\n| c | d |\n| - | - |\n| e | f |\n", "html html blank row delimiter row blank", 1},
		"…where an attribute's name stands":                                                                                     {"<div <!-- x>\nz\n\n| c | d |\n| - | - |\n| e | f |\n", "html html blank row delimiter row blank", 1},
		"…in a tag a line's end runs through":                                                                                   {"<div\n title=\"<!--\"> x\nz\n\n| c | d |\n| - | - |\n| e | f |\n", "html html html blank row delimiter row blank", 1},
		"…in a single-quoted attribute":                                                                                         {"<div a='<!--'> x\nz\n\n| c | d |\n| - | - |\n| e | f |\n", "html html blank row delimiter row blank", 1},
		"…behind a `>` a quoted value holds: the tag ends past it":                                                              {"<div a=\"x>y<!-- w\">\nz\n\n| c | d |\n| - | - |\n| e | f |\n", "html html blank row delimiter row blank", 1},
		"…inside a tag a `pre` block's line carries":                                                                            {"<pre>\n<div a=\"<!--\"> x\n</pre>\n\n| c | d |\n| - | - |\n| e | f |\n", "html html html blank row delimiter row blank", 1},
		"…inside a tag a `script`'s line carries":                                                                               {"<script>\nvar x = \"<div a=\"<!--\">\";\n</script>\n\n| c | d |\n| - | - |\n| e | f |\n", "html html html blank row delimiter row blank", 1},
		"a comment's opener inside a processing instruction opens no comment":                                                   {"<?p <!-- q ?>\nz\n\n| c | d |\n| - | - |\n| e | f |\n", "html paragraph blank row delimiter row blank", 1},
		"…inside a declaration":                                                                                                 {"<!DOCTYPE a <!-- b>\nz\n\n| c | d |\n| - | - |\n| e | f |\n", "html paragraph blank row delimiter row blank", 1},
		"…inside a CDATA section":                                                                                               {"<![CDATA[ <!-- q ]]>\nz\n\n| c | d |\n| - | - |\n| e | f |\n", "html paragraph blank row delimiter row blank", 1},
		"a processing instruction ends at its first `>`: an opener after it holds":                                              {"<?p \"a>b\" <!-- q ?>\nz\n\n| c | d |\n| - | - |\n| e | f |\n", "front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"a tag closed on its line, an opener under it holds":                                                                    {"<div a=\"<!--\" >\n<!-- r\nz\n\n| c | d |\n| - | - |\n| e | f |\n", "html front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"a comment closed in its block, an opener under a tag's line holds":                                                     {"<!-- a -->\n<div b=\"<!--\">\n<!-- c\nz\n\n| c | d |\n| - | - |\n| e | f |\n", "html html front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"an opener inside a quoted value a tag leaves open opens nothing: the open quote holds the rest":                        {"<div a=\"y\n<!-- q\nz\n\n| c | d |\n| - | - |\n| e | f |\n", "html html html front-matter front-matter front-matter front-matter front-matter", 0},
		"a quoted value a tag leaves open holds the rest of the page where nothing raw closes it, a table before it renders":    {"| a | b |\n| - | - |\n\n<div a=\"y\nz\n", "row delimiter blank html html front-matter", 1},
		"…on a page whose block stands first: nothing renders after it":                                                         {"<div a=\"y\nz\n\n| c | d |\n| - | - |\n| e | f |\n", "html html front-matter front-matter front-matter front-matter front-matter", 0},
		"…a raw tag's quotes on a paragraph's line close the value, its `>` the tag: the table under it renders":                {"<div a=\"y\nz\n\nx <b title=\"w\"> y\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter paragraph blank row delimiter row blank", 1},
		"…a stray backtick opens no code span: a tag after it is raw, the same way":                                             {"<div a=\"y\nz\n\nx `<a b=\"x\"> y\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter paragraph blank row delimiter row blank", 1},
		"…an autolink's markup, the same way":                                                                                   {"<div a=\"y\nz\n\nx <http://a/\"b> y\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter paragraph blank row delimiter row blank", 1},
		"…a raw comment's quote: the `-->` is the comment's own close, and the tag closes on the `>`":                           {"<div a=\"y\nz\n\nx <!-- \" --> y\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter paragraph blank row delimiter row blank", 1},
		"…a paragraph's lines render together: a tag through their ends closes it":                                              {"<div a=\"y\nz\n\nx <b\n title=\"w\"> y\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter front-matter paragraph blank row delimiter row blank", 1},
		"…not a code span's content through their ends":                                                                         {"<div a=\"y\nz\n\nx `<b title=\"w\">\n` y\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"…through a table, its text; closed after it, that table was swallowed and the next renders":                            {"<div a=\"y\nz\n\n| a | b |\n| - | - |\n| c | d |\n\nx <b title=\"w\"> y\n\n| e | f |\n| - | - |\n| g | h |\n", "html html front-matter front-matter front-matter front-matter front-matter paragraph blank row delimiter row blank", 1},
		"…by a raw tag in a cell of the swallowed table: the next table renders":                                                {"<div a=\"y\nz\n\n| x <b title=\"w\"> y | b |\n| - | - |\n| c | d |\n\n| e | f |\n| - | - |\n| g | h |\n", "html html front-matter front-matter front-matter front-matter blank row delimiter row blank", 1},
		"…by a cell of a lazy row, the same way":                                                                                {"<div a=\"y\nz\n\n| a | b |\n| - | - |\n| c | d |\nx <b title=\"w\"> y\n\n| e | f |\n| - | - |\n| g | h |\n", "html html front-matter front-matter front-matter front-matter front-matter blank row delimiter row blank", 1},
		"…by an autolink's markup in a cell":                                                                                    {"<div a=\"y\nz\n\n| x <http://a/> y | b |\n| - | - |\n| c | d |\n\n| e | f |\n| - | - |\n| g | h |\n", "html html front-matter front-matter front-matter front-matter blank row delimiter row blank", 1},
		"…by a raw comment's quote in a cell":                                                                                   {"<div a=\"y\nz\n\n| x <!-- \" --> y | b |\n| - | - |\n| c | d |\n\n| e | f |\n| - | - |\n| g | h |\n", "html html front-matter front-matter front-matter front-matter blank row delimiter row blank", 1},
		"…by the style a cell of an aligned column renders":                                                                     {"<div a=\"y\nz\n\n| a | b |\n| :- | - |\n| c | d |\n\n| e | f |\n| - | - |\n| g | h |\n", "html html front-matter front-matter front-matter front-matter blank row delimiter row blank", 1},
		"…the second column's as well as the first":                                                                             {"<div a=\"y\nz\n\n| a | b |\n| - | :-: |\n| c | d |\n\n| e | f |\n| - | - |\n| g | h |\n", "html html front-matter front-matter front-matter front-matter blank row delimiter row blank", 1},
		"…by the class a fence's info string renders: the block after it stands":                                                {"<div a=\"y\nz\n\n```go\nx\n```\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter code code code blank row delimiter row blank", 1},
		"…by the start tag of an ordered list that does not start at one":                                                       {"<div a=\"y\nz\n\n3. item\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter paragraph blank row delimiter row blank", 1},
		"…on no quote of a cell's text: it renders escaped":                                                                     {"<div a=\"y\nz\n\n| x \" y | b |\n| - | - |\n| c | d |\n\n| e | f |\n| - | - |\n| g | h |\n", "html html front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"…nor of a cell's code span":                                                                                            {"<div a=\"y\nz\n\n| x `<b title=\"w\">` y | b |\n| - | - |\n| c | d |\n\n| e | f |\n| - | - |\n| g | h |\n", "html html front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"…nor of an entity a cell names":                                                                                        {"<div a=\"y\nz\n\n| x &quot; y | b |\n| - | - |\n| c | d |\n\n| e | f |\n| - | - |\n| g | h |\n", "html html front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"…nor of a code block's content: it renders escaped":                                                                    {"<div a=\"y\nz\n\n```\n<b title=\"w\">\n```\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"…nor of an indented block's":                                                                                           {"<div a=\"y\nz\n\n    <b title=\"w\">\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"…nor of a task item's checkbox":                                                                                        {"<div a=\"y\nz\n\n- [ ] x\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"…nor of a done one's":                                                                                                  {"<div a=\"y\nz\n\n- [x] x\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"…nor of a bracketed letter, which is text":                                                                             {"<div a=\"y\nz\n\n- [y] x\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"…nor of an ordered list that starts at one: its tag carries no quote":                                                  {"<div a=\"y\nz\n\n1. item\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"…on no single-quoted title: a value closes on its own quote":                                                           {"<div a=\"y\nz\n\nx <b title='w'> y\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"…on no quote of plain text":                                                                                            {"<div a=\"y\nz\n\nx \" y\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"…on no quote a code span's content carries":                                                                            {"<div a=\"y\nz\n\nx `\"` y\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"…on no quote a backslash escapes":                                                                                      {"<div a=\"y\nz\n\nx \\\" y\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"…on no quote an entity names":                                                                                          {"<div a=\"y\nz\n\nx &quot; y\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"…on no quote an unclosed tag's value carries":                                                                          {"<div a=\"y\nz\n\nx <b title=w\"x> y\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"…on no quote of a tag left unclosed, a paragraph":                                                                      {"<div a=\"y\nz\n\n<a \">\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"…a single-quoted value closes on no double quote":                                                                      {"<div a='y\nz\n\nx <b title=\"w\"> y\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"…closed by a heading's raw tag, the same way":                                                                          {"<div a=\"y\nz\n\n## x <b title=\"w\"> y\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter heading blank row delimiter row blank", 1},
		"…on no quote of a plain heading's markup":                                                                              {"<div a=\"y\nz\n\n## x\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"…closed by a list item's raw tag":                                                                                      {"<div a=\"y\nz\n\n- x <b title=\"w\"> y\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter paragraph blank row delimiter row blank", 1},
		"…on no quote of a plain list's tags":                                                                                   {"<div a=\"y\nz\n\n- item\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"…on no quote of a thematic break's tag":                                                                                {"<div a=\"y\nz\n\n***\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"…closed by an email autolink's markup":                                                                                 {"<div a=\"y\nz\n\nx <a@b.c> y\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter paragraph blank row delimiter row blank", 1},
		"…closed through a hard break's line":                                                                                   {"<div a=\"y\nz\n\nx\\\n<b title=\"w\"> y\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter front-matter paragraph blank row delimiter row blank", 1},
		"…closed by a cell of a row in a quote":                                                                                 {"<div a=\"y\nz\n\n> | x <b title=\"w\"> y | b |\n> | - | - |\n> | c | d |\n\n| e | f |\n| - | - |\n| g | h |\n", "html html front-matter front-matter front-matter front-matter blank row delimiter row blank", 1},
		"…closed by a cell of the last column":                                                                                  {"<div a=\"y\nz\n\n| a | x <b title=\"w\"> y |\n| - | - |\n| c | d |\n\n| e | f |\n| - | - |\n| g | h |\n", "html html front-matter front-matter front-matter front-matter blank row delimiter row blank", 1},
		"…closed by a cell of a body row":                                                                                       {"<div a=\"y\nz\n\n| a | b |\n| - | - |\n| x <b title=\"w\"> y | q |\n\n| e | f |\n| - | - |\n| g | h |\n", "html html front-matter front-matter front-matter front-matter blank row delimiter row blank", 1},
		"…closed by the style, a body cell's tag standing outside the value":                                                    {"<div a=\"y\nz\n\n| a | b |\n| - | :- |\n| x <b title=\"w\"> y | q |\n\n| e | f |\n| - | - |\n| g | h |\n", "html html front-matter front-matter front-matter front-matter blank row delimiter row blank", 1},
		"…closed by the class, the block's content standing after it":                                                           {"<div a=\"y\nz\n\n```go\n<b title=\"w\">\n```\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter code code code blank row delimiter row blank", 1},
		"…closed by a tilde fence's class":                                                                                      {"<div a=\"y\nz\n\n~~~go\nx\n~~~\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter code code code blank row delimiter row blank", 1},
		"…nor of a quote a backslash escapes in one":                                                                            {"<div a=\"y\nz\n\n| x \\\" y | b |\n| - | - |\n| c | d |\n\n| e | f |\n| - | - |\n| g | h |\n", "html html front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"…on no quote a backslash-escaped backslash precedes":                                                                   {"<div a=\"y\nz\n\nx \\\\\" y\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"…by the class, whatever the info string holds: a quote of it is escaped, the class's own quotes raw":                   {"<div a=\"y\nz\n\n``` a \" b\nx\n```\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter code code code blank row delimiter row blank", 1},
		"…on no info string: spaces alone open no class":                                                                        {"<div a=\"y\nz\n\n```   \nx\n```\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"…the info string past a tab after the fence":                                                                           {"<div a=\"y\nz\n\n```\tx\ny\n```\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter code code code blank row delimiter row blank", 1},
		"…a tilde in a backtick fence's info string":                                                                            {"<div a=\"y\nz\n\n```~go\nx\n```\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter code code code blank row delimiter row blank", 1},
		"…a backtick in a tilde fence's":                                                                                        {"<div a=\"y\nz\n\n~~~`go\nx\n~~~\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter code code code blank row delimiter row blank", 1},
		"…inside a list item":                                                                                                   {"<div a=\"y\nz\n\n- ```go\n  x\n  ```\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter code code code blank row delimiter row blank", 1},
		"…inside a quote":                                                                                                       {"<div a=\"y\nz\n\n> ```go\n> x\n> ```\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter code code code blank row delimiter row blank", 1},
		"…a fence the page never closes: the lines under it are its content, a table's among them":                              {"<div a=\"y\nz\n\n```go\nx\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter code code code code code code", 0},
		"…a carriage return after the info string is none of it":                                                                {"<div a=\"y\nz\n\n```go\r\nx\r\n```\r\n\r\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter code code code blank row delimiter row blank", 1},
		"…a comment in the block's content is escaped text":                                                                     {"<div a=\"y\nz\n\n```go\n<!-- q\n```\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter code code code blank row delimiter row blank", 1},
		"…a list whose marker a parenthesis closes":                                                                             {"<div a=\"y\nz\n\n3) x\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter paragraph blank row delimiter row blank", 1},
		"…one that starts at zero":                                                                                              {"<div a=\"y\nz\n\n0. x\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter paragraph blank row delimiter row blank", 1},
		"…an item that carries nothing but its marker":                                                                          {"<div a=\"y\nz\n\n3.\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter block blank row delimiter row blank", 1},
		"…a list inside a quote":                                                                                                {"<div a=\"y\nz\n\n> 3. x\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter paragraph blank row delimiter row blank", 1},
		"…a list inside a list item":                                                                                            {"<div a=\"y\nz\n\n- 3. x\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter paragraph blank row delimiter row blank", 1},
		"…on no ordered list that interrupts a paragraph: only one starting at one does":                                        {"<div a=\"y\nz\n\nx\n3. y\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"…a second list, started at another number":                                                                             {"<div a=\"y\nz\n\n1. a\n\n3. b\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"…a list after a bullet's":                                                                                              {"<div a=\"y\nz\n\n- a\n\n3. b\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter front-matter front-matter paragraph blank row delimiter row blank", 1},
		"…a comment the item's line opens after the start tag holds the rest":                                                   {"<div a=\"y\nz\n\n3. <!-- q\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"…a lazy line of a paragraph in a list item":                                                                            {"<div a=\"y\nz\n\n- x\ny <b title=\"w\"> z\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter front-matter lazy blank row delimiter row blank", 1},
		"…a tag through the second and third lines of a paragraph":                                                              {"<div a=\"y\nz\n\nx\ny <b\n title=\"w\"> z\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter front-matter front-matter paragraph blank row delimiter row blank", 1},
		"…not a code span's content through three lines":                                                                        {"<div a=\"y\nz\n\nx `\ny <b title=\"w\"> z\n` w\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"…a paragraph a line under made a heading: its lines are read together all the same":                                    {"<div a=\"y\nz\n\nx <b\n title=\"w\"> y\n===\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter front-matter paragraph blank blank row delimiter row blank", 1},
		"…a heading's closing sequence after the tag":                                                                           {"<div a=\"y\nz\n\n## x <b title=\"w\"> y ##\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter heading blank row delimiter row blank", 1},
		"…through a hard break's line, two spaces ending the one before":                                                        {"<div a=\"y\nz\n\nx  \n<b title=\"w\"> y\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter front-matter paragraph blank row delimiter row blank", 1},
		"…a comment the same cell opens after the tag holds the rest":                                                           {"<div a=\"y\nz\n\n| x <b title=\"w\"> y <!-- q | b |\n| - | - |\n\n| e | f |\n| - | - |\n| g | h |\n", "html html front-matter front-matter front-matter blank row delimiter row blank", 1},
		"…a processing instruction the same cell opens after it holding the rest":                                               {"<div a=\"y\nz\n\n| x <b title=\"w\"> y <?q | b |\n| - | - |\n\n| e | f |\n| - | - |\n| g | h |\n", "html html front-matter front-matter front-matter blank row delimiter row blank", 1},
		"…the header's cells closing before any body row is read":                                                               {"<div a=\"y\nz\n\n| a | b |\n| :- | :- |\n| c |\n\n| e | f |\n| - | - |\n| g | h |\n", "html html front-matter front-matter front-matter front-matter blank row delimiter row blank", 1},
		"…by an autolink of any scheme":                                                                                         {"<div a=\"y\nz\n\nx <ab:c.d> y\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter paragraph blank row delimiter row blank", 1},
		"…nor of a task item's checkbox inside a quote":                                                                         {"<div a=\"y\nz\n\n> - [ ] x\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"a tag a cell opens before an aligned column's cell closes the value first":                                             {"<div a=\"y\nz\n\n| x <b title=\"w\"> y | b |\n| - | :- |\n| c | d |\n\n| e | f |\n| - | - |\n| g | h |\n", "html html front-matter front-matter front-matter front-matter blank row delimiter row blank", 1},
		"a code span in the first cell, the aligned second cell closes the value":                                               {"<div a=\"y\nz\n\n| `x` | b |\n| :- | - |\n\n| e | f |\n| - | - |\n| g | h |\n", "html html front-matter front-matter front-matter blank row delimiter row blank", 1},
		"a tag in a row a list item holds, the same way":                                                                        {"<div a=\"y\nz\n\n- | x <b title=\"w\"> y | b |\n  | - | - |\n  | c | d |\n\n| e | f |\n| - | - |\n| g | h |\n", "html html front-matter front-matter front-matter front-matter blank row delimiter row blank", 1},
		"a backslash-escaped pipe before the tag in its cell":                                                                   {"<div a=\"y\nz\n\n| x \\| <b title=\"w\"> y | b |\n| - | - |\n| c | d |\n\n| e | f |\n| - | - |\n| g | h |\n", "html html front-matter front-matter front-matter front-matter blank row delimiter row blank", 1},
		"a tag a paragraph's last line leaves incomplete is text":                                                               {"<div a=\"y\nz\n\nx <b title=\"w\"\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"an autolink inside a code span is the code span's content":                                                             {"<div a=\"y\nz\n\nx `<http://a/>` y\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"both columns aligned, the first cell closes":                                                                           {"<div a=\"y\nz\n\n| a | b |\n| :- | :- |\n| c | d |\n\n| e | f |\n| - | - |\n| g | h |\n", "html html front-matter front-matter front-matter front-matter blank row delimiter row blank", 1},
		"a comment block through a blank line, the table's lines its own: the sanitizer reads the quote, and the table is none": {"<div a=\"y\nz\n\n<!-- \" --\n> x\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter front-matter html html html html html html", 0},
		"an HTML block one line above the closing line is the value's text: a comment its line opens after its own close holds nothing": {"<div a=\"y\nz\n\n<!-- q --> x <!-- r\ny <b title=\"w\"> z\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter front-matter paragraph blank row delimiter row blank", 1},
		"…above a heading's":                      {"<div a=\"y\nz\n\n<!-- q --> x <!-- r\n## y <b title=\"w\"> z\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter front-matter heading blank row delimiter row blank", 1},
		"…above a row whose cell closes it":       {"<div a=\"y\nz\n\n<!-- q --> x <!-- r\n| y <b title=\"w\"> z | b |\n| - | - |\n\n| e | f |\n| - | - |\n| g | h |\n", "html html front-matter front-matter front-matter front-matter blank row delimiter row blank", 1},
		"…above a fence whose class closes it":    {"<div a=\"y\nz\n\n<!-- q --> x <!-- r\n```go\nq\n```\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter front-matter code code code blank row delimiter row blank", 1},
		"…above a list whose start tag closes it": {"<div a=\"y\nz\n\n<!-- q --> x <!-- r\n3. y\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter front-matter paragraph blank row delimiter row blank", 1},
		"a paragraph whose text a tag's quoting would close is escaped: a line that is no HTML block closes nothing": {"<div a=\"y\nz\n\n<x a='1'> y  <!-- a\n\" > x\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"…nor a tag followed by text on its line":                                                     {"<div a=\"y\nz\n\n<x a='1'> y\n\" > x\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"…nor a tag and text of any kind":                                                             {"<div a=\"y\nz\n\n<x a='1'> y  Q a\n\" > x\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"…nor a raw comment closed on its line, its quote on the next":                                {"<div a=\"y\nz\n\n<x a='1'> y  <!-- a b -->\n\" > x\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"…while a raw comment the lines of a paragraph span, its quote inside, closes it":             {"<div a=\"y\nz\n\n<x a='1'> y  <!-- a\n\" > x -->\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter front-matter paragraph blank row delimiter row blank", 1},
		"…its close the quote of the value alone":                                                     {"<div a=\"y\nz\n\n<x a='1'> y  <!-- a\n\" --> x\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter front-matter paragraph blank row delimiter row blank", 1},
		"a tag alone on its line is an HTML block: raw, its quote on the next line closing the value": {"<div a=\"y\nz\n\n<x a='1'>\n\" > x\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter front-matter html blank row delimiter row blank", 1},
		"…an HTML comment's line, the same":                                                           {"<div a=\"y\nz\n\n<!-- a\n\" > x\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter front-matter html html html html html html", 0},
		"…the quote on the comment's own line, the same":                                              {"<div a=\"y\nz\n\n<!-- a \" > x\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter html html html html html html", 0},
		"a tag a line of the first block opens inside the value holds nothing":                        {"<div a=\"y\nz <x a='1'> w\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter front-matter front-matter front-matter front-matter", 0},
		"…nor a comment its line opens":                                                               {"<div a=\"y\nz <!-- a\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter front-matter front-matter front-matter front-matter", 0},
		"an incomplete tag in a paragraph's text, the same":                                           {"<div a=\"y\nz\n\ny <b w\n\" > x\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"a page that ends inside the value on a paragraph's line names the whole page held":           {"<div a=\"y\nz\n\nx \" y", "html html front-matter front-matter", 0},
		"…on a line that ends with a backslash":                                                       {"<div a=\"y\nz\n\nx \\", "html html front-matter front-matter", 0},
		"a paragraph a list item holds, a fence's class on the line after it":                         {"<div a=\"y\nz\n\n- x\n```go\nq\n```\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter front-matter code code code blank row delimiter row blank", 1},
		"a row one cell long under a header of two: its padded cell is the value's text":              {"<div a=\"y\nz\n\n| a | b |\n| - | - |\nx\n\n| e | f |\n| - | - |\n| g | h |\n", "html html front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"a cell past the header's count is not rendered: a tag in it closes nothing":                  {"<div a=\"y\nz\n\n| a | b |\n| - | - |\n| c | d | x <b title=\"w\"> y |\n\n| e | f |\n| - | - |\n| g | h |\n", "html html front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"a tag a backslash escapes is text: it closes nothing":                                        {"<div a=\"y\nz\n\nx \\<b title=\"w\"> y\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"…a comment's opener, its quote no raw one":                                                   {"<div a=\"y\nz\n\nx \\<!-- \" --> y\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"whitespace between a tag's `=` and its quote opens the value: a space":                       {"<div a= \"y>\n\n| a | b |\n| - | - |\n| c | d |\n", "html front-matter front-matter front-matter front-matter front-matter", 0},
		"…a tab":                {"<div a=\t\"y>\n\n| a | b |\n| - | - |\n| c | d |\n", "html front-matter front-matter front-matter front-matter front-matter", 0},
		"…the block's line end": {"<div a=\n\"y>\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter front-matter front-matter front-matter front-matter", 0},
		"…a carriage return":    {"<div a=\r\"y>\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter front-matter front-matter front-matter front-matter", 0},
		"…a form feed":          {"<div a=\f\"y>\n\n| a | b |\n| - | - |\n| c | d |\n", "html front-matter front-matter front-matter front-matter front-matter", 0},
		"a block whose last byte is `<` leaves no tag open":                                                              {"<div a=y\nx <\n\n| a | b |\n| - | - |\n| c | d |\n", "html html blank front-matter front-matter front-matter blank", 0},
		"an autolink in the last cell: the tag closes in it":                                                             {"<div a=\"y\nz\n\n| a | x <http://a/> y |\n| - | - |\n| c | d |\n\n| e | f |\n| - | - |\n| g | h |\n", "html html front-matter front-matter front-matter front-matter blank row delimiter row blank", 1},
		"a tag left open, no quoted value, swallows the table that stands first after its block; the next table renders": {"<div a=y\nz\n\n| c | d |\n| - | - |\n| e | f |\n\n| g | h |\n| - | - |\n| i | j |\n", "html html blank front-matter front-matter front-matter blank row delimiter row blank", 1},
		"…reading through a block of HTML that renders no `>`":                                                           {"<div a=y\nz\n\n<div b=q\nw\n\n| c | d |\n| - | - |\n| e | f |\n", "html html blank front-matter front-matter blank front-matter front-matter front-matter blank", 0},
		"…and a paragraph after it takes the close: the table past the paragraph renders":                                {"<div a=y\nz\n\nProse here.\n\n| c | d |\n| - | - |\n| e | f |\n", "html html blank paragraph blank row delimiter row blank", 1},
		"…a heading takes the close, the same way":                                                                       {"<div a=y\nz\n\n## Head\n\n| c | d |\n| - | - |\n| e | f |\n", "html html blank heading blank row delimiter row blank", 1},
		"…a list item takes the close, the same way":                                                                     {"<div a=y\nz\n\n- item\n\n| c | d |\n| - | - |\n| e | f |\n", "html html blank paragraph blank row delimiter row blank", 1},
		"…a fence takes the close, the same way":                                                                         {"<div a=y\nz\n\n```\n|x|y|\n```\n\n| c | d |\n| - | - |\n| e | f |\n", "html html blank code code code blank row delimiter row blank", 1},
		"a tag an opener in its quoted value leaves open swallows the table after it":                                    {"<div a=\"<!--\" y\nz\n\n| c | d |\n| - | - |\n| e | f |\n", "html html blank front-matter front-matter front-matter blank", 0},
		"an empty comment, `<!-->`, is whole as its opener closes it: it holds nothing":                                  {"<!-->\nz\n\n| c | d |\n| - | - |\n| e | f |\n", "html paragraph blank row delimiter row blank", 1},
		"…`<!--->`, the same": {"<!--->\nz\n\n| c | d |\n| - | - |\n| e | f |\n", "html paragraph blank row delimiter row blank", 1},
		// The eighth round's pins: what a paragraph and an item are to the release, and two holds in sequence.
		"a comment opened in one item's line and closed in another's releases nothing: two items are two inline containers":        {"<div>\n<!-- x\n</div>\n\n- <!-- y\n- --> z\n\n| a | b |\n| - | - |\n| c | d |\n\n| e | f |\n| - | - |\n| g | h |\n", "html front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"a release inside a paragraph holds its lines up to the line the `-->` stands on, and no line after it in the paragraph":   {"<div>\n<!-- x\n</div>\n\ntext <!-- y\n--> more\nstill prose\n\n| a | b |\n| - | - |\n| c | d |\n", "html front-matter front-matter front-matter front-matter front-matter paragraph blank row delimiter row blank", 1},
		"a paragraph and an item's are two inline containers: a backtick string the first ends with swallows no tag of the second": {"<div>\n<!-- x\n</div>\n\na `\n- b <b title=\"-->\"> w ` c\n\n| a | b |\n| - | - |\n| c | d |\n\n| e | f |\n| - | - |\n", "html front-matter front-matter front-matter front-matter front-matter blank row delimiter row blank row delimiter blank", 2},
		"two holds in sequence: the first released, the second never":                                                              {"<div>\n<!-- a\n</div>\n\nx <b title=\"-->\"> y\n\n<div>\n<!-- b\n</div>\n\nz\n\n| a | b |\n| - | - |\n| c | d |\n", "html front-matter front-matter front-matter front-matter blank html front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		// The constructs the walk reads to the first `>`, which a block leaves without it — they stay open as a tag does —,
		// and the walk's own ends (measured on the endpoint, the closing round).
		"a closing tag no name follows that the block leaves without its `>` stays open as a tag does: the table first after it is swallowed": {"<div>\n</\n\n| a | b |\n| - | - |\n| c | d |\n", "html html blank front-matter front-matter front-matter blank", 0},
		"…a space after the slash, the same way":                                                                  {"<div>\n</ x\n\n| a | b |\n| - | - |\n| c | d |\n", "html html blank front-matter front-matter front-matter blank", 0},
		"…a `>` on its line closes it, a quote notwithstanding: the table renders":                                {"<div>\n</\" x>\n\n| a | b |\n| - | - |\n| c | d |\n", "html html blank row delimiter row blank", 1},
		"…and a paragraph after it takes the close: the table past it renders":                                    {"<div>\n</\n\nx\n\n| a | b |\n| - | - |\n| c | d |\n", "html html blank paragraph blank row delimiter row blank", 1},
		"…a block of HTML that renders a `>` takes the close: the table past it renders":                          {"<div>\n</\n\ny\n\n<!-- a -->\n\n| a | b |\n| - | - |\n| c | d |\n", "html html blank paragraph blank html blank row delimiter row blank", 1},
		"…an item's end closes it: the table after the item renders":                                              {"- <div>\n  </\n\n| a | b |\n| - | - |\n| c | d |\n", "html html blank row delimiter row blank", 1},
		"a closing tag a name follows and no `>` is a tag left open: it holds the same way":                       {"<div>\n</x\n\n| a | b |\n| - | - |\n| c | d |\n", "html html blank front-matter front-matter front-matter blank", 0},
		"…a quoted value standing open in it holds the rest of the page":                                          {"<div>\n</x \"\n\n| a | b |\n| - | - |\n| c | d |\n", "html html blank front-matter front-matter front-matter blank", 0},
		"a closing tag whose `>` stands on its line ends there, a quote no value opens: an opener under it holds": {"<div>\n</x \"> <!-- y\n\n| a | b |\n| - | - |\n| c | d |\n", "html front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"a processing instruction the block leaves without its `>`, the same way":                                 {"<div>\n<?\n\n| a | b |\n| - | - |\n| c | d |\n", "html html blank front-matter front-matter front-matter blank", 0},
		"…one a name follows, the same":                                                                           {"<div>\n<?x\n\n| a | b |\n| - | - |\n| c | d |\n", "html html blank front-matter front-matter front-matter blank", 0},
		"…and a paragraph after it takes the close, the same way":                                                 {"<div>\n<?\n\nx\n\n| a | b |\n| - | - |\n| c | d |\n", "html html blank paragraph blank row delimiter row blank", 1},
		"a declaration the block leaves without its `>`, the same way":                                            {"<div>\n<!\n\n| a | b |\n| - | - |\n| c | d |\n", "html html blank front-matter front-matter front-matter blank", 0},
		"…`<!x`, the same":            {"<div>\n<!x\n\n| a | b |\n| - | - |\n| c | d |\n", "html html blank front-matter front-matter front-matter blank", 0},
		"…`<!DOCTYPE`, the same":      {"<div>\n<!DOCTYPE\n\n| a | b |\n| - | - |\n| c | d |\n", "html html blank front-matter front-matter front-matter blank", 0},
		"…`<!DOCTYPE html`, the same": {"<div>\n<!DOCTYPE html\n\n| a | b |\n| - | - |\n| c | d |\n", "html html blank front-matter front-matter front-matter blank", 0},
		"a CDATA section the block leaves without its `>`, the same way":                                                      {"<div>\n<![CDATA[\n\n| a | b |\n| - | - |\n| c | d |\n", "html html blank front-matter front-matter front-matter blank", 0},
		"`<!-->` is whole: an opener on its heels holds from the second":                                                      {"<div>\n<!--><!-- x\n</div>\n\n| a | b |\n| - | - |\n| c | d |\n", "html front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"`<!--->` is whole: an opener on its heels holds from the second":                                                     {"<div>\n<!---><!-- x\n</div>\n\n| a | b |\n| - | - |\n| c | d |\n", "html front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"`</>` is whole: an opener after it on the line holds":                                                                {"<div>\n</> <!-- x\n</div>\n\n| a | b |\n| - | - |\n| c | d |\n", "html front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"`<?>` is whole: an opener after it on the line holds":                                                                {"<div>\n<?> <!-- x\n</div>\n\n| a | b |\n| - | - |\n| c | d |\n", "html front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"a declaration ends at its first `>`, a quote notwithstanding: an opener under it, closed on the line, holds nothing": {"<div>\n<!a x=\"> <!-- y -->\n</div>\n\n| a | b |\n| - | - |\n| c | d |\n", "html html html blank row delimiter row blank", 1},
		"a declaration ends at its first `>`, a quote notwithstanding: an opener under it holds":                              {"<div>\n<!a x=\"> <!-- y\n</div>\n\n| a | b |\n| - | - |\n| c | d |\n", "html front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"a tag's empty quoted value is closed: the table after the block renders":                                             {"<div class=\"\">\n\n| a | b |\n| - | - |\n| c | d |\n", "html blank row delimiter row blank", 1},
		"a tag left open, a block of HTML that renders a `>` after it takes the close: the table past it renders":             {"<div class=x\n\n</div>\n\n| a | b |\n| - | - |\n| c | d |\n", "html blank html blank row delimiter row blank", 1},
		"…one that renders no `>` is read through: the table after it is swallowed":                                           {"<div class=x\n\n<!-- a\n\n| a | b |\n| - | - |\n| c | d |\n", "html blank front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"a `<` the block's last byte opens nothing: the table after renders":                                                  {"<div>\n<\n\n| a | b |\n| - | - |\n| c | d |\n", "html html blank row delimiter row blank", 1},
		"a tag the block's text ends at its `=` is left open: the table after it is swallowed":                                {"<div>\n<a =\n\n| a | b |\n| - | - |\n| c | d |\n", "html html blank front-matter front-matter front-matter blank", 0},
		"a tag the block's text ends at its value's quote is left open on it: the rest is held":                               {"<div>\n<a x=\"\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter front-matter front-matter front-matter front-matter", 0},
		"a tag left open and the page ending after it reads to its end":                                                       {"x\n\n<div class=x\n\n", "paragraph blank html blank blank", 0},
		"…through a block of HTML to the page's end":                                                                          {"x\n\n<div class=x\n\n<!-- a\n", "paragraph blank html blank front-matter front-matter", 0},
		"a release on the line after the opener's — a comment block closing where an item ends — holds the item's two lines":  {"- <div>\n  <!-- x\n<!-- a --> y\n\n| a | b |\n| - | - |\n| c | d |\n", "html front-matter front-matter blank row delimiter row blank", 1},
		// A block whose last line closes its construct and opens a tag: the table on the very line after it.
		"a script block's closer and an open tag on one line: the table on the very line after the block is swallowed": {"<script>\n</script> <a b=c\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter front-matter front-matter blank", 0},
		"…a paragraph on that line takes the close: the table past it renders":                                         {"<script>\n</script> <a b=c\nx\n\n| a | b |\n| - | - |\n| c | d |\n", "html html paragraph blank row delimiter row blank", 1},
		"…the tag closed on the line: the table renders":                                                               {"<script>\n</script> <a b=c>\n| a | b |\n| - | - |\n| c | d |\n", "html html row delimiter row blank", 1},
		"a comment block's closer and an open tag on one line, the same way":                                           {"<!-- a --> <b c=d\n| a | b |\n| - | - |\n| c | d |\n", "html front-matter front-matter front-matter blank", 0},
		// A comment the block closed is no start of a hold, whatever its lines leave open under it.
		"a comment the block closed and a construct under it left without its `>`: the line is an HTML block's, the hold starts after it": {"<!-- a --> </\n\n| a | b |\n| - | - |\n| c | d |\n", "html blank front-matter front-matter front-matter blank", 0},
		"…and a tag under it left open, the same way": {"<!-- a --> <b c=d\n\n| a | b |\n| - | - |\n| c | d |\n", "html blank front-matter front-matter front-matter blank", 0},
		// The sanitizer reads the page once: a block is read from where the page's reading stands, and an opener that
		// stands where a hold or an open tag already reaches was their text (measured on the endpoint, the closing round).
		"a tag a hold's release leaves open was the hold's text: the block is read from the release, and the tables after it render": {"<div>\n<!-- x\n</div>\n\n<div a=\"y\n--> q\nz\n\n| a | b |\n| - | - |\n| c | d |\n\n| a | b |\n| - | - |\n| c | d |\n", "html front-matter front-matter front-matter front-matter front-matter html blank row delimiter row blank row delimiter row blank", 2},
		"…an unquoted tag, the same way":                                                                                                   {"<div>\n<!-- x\n</div>\n\n<div a=y\n--> q\nz\n\n| a | b |\n| - | - |\n| c | d |\n\n| a | b |\n| - | - |\n| c | d |\n", "html front-matter front-matter front-matter front-matter front-matter html blank row delimiter row blank row delimiter row blank", 2},
		"…the release after the block, the same way":                                                                                       {"<div>\n<!-- x\n</div>\n\n<div a=\"y\nq\nz\n--> r\n\n| a | b |\n| - | - |\n| c | d |\n\n| a | b |\n| - | - |\n| c | d |\n", "html front-matter front-matter front-matter front-matter front-matter front-matter front-matter blank row delimiter row blank row delimiter row blank", 2},
		"…the hold in an item, the block after the item, the same way":                                                                     {"- <div>\n  <!-- x\n\n<div a=y\n--> q\nz\n\n| a | b |\n| - | - |\n| c | d |\n", "html front-matter front-matter front-matter front-matter html blank row delimiter row blank", 1},
		"…an opener on the release line, before its `-->`, is the hold's text":                                                             {"<div>\n<!-- x\n</div>\n\n<div a=\"y --> q\nz\n\n| a | b |\n| - | - |\n| c | d |\n", "html front-matter front-matter front-matter front-matter html blank row delimiter row blank", 1},
		"…and an open tag after the release on that line holds what follows: the table is swallowed":                                       {"<div>\n<!-- x\n</div>\n\n<div a=\"y\n--> q <b c=d\nz\n\n| a | b |\n| - | - |\n| c | d |\n", "html front-matter front-matter front-matter front-matter front-matter html blank front-matter front-matter front-matter blank", 0},
		"…the release on the block's last line, an open tag after it, the same way":                                                        {"<div>\n<!-- x\n</div>\n\n<div a=\"y\n--> q <b c=d\n\n| a | b |\n| - | - |\n| c | d |\n", "html front-matter front-matter front-matter front-matter front-matter blank front-matter front-matter front-matter blank", 0},
		"…a comment opened after the release on that line holds the rest":                                                                  {"<div>\n<!-- x\n</div>\n\n<div a=\"y\n--> q <!-- w\nz\n\n| a | b |\n| - | - |\n| c | d |\n", "html front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"…a comment opened and closed after the release holds nothing: the table renders":                                                  {"<div>\n<!-- x\n</div>\n\n<div a=\"y\n--> q <!-- w --> v\nz\n\n| a | b |\n| - | - |\n| c | d |\n", "html front-matter front-matter front-matter front-matter front-matter html blank row delimiter row blank", 1},
		"a comment's opener inside the reach of a tag left open is the tag's text: a paragraph takes the close, the table past it renders": {"<div a=y\nz\n\n<!-- q\n\n--> w\n\n| a | b |\n| - | - |\n| c | d |\n", "html html blank front-matter front-matter html blank row delimiter row blank", 1},
		"…the opener before the `>` that closes the tag on an HTML block's line, the table after it renders":                               {"<div a=y\nz\n\n<!-- q </div>\n\n| a | b |\n| - | - |\n| c | d |\n", "html html blank html html html html html html", 0},
		"…and after that `>`, an opener holds: the table is swallowed":                                                                     {"<div a=y\nz\n\n</div> <!-- q\n\n| a | b |\n| - | - |\n| c | d |\n", "html html blank front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"a tag closed on an HTML block's line, an open tag after the `>` on that line: the table is swallowed":                             {"<div a=y\nz\n\n</div> <b c=d\n\n| a | b |\n| - | - |\n| c | d |\n", "html html blank html blank front-matter front-matter front-matter blank", 0},
		"…read through a block that renders no `>`, closed on the next line's, an open tag after it holds":                                 {"<div a=y\nz\n\n<!-- a\n</div> <b c=d\n\n| a | b |\n| - | - |\n| c | d |\n", "html html blank front-matter html html html html html html", 0},
		"a comment closed and one opened before the `>` that closes the tag on its line: the tag closes there, the table renders":          {"<div a=y\nz\n\n<!-- q --> </div> <!-- w\n\n| a | b |\n| - | - |\n| c | d |\n", "html html blank front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"a tag closed by a table's own start tag, a comment's opener under it holds: the next table is swallowed":                          {"<div a=y\nz\n\n| a | b |\n| - | - |\n| c | d |\n\n<!-- q\n\n| a | b |\n| - | - |\n| c | d |\n", "html html blank front-matter front-matter front-matter blank html html html html html html", 0},
		"a quoted value left open holds a block under it whole, `-->` or not":                                                              {"<div a=\"y\nz\n\n<!-- q -->\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"a hold released by a tag's attribute on a paragraph's line, a tag an HTML block under it leaves open: it holds":                   {"<div>\n<!-- x\n</div>\n\nx <b title=\"-->\"&gt; y\n\n<div a=y\nz\n\n| a | b |\n| - | - |\n| c | d |\n", "html front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"a tag an item's block leaves open ends with the item: a comment's opener under it holds":                                          {"- <div a=y\n  z\n\n<!-- q\n\n| a | b |\n| - | - |\n| c | d |\n", "html html blank html html html html html html", 0},
		"whitespace between a tag's `=` and its quote: the quoted value stands open across a `>`, the table is swallowed":                  {"<div a= \"x>y\nz\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter front-matter front-matter front-matter front-matter", 0},
		"a tag left open is closed by an HTML block's line that renders a `>`: the table past it renders":                                  {"<div a=y\nz\n\n<span t=\"x\">\n\n| a | b |\n| - | - |\n| c | d |\n", "html html blank html blank row delimiter row blank", 1},
		// The tag's reading goes on through the lines it reads as its own; a list item's padding (measured on the endpoint,
		// the closing round's mutation pass).
		"an HTML line whose first byte is the `>` that closes an open tag: the table past it renders":                       {"<div a=y\nz\n\n<!-- q\n> | -->\n\n| a | b |\n| - | - |\n| c | d |\n", "html html blank front-matter html blank row delimiter row blank", 1},
		"a hold released on a later block's first line, an open tag after the release on that line: the table is swallowed": {"<div>\n<!-- x\n\n<!-- a --> <b c=d\n\n| a | b |\n| - | - |\n| c | d |\n", "html front-matter front-matter front-matter blank front-matter front-matter front-matter blank", 0},
		"a quote a line the tag reads through opens, after an `=`, is a value left open: the rest of the page is held":      {"<div a=y\nz\n\n<div a=\"y\n\nx\n\n| a | b |\n| - | - |\n| c | d |\n", "html html blank front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"…across a quote's line and a table: a quoted value is the value's text whatever tag renders in it":                 {"<div a=y\nz\n\n<div a=\"y\n\n> q\n\n| a | b |\n| - | - |\n| c | d |\n", "html html blank front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"…a table under it is swallowed":                                                                       {"<div a=y\nz\n\n<div a=\"y\n\n| a | b |\n| - | - |\n| c | d |\n", "html html blank front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"…a single quote, the same way":                                                                        {"<div a=y\nz\n\n<div a='y\n\n| a | b |\n| - | - |\n| c | d |\n", "html html blank front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"…a quote a paragraph's text carries is escaped: it closes nothing":                                    {"<div a=y\nz\n\n<div a=\"y\n\n\" >\n\n| a | b |\n| - | - |\n| c | d |\n", "html html blank front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"…closed by a quote an HTML line carries: the tag closes on the `>` after it, the table renders":       {"<div a=y\nz\n\n<div a=\"y\n\n<!-- \" -->\n\n| a | b |\n| - | - |\n| c | d |\n", "html html blank front-matter front-matter html blank row delimiter row blank", 1},
		"…closed by a quote a paragraph's raw comment carries, the same way":                                   {"<div a=y\nz\n\n<div a=\"y\n\nx <!-- \" --> y\n\n| a | b |\n| - | - |\n| c | d |\n", "html html blank front-matter front-matter paragraph blank row delimiter row blank", 1},
		"…closed by a later line: the table under it is swallowed, the one after it renders":                   {"<div a=y\nz\n\n<div a=\"y\n\n| a | b |\n| - | - |\n| c | d |\n\n<!-- \" -->\n\n| a | b |\n| - | - |\n| c | d |\n", "html html blank front-matter front-matter front-matter front-matter front-matter front-matter html blank row delimiter row blank", 1},
		"a quote opened and closed on the line the tag reads through: the `>` after it closes the tag":         {"<div a=y\nz\n\n<div a=\"y\" >\n\n| a | b |\n| - | - |\n| c | d |\n", "html html blank html blank row delimiter row blank", 1},
		"a quote where an attribute's name stands opens no value: the `>` on the line closes the tag":          {"<div a=y\nz\n\n<div \"y>\n\n| a | b |\n| - | - |\n| c | d |\n", "html html blank html blank row delimiter row blank", 1},
		"a quote after an unquoted value is an attribute's name, no value: the `>` on the line closes the tag": {"<div a=y \"w>\n\n| a | b |\n| - | - |\n| c | d |\n", "html blank row delimiter row blank", 1},
		"…on a line the tag reads through, the same way":                                                       {"<div a=y\nz\n\n<div a=y \"w>\n\n| a | b |\n| - | - |\n| c | d |\n", "html html blank html blank row delimiter row blank", 1},
		"an `=` at a block's end arms no value across the block: the next block's line is read as it stands":   {"<div a=\n\n<!-- \" -->\n\n| a | b |\n| - | - |\n| c | d |\n", "html blank html blank row delimiter row blank", 1},
		"a line the tag reads through and no quote opens: the block after it closes the tag":                   {"<div a=y\nz\n\n<div a=y\n\n> q\n\n| a | b |\n| - | - |\n| c | d |\n", "html html blank front-matter blank paragraph blank row delimiter row blank", 1},
		"a list item padded two, a table three columns past its margin: a table":                               {"-  x\n\n      | a | b |\n      | - | - |\n      | c | d |\n", "paragraph blank row delimiter row blank", 1},
		"…four columns past its margin: code":                                                                  {"-  x\n\n       | a | b |\n       | - | - |\n       | c | d |\n", "paragraph blank code code code code", 0},
		"the tokenizer reads a tag as its states are: an `=` in a closing tag's name is the name's — no value opens; the first table after the block is swallowed, the second rendered": {"<div>\n<</a=\"\n\n| a | b |\n| - | - |\n| c | d |\n\n| e | f |\n| - | - |\n| g | h |\n", "html html blank front-matter front-matter front-matter blank row delimiter row blank", 1},
		"…an `=` before an attribute's name is a name itself: no value opens":                                                                                                           {"<div>\n<div = \"x>\n| a | b |\n| - | - |\n| c | d |\n\n| e | f |\n| - | - |\n| g | h |\n", "html html html html html blank row delimiter row blank", 1},
		"…an `=` in a tag's name is the name's":                                                                    {"<div>\n<div =\"x>\n| a | b |\n| - | - |\n| c | d |\n\n| e | f |\n| - | - |\n| g | h |\n", "html html html html html blank row delimiter row blank", 1},
		"…a second `=` in a value's place makes the value unquoted":                                                {"<div>\n<div a== \"x>\n| a | b |\n| - | - |\n| c | d |\n\n| e | f |\n| - | - |\n| g | h |\n", "html html html html html blank row delimiter row blank", 1},
		"…after a quoted value an `=` is an attribute's name":                                                      {"<div>\n<div a=\"x\" = \"y>\n| a | b |\n| - | - |\n| c | d |\n\n| e | f |\n| - | - |\n| g | h |\n", "html html html html html blank row delimiter row blank", 1},
		"…in a closing tag's attributes, the same":                                                                 {"<div>\n</a =\"x>\n| a | b |\n| - | - |\n| c | d |\n\n| e | f |\n| - | - |\n| g | h |\n", "html html html html html blank row delimiter row blank", 1},
		"…an `=`, whitespace, then a quote: the value opens":                                                       {"<div>\n<div a= \"x>\n| a | b |\n| - | - |\n| c | d |\n\n| e | f |\n| - | - |\n| g | h |\n", "html html html html html front-matter front-matter front-matter front-matter front-matter", 0},
		"a fence whose info is a form feed or a vertical tab names a language: its class's quote closes the value": {"<div a=\"x\n\n```\u000b\ny\n```\n\n| a | b |\n| - | - |\n| c | d |\n", "html front-matter code code code blank row delimiter row blank", 1},
		"…a character reference of a space is decoded and trimmed: no class, and the value stands":                 {"<div a=\"x\n\n```&#9;\ny\n```\n\n| a | b |\n| - | - |\n| c | d |\n", "html front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"…a reference without its semicolon is not decoded":                                                        {"<div a=\"x\n\n```&#9\ny\n```\n\n| a | b |\n| - | - |\n| c | d |\n", "html front-matter code code code blank row delimiter row blank", 1},
		"an indented code block's markup carries no quote":                                                         {"<div a=\"x\n\n    code\n\n| a | b |\n| - | - |\n| c | d |\n", "html front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"an ordered list's start closes the value":                                                                 {"<div a=\"x\n\n3. q\n\n| a | b |\n| - | - |\n| c | d |\n", "html front-matter paragraph blank row delimiter row blank", 1},
		"an aligned cell's style closes it in the table it swallows, and the table after renders":                  {"<div a=\"x\n\n| a | b |\n| :- | - |\n| c | d |\n\n| a | b |\n| - | - |\n| c | d |\n", "html front-matter front-matter front-matter front-matter blank row delimiter row blank", 1},
		"a header row of the paragraph the value's text stands in: its aligned cell's style closes the value — the paragraph's lines are read together, a row of the paragraph's own not among them —, the table is swallowed and the table after renders": {"<div a=\"y\nz\n\nx\n| a | b |\n| - | :- |\n\n| e | f |\n| - | - |\n| g | h |\n", "html html front-matter front-matter front-matter front-matter blank row delimiter row blank", 1},
		"an item's paragraph ends at the next item's line: the reading goes on inside the value, and the table after the list renders":                                                                                                                     {"<div a=\"y\nz\n\n- x\n3. x\n\n| a | b |\n| - | - |\n| c | d |\n", "html html front-matter front-matter paragraph blank row delimiter row blank", 1},
		// What the tokenizer reads of a closing tag no name follows, of a value's first characters, and of an
		// address under an open value (measured on the endpoint, #4690's last pass).
		"a closing tag no name follows is read to its first `>`, a quote after it opening none: the table under the block renders":                 {"<div>\n</3 x=\"a>\n\n| a | b |\n| - | - |\n| c | d |\n", "html html blank row delimiter row blank", 1},
		"a `/` first in a value's place is the value's own: a quote after it opens nothing, the tag closes on its `>`":                             {"<div a=/x=\"z>\n\n| a | b |\n| - | - |\n| c | d |\n", "html blank row delimiter row blank", 1},
		"a `/`-led value a space ends, an `=` and a quote after: the quote opens — the first table's start tag closes the tag, the second renders": {"<div a=/b =\"\n\n| a | b |\n| - | - |\n| c | d |\n\n| e | f |\n| - | - |\n| g | h |\n", "html blank front-matter front-matter front-matter blank row delimiter row blank", 1},
		"a declaration's quote on a block's line closes the value, its `>` the tag":                                                                {"<div a=\"x>\n\n<!A \"y>\n\n| a | b |\n| - | - |\n| c | d |\n", "html front-matter html blank row delimiter row blank", 1},
		"…on a paragraph's line, its name two letters; a lower-case one after the first is no declaration, the value stands":                       {"<div a=\"x>\n\ny <!AA \"y>\n\n| a | b |\n| - | - |\n| c | d |\n", "html front-matter paragraph blank row delimiter row blank", 1},
		"…no declaration, the same value standing":                                                                    {"<div a=\"x>\n\ny <!Aa \"y>\n\n| a | b |\n| - | - |\n| c | d |\n", "html front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"an autolink whose scheme is thirty-two characters closes the value; thirty-three are text, the value stands": {"<div a=\"x>\n\n<" + strings.Repeat("a", 32) + ":x>\n\n| a | b |\n| - | - |\n| c | d |\n", "html front-matter paragraph blank row delimiter row blank", 1},
		"…thirty-three characters: text":                                                                              {"<div a=\"x>\n\n<" + strings.Repeat("a", 33) + ":x>\n\n| a | b |\n| - | - |\n| c | d |\n", "html front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
		"a mailbox whose label is sixty-three characters closes the value; sixty-four are text":                       {"<div a=\"x>\n\n<aa@" + strings.Repeat("b", 63) + ">\n\n| a | b |\n| - | - |\n| c | d |\n", "html front-matter paragraph blank row delimiter row blank", 1},
		"…sixty-four characters: text":                                                                                {"<div a=\"x>\n\n<aa@" + strings.Repeat("b", 64) + ">\n\n| a | b |\n| - | - |\n| c | d |\n", "html front-matter front-matter front-matter front-matter front-matter front-matter front-matter", 0},
	} {
		lines, tables := ReadBlocks(tc.page)
		var kinds []string
		for _, l := range lines {
			k := strings.ReplaceAll(l.Kind.String(), " ", "-")
			if l.Lazy {
				k = "lazy"
			}
			kinds = append(kinds, k)
		}
		if got := strings.Join(kinds, " "); got != tc.kinds || len(tables) != tc.tables {
			t.Errorf("%s:\n  read   %s, %d tables\n  GitHub %s, %d tables", name, got, len(tables), tc.kinds, tc.tables)
		}
	}
}

// newParserForTest is the parser on a line of its own, its first non-space found.
func newParserForTest(line string) *blockParser {
	p := &blockParser{root: &block{kind: bDocument, open: true}, line: line + "\n", out: &LineBlock{}}
	p.cur = p.root
	p.findFirstNonspace()
	return p
}

func load(t *testing.T, path string, into any) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, into); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
}

// padded is the row as the renderer keeps it: the cells past the table's
// width dropped, the missing ones empty.
func padded(cells []string, width int) []string {
	if len(cells) > width {
		cells = cells[:width]
	}
	for len(cells) < width {
		cells = append(cells, "")
	}
	return cells
}

// rowCells is the text's cells as the table extension cuts and keeps them:
// cut on the pipes a backslash does not escape, trimmed of the ASCII
// whitespace the scanner reads — a no-break space is a character of the
// cell —, and `\|` read as the pipe it escapes.
func rowCells(text string) []string {
	const space = " \t\v\f\r\n"
	text = strings.Trim(text, space)
	var cells []string
	start := 0
	for i := 0; i < len(text); i++ {
		if text[i] == '\\' && i+1 < len(text) && text[i+1] == '|' {
			i++
			continue
		}
		if text[i] == '|' {
			cells = append(cells, strings.Trim(text[start:i], space))
			start = i + 1
		}
	}
	cells = append(cells, strings.Trim(text[start:], space))
	if len(cells) > 1 && cells[0] == "" && strings.HasPrefix(text, "|") {
		cells = cells[1:]
	}
	if len(cells) > 1 && cells[len(cells)-1] == "" && strings.HasSuffix(text, "|") {
		cells = cells[:len(cells)-1]
	}
	for i, c := range cells {
		cells[i] = strings.ReplaceAll(c, `\|`, "|")
	}
	return cells
}

func equal(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// described is the page as the reading read it, beside GitHub's tables: what
// a failure shows.
func described(text string, lines []LineBlock, tables []Table, want []oracleTable) string {
	var b strings.Builder
	raw := Lines(text)
	for i, l := range lines {
		fmt.Fprintf(&b, "  %2d %-9s %s\n", i+1, l.Kind, raw[i])
	}
	for _, tb := range tables {
		fmt.Fprintf(&b, "  read:   header %d, delimiter %d, width %d, rows %v\n", tb.Header, tb.Delimiter, tb.Width, tb.Rows)
	}
	for i, w := range want {
		fmt.Fprintf(&b, "  GitHub: table %d, head %q, %d rows\n", i+1, w.Head, len(w.Rows))
	}
	return b.String()
}

// TestTheScannersReadAsTheParserDoes pins the port's scanners on the lines
// their rules turn on: a marker's padding, a tag's grammar, a row's cells.
func TestTheScannersReadAsTheParserDoes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		line   string
		marker int    // the bytes the marker takes, zero where the line opens none under a paragraph's absence
		pad    int    // the columns from the marker's start to the item's text
		text   string // what stands after them
	}{
		{line: "- text", marker: 1, pad: 2, text: "text\n"},
		{line: "-  text", marker: 1, pad: 3, text: "text\n"},
		{line: "-    text", marker: 1, pad: 5, text: "text\n"},
		{line: "-     text", marker: 1, pad: 2, text: "    text\n"}, // five spaces or more: an indented code block is the item's first block
		{line: "-      text", marker: 1, pad: 2, text: "     text\n"},
		{line: "10. text", marker: 3, pad: 4, text: "text\n"},
		{line: "1)  text", marker: 2, pad: 4, text: "text\n"},
		{line: "-\ttext", marker: 1, pad: 4, text: "text\n"}, // the tab reaches the fourth column
		{line: "-", marker: 1, pad: 2, text: "\n"},
		{line: "-\fx", marker: 0}, // a form feed after the marker is no space the parser reads: cmark_isspace is a space, a tab, a line's end — the scanners' spacechar alone takes the form feed and the vertical tab
		{line: "-\vx", marker: 0}, {line: "1.\fx", marker: 0},
		{line: "-dash", marker: 0},
		{line: "1.5 million", marker: 0},
		{line: "12345678901. x", marker: 0},
	} {
		p := newParserForTest(tc.line)
		matched, data, ok := parseListMarker(p.line, p.firstNonspace, false)
		if !ok {
			if tc.marker != 0 {
				t.Errorf("%q: no marker, want one of %d bytes", tc.line, tc.marker)
			}
			continue
		}
		container := p.root
		p.openListItem(&container, matched, data)
		if pad := container.list.padding; matched != tc.marker || pad != tc.pad || p.line[p.offset:] != tc.text {
			t.Errorf("%q: marker %d, padding %d, text %q; want %d, %d, %q", tc.line, matched, pad, p.line[p.offset:], tc.marker, tc.pad, tc.text)
		}
	}
	for _, tc := range []struct {
		line string
		ok   bool // an item under an open paragraph
	}{
		{line: "- x", ok: true}, {line: "1. x", ok: true}, {line: "1) x", ok: true}, {line: "+ x", ok: true},
		{line: "-", ok: false}, {line: "1.", ok: false}, {line: "10. x", ok: false}, {line: "2) x", ok: false}, {line: "- x", ok: true},
	} {
		if _, _, ok := parseListMarker(tc.line+"\n", 0, true); ok != tc.ok {
			t.Errorf("parseListMarker(%q, under a paragraph) opens an item: %v, want %v", tc.line, ok, tc.ok)
		}
	}
	for _, tc := range []struct {
		line  string
		cells []string
	}{
		{line: "| a | b |", cells: []string{"a", "b"}},
		{line: "| c || d |", cells: []string{"c", "", "d"}},
		{line: "a | b", cells: []string{"a", "b"}},
		{line: "| a | b", cells: []string{"a", "b"}},
		{line: "| `a\\|b` | c |", cells: []string{"`a|b`", "c"}},
		// Two backslashes before a pipe: the scanner's automaton reads the pipe as the cell's, by its longest match (measured on the endpoint).
		{line: "| x \\\\| y | z |", cells: []string{"x \\| y", "z"}},
		{line: "| `a\\\\|b` | c |", cells: []string{"`a\\|b`", "c"}},
		{line: "| a\\\\ | b |", cells: []string{"a\\\\", "b"}},
		{line: "|\\|x|", cells: []string{"|x"}},
		{line: "|||||", cells: []string{"", "", "", ""}},
		{line: "text", cells: []string{"text"}},
		{line: "| x", cells: []string{"x"}},
		{line: "\u00a0| c | d |", cells: []string{"\u00a0", "c", "d"}},
	} {
		if got := rowCells(tc.line); !equal(got, tc.cells) {
			t.Errorf("rowCells(%q) = %q, want %q", tc.line, got, tc.cells)
		}
		if n, _, _ := rowFromString(tc.line + "\n"); n != len(tc.cells) {
			t.Errorf("rowFromString(%q) cuts %d cells, want %d", tc.line, n, len(tc.cells))
		}
	}
	for _, tc := range []struct {
		text   string
		cells  int
		opens  bool
		closes bool
	}{{"| a | b |", 2, true, true}, {"a | b", 2, false, false}, {"| a | b", 2, true, false}, {"| `a\\|b` |", 1, true, true}} {
		cells, opens, closes := RowShape(tc.text)
		if cells != tc.cells || opens != tc.opens || closes != tc.closes {
			t.Errorf("RowShape(%q) = %d, %v, %v; want %d, %v, %v", tc.text, cells, opens, closes, tc.cells, tc.opens, tc.closes)
		}
	}
	for line, want := range map[string]bool{
		"| - | - |": true, "- | -": true, "-|-": true, ":-": true, "---": true, ":---: | :---:": true,
		"| - | - | x": false, "| |": false, "|-||": false, "- - -": false, "a | - | -": false,
	} {
		if got := IsDelimiterRow(line); got != want {
			t.Errorf("IsDelimiterRow(%q) = %v, want %v", line, got, want)
		}
	}
	for line, typ := range map[string]int{
		"<script>": 1, "<PRE>": 1, "<pre class=\"x\">": 1, "<textarea\t": 1, "<pre\n": 1, "<prex>": 0,
		"<!-- x -->": 2, "<?php": 3, "<!DOCTYPE html>": 4, "<![CDATA[x": 5,
		"<div>": 6, "</div>": 6, "<div/>": 6, "<DIV>": 6, "</TaBlE>": 6, "<em>": 0,
		"<![cdata[": 5, "<![CdAta[": 5, "<![CDATAx[": 0, "<!cdata[": 0,
	} {
		if got := scanHTMLBlockStart(line + "\n"); got != typ {
			t.Errorf("scanHTMLBlockStart(%q) = %d, want %d", line, got, typ)
		}
	}
	for line, want := range map[string]bool{
		"<em>": true, "</em>": true, "<br/>": true, "<x a=\"1\" b>": true, "<x a='1'>": true, "<x a=1>": true, "<x a=\"1>b\">": true,
		"<x_a>": false, "<x=y>": false, "<x / >": false, "</x y>": false, "<x a=\"1>": false, "<x >y": false, "<x a=\"1>b>": false, // the quote does not close
	} {
		if got := scanHTMLBlockStart7(line + "\n"); got != want {
			t.Errorf("scanHTMLBlockStart7(%q) = %v, want %v", line, got, want)
		}
	}
}

// TestTheBoundsHold pins the two bounds the parser and its table extension
// hold, as GitHub's markdown endpoint rendered them: ninety-nine list levels
// open on one line — the hundredth marker is the item's text —, and a table
// reads rows while the cells it added to rows shorter than its header are at
// most 524288: the row that passes them ends the table, and is a paragraph's
// text after it, as is every line under it.
func TestTheBoundsHold(t *testing.T) {
	t.Parallel()
	t.Run("a list opens ninety-nine levels on a line, and no hundredth", func(t *testing.T) {
		for n, text := range map[int]string{99: "x", 100: "- x"} {
			lines, _ := ReadBlocks(strings.Repeat("- ", n) + "x\n")
			if l := lines[0]; l.Kind != KindParagraph || l.Text != text {
				t.Errorf("%d markers: line 1 is a %s %q, want a paragraph %q", n, l.Kind, l.Text, text)
			}
		}
		// Where a table hangs on it: the refused marker is the header's first cell, which the delimiter row's count no longer meets.
		for n, want := range map[int]int{99: 1, 100: 0} {
			margin := strings.Repeat(" ", 2*n)
			page := strings.Repeat("- ", n) + "| a | b |\n" + margin + "|---|---|\n" + margin + "| 1 | 2 |\n"
			if _, tables := ReadBlocks(page); len(tables) != want {
				t.Errorf("%d markers: %d tables, want %d", n, len(tables), want)
			}
		}
	})
	t.Run("a table stops at 524288 completed cells, the row that passes them a paragraph's", func(t *testing.T) {
		const width, read = 33, 16385 // 16384 rows of one cell complete 524288: the 16385th is read, and the 16386th is not
		head := "|" + strings.Repeat("x|", width) + "\n|" + strings.Repeat("---|", width) + "\n"
		for rows := read; rows <= read+2; rows++ {
			lines, tables := ReadBlocks(head + strings.Repeat("|a|\n", rows))
			if len(tables) != 1 || len(tables[0].Rows) != read {
				t.Fatalf("%d rows: %d tables of %d rows, want one of %d rows", rows, len(tables), len(tables[0].Rows), read)
			}
			for i, l := range lines[2+read : len(lines)-1] { // the page's last line is the empty one its final newline leaves
				if l.Kind != KindParagraph || l.Text != "|a|" {
					t.Errorf("%d rows: line %d is a %s %q; past the bound the table ends, and the line is a paragraph's", rows, 3+read+i, l.Kind, l.Text)
				}
			}
			if last := lines[1+read]; last.Kind != KindRow || last.Text != "|a|" {
				t.Errorf("%d rows: line %d is a %s %q, want the last row the extension read", rows, 2+read, last.Kind, last.Text)
			}
		}
	})
	t.Run("a fence's length is kept in a byte: a fence of more than 255 is closed by 255, and by nothing shorter", func(t *testing.T) {
		fence := strings.Repeat("`", 300)
		for closing, want := range map[int]int{254: 0, 255: 1, 256: 1, 300: 1} {
			if _, tables := ReadBlocks(fence + "\nx\n" + strings.Repeat("`", closing) + "\n| a | b |\n| - | - |\n| c | d |\n"); len(tables) != want {
				t.Errorf("a fence of 300 closed by %d: %d tables, want %d", closing, len(tables), want)
			}
		}
	})
	t.Run("a row's cells are kept in sixteen bits: the row that reaches 65536 is refused, and ends its table", func(t *testing.T) {
		for cells, rows := range map[int]int{65535: 3, 65536: 1} {
			lines, tables := ReadBlocks("| a | b |\n| - | - |\n| 1 | 2 |\n" + strings.Repeat("|", cells+1) + "\n| 3 | 4 |\n")
			if len(tables) != 1 || len(tables[0].Rows) != rows {
				t.Errorf("%d cells: %d tables of %d rows, want one of %d rows", cells, len(tables), len(tables[0].Rows), rows)
				continue
			}
			for n := 4; n <= 5; n++ {
				kind := KindRow
				if cells >= maxRowCells {
					kind = KindParagraph // refused: the row is a paragraph's line, and the row after it joins the paragraph
				}
				if lines[n-1].Kind != kind {
					t.Errorf("%d cells: line %d is a %s, want a %s", cells, n, lines[n-1].Kind, kind)
				}
			}
		}
	})
}

// reads is the page as ReadBlocks reads it: each line's kind, a lazy
// paragraph line's "lazy" for its kind.
func reads(page string) []string {
	lines, _ := ReadBlocks(page)
	kinds := make([]string, len(lines))
	for i, l := range lines {
		k := strings.ReplaceAll(l.Kind.String(), " ", "-")
		if l.Lazy {
			k = "lazy"
		}
		kinds[i] = k
	}
	return kinds
}

// TestTheScannersReadToTheEndOfTheirInput holds every scanner to its reading
// of a line that stops before its newline — the end of its input, where a
// bound off by one reads past it —, and to the lines their rules turn on
// that the pages above hold no sample of.
func TestTheScannersReadToTheEndOfTheirInput(t *testing.T) {
	t.Parallel()
	yes := func(b bool) int {
		if b {
			return 1
		}
		return 0
	}
	for _, tc := range []struct {
		name string
		got  func() int
		want int
	}{
		{"spaces to the end", func() int { return skipSpaceChars(" \t ", 0) }, 3},
		{"no input", func() int { return skipSpaceChars("", 0) }, 0},
		{"a space to the end", func() int { return skipSpaces(" ", 0) }, 1},
		{"no input at all", func() int { return skipSpaces("", 0) }, 0},
		{"a lone carriage return is no newline", func() int { return yes(skipNewline("\r", 0)) }, 0},
		{"a carriage return before a text", func() int { return yes(skipNewline("\rx", 0)) }, 0},
		{"a carriage return and a line feed", func() int { return yes(skipNewline("\r\n", 0)) }, 1},
		{"a line feed", func() int { return yes(skipNewline("\n", 0)) }, 1},
		{"the end of the input", func() int { return yes(skipNewline("x", 1)) }, 0},
		{"hashes alone: one, two, three", func() int { return scanATXHeadingStart("#") + scanATXHeadingStart("##") + scanATXHeadingStart("###") }, 0},
		{"six hashes and a text", func() int { return scanATXHeadingStart("###### x") }, 7},
		{"seven hashes", func() int { return scanATXHeadingStart("####### x") }, 0},
		{"a hash and a text", func() int { return scanATXHeadingStart("#x") }, 0},
		{"a hash and the line's end", func() int { return scanATXHeadingStart("#\n") }, 2},
		{"a hash and a space", func() int { return scanATXHeadingStart("# ") }, 2},
		{"two hashes, two spaces", func() int { return scanATXHeadingStart("##  x") }, 4},
		{"six hashes and the line's end", func() int { return scanATXHeadingStart("######\n") }, 7},
		{"four backticks and nothing after", func() int { return scanOpenCodeFence("````") }, 4},
		{"three backticks and nothing after", func() int { return scanOpenCodeFence("```") }, 0},
		{"two backticks", func() int { return scanOpenCodeFence("``") }, 0},
		{"a tilde", func() int { return scanOpenCodeFence("~") }, 0},
		{"three backticks and the line's end", func() int { return scanOpenCodeFence("```\n") }, 3},
		{"tildes with an info string", func() int { return scanOpenCodeFence("~~~x\n") }, 3},
		{"backticks with a backtick in the info string", func() int { return scanOpenCodeFence("```x`y\n") }, 0},
		{"a closing fence and nothing after it is none", func() int { return scanCloseCodeFence("````", '`') }, 0},
		{"a closing fence and the line's end", func() int { return scanCloseCodeFence("```\n", '`') }, 3},
		{"a closing fence and spaces", func() int { return scanCloseCodeFence("````  \n", '`') }, 4},
		{"two backticks close nothing", func() int { return scanCloseCodeFence("`` x\n", '`') }, 0},
		{"tildes close no fence of backticks", func() int { return scanCloseCodeFence("~~~\n", '`') }, 0},
		{"a closing fence and a carriage return", func() int { return scanCloseCodeFence("```\r\n", '`') }, 3},
		{"a fence with a text after it", func() int { return scanCloseCodeFence("```x\n", '`') }, 0},
		{"no input", func() int { return scanHTMLBlockStart("") }, 0},
		{"a lower-than alone", func() int { return scanHTMLBlockStart("<") }, 0},
		{"a processing instruction alone", func() int { return scanHTMLBlockStart("<?") }, 3},
		{"a markup declaration's opener alone", func() int { return scanHTMLBlockStart("<!") }, 0},
		{"a declaration of one letter", func() int { return scanHTMLBlockStart("<!Z>") }, 4},
		{"a CDATA opener and nothing after", func() int { return scanHTMLBlockStart("<![CDATA[") }, 5},
		{"a raw text name and nothing after", func() int { return scanHTMLBlockStart("<pre") }, 0},
		{"a block tag's name and nothing after", func() int { return scanHTMLBlockStart("<div") }, 0},
		{"a block tag and a slash", func() int { return scanHTMLBlockStart("<div/") }, 0},
		{"a name a digit begins", func() int { return scanHTMLBlockStart("<1div>") + scanHTMLBlockStart("<-div>") }, 0},
		{"a raw text name and the line's end", func() int { return scanHTMLBlockStart("<pre\n") }, 1},
		{"a tag of a letter", func() int { return scanHTMLBlockStart("<x>") + scanHTMLBlockStart("<x a=\"1\">") }, 0},
		{"block tags in any case", func() int { return scanHTMLBlockStart("<DIV>") + scanHTMLBlockStart("</TaBlE>") }, 12},
		{"a tag and nothing after", func() int { return scanHTMLTag("") }, 0},
		{"a name alone", func() int { return scanHTMLTag("x") }, 0},
		{"a name of two letters", func() int { return scanHTMLTag("xy") }, 0},
		{"a name and a slash", func() int { return scanHTMLTag("x/") }, 0},
		{"a name and a space", func() int { return scanHTMLTag("x ") }, 0},
		{"a name and its close", func() int { return scanHTMLTag("x>") }, 2},
		{"a name and an attribute's start", func() int { return scanHTMLTag("x a") }, 0},
		{"a name and an empty value", func() int { return scanHTMLTag("x a=") + scanHTMLTag("x a=>") }, 0},
		{"a name, an attribute and a quoted value", func() int { return scanHTMLTag("x ab=\"1\">") }, 9},
		{"a name, an attribute and a bare value", func() int { return scanHTMLTag("x a=b>") }, 6},
		{"a bare value a backtick cuts", func() int { return scanHTMLTag("x a=b`c>") }, 0},
		{"an attribute of a letter", func() int { return scanHTMLTag("x a>") }, 4},
		{"an attribute of an empty quoted value", func() int { return scanHTMLTag("x a=\"\">") }, 7},
		{"a closing tag", func() int { return scanHTMLTag("/x>") }, 3},
		{"a closing tag with a text", func() int { return scanHTMLTag("/x y>") }, 0},
		{"a closing name alone, without its bracket", func() int { return scanHTMLTag("/x") + scanHTMLTag("/x  ") }, 0},
		{"an attribute's name a digit continues", func() int {
			return yes(scanHTMLTag("x a1=\"1\">") > 0) + yes(scanHTMLBlockStart7("<x a1=\"1\">\n"))
		}, 2},
		{"a second equals after a value makes no tag", func() int {
			return scanHTMLTag("x a=1 =\"y\">") + yes(scanHTMLBlockStart7("<x a=1 =\"y\">\n"))
		}, 0},
		{"two quoted values, empty", func() int { return scanAttributeValue("\"\"") + scanAttributeValue("''") }, 4},
		{"an unquoted value to the end of its input", func() int { return scanAttributeValue("abc") + scanAttributeValue("1X2") }, 6},
		{"a quoted value that never closes", func() int { return scanAttributeValue("\"abc") }, 0},
		{"a name an underscore cuts", func() int { return scanHTMLTag("x_a>") }, 0},
		{"no underline", func() int {
			return scanSetextHeadingLine("") + scanSetextHeadingLine("===") + scanSetextHeadingLine("=== x\n") + scanSetextHeadingLine("=x\n")
		}, 0},
		{"an equals underline", func() int {
			return scanSetextHeadingLine("===\n") + scanSetextHeadingLine("=\n") + scanSetextHeadingLine("=== \n")
		}, 3},
		{"a dash underline", func() int {
			return scanSetextHeadingLine("---\n") + scanSetextHeadingLine("- \n") + scanSetextHeadingLine("--\t\n")
		}, 6},
		{"no definition", func() int {
			return scanFootnoteDefinition("[^a") + scanFootnoteDefinition("[^]: x\n") + scanFootnoteDefinition("[^1]x\n") + scanFootnoteDefinition("[^a b]: x\n") + scanFootnoteDefinition("[^]:") + scanFootnoteDefinition("")
		}, 0},
		{"a definition", func() int { return scanFootnoteDefinition("[^1]: x\n") }, 6},
		{"a definition and the line's end", func() int { return scanFootnoteDefinition("[^1]:\n") }, 5},
		{"a definition and a tab", func() int { return scanFootnoteDefinition("[^1]:\t\n") }, 6},
		{"no row", func() int { return scanTableCellEnd("", 0) + scanTableCellEnd("a", 1) + scanTableCellEnd("x", 0) }, 0},
		{"a pipe and the spaces after it", func() int { return scanTableCellEnd("|", 0) + scanTableCellEnd("|  ", 0) }, 4},
		{"no row end", func() int {
			return scanTableRowEnd("", 0) + scanTableRowEnd("x", 1) + scanTableRowEnd("\rx", 0) + scanTableRowEnd(" ", 0) + scanTableRowEnd("\r", 0)
		}, 0},
		{"row ends", func() int {
			return scanTableRowEnd("\n", 0) + scanTableRowEnd("\r\n", 0) + scanTableRowEnd("  \n", 0) + scanTableRowEnd(" \r\n", 0)
		}, 9},
		{"no delimiter row without its end", func() int {
			return yes(scanTableStart("-")) + yes(scanTableStart("|")) + yes(scanTableStart(":-")) + yes(scanTableStart("|-")) + yes(scanTableStart("---")) + yes(scanTableStart("| ---")) + yes(scanTableStart("| --- |")) + yes(scanTableStart("| --- | ---")) + yes(scanTableStart("| :- |")) + yes(scanTableStart("| - | x")) + yes(scanTableStart("| | \n")) + yes(scanTableStart("|-||\n")) + yes(scanTableStart(""))
		}, 0},
		{"delimiter rows", func() int {
			return yes(scanTableStart("-\n")) + yes(scanTableStart("|---|\n")) + yes(scanTableStart(":-\n")) + yes(scanTableStart("| - | - |\n")) + yes(scanTableStart("|\t-\t| - |\n"))
		}, 5},
		{"a marker follows", func() int {
			return yes(tableMarkerFollows("-", 0)) + yes(tableMarkerFollows("--", 0)) + yes(tableMarkerFollows(":-", 0)) + yes(tableMarkerFollows(" :--", 1))
		}, 4},
		{"no marker follows", func() int {
			return yes(tableMarkerFollows("", 0)) + yes(tableMarkerFollows(":", 0)) + yes(tableMarkerFollows("|", 0)) + yes(tableMarkerFollows(":x", 0)) +
				yes(tableMarkerFollows(": -", 0)) // no space between the optional colon and the dashes
		}, 0},
		{"no tag, or no line's end after it", func() int {
			return yes(scanHTMLBlockStart7("")) + yes(scanHTMLBlockStart7("<")) + yes(scanHTMLBlockStart7("<x")) + yes(scanHTMLBlockStart7("<x>")) + yes(scanHTMLBlockStart7("<x>\t"))
		}, 0},
		{"a tag alone", func() int {
			return yes(scanHTMLBlockStart7("<x>\n")) + yes(scanHTMLBlockStart7("</x>\n")) + yes(scanHTMLBlockStart7("<x>\t\n")) + yes(scanHTMLBlockStart7("<x>\r\n"))
		}, 4},
		{"a tag with attributes", func() int {
			return yes(scanHTMLBlockStart7("<x ab=\"1\">\n")) + yes(scanHTMLBlockStart7("<x a=\"\">\n")) + yes(scanHTMLBlockStart7("<x a=b>\n"))
		}, 3},
		{"a tag no value closes", func() int {
			return yes(scanHTMLBlockStart7("<x a=>\n")) + yes(scanHTMLBlockStart7("<x a=b`c>\n")) + yes(scanHTMLBlockStart7("<x / >\n")) + yes(scanHTMLBlockStart7("<x >y\n")) +
				yes(scanHTMLBlockStart7("<x a=\"1>\n"))
		}, 0},
		{"the letters", func() int {
			return yes(isASCIILetter('a')) + yes(isASCIILetter('z')) + yes(isASCIILetter('A')) + yes(isASCIILetter('Z'))
		}, 4},
		{"not the letters", func() int {
			return yes(isASCIILetter('0')) + yes(isASCIILetter('`')) + yes(isASCIILetter('[')) + yes(isASCIILetter('{')) + yes(isASCIILetter('@'))
		}, 0},
		{"a list matches itself", func() int {
			return yes(listData{bullet: '-'}.sameList(listData{bullet: '-'})) + yes(listData{}.sameList(listData{})) + yes(listData{paren: true}.sameList(listData{paren: true}))
		}, 3},
		{"no other list matches", func() int {
			return yes(listData{bullet: '-'}.sameList(listData{bullet: '*'})) + yes(listData{bullet: '-', paren: true}.sameList(listData{bullet: '-'})) + yes(listData{paren: true}.sameList(listData{}))
		}, 0},
		{"a parenthesis closes an ordered marker, a dot does not", func() int {
			_, a, _ := parseListMarker("1) x", 0, false)
			_, b, _ := parseListMarker("1. x", 0, false)
			return yes(a.paren) + yes(b.paren)
		}, 1},
	} {
		if got := holds(t, tc.name, tc.got); got != tc.want {
			t.Errorf("%s: got %d, want %d", tc.name, got, tc.want)
		}
	}
	for _, tc := range []struct {
		text  string
		cells int
		ok    bool
	}{
		{"", 0, false}, {"\n", 0, false}, {"a\rb\n", 1, false}, {"a\\", 1, true}, {"a|\n", 1, true}, {"|", 0, false}, {"|\n", 0, false},
		{"a|", 1, true},       // a row that ends at its input's end, with no line's end
		{"a\\X|b\n", 2, true}, // a backslash before a letter punctuation it is not is a character, and the letter another
	} {
		got, _, ok := rowFromString(tc.text)
		if got != tc.cells || ok != tc.ok {
			t.Errorf("rowFromString(%q) = %d cells, a row %v; want %d, %v", tc.text, got, ok, tc.cells, tc.ok)
		}
	}
	if cells, opens, closes := RowShape("|"); cells != 0 || !opens || !closes {
		t.Errorf(`RowShape("|") = %d cells, opens %v, closes %v; want 0, true, true`, cells, opens, closes)
	}
}

// holds runs the call and returns what it returned: a panic — a read past
// the input's end — is reported as the failure it is.
func holds(t *testing.T, name string, call func() int) (got int) {
	t.Helper()
	defer func() {
		if r := recover(); r != nil {
			t.Errorf("%s: panicked: %v", name, r)
		}
	}()
	return call()
}

// TestTheLinesOfAPlainPage pins what the port reads of lines no table
// stands on, where a rule turns that the tables cannot show: a blank line is
// an indented code block's own, and a list item's own; a line a footnote
// definition does not continue is a lazy line; a list marker is not read
// four columns in, and is code where its list stands open; the indent a
// line's text stands at is counted from the margin of the containers it
// matched; a fence closes on a run of its own length; a carriage return
// alone ends a line. The last three measured on the endpoint.
func TestTheLinesOfAPlainPage(t *testing.T) {
	t.Parallel()
	for page, want := range map[string]string{
		"    a\n\n    b\n":   "code code code code", // a blank line stays the code block's until a line that is not code follows
		"[^1]: text\nq\n":    "paragraph lazy blank",
		"1000. a\n    - b\n": "paragraph lazy blank",
		"```\nx\n   ```\n":   "code code code blank",
		"> q\n   >r\n":       "paragraph paragraph blank",
		"- a\n\n  b\n":       "paragraph blank paragraph blank",
		"- a\n\n     b\n":    "paragraph blank paragraph blank",
		"- a\n\n      b\n":   "paragraph blank code code",
		// A tab inside a quote's prefix, under a list item: a byte-counted advance over it carries the column to the tab's stop, and the delimiter row under it, two columns past the quote's margin, is the item's.
		"- x\n  \t> -\t| a | b |\n  \t>   | - | - |\n  \t>   | 1 | 2 |\n": "paragraph row delimiter row blank",
	} {
		if got := strings.Join(reads(page), " "); got != want {
			t.Errorf("%q: read %q, want %q", page, got, want)
		}
	}
	_, tables := ReadBlocks("> | a | b |\n> | - | - |\n   > | c | d |\n")
	if len(tables) != 1 || len(tables[0].Rows) != 1 || tables[0].Rows[0] != 3 {
		t.Errorf("a quote marker three columns in continues the quote: %v", tables)
	}
	if text := strings.Join(reads("   > | a | b |\n   > | - | - |\n   > | c | d |\n"), " "); text != "row delimiter row blank" {
		t.Errorf("a quote opened three columns in holds the table: read %q", text)
	}
	if lines, _ := ReadBlocks("  ```\n    x\n  ```\n"); lines[1].Text != "  x" {
		t.Errorf("a fence's offset is skipped, and no more: the code line reads %q, want %q", lines[1].Text, "  x")
	}
	// A marker whose spaces run to the line's end pads its item to the marker alone: the two columns under it are the item's margin.
	if lines, _ := ReadBlocks("-   \n  | a | b |\n  | - | - |\n  | c | d |\n"); lines[2].In&InItem == 0 || lines[2].Indent != 0 {
		t.Errorf("an item padded to its marker holds the two columns under it as its margin: the row stands in=%b at %d, want in an item at 0", lines[2].In, lines[2].Indent)
	}
	if _, tables := ReadBlocks("```\na\n```\n\n| a | b |\n| - | - |\n| c | d |\n"); len(tables) != 1 {
		t.Errorf("a closing fence of its opener's own length closes the block, and the table after it is a table's: %v", tables)
	}
	if _, tables := ReadBlocks("| a | b |\n| - | - |\n| c | d |\r| e | f |\n| g | h |\n"); len(tables) != 1 || len(tables[0].Rows) != 3 {
		t.Errorf("a carriage return alone ends a line: three rows, read %v", tables)
	}
	if got := strings.Join(reads("- a\n\n - b\n\n  - c\n\n   - d\n\n    - e\n\n      | a | b |\n      | - | - |\n      | c | d |\n"), " "); got != "paragraph blank paragraph blank paragraph blank paragraph blank code code code code code code" {
		t.Errorf("a list item four columns in is code where its list stands open: read %q", got)
	}
	// A marker's padding is the columns to its text, one where five or more follow: an item padded two holds a table three columns past its margin, and code four.
	for page, want := range map[string]string{
		"-  x\n\n      | a | b |\n      | - | - |\n      | c | d |\n":         "paragraph blank row delimiter row blank",
		"-    x\n\n        | a | b |\n        | - | - |\n        | c | d |\n": "paragraph blank row delimiter row blank",
		"-  x\n\n       | a | b |\n       | - | - |\n       | c | d |\n":      "paragraph blank code code code code",
	} {
		if got := strings.Join(reads(page), " "); got != want {
			t.Errorf("a list item's padding is counted to its text: %q read %q, want %q", page, got, want)
		}
	}
	for page, want := range map[string]int{
		"10. x\n    | a | b |\n":   0,
		"- x\n      | a | b |\n":   4,
		"10. x\n\n\t| a | b |\n":   0,
		"10. x\n\n  \t| a | b |\n": 0,
		"- x\n\n    | a | b |\n":   2,
		"x\n  | a | b |\n":         2,
	} {
		lines, _ := ReadBlocks(page)
		if lines[len(lines)-2].Indent != want {
			t.Errorf("%q: the row stands %d columns under its margin, want %d", page, lines[len(lines)-2].Indent, want)
		}
	}
	// The scanners' classes, each measured on the endpoint: a NUL byte is the
	// automaton's end of input, and no line's end — no break, no underline, no
	// item opens on it —; a vertical tab and a form feed are the scanners'
	// spaces, a tag's whitespace as much as a row's end; a tag's name heads
	// with an ASCII letter, and an attribute's value follows its `=`.
	for page, want := range map[string]string{
		"***\x00x\n\n| a | b |\n| - | - |\n| c | d |\n":      "paragraph blank row delimiter row blank",
		"* * *\x00\n\n| a | b |\n| - | - |\n| c | d |\n":     "paragraph blank row delimiter row blank",
		"# a\x00b\n\n| a | b |\n| - | - |\n| c | d |\n":      "heading blank row delimiter row blank",
		"a\n= = =\x00\n\n| a | b |\n| - | - |\n| c | d |\n":  "paragraph paragraph blank row delimiter row blank",
		"<x\x00y>\n\n| a | b |\n| - | - |\n| c | d |\n":      "paragraph blank row delimiter row blank",
		"<x\vy>\n\n| a | b |\n| - | - |\n| c | d |\n":        "html blank row delimiter row blank",
		"<x\fy>\n\n| a | b |\n| - | - |\n| c | d |\n":        "html blank row delimiter row blank",
		"<x a=\"1\"\f>\n\n| a | b |\n| - | - |\n| c | d |\n": "html blank row delimiter row blank",
		"<-x>\n\n| a | b |\n| - | - |\n| c | d |\n":          "paragraph blank row delimiter row blank",
		"<x a x\"y\">\n\n| a | b |\n| - | - |\n| c | d |\n":  "paragraph blank row delimiter row blank",
	} {
		if got := strings.Join(reads(page), " "); got != want {
			t.Errorf("%q: read %q, want %q", page, got, want)
		}
	}
	// The parser's whitespace is narrower than the scanners' — cmark_isspace
	// is a space, a tab, a line's end —, each measured on the endpoint: a form
	// feed or a vertical tab after a list marker opens no item, the line is a
	// paragraph's, and the table-looking lines under it are a table's; a space
	// before it makes the item, and the lines under it its text.
	for page, want := range map[string]string{
		"-\v\n| a | b |\n| - | - |\n| c | d |\n":  "paragraph row delimiter row blank",
		"1.\f\n| a | b |\n| - | - |\n| c | d |\n": "paragraph row delimiter row blank",
		"||\n-\v\n":                               "row delimiter blank",
		"x\n-\v\n| a | b |\n| - | - |\n":          "row delimiter row row blank",
		"-\v x\n| a | b |\n| - | - |\n":           "paragraph row delimiter blank",
		"- \v\n| a | b |\n| - | - |\n| c | d |\n": "paragraph lazy lazy lazy blank",
	} {
		if got := strings.Join(reads(page), " "); got != want {
			t.Errorf("%q: read %q, want %q", page, got, want)
		}
	}
	// What opens a block of its own and what does not, each measured on the
	// endpoint: three markers apart are a break as a run of three is, a
	// tab parting them as a space; four columns in, a break, a quote and a
	// footnote definition are code; a blank line four columns in opens no
	// code, and ends the table it stands in; an item whose marker's spaces
	// run to the line's end is padded to its marker, and holds the table.
	for page, want := range map[string]string{
		"***\n| a | b |\n| - | - |\n| c | d |\n":              "block row delimiter row blank",
		"_ _ _\n| a | b |\n| - | - |\n| c | d |\n":            "block row delimiter row blank",
		"_\t_\t_\n| a | b |\n| - | - |\n| c | d |\n":          "block row delimiter row blank",
		"    * * *\n\n| a | b |\n| - | - |\n| c | d |\n":      "code code row delimiter row blank",
		"    > | a | b |\n    > | - | - |\n    > | c | d |\n": "code code code code",
		"    [^1]: x\n\n| a | b |\n| - | - |\n| c | d |\n":    "code code row delimiter row blank",
		"| a | b |\n| - | - |\n    \n| c | d |\n":             "row delimiter blank paragraph blank",
		"-   \n  | a | b |\n  | - | - |\n  | c | d |\n":       "block row delimiter row blank",
		// A heading's hashes alone on their line open a heading that carries no text, as an item's marker alone opens its item; seven open none.
		"#\n| a | b |\n| - | - |\n| c | d |\n":       "block row delimiter row blank",
		"#######\n| a | b |\n| - | - |\n| c | d |\n": "paragraph row delimiter row blank",
		// A thematic break takes the paragraph it stands under, and a quote's marker four columns past its item's margin is none of it: code.
		"prose\n***\n| a | b |\n| - | - |\n| c || d |\n":         "paragraph block row delimiter row blank",
		"  - item\n\n        > | a | b |\n        > | - | - |\n": "paragraph blank code code code",
	} {
		if got := strings.Join(reads(page), " "); got != want {
			t.Errorf("%q: read %q, want %q", page, got, want)
		}
	}
	// A fence's offset is skipped in its code lines where whitespace stands for it, and no further: a line whose text begins at once reads whole.
	for page, text := range map[string]string{
		"   ~~~\n+ plus\n   ~~~\n":           "+ plus",
		"   ~~~\n   + plus\n+ raw\n   ~~~\n": "+ raw",
	} {
		lines, _ := ReadBlocks(page)
		if got := lines[len(lines)-3].Text; got != text {
			t.Errorf("%q: the code line reads %q, want %q", page, got, text)
		}
	}
}

// TestAnHTMLBlocksLinesCarryItsType pins LineBlock.HTML: on each of an HTML
// block's lines the type of the block, as the spec numbers them by their
// start condition — one to six by their opener, seven a complete tag alone
// on its line where no paragraph stands open —, and zero on every line that
// is none's. A block of the first five types ends on the line its end
// condition is met; one of the sixth or seventh on a blank line, and the
// seventh opens none under a paragraph, where the sixth ends it. A line the
// sanitizer's hold takes is held and carries none (#4774).
func TestAnHTMLBlocksLinesCarryItsType(t *testing.T) {
	t.Parallel()
	types := func(page string) string {
		lines, _ := ReadBlocks(page)
		got := make([]string, len(lines))
		for i, l := range lines {
			got[i] = fmt.Sprint(l.HTML)
		}
		return strings.Join(got, " ")
	}
	for page, want := range map[string]string{
		"<script>\nx\n</script>\n| a |\n":               "1 1 1 0 0",
		"<!-- c -->\nx\n":                               "2 0 0",
		"<?x\ny\n?>\nz\n":                               "3 3 3 0 0",
		"<!DOCTYPE html>\n| a | b |\n| - | - |\n":       "4 0 0 0",
		"<![CDATA[\nx\n]]>\ny\n":                        "5 5 5 0 0",
		"<!--\nx\n| a | b |\n| - | - |\n":               "2 2 2 2 2",
		"<details>\n<summary>s</summary>\n| a | b |\n":  "6 6 6 0",
		"<div>\n\n<div>\nx\n</div>\n":                   "6 0 6 6 6 0",
		"> <div>\n> | a |\n</div>\n":                    "6 6 6 0",
		"<x>\n| a |\n\n<x>\ny\n":                        "7 7 0 7 7 0",
		"p\n<x>\nq\n":                                   "0 0 0 0",
		"p\n<details>\nq\n":                             "0 6 6 0",
		"<div>\n<!-- x\n| a | b |\n| - | - |\n":         "6 0 0 0 0",
		"| a | b |\n| - | - |\n\n    | c | d |\n```x\n": "0 0 0 0 0 0",
	} {
		if got := types(page); got != want {
			t.Errorf("%q: the lines carry %q, want %q", page, got, want)
		}
	}
}

// TestTheRawInlineReaders pins the readers heldLines leans on: what of a text
// container's lines the renderer emits as it stands — where a `-->` reaches
// the page's rendering —, and what it escapes. Each line is one GitHub's
// endpoint was measured on (#4690's seventh round, and the pages
// TestTheCommentHoldHoldsItsLines holds).
func TestTheRawInlineReaders(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		lines []string
		want  int
	}{
		{[]string{`x <b title="-->"> y`}, 1},
		{[]string{`x <b title="-->" y`}, 0},      // the tag never ends: text
		{[]string{`x <b></b title="-->"> y`}, 0}, // a closing tag an attribute follows is text
		{[]string{`x <http://a-->b> y`}, 0},      // an autolink's address
		{[]string{`x <mailto:a-->b> y`}, 0},
		{[]string{"x `<!--` y --> more"}, 0},     // the opener in a code span, the closer in text
		{[]string{"x `<!-- y -->` z"}, 0},        // a code span's content
		{[]string{"x ` <b title=\"-->\"> y"}, 1}, // a backtick string nothing of its length closes is text
		{[]string{`x <!-- x ---> y`}, 0},         // a comment a dash's run ends is no comment
		{[]string{`x <!-- x ---> y --> w`}, 1},   // one the run stands inside is, and the run's `-->` reaches the page
		{[]string{`x <!--> y --> w`}, 1},         // the scanner's comment may open on a bracket
		{[]string{`x <!DOCTYPE --> > y`}, 1},     // a declaration
		{[]string{`x <!doctype --> > y`}, 0},     // … upper-case letters and a space
		{[]string{`x <!D--> > y`}, 0},            // … the space a line's end is not
		{[]string{`x <?p --> ?> y`}, 1},          // a processing instruction
		{[]string{`x <![CDATA[ --> ]]> y`}, 1},   // a CDATA section
		{[]string{`x [a](b "-->") y`}, 0},        // a link's title
		{[]string{"x <b", ` title="-->"> y`}, 2}, // a tag a line's end runs through
		{[]string{`x <b title="-->`, `"> y`}, 1}, // the line the `-->` stands on, not the tag's last
		{[]string{"a <!--", "b", "--> c"}, 3},    // a comment a line's end runs through
		{[]string{"x `<!--", "-->` y"}, 0},       // a code span a line's end runs through
		{[]string{"x -->", "y"}, 0},
		{[]string{`x \<!-- y --> z`}, 0},                  // an opener a backslash escapes is text
		{[]string{`x \\<!-- y --> z`}, 1},                 // an escaped backslash, then the comment
		{[]string{"x\\", "<!-- y -->"}, 2},                // a hard line break, then the comment
		{[]string{`x \\\<!-- y --> z`}, 0},                // an escaped backslash, an escaped opener
		{[]string{"x <!DOCTYPE", "--> y"}, 2},             // a declaration's separator is the line's end
		{[]string{"a", "b", "c", "z <!-- w -->", "q"}, 4}, // the lines are one byte apart: the release is named on its own line, late in a paragraph
		{[]string{"a", "b", "c", "d", "e", "z <!-- w -->", "q"}, 6},
		{[]string{"a", "b", "c", "d", "z <!DOCTYPE qwerty -->", "q"}, 5},
		{[]string{"a", "b", "c", "z <!-- w -->"}, 4},
		{[]string{"y \\<!-- z --> w"}, 0},        // an escaped opener releases nothing
		{[]string{"y \\<b title=\"-->\"> w"}, 0}, // … nor an escaped tag whose value carries it
		{[]string{"y <!x --> z"}, 0},             // lower-case letters open no declaration: text
		{[]string{"y <!0 x --> z"}, 0},           // … nor does a digit
		{[]string{"y <!- x --> z"}, 0},
		{[]string{"y <AB x --> z"}, 0}, // a tag's attribute list that runs into `-->` is no tag: text
	} {
		if got := rawCloseLine(tc.lines); got != tc.want {
			t.Errorf("rawCloseLine(%q) = line %d, want %d", tc.lines, got, tc.want)
		}
	}
	for _, tc := range []struct {
		text string
		want int
	}{
		{`<b title="-->"> y`, 15}, {`<b title="-->" y`, 0}, {"<!---->", 7}, {"<!-- x --->", 0}, {"<!-- x ---> y -->", 17},
		{"<?p ?>", 6}, {"<?p", 0}, {"<![CDATA[ ]]>", 13}, {"<!DOCTYPE html>", 15}, {"<!DOCTYPE", 0}, {`<x a=1 ="y">`, 0},
		{"", 0}, {"<", 0}, {"<1>", 0}, {"</x >", 5},
	} {
		if got := rawInlineLen(tc.text); got != tc.want {
			t.Errorf("rawInlineLen(%q) = %d, want %d", tc.text, got, tc.want)
		}
	}
	for _, tc := range []struct {
		s         string
		run, want int
	}{
		{"abc`x``y`z", 1, 3}, {"a``b`c", 2, 1}, {"a`b", 2, -1}, {"", 1, -1},
	} {
		if got := codeSpanClose(tc.s, tc.run); got != tc.want {
			t.Errorf("codeSpanClose(%q, %d) = %d, want %d", tc.s, tc.run, got, tc.want)
		}
	}
	for _, tc := range []struct {
		s    string
		want int
	}{
		{"<http://a> x", 10}, {"<http://a-->b>", 12}, {"<ab:{x-->y>", 9}, {"<a:b>", 0}, {"<ab:cd>", 7}, {"<x@y.z>", 7}, {"<x@y--z>", 8}, {"<x@y-->", 0},
		{"<x y>", 0}, {"<x\x01y>", 0}, {"<ab:x<y>", 0}, {"<x", 0}, {"<x>", 0}, {`<b title="a">`, 0},
	} {
		if got := autolinkLen(tc.s); got != tc.want {
			t.Errorf("autolinkLen(%q) = %d, want %d", tc.s, got, tc.want)
		}
	}
}
