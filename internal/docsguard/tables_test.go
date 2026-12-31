package docsguard

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/mdcode"
)

// The messages of a row an HTML block holds, as TableShapeProblems writes
// them: one row, and a run of pipe-led lines (#4774).
const inBlock = "rows stand inside an HTML block — GitHub renders these %d lines as the block's text, not as a table: a blank line ends the block, write one before the table"
const inBlockRow = "a row stands inside an HTML block — GitHub renders it as the block's text, not as a table: a blank line ends the block, write one before the table"

// TestTheTablesShapeReading pins the reading on built pages, each shaped
// like a defect a hand-maintained table carried or could. The oracle is
// cmark-gfm — GitHub's renderer —, measured through its markdown endpoint
// when this was written (#4690): what it makes of a row without its opening
// pipe, of a line of prose inside a table, of a line that opens a block of
// its own, of a mark, an indentation or a fence, is what the reading says of
// it. The pages are read under the diagnostics catalogue's row shape.
func TestTheTablesShapeReading(t *testing.T) {
	t.Parallel()
	catalogue := Rows{Head: regexp.MustCompile(`^\| \*\*C[0-9]{3}\*\* \|`)}
	const head = "| Code | Severity | Description | Cause | Fix |\n|------|----------|-------------|-------|-----|\n"
	const c307 = "| **C307** | warning | A compute field cannot hold the collection literal | A cause | A fix |"
	const c001 = "| **C001** | error | d | c | f |"
	const merged = "| **C357** | warning | d | c | f || **C308** | warning | d | c | f |"
	const notWhole = "a row that is not whole — it starts or ends without a pipe"
	const alone = "a row stands alone — no delimiter row follows it"
	const mark = "a byte-order mark stands inside the page"
	const where = "a row stands where a table's delimiter row belongs — the table above was cut, or its header lost"
	const indented = "a row stands where a table's delimiter row belongs, indented as code — GitHub reads a paragraph here, and no table begins"
	const noHeader = "a row stands under a delimiter row that has no header of its own — the header was lost above it, or glued to the line before"
	for _, tc := range []struct {
		name string
		page string
		want []string // each problem as it starts, in order; none on a page GitHub renders whole
	}{
		// Pages GitHub renders whole.
		{name: "a whole table", page: head + c001 + "\n"},
		{name: "a pipe a backslash escapes is text", page: head + "| **C001** | error | `a\\|b` | c | f |\n"},
		{name: "an empty cell is a cell", page: head + "| **C001** | error | d |  | f |\n"},
		{name: "a page saved with CRLF line ends", page: strings.ReplaceAll(head+c001+"\n", "\n", "\r\n")},
		{name: "a byte-order mark at the page's start", page: "\uFEFF" + head + c001 + "\n"},
		{name: "a row indented by three spaces", page: head + "   " + c001 + "\n"},
		{name: "a pipe-led line indented in prose is code, and no table's", page: "Run this:\n\n    | grep x\n"},
		{name: "a line of prose above a header", page: "Some prose.\n" + head + c307 + "\n"},
		{name: "a heading right after the last row ends the table", page: head + c307 + "\n## Next\n"},
		{name: "a list item right after the last row ends the table", page: head + c307 + "\n- item\n"},
		{name: "a rule right after the last row ends the table", page: head + c307 + "\n- - -\n"},
		{name: "an HTML comment right after the last row ends the table", page: head + c307 + "\n<!-- a note -->\n"},
		{name: "a footnote right after the last row ends the table", page: head + c307 + "\n[^1]: a note\n"},
		{name: "a quote right after the last row ends the table", page: head + c307 + "\n> quoted\n"},
		{name: "an HTML tag right after the last row ends the table", page: head + c307 + "\n<div>x</div>\n"},

		// A row that is not a row of its table.
		{name: "two rows on one line", page: head + merged + "\n",
			want: []string{"line 3: 11 cells where the table holds 5 — two rows on one line, or a cell missing"}},
		{name: "two rows on one line, indented two spaces, the table's last row", page: head + c307 + "\n  " + merged + "\n",
			want: []string{"line 4: 11 cells where the table holds 5"}},
		{name: "two rows on one line, indented two spaces, mid-table", page: head + "  " + merged + "\n" + c307 + "\n",
			want: []string{"line 3: 11 cells where the table holds 5"}},
		{name: "two rows on one line, on a page saved with CRLF line ends", page: strings.ReplaceAll(head+"  "+merged+"\n", "\n", "\r\n"),
			want: []string{"line 3: 11 cells where the table holds 5"}},
		{name: "a pipe inside a code span, unescaped: a cell split on GitHub", page: head + "| **C158** | warning | d | a `|` in the cause | f |\n",
			want: []string{"line 3: 6 cells where the table holds 5"}},
		{name: "a row of pipes: four empty cells", page: head + "|||||\n",
			want: []string{"line 3: 4 cells where the table holds 5"}},
		{name: "a data row that heads with no code", page: head + "| C001 | error | d | c | f |\n",
			want: []string{"line 3: a row that does not head as the page's rows do"}},
		{name: "a mark inside a cell is a character: the head is no code", page: head + "| **C001**\uFEFF | error | d | c | f |\n",
			want: []string{"line 3: a row that does not head as the page's rows do"}},

		// The delimiter row.
		{name: "a delimiter row one cell short: GitHub renders no table", page: "| Code | Severity | Description | Cause | Fix |\n|------|----------|-------------|-------|\n" + c307 + "\n",
			want: []string{"line 1: a row stands alone — no delimiter row follows it, so GitHub renders it as text: a line that is no row cut it from its table, or the delimiter row is missing", "line 2: the delimiter row holds 4 cells where the header holds 5 — GitHub renders no table at all"}},
		{name: "a delimiter row short of its closing pipe: read as one, and not whole", page: "| Code | Severity | Description | Cause | Fix |\n|------|----------|-------------|-------|-----\n" + c307 + "\n",
			want: []string{"line 2: " + notWhole + ": |------|----------|-------------|-------|-----"}},
		{name: "a delimiter row that lost its opening pipe: read as one, and not whole", page: "| Code | Severity | Description | Cause | Fix |\n------|----------|-------------|-------|-----|\n" + c307 + "\n",
			want: []string{"line 2: " + notWhole + ": ------|----------|-------------|-------|-----|"}},
		{name: "a delimiter row that lost its opening pipe, one cell short", page: "| Code | Severity | Description | Cause | Fix |\n------|----------|-------------|-------|\n" + c307 + "\n",
			want: []string{"line 1: a row stands alone — no delimiter row follows it, so GitHub renders it as text: a line that is no row cut it from its table, or the delimiter row is missing"}},
		{name: "a row where the delimiter row belongs", page: "| Code | Severity | Description | Cause | Fix |\n" + c307 + "\n",
			want: []string{"line 1: a row stands alone — no delimiter row follows it, so GitHub renders it as text: a line that is no row cut it from its table, or the delimiter row is missing", "line 2: " + where}},
		{name: "a row indented by four spaces where the delimiter row belongs: a paragraph on GitHub, no table", page: "| Code | Severity | Description | Cause | Fix |\n    |------|----------|-------------|-------|-----|\n" + c307 + "\n",
			want: []string{"line 1: a row stands alone — no delimiter row follows it, so GitHub renders it as text: a line that is no row cut it from its table, or the delimiter row is missing", "line 2: " + indented}},

		// A row that lost a pipe.
		{name: "a row short of its closing pipe: whole on GitHub, and the catalogue writes both", page: head + "| **C001** | error | d | c | f\n",
			want: []string{"line 3: " + notWhole + ": | **C001** | error | d | c | f"}},
		{name: "a row ending on an escaped pipe", page: head + "| **C001** | error | d | c | f \\|\n",
			want: []string{"line 3: " + notWhole}},
		{name: "a row that lost its opening pipe, mid-table", page: head + c307 + "\n**C001** | error | d | c | f |\n| **C308** | warning | d | c | f |\n",
			want: []string{"line 4: " + notWhole + ": **C001** | error | d | c | f |"}},
		{name: "a row that lost its opening pipe, the table's last row", page: head + c307 + "\n**C001** | error | d | c | f |\n",
			want: []string{"line 4: " + notWhole}},
		{name: "a row that lost both its pipes", page: head + "**C001** | error | d | c | f\n" + c307 + "\n",
			want: []string{"line 3: " + notWhole + ": **C001** | error | d | c | f"}},
		{name: "a row that lost its opening pipe, indented three spaces", page: head + "   **C001** | error | d | c | f |\n" + c307 + "\n",
			want: []string{"line 3: " + notWhole}},
		{name: "a header that lost its opening pipe", page: "Code | Severity | Description | Cause | Fix |\n|------|----------|-------------|-------|-----|\n" + c307 + "\n",
			want: []string{"line 1: a table's header is not a whole row — it starts without a pipe: Code | Severity | Description | Cause | Fix |"}},
		{name: "a header short of its closing pipe: GitHub reads five cells there", page: "| Code | Severity | Description | Cause | Fix\n|------|----------|-------------|-------|-----|\n" + c307 + "\n",
			want: []string{"line 1: a table's header is not a whole row: | Code | Severity | Description | Cause | Fix"}},

		// What ends a table.
		{name: "a table cut in two by a blank line", page: head + c001 + "\n\n" + c307 + "\n| **C308** | warning | d | c | f |\n",
			want: []string{"line 5: a row stands alone — no delimiter row follows it, so GitHub renders it as text: a line that is no row cut it from its table, or the delimiter row is missing", "line 6: " + where}},
		{name: "a row alone after a blank line: cut from its table", page: head + c001 + "\n\n" + c307 + "\n",
			want: []string{"line 5: " + alone}},
		{name: "a row alone at the page's end, no final newline", page: "Intro.\n\n" + c307,
			want: []string{"line 3: " + alone}},
		{name: "a row after a heading, with no header of its own", page: head + c307 + "\n## Next\n" + c001 + "\n",
			want: []string{"line 5: " + alone}},
		{name: "a second table glued to the first", page: head + c001 + "\n" + head + c307 + "\n",
			want: []string{"line 4: a table begins where the one above has not ended — separate the two with a blank line"}},
		{name: "a second table glued to the first, its header the first's cells without the pipes' padding", page: head + "|Code|Severity|Description|Cause|Fix|\n|------|----------|-------------|-------|-----|\n" + c307 + "\n",
			want: []string{"line 3: a table begins where the one above has not ended — separate the two with a blank line"}},
		{name: "a row of the header's cell count, other text, a delimiter row under it: no second table", page: head + "| **C002** | error | d | c | f |\n|------|----------|-------------|-------|-----|\n" + c307 + "\n",
			want: []string{"line 4: a row that does not head as the page's rows do"}},
		{name: "the header's text again as a row, no delimiter row after it: a row on GitHub, and its head is judged", page: head + c001 + "\n| Code | Severity | Description | Cause | Fix |\n\nProse.\n",
			want: []string{"line 4: a row that does not head as the page's rows do"}},
		{name: "the header's text again as a row, rows after it", page: head + c001 + "\n| Code | Severity | Description | Cause | Fix |\n" + c307 + "\n",
			want: []string{"line 4: a row that does not head as the page's rows do"}},
		{name: "the header's text again as a row, a row that lost its pipe after it", page: head + c001 + "\n| Code | Severity | Description | Cause | Fix |\n**C002** | error | d | c | f |\n",
			want: []string{"line 4: a row that does not head as the page's rows do", "line 5: " + notWhole}},
		{name: "a row indented by four spaces after a row: a code block on GitHub, which cuts the table", page: head + c307 + "\n    " + c001 + "\n" + "| **C002** | error | d | c | f |\n",
			want: []string{"line 4: a row indented as a code block — four spaces, or a tab, make one of it on GitHub, and cut its table", "line 5: " + alone}},
		{name: "a row indented by a tab after a row: a code block, which cuts the table", page: head + c307 + "\n\t" + c001 + "\n| **C002** | error | d | c | f |\n",
			want: []string{"line 4: a row indented as a code block — four spaces, or a tab, make one of it on GitHub, and cut its table", "line 5: " + alone}},
		{name: "a line indented by a tab after a row is code too, and cuts the table", page: head + c307 + "\n\t**C001** | error | d | c | f |\n| **C002** | error | d | c | f |\n",
			want: []string{"line 5: " + alone}},
		{name: "a row indented by four spaces right under the delimiter row: a code block, which cuts the table", page: head + "    " + c001 + "\n" + c307 + "\n",
			want: []string{"line 3: a row indented as a code block — four spaces, or a tab, make one of it on GitHub, and cut its table", "line 4: " + alone}},
		{name: "a row indented by four spaces under a quote's table: a code block in the quote, which cuts the table as a plain table's", page: "Intro.\n\n> | Code | Severity | Description | Cause | Fix |\n> |------|----------|-------------|-------|-----|\n>     | **C307** | warning | d | c | f |\n> | **C002** | error | d | c | f |\n",
			want: []string{"line 5: a row indented as a code block — four spaces, or a tab, make one of it on GitHub, and cut its table", "line 6: " + alone}},
		{name: "a row indented by five spaces under a quote's table, a tab after its marker: the same", page: "Intro.\n\n> | Code | Severity | Description | Cause | Fix |\n> |------|----------|-------------|-------|-----|\n>\t     | **C307** | warning | d | c | f |\n> | **C002** | error | d | c | f |\n",
			want: []string{"line 5: a row indented as a code block — four spaces, or a tab, make one of it on GitHub, and cut its table", "line 6: " + alone}},

		// What does not end a table: GitHub reads the line as a row of it.
		{name: "a line of prose inside the table", page: head + c307 + "\na note on C307\n",
			want: []string{"line 4: a line that is no row stands inside the table — GitHub makes it a row of it: end the table with a blank line before it"}},
		{name: "a line of prose inside the table, a row after it", page: head + c307 + "\na note on C307\n" + c001 + "\n",
			want: []string{"line 4: a line that is no row stands inside the table"}},
		{name: "a line that is no row, with pipes: a row of the table's on GitHub, short", page: head + c307 + "\n**C001** | error | d\n" + c001 + "\n",
			want: []string{"line 4: a line that is no row stands inside the table — GitHub makes it a row of it"}},

		// A lazy line under a quote: the row after it is read where it stands.
		{name: "a delimiter row below a quote's margin is a lazy line: no table opens, and the row indented under it stands where the delimiter row belonged", page: "Intro.\n\n> | Code | Severity | Description | Cause | Fix |\n|------|----------|-------------|-------|-----|\n> | - | - |\n>     | **C307** | warning | d | c | f |\n> | **C002** | error | d | c | f |\n",
			want: []string{"line 3: " + alone, "line 6: " + indented}},
		{name: "a delimiter row below an item's margin is a lazy line the same way", page: "- text\n\n  | Code | Severity | Description | Cause | Fix |\n|------|----------|-------------|-------|-----|\n  | - | - |\n      | **C307** | warning | d | c | f |\n  | **C002** | error | d | c | f |\n",
			want: []string{"line 3: " + alone, "line 6: " + indented}},

		// A byte-order mark inside the page.
		{name: "a byte-order mark before a data row: GitHub reads a cell of it", page: head + c307 + "\n\uFEFF| **C308** | warning | d | c | f |\n",
			want: []string{"line 4: " + mark}},
		{name: "a byte-order mark between a header and its delimiter row: GitHub renders no table — the delimiter-looking row and the row under it are text", page: "| Code | Severity | Description | Cause | Fix |\n\uFEFF|------|----------|-------------|-------|-----|\n" + c307 + "\n",
			want: []string{"line 1: a row stands alone — no delimiter row follows it, so GitHub renders it as text: a line that is no row cut it from its table, or the delimiter row is missing", "line 2: a byte-order mark stands inside the page — GitHub reads it as a character of its line, not as a mark: it belongs at the page's start alone", "line 3: a row stands alone — no delimiter row follows it, so GitHub renders it as text: a line that is no row cut it from its table, or the delimiter row is missing"}},
		{name: "a byte-order mark before a header, inside the page: GitHub renders no table — the row under the delimiter-looking one has no header of its own", page: "\n\uFEFF" + head + c307 + "\n",
			want: []string{"line 2: " + mark, "line 4: a row stands under a delimiter row that has no header of its own — the header was lost above it, or glued to the line before"}},
		{name: "a byte-order mark inside a fenced code block is a character of the code: nothing is named", page: "Run:\n\n```sh\n\uFEFF| grep x\n```\ntext\n"},
		{name: "a byte-order mark inside a block of indented code is a character of the code: nothing is named", page: "Run:\n\n    \uFEFF| grep x\n\ntext\n"},
		{name: "a byte-order mark in a heading is a character of its text: nothing is named", page: "Run\n===\n\n# \uFEFFA heading\n"},
		{name: "a byte-order mark in a line of HTML is a character of the block: nothing is named", page: "<div>\n\uFEFFx\n</div>\n\n" + head + c307 + "\n"},
		{name: "two byte-order marks at the page's start: one is a character, and no table opens", page: "\uFEFF\uFEFF" + head + c307 + "\n",
			want: []string{"line 1: " + mark, "line 3: a row stands under a delimiter row that has no header of its own — the header was lost above it, or glued to the line before"}},

		// A fenced code block: nothing inside it is read.
		{name: "a shell pipeline inside a fenced code block is no row", page: "Run:\n\n```sh\n| jq -r .status.token)\" \\\n| xargs\n```\n"},
		{name: "a tilde fence in prose", page: "Text.\n\n~~~\n| a |\n~~~\n\nMore.\n"},
		{name: "a fence opened and never closed: nothing after it is read", page: head + c307 + "\n```\n" + c001 + "\nProse.\n"},
		{name: "a fence inside the rows, closed by a longer one, a table after", page: head + c307 + "\n```\n| a | b |\n`````\n\n" + head + c001 + "\n"},
		{name: "a fence closes on as many of its own character: a shorter line inside it closes nothing", page: head + c307 + "\n`````\n```\n| a | b |\n`````\n\n" + head + c001 + "\n"},
		{name: "a fence closes on its own character alone", page: head + c307 + "\n```\n~~~\n| a | b |\n```\n\n" + head + c001 + "\n"},
		{name: "a comment's opening on a fence's line inside the block closes nothing", page: "```\ncode\n```<!--\n| a |\n```\n"},
		{name: "a comment's opener inside a fence opens no comment: the fence closes, and a table after it is read", page: head + c307 + "\n```sh\necho '<!-- a fence holds this line; no comment opens'\n```\n\n" + head + "| C307 | warning | d | c | f |\n",
			want: []string{"line 10: a row that does not head as the page's rows do"}},
		{name: "the delimiter row's place: a rule of three dashes is no delimiter row", page: "| a | b |\n---\n| c | d |\n", want: []string{"line 1: " + alone, "line 3: " + alone}},
		{name: "a fence right after a row ends the table: a row after it stands alone", page: head + c307 + "\n```\ncode\n```\n" + c001 + "\n",
			want: []string{"line 7: " + alone}},
		{name: "a backtick in a fence's info string opens nothing: the line is a row of the table", page: head + c307 + "\n``` a`b\n" + c001 + "\n",
			want: []string{"line 4: a line that is no row stands inside the table — GitHub makes it a row of it: end the table with a blank line before it"}},

		// A line of the page that is no table's.
		{name: "a prose line that begins with a pipe is no row, and no header to mend", page: "| a prose line that begins with a pipe\n\nProse.\n"},
		{name: "a sentence wrapped onto a line that begins with a pipe", page: "Text (Standalone |\n| AppendToNative), set per backend.\n\nMore.\n"},
		{name: "a row of the page's shape outside every table, its opening pipe lost", page: "Intro.\n\n**C307** | warning | d | c | f |\n\nOutro.\n",
			want: []string{"line 3: a row outside every table, without the pipe it opens with: **C307** | warning | d | c | f |"}},
		{name: "the header's text again as a row, the page's last line", page: head + c001 + "\n| Code | Severity | Description | Cause | Fix |",
			want: []string{"line 4: a row that does not head as the page's rows do"}},
		{name: "a note closed on its own line, a row after it stands alone", page: head + c307 + "\n<!--\n| a | b |\n-->\n" + c001 + "\n",
			want: []string{"line 7: " + alone}},
		{name: "a note closed on its line, inside the table: a row of it on GitHub", page: head + c307 + "\na note <!-- and a comment -->\n",
			want: []string{"line 4: a line that is no row stands inside the table — GitHub makes it a row of it: end the table with a blank line before it: a note"}},

		// An HTML comment is a block of whole lines, and nowhere else.
		{name: "a comment's opener in a cell is the cell's text: the row after it is read, and named", page: head + "| **C001** | error | d | c | <!-- |\n" + merged + "\n-->\n",
			want: []string{"line 4: 11 cells where the table holds 5", "line 5: a line that is no row stands inside the table"}},
		{name: "a comment opened in one cell and closed in another is three cells' text", page: head + "| **C001** | <!-- x | y --> | c | f |\n" + c001 + "\n"},
		{name: "a comment's opener in a header's cell: the table opens", page: "| Code | Severity | Description | Cause | <!-- |\n|------|----------|-------------|-------|-----|\n" + c001 + "\n"},
		{name: "a line of prose holding a comment's opener is a row of the table, and the rows after it are read", page: head + c001 + "\nsome text <!-- x\n" + c001 + "\n",
			want: []string{"line 4: a line that is no row stands inside the table"}},
		{name: "a comment's block holds the rows inside it, a merged row and a fence's delimiter included", page: "<!--\n" + head + merged + "\n```\n| c |\n```\n-->\n\n" + head + c001 + "\n"},
		{name: "a comment after the rows ends the table, and holds the rows after it", page: head + c307 + "\n<!-- a note\n" + c001 + "\n"},
		{name: "the line that closes a comment is the block's last line: a row after the close on it opens nothing", page: "<!-- c --> | a | b |\n| c | d |\n\nafter\n",
			want: []string{"line 2: " + alone}},
		{name: "a comment closed on its line, then a table", page: "<!-- c --> | a | b |\n\n" + head + merged + "\n",
			want: []string{"line 5: 11 cells where the table holds 5"}},
		{name: "a comment's opener inside a line of prose opens no block: the table after it is read", page: "Some prose <!-- a comment\n" + head + merged + "\n",
			want: []string{"line 4: 11 cells where the table holds 5"}},
		{name: "a comment's opener indented four spaces, under prose, is prose: the table after it is read", page: "Prose\n    <!-- x\n" + head + merged + "\n",
			want: []string{"line 5: 11 cells where the table holds 5"}},
		{name: "a comment's opener at a line's start inside a fence opens no block: the fence closes", page: "```\n<!-- an example, unclosed\n```\n\n" + head + merged + "\n",
			want: []string{"line 7: 11 cells where the table holds 5"}},
		{name: "a tag's block after the rows ends the table; a blank line closes it, and the table after is read", page: head + c307 + "\n<div>x</div>\n\n" + head + merged + "\n",
			want: []string{"line 8: 11 cells where the table holds 5"}},
		{name: "a tag inline in text after the rows is a row of the table on GitHub, and the row after it is read", page: head + c307 + "\n<em>x</em> and more\n" + c001 + "\n",
			want: []string{"line 4: a line that is no row stands inside the table"}},
		// An HTML block of CommonMark's other types holds its lines until a blank line, or the line that holds what its type ends with.
		{name: "a block-level tag after the rows holds the lines after it: the table it swallows is not read", page: head + c307 + "\n<div>x</div>\n" + head + merged + "\n",
			want: []string{"line 5: " + fmt.Sprintf(inBlock, 3)}},
		{name: "a complete tag alone after the rows ends the table, and holds the line after it: the block's line is nobody's", page: head + c307 + "\n<em>\n" + c001 + "\n",
			want: []string{"line 5: " + inBlockRow}},
		{name: "a closing tag after the rows holds the lines after it until a blank line", page: head + c307 + "\n</div>\n" + head + merged + "\n",
			want: []string{"line 5: " + fmt.Sprintf(inBlock, 3)}},
		{name: "a processing instruction holds its lines until the line that holds its close; the table after that line is read", page: head + c307 + "\n<?php\n" + head + merged + "\n?>\n" + head + merged + "\n",
			want: []string{"line 11: 11 cells where the table holds 5"}},
		{name: "a processing instruction closed on its own line holds nothing: the table after it is read", page: head + c307 + "\n<?xml version=\"1.0\"?>\n" + head + merged + "\n",
			want: []string{"line 7: 11 cells where the table holds 5"}},
		{name: "a declaration ends with its own line: the table after it is read", page: head + c307 + "\n<!DOCTYPE html>\n" + head + merged + "\n",
			want: []string{"line 7: 11 cells where the table holds 5"}},
		{name: "a CDATA section holds its lines until the line that holds its close", page: head + c307 + "\n<![CDATA[\n" + head + merged + "\n]]>\n" + head + merged + "\n",
			want: []string{"line 11: 11 cells where the table holds 5"}},
		{name: "a fence does not open inside a tag's block, and the blank line that ends the block lets the table after it be read", page: head + c307 + "\n<div>\n```\n" + head + merged + "\n```\n\n" + head + c001 + "\n",
			want: []string{"line 6: " + fmt.Sprintf(inBlock, 3)}},
		{name: "a tag's block between a header and its delimiter row: the header is rendered as text, and the block holds the delimiter row", page: "| Code | Severity | Description | Cause | Fix |\n<div>\n|------|----------|-------------|-------|-----|\n",
			want: []string{"line 1: " + alone, "line 3: " + inBlockRow}},
		{name: "a comment opener inside a tag's block holds the rest of the page, as an unclosed comment does: a `-->` the page reads as a row closes nothing", page: head + c307 + "\n<div>\n<!-- x\n" + head + c001 + "\n\n" + head + merged + "\n-->\n\n" + head + merged + "\n"},
		{name: "a comment opener inside a tag's block holds the page until a line of HTML closes it: the table after that line is read", page: head + c307 + "\n<div>\n<!-- x\n</div>\n<!-- closes it -->\n\n" + head + merged + "\n",
			want: []string{"line 11: 11 cells where the table holds 5"}},
		{name: "a comment opener inside a tag's block holds the page until a comment block after it closes it: the table after that line is read", page: head + c307 + "\n<div>\n<!-- x\n</div>\n\n<!-- closes it -->\n\n" + head + merged + "\n",
			want: []string{"line 12: 11 cells where the table holds 5"}},
		{name: "the line that closes a comment's hold is nobody's: a catalogue row carrying the closing comment names nothing, and the table after it is read", page: head + c307 + "\n<div>\n<!-- x\n</div>\n\n" + c001 + " <!-- z -->\n\n" + head + merged + "\n",
			want: []string{"line 12: 11 cells where the table holds 5"}},
		{name: "a comment opener a list item holds, closed by a line of the item: nothing is held", page: "- <!-- x\n  -->\n\n" + head + merged + "\n",
			want: []string{"line 6: 11 cells where the table holds 5"}},
		{name: "a tag's block a paragraph does not stop: the table it swallows is not read", page: "Some prose.\n<div>\n" + head + merged + "\n",
			want: []string{"line 3: " + fmt.Sprintf(inBlock, 3)}},
		{name: "a raw-text element opened within three spaces of the margin holds its lines until its close, and no further", page: "   <script>\n" + head + merged + "\n</script>\n" + head + merged + "\n",
			want: []string{"line 8: 11 cells where the table holds 5"}},
		{name: "a block-level tag opened within three spaces of the margin holds its lines until a blank line", page: "  <div>\n" + head + merged + "\n\n" + head + merged + "\n",
			want: []string{"line 2: " + fmt.Sprintf(inBlock, 3), "line 8: 11 cells where the table holds 5"}},
		{name: "a tag's block inside a list item holds the item's lines until a blank line", page: "- x\n  <div>\n  | a | b |\n  | - | - |\n\n  | c | d |\n  | - | - |\n  | e | f | g |\n",
			want: []string{"line 3: " + fmt.Sprintf(inBlock, 2), "line 8: 3 cells where the table holds 2"}},

		// A block the item's line opens in its own text, judged on that text.
		{name: "a block-level tag on an item's line holds the item's lines", page: "- <div>\n  | a | b |\n  | - | - |\n  | c | d | e |\n",
			want: []string{"line 2: " + fmt.Sprintf(inBlock, 3)}},
		{name: "a comment on an item's line holds the item's lines", page: "- <!-- x\n  | a | b |\n  | - | - |\n  | c | d | e |\n"},
		{name: "a comment opened and closed on an item's line holds nothing: the table in the item is read, and a defect of it named", page: "- <!-- x -->\n  | a | b |\n  | - | - |\n  | c | d | e |\n",
			want: []string{"line 4: 3 cells where the table holds 2"}},
		{name: "a raw-text element on an item's line holds the item's lines until its close", page: "- <script>\n  | a | b |\n  | - | - |\n  </script>\n\n  | c | d |\n  | - | - |\n  | e | f | g |\n",
			want: []string{"line 8: 3 cells where the table holds 2"}},
		{name: "a complete tag alone on an item's line opens a block there, no paragraph standing above it", page: "- <em>\n  | a | b |\n  | - | - |\n  | c | d | e |\n",
			want: []string{"line 2: " + fmt.Sprintf(inBlock, 3)}},
		{name: "a tag inline in an item's text opens no block: the table glued to the item's paragraph is read", page: "- text <div>\n  | a | b |\n  | - | - |\n"},
		{name: "a blank line ends the block an item's line opened: the table after it, in the item, is read", page: "- <div>\n\n  | a | b |\n  | - | - |\n  | c | d | e |\n",
			want: []string{"line 5: 3 cells where the table holds 2"}},
		{name: "five spaces after the marker make the item's first block code: the tag is its text, and the rows after it code, a merged one included", page: "-     <div>\n      | a | b |\n      | - | - |\n      | c || d |\n"},
		{name: "a block on a nested item's line holds the inner item's lines, a merged row among them", page: "- outer\n  - <div>\n    | a | b |\n    | - | - |\n    | c || d |\n",
			want: []string{"line 3: " + fmt.Sprintf(inBlock, 3)}},
		{name: "a block on an item's line the page indents two spaces, a merged row among the held lines", page: "  - <div>\n    | a | b |\n    | - | - |\n    | c || d |\n",
			want: []string{"line 2: " + fmt.Sprintf(inBlock, 3)}},
		{name: "a block on an ordered item's line", page: "10. <div>\n    | a | b |\n    | - | - |\n",
			want: []string{"line 2: " + fmt.Sprintf(inBlock, 2)}},
		{name: "a block on an item's line a tab follows the marker of", page: "-\t<div>\n    | a | b |\n    | - | - |\n    | c | d | e |\n",
			want: []string{"line 2: " + fmt.Sprintf(inBlock, 3)}},
		{name: "details on an item's line hold the summary line, and a blank line ends the block", page: "- <details>\n  <summary>S</summary>\n\n  | **C001** | error |\n  | - | - |\n  | **C002** | error |\n\n  </details>\n"},
		{name: "an item holds its lines across a blank line: the table after it, four spaces in under a two-digit marker, is read", page: "10. x\n\n    | a | b |\n    | - | - |\n    | c | d | e |\n",
			want: []string{"line 5: 3 cells where the table holds 2"}},
		{name: "five spaces after the marker make the item's first block code; the table after it, in the item, is read", page: "-     <div>\n  | a | b |\n  | - | - |\n  | c | d | e |\n",
			want: []string{"line 4: 3 cells where the table holds 2"}},
		{name: "an item's line indented four spaces is code: its tag opens no block, and the page's table after it is read", page: "    - <div>\n| a | b |\n| - | - |\n| c | d | e |\n",
			want: []string{"line 4: 3 cells where the table holds 2"}},
		{name: "a block on an item's line holds the item's lines until a blank line, and the item ends at the page's margin: the table after it is the page's", page: "- <div>\n\n| a | b |\n| - | - |\n| c | d | e |\n",
			want: []string{"line 5: 3 cells where the table holds 2"}},
		{name: "a processing instruction's lines are its own until its close, a `>` among them notwithstanding", page: head + c307 + "\n<?php\nif (a > b) {}\n" + head + merged + "\n?>\n" + head + c001 + "\n"},
		{name: "a CDATA section's lines are its own until its close, a `>` among them notwithstanding", page: head + c307 + "\n<![CDATA[\nx > y\n" + head + merged + "\n]]>\n" + head + c001 + "\n"},
		// A list item's paragraph, and a blockquote's, continue below the margin: no table opens from them on GitHub.
		{name: "a list item's paragraph continues below its margin: the table-looking lines are the item's text, and each row of them is named as text", page: "- text\n| **C307** | warning | d | c | f |\n| - | - |\n| c || d |\n",
			want: []string{"line 2: a row stands alone — GitHub renders it as text: it stands below a list item's margin, in that paragraph", "line 4: a row stands alone — GitHub renders it as text: it stands below a list item's margin, in that paragraph"}},
		{name: "… an ordered item of two digits, the same", page: "10. text\n| a | b |\n| - | - |\n| c || d |\n",
			want: []string{"line 2: a row stands alone — GitHub renders it as text: it stands below a list item's margin, in that paragraph", "line 4: a row stands alone — GitHub renders it as text: it stands below a list item's margin, in that paragraph"}},
		// … and one cell, where the page's rows' shape names it: a row of that shape is named as text below the margin, be it of one cell.
		{name: "… a lazy line of one cell that heads as the page's rows do is named as text the same", page: "- text\n| **C307** |\n",
			want: []string{"line 2: a row stands alone — GitHub renders it as text: it stands below a list item's margin, in that paragraph: | **C307** |"}},
		{name: "… a blank line ends the lazy paragraph: the delimiter-looking line is text, and the table after the blank line is the page's", page: "- text\n| a | b |\n| - | - |\n\n| a | b |\n| - | - |\n| c | d | e |\n",
			want: []string{"line 2: a row stands alone — GitHub renders it as text: it stands below a list item's margin, in that paragraph", "line 7: 3 cells where the table holds 2 — two rows on one line, or a cell missing"}},
		{name: "… a heading ends it: the table after it is read", page: "- text\n# H\n| a | b |\n| - | - |\n| c | d | e |\n",
			want: []string{"line 5: 3 cells where the table holds 2"}},
		{name: "… a new bullet item ends it, and its own paragraph takes the lines", page: "- text\n- next\n| a | b |\n| - | - |\n| c || d |\n",
			want: []string{"line 3: a row stands alone — GitHub renders it as text: it stands below a list item's margin, in that paragraph", "line 5: a row stands alone — GitHub renders it as text: it stands below a list item's margin, in that paragraph"}},
		{name: "… a header and a delimiter row as the paragraph's last lines open no table either", page: "- text\n| a | b |\n| c | d |\n| - | - |\n",
			want: []string{"line 2: a row stands alone — GitHub renders it as text: it stands below a list item's margin, in that paragraph", "line 3: a row stands alone — GitHub renders it as text: it stands below a list item's margin, in that paragraph"}},
		{name: "a blockquote's paragraph continues below its marker, the same", page: "> q\n| a | b |\n| - | - |\n| c || d |\n",
			want: []string{"line 2: a row stands alone — GitHub renders it as text: it stands below a blockquote's margin, in that paragraph", "line 4: a row stands alone — GitHub renders it as text: it stands below a blockquote's margin, in that paragraph"}},
		{name: "… an empty quote line holds no paragraph: the table under it is read", page: ">\n| a | b |\n| - | - |\n| c | d | e |\n",
			want: []string{"line 4: 3 cells where the table holds 2"}},
		{name: "… a blank line ends it", page: "> q\n\n| a | b |\n| - | - |\n| c | d | e |\n",
			want: []string{"line 5: 3 cells where the table holds 2"}},
		{name: "… a header and a delimiter row without their pipes, the same", page: "- text\na | b\n-- | --\n"},
		{name: "a row of the page's shape on a lazy line is named, and the blank line ends the paragraph: the table after it is read", page: "- text\n| **C307** | warning | d | c | f |\n\n| a | b |\n| - | - |\n| c | d | e |\n",
			want: []string{"line 2: a row stands alone — GitHub renders it as text: it stands below a list item's margin, in that paragraph", "line 6: 3 cells where the table holds 2 — two rows on one line, or a cell missing"}},
		{name: "an ordered marker that starts past one, with a tag in its text, is prose under a paragraph: the table glued to the paragraph is read", page: "Prose.\n10. <div>\n| a | b |\n| - | - |\n| c || d |\n",
			want: []string{"line 5: 3 cells where the table holds 2"}},
		{name: "a `<div>` after an item's text ends the lazy paragraph, and holds the lines after it", page: "- text\n<div>\n| a | b |\n| - | - |\n| c || d |\n",
			want: []string{"line 3: " + fmt.Sprintf(inBlock, 3)}},
		{name: "a complete tag alone after an item's text opens a block: no paragraph stands open at the page's margin", page: "- text\n<em>\n| a | b |\n| - | - |\n| c || d |\n",
			want: []string{"line 3: " + fmt.Sprintf(inBlock, 3)}},
		// A list that interrupts a paragraph: a bullet or an ordered marker starting at one alone.
		{name: "an ordered item that starts past one interrupts no paragraph: its line is prose, and the four-space rows after a blank line are code", page: "Prose.\n10. x\n\n    | a | b |\n    | - | - |\n    | c || d |\n"},
		{name: "a bare marker under prose is a setext underline, no item: the same", page: "Prose.\n-\n\n    | a | b |\n    | - | - |\n    | c || d |\n"},
		{name: "an ordered item starting at one interrupts the paragraph: its table is read", page: "Prose.\n1. x\n\n    | a | b |\n    | - | - |\n    | c | d | e |\n",
			want: []string{"line 6: 3 cells where the table holds 2"}},
		{name: "a bullet interrupts the paragraph: the item's table is read", page: "Prose.\n- x\n\n  | a | b |\n  | - | - |\n  | c | d | e |\n",
			want: []string{"line 6: 3 cells where the table holds 2"}},
		{name: "a marker under prose followed by four-space lines, no blank between: one paragraph, no code, no table", page: "Prose.\n10. x\n    | a | b |\n    | - | - |\n    | c || d |\n", want: []string{"line 3: a row stands alone — no delimiter row follows it, so GitHub renders it as text: a line that is no row cut it from its table, or the delimiter row is missing", "line 4: " + indented}},
		{name: "a setext underline under a header is no delimiter row: a heading on GitHub, and the table-looking lines named as text", page: "| Code | Severity | Description | Cause | Fix |\n-\n| **C307** | warning | d | c | f |\n",
			want: []string{"line 1: " + alone, "line 3: " + alone}},
		{name: "a colon makes it a delimiter row: a one-column table opens without a pipe", page: "Title\n:-\n",
			want: []string{"line 1: a table's header is not a whole row — it starts without a pipe: Title", "line 2: " + notWhole + ": :-"}},
		// A block an item opens ends with the item; a comment alone holds on, as GitHub's sanitizer does.
		{name: "a block an item's line opens ends with the item: the page's table after the dedent is read", page: "- <div>\n  held\n| a | b |\n| - | - |\n| c || d |\n",
			want: []string{"line 5: 3 cells where the table holds 2"}},
		{name: "… a `pre` element, the same", page: "- <pre>\n  x\n| a | b |\n| - | - |\n| c || d |\n",
			want: []string{"line 5: 3 cells where the table holds 2"}},
		{name: "… a comment alone holds on", page: "- <!-- x\n  held\n| a | b |\n| - | - |\n| c || d |\n"},
		{name: "… a processing instruction, like the others", page: "- <?php\n  x\n| a | b |\n| - | - |\n| c || d |\n",
			want: []string{"line 5: 3 cells where the table holds 2"}},
		{name: "… a block opened inside the item's lines, the same", page: "- x\n  <div>\n  held\n| a | b |\n| - | - |\n| c || d |\n",
			want: []string{"line 6: 3 cells where the table holds 2"}},
		{name: "… a `pre` that outlives its item ends at the item; a close tag after the rows holds the lines under it", page: "- <pre>\n  x\n| a | b |\n| - | - |\n| c || d |\n</pre>\n| e | f |\n| - | - |\n| g || h |\n",
			want: []string{"line 5: 3 cells where the table holds 2", "line 7: " + fmt.Sprintf(inBlock, 3)}},
		// A raw-text block ends at the close of any of the four elements; a self-closing one is a complete tag alone.
		{name: "a raw-text block ends at the close of any of the four: `</script>` closes a `pre`", page: "<pre>\n<script>\n</script>\n\n| a | b |\n| - | - |\n| c || d |\n</pre>\n",
			want: []string{"line 7: 3 cells where the table holds 2"}},
		{name: "… `</pre>` closes a `pre` a `<script>` line opened inside", page: "<pre>\n<script>\n</pre>\n\n| a | b |\n| - | - |\n| c || d |\n",
			want: []string{"line 7: 3 cells where the table holds 2"}},
		{name: "… `</textarea>` closes a `style`, no opener inside", page: "<style>\n</textarea>\n\n| a | b |\n| - | - |\n| c || d |\n",
			want: []string{"line 6: 3 cells where the table holds 2"}},
		{name: "… in whatever case: `</PRE>` closes a `script`", page: "<script>\n</PRE>\n\n| a | b |\n| - | - |\n| c || d |\n",
			want: []string{"line 6: 3 cells where the table holds 2"}},
		{name: "a close with text before `>` is none: the block holds on", page: "<pre>\n</pre x>\n\n| a | b |\n| - | - |\n| c || d |\n"},
		{name: "a self-closing `<script/>` is no raw-text element: a complete tag alone, which a blank line ends", page: "<script/>\nhello\n\n| a | b |\n| - | - |\n| c || d |\n",
			want: []string{"line 6: 3 cells where the table holds 2"}},
		{name: "… at the page's start it holds the lines after it until a blank line", page: "<script/>\n| a | b |\n| - | - |\n| c || d |\n",
			want: []string{"line 2: " + fmt.Sprintf(inBlock, 3)}},
		{name: "… after a table's rows it holds the lines after it", page: head + c307 + "\n<script/>\n" + head + "|| **C308** | warning | d | c | f |\n",
			want: []string{"line 5: " + fmt.Sprintf(inBlock, 3)}},
		// A header no delimiter row follows leaves its lines to the paragraph.
		{name: "a header no delimiter row follows is named, and the row under it; a glued table may still open under its lines", page: "| a | b |\n| x | y |\n| c | d |\n| - | - |\n",
			want: []string{"line 1: a row stands alone — no delimiter row follows it, so GitHub renders it as text: a line that is no row cut it from its table, or the delimiter row is missing", "line 2: " + where}},
		{name: "… and without one, the lines are text: named at the header and at the row under it, and no further", page: "| a | b |\n| x | y |\n| c || d |\n",
			want: []string{"line 1: a row stands alone — no delimiter row follows it, so GitHub renders it as text: a line that is no row cut it from its table, or the delimiter row is missing", "line 2: " + where}},
		{name: "a row of an item's table a tab indents to its margin", page: "- | Code | Severity |\n\t|------|----------|\n\t| **C001** | error | extra |\n",
			want: []string{"line 3: 3 cells where the table holds 2"}},
		{name: "rows of an item's table two tabs indent six past its margin are the item's paragraph text on GitHub: no table, and the lines named as text", page: "- | Code | Severity |\n  \t\t|------|----------|\n  \t\t| **C001** | error | extra |\n", want: []string{"line 1: a row stands alone — no delimiter row follows it, so GitHub renders it as text: a line that is no row cut it from its table, or the delimiter row is missing", "line 2: " + indented}},
		{name: "a row of an item's table two spaces and a tab indent two past its margin", page: "- | Code | Severity |\n  \t|------|----------|\n  \t| **C001** | error | extra |\n",
			want: []string{"line 3: 3 cells where the table holds 2"}},
		{name: "a block on a nested item's line holds the inner item's lines until a blank line; the table after it, in the item, is read", page: "10. outer\n    - <div>\n\n        | a | b |\n        | - | - |\n        | c | d | e |\n",
			want: []string{"line 6: 3 cells where the table holds 2"}},
		{name: "a processing instruction closed on an item's line holds nothing: the table in the item is read", page: "- <?x?>\n  | a | b |\n  | - | - |\n  | c | d | e |\n",
			want: []string{"line 4: 3 cells where the table holds 2"}},
		{name: "a tag whose name begins as a raw-text element's does, and ends otherwise, is a block of another type: a blank line ends it", page: head + c307 + "\n<textarea-x>\n" + head + c001 + "\n\n" + head + merged + "\n",
			want: []string{"line 5: " + fmt.Sprintf(inBlock, 3), "line 11: 11 cells where the table holds 5"}},
		{name: "a raw-text element indented four spaces is code: it opens no block, and the page's table after it is read", page: "    <script>\n| a | b |\n| - | - |\n| c | d | e |\n",
			want: []string{"line 4: 3 cells where the table holds 2"}},
		{name: "a heading after the rows ends the table and holds nothing: the table after it is read", page: head + c001 + "\n# Title\n" + head + merged + "\n",
			want: []string{"line 7: 11 cells where the table holds 5"}},
		{name: "a self-closing block-level tag under a header interrupts it: the delimiter row is the block's", page: "| a | b |\n<div/>\n| - | - |\n| c | d |\n",
			want: []string{"line 1: " + alone, "line 3: " + fmt.Sprintf(inBlock, 2)}},
		{name: "a self-closing closing tag under a header, the same", page: "| a | b |\n</div/>\n| - | - |\n| c | d |\n",
			want: []string{"line 1: " + alone, "line 3: " + fmt.Sprintf(inBlock, 2)}},
		{name: "a complete tag alone after a blank line opens a block: the table it swallows is not read", page: "| a | b |\n| - | - |\n| **C001** | error |\n" + "\n<em>\n" + "| a | b |\n| - | - |\n| **C002** | error | extra |\n",
			want: []string{"line 6: " + fmt.Sprintf(inBlock, 3)}},
		{name: "… at the page's start", page: "<em>\n" + "| a | b |\n| - | - |\n| **C002** | error | extra |\n",
			want: []string{"line 2: " + fmt.Sprintf(inBlock, 3)}},
		{name: "… after a heading", page: "# T\n\n<em>\n" + "| a | b |\n| - | - |\n| **C002** | error | extra |\n",
			want: []string{"line 4: " + fmt.Sprintf(inBlock, 3)}},
		{name: "… after a fence", page: "```\nx\n```\n\n<em>\n" + "| a | b |\n| - | - |\n| **C002** | error | extra |\n",
			want: []string{"line 6: " + fmt.Sprintf(inBlock, 3)}},
		{name: "… after an item's table", page: "- | a | b |\n  | - | - |\n\n<em>\n" + "| a | b |\n| - | - |\n| **C002** | error | extra |\n",
			want: []string{"line 5: " + fmt.Sprintf(inBlock, 3)}},
		{name: "a `<br/>` alone after a blank line, the same", page: "| a | b |\n| - | - |\n| **C001** | error |\n" + "\n<br/>\n" + "| a | b |\n| - | - |\n| **C002** | error | extra |\n",
			want: []string{"line 6: " + fmt.Sprintf(inBlock, 3)}},
		{name: "the blank line ends the block a tag alone opened: the table after it is read", page: "<em>\n\n" + "| a | b |\n| - | - |\n| **C002** | error | extra |\n",
			want: []string{"line 5: 3 cells where the table holds 2"}},
		{name: "a complete tag alone under a line of prose is prose: the table glued to the paragraph is read", page: "Prose.\n<em>\n" + "| a | b |\n| - | - |\n| **C002** | error | extra |\n",
			want: []string{"line 5: 3 cells where the table holds 2"}},
		{name: "sibling items each holding a table: a defect of the second is named", page: "- | a | b |\n  | - | - |\n- | **C001** | error |\n  | - | - |\n  | e | f | g |\n",
			want: []string{"line 5: 3 cells where the table holds 2"}},
		{name: "an empty item's line sets a margin one past its marker", page: "-\n  | a | b |\n  | - | - |\n  | **C002** | error | extra |\n",
			want: []string{"line 4: 3 cells where the table holds 2"}},
		{name: "an item ending in the middle of its table: the row at the page's margin stands alone", page: "- | a | b |\n  | - | - |\n  | **C001** | error |\n| e | f |\n",
			want: []string{"line 4: " + alone}},
		{name: "… and a line indented as code after that row is the paragraph's", page: "- | a | b |\n  | - | - |\n| e | f |\n    | g | h |\n",
			want: []string{"line 3: a row stands alone — no delimiter row follows it, so GitHub renders it as text: a line that is no row cut it from its table, or the delimiter row is missing", "line 4: " + indented}},
		{name: "after a row that repeats the header's text, a complete tag alone opens a block: the delimiter row under it is the block's", page: head + c307 + "\n" + c307 + "\n<em>\n|------|----------|-------------|-------|-----|\n",
			want: []string{"line 6: " + inBlockRow}},
		{name: "a complete tag alone under a header is prose, no paragraph standing closed: the delimiter row after it stands alone", page: "| Code | Severity | Description | Cause | Fix |\n<em>\n|------|----------|-------------|-------|-----|\n",
			want: []string{"line 1: " + alone, "line 3: " + alone}},
		{name: "a tag CommonMark's grammar refuses, alone after the rows: a row of the table on GitHub", page: head + c307 + "\n<x a=\"1>b>\n" + c001 + "\n",
			want: []string{"line 4: a line that is no row stands inside the table"}},
		{name: "a comment closed and left open again on its line holds the lines after it, as GitHub's page shows", page: "<!-- a --> text <!-- b\n" + head + merged + "\n"},
		{name: "a header glued to the line that closes a comment: the delimiter-looking row under it has no header of its own", page: "<!-- c --> | Code | Severity | Description | Cause | Fix |\n|------|----------|-------------|-------|-----|\n" + c307 + "\n",
			want: []string{"line 3: a row stands under a delimiter row that has no header of its own — the header was lost above it, or glued to the line before"}},

		// A table whose header and delimiter row both begin without a pipe.
		{name: "a header and a delimiter row that begin without a pipe: GitHub reads a table, and both rows are named", page: "Code | Severity | Description | Cause | Fix\n--- | --- | --- | --- | ---\n" + c307 + "\n",
			want: []string{"line 1: a table's header is not a whole row — it starts without a pipe: Code | Severity | Description | Cause | Fix", "line 2: a row that is not whole — it starts or ends without a pipe: --- | --- | --- | --- | ---"}},
		{name: "a delimiter row a cell short under a header without its pipe: no table, and the row after it stands alone", page: "Code | Severity | Description\n--- | ---\n| **C307** | warning | d |\n",
			want: []string{"line 3: " + noHeader}},
		{name: "a delimiter row a dash opens is a list item's line: the row below the page's margin is the item's text, and a row of the page's shape is named", page: "Code | Severity\n- | -\n| **C307** | warning |\n",
			want: []string{"line 3: a row stands alone — GitHub renders it as text: it stands below a list item's margin, in that paragraph"}},

		// A one-column table, and a line of prose that begins with a pipe.
		{name: "two lines of prose that begin with a pipe, one cell each", page: "| x\n| y\n\nProse.\n"},
		{name: "a one-column table opens on its delimiter row, and a row's overflow is dropped", page: "| **C307** |\n| --- |\n| **C308** | warning |\n",
			want: []string{"line 3: 2 cells where the table holds 1"}},

		// A table a list item holds.
		{name: "an item whose line holds a header without its opening pipe", page: "- Code | Severity | Description | Cause | Fix\n  --- | --- | --- | --- | ---\n  " + c307 + "\n",
			want: []string{"line 1: a table's header is not a whole row — it starts without a pipe: Code | Severity | Description | Cause | Fix", "line 2: a row that is not whole — it starts or ends without a pipe: --- | --- | --- | --- | ---"}},
		{name: "a table an ordered item of two digits holds, its header on the item's line, its rows four spaces in", page: "10. | Code | Severity | Description | Cause | Fix |\n    |------|----------|-------------|-------|-----|\n    " + c307 + "\n"},
		{name: "… a defect of it is named", page: "10. | Code | Severity | Description | Cause | Fix |\n    |------|----------|-------------|-------|-----|\n    " + merged + "\n",
			want: []string{"line 3: 11 cells where the table holds 5"}},
		{name: "a table an item opened by a tab holds", page: "-\t| Code | Severity | Description | Cause | Fix |\n    |------|----------|-------------|-------|-----|\n    " + merged + "\n",
			want: []string{"line 3: 11 cells where the table holds 5"}},
		{name: "a table a nested item holds", page: "- outer\n  - inner\n    | Code | Severity |\n    |------|----------|\n    | **C001** | error |\n    | **C002** | error | extra |\n",
			want: []string{"line 6: 3 cells where the table holds 2"}},
		{name: "a table a plain item holds, four spaces in under a two-digit marker", page: "10. Title:\n\n    | Code | Severity | Description | Cause | Fix |\n    |------|----------|-------------|-------|-----|\n    " + c307 + "\n"},
		{name: "a row of an item's table standing further in than the rest, within three spaces of the item's margin", page: "- | Code | Severity |\n  |------|----------|\n  | **C001** | error |\n     | **C002** | error | extra |\n",
			want: []string{"line 4: 3 cells where the table holds 2"}},
		{name: "the item's rows past three spaces of its margin are the item's paragraph text on GitHub: no table, and the lines named as text", page: "- | Code | Severity | Description | Cause | Fix |\n      |------|----------|-------------|-------|-----|\n      " + merged + "\n", want: []string{"line 1: a row stands alone — no delimiter row follows it, so GitHub renders it as text: a line that is no row cut it from its table, or the delimiter row is missing", "line 2: " + indented}},
		{name: "the item's rows at the page's margin are not its table: the header on the item's line stands alone, and the row under the delimiter-looking one is the item's text", page: "10. | Code | Severity | Description | Cause | Fix |\n|------|----------|-------------|-------|-----|\n" + c307 + "\n",
			want: []string{"line 1: a row stands alone — no delimiter row follows it, so GitHub renders it as text: a line that is no row cut it from its table, or the delimiter row is missing", "line 3: a row stands alone — GitHub renders it as text: it stands below a list item's margin, in that paragraph"}},

		// A raw-text element holds its lines, blank lines included.
		{name: "a pre element holds a blank line and the rows under it", page: "<pre>\n\n" + head + merged + "\n</pre>\n"},
		{name: "a pre element's lines are nobody's; the table after its close is read", page: "<pre>\n" + head + merged + "\n</pre>\n\n" + head + merged + "\n",
			want: []string{"line 9: 11 cells where the table holds 5"}},
		{name: "a pre element opened and closed on one line holds nothing: the table after it is read", page: "<pre>x</pre>\n" + head + merged + "\n",
			want: []string{"line 4: 11 cells where the table holds 5"}},
		{name: "a script element holds its rows; the table after is read", page: "<script>\n" + head + merged + "\n</script>\n\n" + head + c001 + "\n"},
		{name: "a raw-text element's close is read in any case, and its closing line is the block's", page: "<TEXTAREA>\n" + head + merged + "\n</TeXtArEa> | a | b |\n| - | - |\n",
			want: []string{"line 6: " + alone}},
		{name: "a pre element never closed holds the rest of the page", page: "<pre>\n" + head + merged + "\n"},
		{name: "a table a list item holds within three spaces of the margin, its header on the item's line, a defect of it named before the item ends", page: "- | Code | Severity | Description | Cause | Fix |\n  |------|----------|-------------|-------|-----|\n  " + merged + "\n\nafter\n",
			want: []string{"line 3: 11 cells where the table holds 5"}},
		{name: "a table a list item holds: a defect of it is named", page: "- | Code | Severity | Description | Cause | Fix |\n  |------|----------|-------------|-------|-----|\n  " + merged + "\n",
			want: []string{"line 3: 11 cells where the table holds 5"}},

		{name: "a page that ends on a delimiter row, without its newline", page: "x\n\n| - | - |",
			want: []string{"line 3: " + alone}},
		{name: "a delimiter-looking row is a row: its cells are counted", page: head + "| - | - |\n",
			want: []string{"line 3: 2 cells where the table holds 5"}},
		{name: "a row of the page's shape inside an item of four columns, without the pipe it opens with", page: "10. text\n    " + strings.TrimPrefix(c001, "| ") + "\n",
			want: []string{"line 2: a row outside every table, without the pipe it opens with"}},
		{name: "a row of the page's shape outside every table, four columns into the page, is code and names nothing", page: "text\n\n    " + strings.TrimPrefix(c001, "| ") + "\n"},
		{name: "a byte-order mark before a row names the mark alone", page: "x\n\n\ufeff| a | b |\n| c | d |\n",
			want: []string{"line 3: " + mark, "line 4: " + alone}},
		{name: "a tab-indented row under a pipe-led line, at an item's margin of four columns, is a paragraph's text", page: "10. x\n\n\t| a | b |\n\t| c | d |\n",
			want: []string{"line 3: " + alone, "line 4: " + where}},
		{name: "a lazy row below a footnote definition's margin", page: "x[^1]\n\n[^1]: text\n" + c001 + "\n",
			want: []string{"line 4: a row stands alone — GitHub renders it as text: it stands below a footnote definition's margin"}},

		// The paragraph a row stands in is the one its lines share: a pipe-led line
		// of another paragraph — an item's, a quote's, a footnote definition's —
		// is neither the header above it nor the first of its run.
		{name: "a lazy line of one cell that begins with a pipe is prose, and names nothing", page: "> x\n| a |\n\n| b | c |\n| - | - |\n"},
		{name: "a row over a pipe-led line of another paragraph stands alone, not under a lost header", page: "x\n-  | a | b\n    [^1]: | c | d |\n",
			want: []string{"line 2: " + alone, "line 3: " + alone}},
		{name: "… the other paragraph a quote's", page: "x\n-  | a | b\n>  | c | d |\n",
			want: []string{"line 2: " + alone, "line 3: " + alone}},
		{name: "… under a pipe-led line of another paragraph, a row is still the second of its run", page: "| x | y |\n> | a\n> | b | c |\n",
			want: []string{"line 1: " + alone, "line 3: " + where}},
		{name: "… each item's paragraph its own: a row under a one-celled line stands alone", page: "| x | y |\n- | a\n- | b | c |\n",
			want: []string{"line 1: " + alone, "line 3: " + alone}},
		{name: "a delimiter-looking line a pipe-led row of another paragraph follows is a row without its header", page: "| - | -\n- | a | b |\n",
			want: []string{"line 1: " + alone, "line 2: " + alone}},
		{name: "… followed by the prose of its own paragraph, the same", page: "| - | -\nx y\n",
			want: []string{"line 1: " + alone}},

		// What is no page of tables: front matter, code.
		{name: "a front matter block is not read", page: "---\ntitle: | not a row\nowner: | nor this\n---\n\n" + head + c001 + "\n"},
		{name: "a row-shaped line inside a front matter block is no row", page: "---\ntitle: x\n| a | b |\n---\n\nIntro.\n"},
		{name: "rows inside a front matter block are no rows", page: "---\n| a | b |\n|---|---|\n| **C001** | error |\n---\n\n"},
		{name: "a page whose lines end on a carriage return alone", page: strings.ReplaceAll(head+c001+"\n", "\n", "\r")},
		{name: "a fence a list item holds", page: "- an item\n\n  ```sh\n  | jq .x \" \\\n  ```\n\n" + head + c001 + "\n"},
		{name: "a fence a quote holds", page: "> a quote\n>\n> ```\n> | x |\n> ```\n\n" + head + c001 + "\n"},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			problems := TableShapeProblems(tc.page, catalogue)
			if len(problems) != len(tc.want) {
				t.Fatalf("%d problems, want %d: %q", len(problems), len(tc.want), problems)
			}
			for i, want := range tc.want {
				if !strings.HasPrefix(problems[i], want) {
					t.Errorf("problem %d is not said as read: want it to start %q, got %q", i+1, want, problems[i])
				}
			}
		})
	}
}

// TestATwinIsNamedByItsCells: a second table's header is the first's cells,
// whatever the spacing of the pipes — GitHub renders `|a|b|` where the first
// table's header reads `| a | b |` —, and the shape of the tables alone names
// it (#4690, the seventh round).
func TestATwinIsNamedByItsCells(t *testing.T) {
	t.Parallel()
	want := "line 3: a table begins where the one above has not ended"
	problems := TableShapeProblems("| a | b |\n| --- | --- |\n|a|b|\n| --- | --- |\n| x | y |\n", Rows{})
	if len(problems) != 1 || !strings.HasPrefix(problems[0], want) {
		t.Errorf("got %q, want %q alone", problems, want)
	}
}

// TestNoRowShapeAsked: the zero Rows holds the tables to their shape alone.
func TestNoRowShapeAsked(t *testing.T) {
	t.Parallel()
	const head = "| Code | Severity | Description | Cause | Fix |\n|------|----------|-------------|-------|-----|\n"
	for name, page := range map[string]string{
		"a row that heads otherwise than the others":               head + "| C001 | error | d | c | f |\n",
		"the header's text again as a row, no delimiter row after": head + "| **C001** | error | d | c | f |\n| Code | Severity | Description | Cause | Fix |\n",
		"a lazy line is nothing to the shape alone":                "- text\nmore\n",
	} {
		if problems := TableShapeProblems(page, Rows{}); len(problems) > 0 {
			t.Errorf("%s: the shape of the tables alone names %q", name, problems)
		}
	}
}

// TestALineIsNamedOnce holds the invariant the order the problems come in
// rests on: a line is named once. Each is "line N: …", in the order of the
// lines, and two of one line would stand in an order no sort promises. The
// passes that judge a line hand it on — a marked line has the mark's story
// alone, a table's rows are the table's alone —, and this says so of every
// page of the port's corpus, under the shape of the tables alone.
func TestALineIsNamedOnce(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile("../mdcode/testdata/blocks/pages.json")
	if err != nil {
		t.Fatal(err)
	}
	var pages []struct{ Name, Text string }
	if err := json.Unmarshal(data, &pages); err != nil {
		t.Fatal(err)
	}
	if len(pages) < 3000 {
		t.Fatalf("the corpus is gone: %d pages", len(pages))
	}
	named := regexp.MustCompile(`^line (\d+): `)
	for _, pg := range pages {
		seen := map[string]bool{}
		for _, problem := range TableShapeProblems(pg.Text, Rows{}) {
			m := named.FindStringSubmatch(problem)
			if m == nil {
				t.Errorf("%s: a problem names no line: %q", pg.Name, problem)
				continue
			}
			if seen[m[1]] {
				t.Errorf("%s: line %s is named twice: %q", pg.Name, m[1], problem)
			}
			seen[m[1]] = true
		}
	}
}

// TestARowAnHTMLBlockHolds: a table written under a tag with no blank line between
// — a block-level one, or a complete tag alone on its line — is the HTML block's on
// GitHub, its lines the block's text, and no table is read there (#4774). Each page
// here was rendered on GitHub's markdown endpoint when this was written: as many
// tables as GitHub rendered are read, and the shape names what that rendering shows
// — a pipe-led line of two cells or more in a block of the sixth or seventh type, a
// run of them once, at its first. The first five types name nothing: no table renders
// in any of them, and none is written to hold one — a comment renders nothing at all,
// a pre shows its lines as they stand, a script is shown as text.
func TestARowAnHTMLBlockHolds(t *testing.T) {
	t.Parallel()
	three := fmt.Sprintf(inBlock, 3)
	for _, tc := range []struct {
		name   string
		page   string
		tables int // the tables GitHub rendered
		want   []string
	}{
		// Swallowed: the rows are the block's text.
		{name: "under details and a summary", page: "<details>\n<summary>S</summary>\n| a | b |\n| - | - |\n| c | d |\n</details>\n", want: []string{"line 3: " + three}},
		{name: "under a div", page: "<div>\n| a | b |\n| - | - |\n| c | d |\n</div>\n", want: []string{"line 2: " + three}},
		{name: "under a tag of the seventh type, the page's first line", page: "<x>\n| a | b |\n| - | - |\n| c | d |\n", want: []string{"line 2: " + three}},
		{name: "under a paragraph: the sixth type ends it", page: "text\n<details>\n| a | b |\n| - | - |\n| c | d |\n", want: []string{"line 3: " + three}},
		{name: "under a quote's marker", page: "> <details>\n> | a | b |\n> | - | - |\n> | c | d |\n", want: []string{"line 2: " + three}},
		{name: "under a list item's margin", page: "- <details>\n  | a | b |\n  | - | - |\n  | c | d |\n", want: []string{"line 2: " + three}},
		{name: "two runs, each named at its first line", page: "<div>\n| a | b |\ntext\n| c | d |\n</div>\n", want: []string{"line 2: " + inBlockRow, "line 4: " + inBlockRow}},
		{name: "two runs a tag line parts, the same", page: "<div>\n| a | b |\n<span>x</span>\n| c | d |\n</div>\n", want: []string{"line 2: " + inBlockRow, "line 4: " + inBlockRow}},
		{name: "a table, then a div, then a table: the first is a table's, the second the block's", page: "| a | b |\n| - | - |\n| c | d |\n<div>\n| e | f |\n| - | - |\n| g | h |\n",
			tables: 1, want: []string{"line 5: " + three}},

		// Read as tables: a blank line ended the block.
		{name: "a blank line before the table and after it", page: "<details>\n<summary>S</summary>\n\n| a | b |\n| - | - |\n| c | d |\n\n</details>\n", tables: 1},
		{name: "a blank line before the table; the closing tag stands after its rows", page: "<details>\n\n| a | b |\n| - | - |\n| c | d |\n</details>\n", tables: 1},
		{name: "a tag of the seventh type under a paragraph opens no block", page: "p\n<x>\n| a | b |\n| - | - |\n| c | d |\n", tables: 1},
		{name: "a declaration ends on its own line", page: "<!DOCTYPE html>\n| a | b |\n| - | - |\n| c | d |\n", tables: 1},
		{name: "the sixth type under a paragraph, a blank line, the table", page: "text\n<details>\n\n| a | b |\n| - | - |\n| c | d |\n", tables: 1},
		{name: "two tables around a div", page: "| a | b |\n| - | - |\n| c | d |\n\n<div align=\"center\">\n\n| e | f |\n| - | - |\n| g | h |\n", tables: 2},
		{name: "two tables inside details, a blank line around each", page: "<details>\n\n| a | b |\n| - | - |\n| c | d |\n\n| e | f |\n| - | - |\n| g | h |\n\n</details>\n", tables: 2},

		// Rendering no table, and written to hold none: the first five types.
		{name: "a script", page: "<script>\n| a | b |\n| - | - |\n| c | d |\n</script>\n"},
		{name: "a pre", page: "<pre>\n| a | b |\n| - | - |\n| c | d |\n</pre>\n"},
		{name: "a comment", page: "<!--\n| a | b |\n| - | - |\n| c | d |\n-->\n"},
		{name: "a processing instruction", page: "<?x\n| a | b |\n| - | - |\n| c | d |\n?>\n"},

		// A div's text that is no row.
		{name: "a line of one cell is prose that begins with a pipe", page: "<div>\n| a\n</div>\n"},
		{name: "a text holding a pipe, not beginning with one", page: "<div>\na | b\n</div>\n"},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, tables := mdcode.ReadBlocks(tc.page); len(tables) != tc.tables {
				t.Errorf("%d tables read, GitHub rendered %d", len(tables), tc.tables)
			}
			problems := TableShapeProblems(tc.page, Rows{})
			if len(problems) != len(tc.want) {
				t.Fatalf("%d problems, want %d: %q", len(problems), len(tc.want), problems)
			}
			for i, want := range tc.want {
				if !strings.HasPrefix(problems[i], want) {
					t.Errorf("problem %d is not said as read: want it to start %q, got %q", i+1, want, problems[i])
				}
			}
		})
	}
}
