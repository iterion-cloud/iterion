package repomap

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// The masking follows CommonMark (#3991): what renders as a link, a field or
// an autolink is read as one, and what renders as code is text. Each row is
// one note after a relation's targets, isolated in an otherwise well-formed
// record; a record link CommonMark renders is refused, one a code span
// quotes, or one that resolves outside docs/adr, reads. The readings were
// held to micromark 4.0.2, CommonMark's JavaScript reference.

// amendsTail is a record amending 003-c, its relation line closed by the
// given note, and the record it amends.
func amendsTail(tail string) map[string]string {
	return map[string]string{
		"docs/adr/002-b.md": "# ADR-002\n\n- **Status**: Accepted\n- **Amends**: [ADR-003](003-c.md)" + tail + "\n" + adrSection,
		"docs/adr/003-c.md": "# ADR-003\n\n- **Status**: Accepted\n- **Amended by**: [ADR-002](002-b.md)\n" + adrSection,
	}
}

func TestARecordLinkIsReadAsCommonMarkRendersIt(t *testing.T) {
	for _, tc := range []struct{ name, tail string }{
		{"a backtick closing a code span inside a would-be tag", " — <n `x>` [ADR-077](077-nope.md) `y`"},
		{"a tag whose quoted attribute holds `>`, then a link", ` — <a title="x>y">t</a> [ADR-077](077-nope.md)`},
		{"a closing tag, then a link", " — </a> [ADR-077](077-nope.md)"},
		{"a backslash in a destination does not close it early: a link, then a stray backtick", " — [t](a\\)b`) [ADR-077](077-nope.md) `c"},
		{"a backslash in a link title does not close it early: a link, then a stray backtick", " — [t](a \"x\\\"y`\") [ADR-077](077-nope.md) `z"},
		{"a comment holding a backtick, then a link and a stray backtick", " — <!-- x` --> [ADR-077](077-nope.md) `y"},
		{"a declaration holding a backtick, then a link and a stray backtick", " — <!DOCTYPE x`y> [ADR-077](077-nope.md) `z"},
		{"a processing instruction holding a backtick, then a link and a stray backtick", " — <?php x`y?> [ADR-077](077-nope.md) `z"},
		{"a CDATA section holding a backtick, then a link and a stray backtick", " — <![CDATA[x`y]]> [ADR-077](077-nope.md) `z"},
		{"a URI autolink holding a backtick, then a link and a stray backtick", " — <http://example.com/`x> [ADR-077](077-nope.md) `z"},
		{"an email autolink holding a backtick, then a link and a stray backtick", " — <a`b@example.com> [ADR-077](077-nope.md) `z"},
		{"text in parentheses that is no link, then a link", " — [1] (see x) [ADR-077](077-nope.md)"},
		{"an angle destination holding spaces and a backtick, then a link", " — [t](<a b `c` d>) [ADR-077](077-nope.md)"},
		{"an unquoted attribute value holding a backtick is no tag: the link renders", " — <a title=x`y>`[ADR-077](077-nope.md)`"},
		{"a closing tag holding a backtick is no tag", " — </a `x>`[ADR-077](077-nope.md)`"},
		{"a slash followed by a space is no tag", " — <a/ `x>`[ADR-077](077-nope.md)`"},
		{"dot segments before a record file name", " — [x](././004-d.md)"},
		{"a dot segment through adr", " — [x](docs/adr/./004-d.md)"},
		{"a dot segment through adr and back", " — [x](docs/x/../adr/004-d.md)"},
		{"a dot segment after the last adr directory, landing back in it", " — [x](adr/./../004-d.md)"},
		{"dot segments above adr, landing back in it", " — [x](adr/../004-d.md)"},
		{"dot segments above the repository, landing back in docs/adr", " — [x](../../docs/adr/004-d.md)"},
		{"dot segments in a root-relative path", " — [x](/docs/adr/x/../004-d.md)"},
		{"a path through adr, read from the record's directory or the root's", " — [x](docs/adr/004-d.md)"},
		{"dot segments in a URL", " — [x](https://github.com/iterion-cloud/iterion/blob/main/./docs/adr/004-d.md)"},
		{"a dot segment in a URL after its last adr directory, landing back in it", " — [x](https://github.com/iterion-cloud/iterion/blob/main/docs/adr/adr/../004-d.md)"},
		{"an angle destination whose `>` is escaped", " — [t](<a\\>b`>) [ADR-077](077-nope.md) `z"},
		{"a URL whose dot segments climb above the host and land back in it", " — [x](https://github.com/../iterion-cloud/iterion/blob/main/docs/adr/004-d.md)"},
		{"a URL written with two slashes", " — [x](//github.com/iterion-cloud/iterion/blob/main/docs/adr/004-d.md)"},
		{"a stray backtick, then a link: the run has no closer in the paragraph and is literal", " — it's `done and [ADR-077](077-nope.md)"},
		{"a link inside a would-be destination of another: the inner link renders", " — [a](b[c](004-d.md) and more"},
		{"a thematic break below ends the paragraph: the stray backtick closes nothing", " — see `the plan [ADR-077](077-nope.md)\n***\n` done"},
		{"a blockquote below ends the paragraph", " — see `the plan [ADR-077](077-nope.md)\n> quoted\n` done"},
		{"an ordered item below ends the paragraph", " — see `the plan [ADR-077](077-nope.md)\n1. done\n` done"},
		{"a `+` item below ends the paragraph", " — see `the plan [ADR-077](077-nope.md)\n+ done\n` done"},
		{"an item nested under the bullet ends the paragraph", " — see `the plan [ADR-077](077-nope.md)\n  - done\n` done"},
		{"an item nested deeper under the bullet ends the paragraph", " — see `the plan [ADR-077](077-nope.md)\n    - done\n` done"},
		{"a blockquote nested under the bullet ends the paragraph", " — see `the plan [ADR-077](077-nope.md)\n    > quoted\n` done"},
		{"a setext underline under the bullet ends the paragraph", " — see `the plan [ADR-077](077-nope.md)\n  ---\n` done"},
		{"an HTML block below ends the paragraph", " — see `the plan [ADR-077](077-nope.md)\n<div>\n` done"},
		{"a comment block below ends the paragraph", " — see `the plan [ADR-077](077-nope.md)\n<!-- c -->\n` done"},
		{"a closing tag alone on its line below ends the paragraph", " — see `the plan [ADR-077](077-nope.md)\n</div>\n` done"},
		{"a tag alone on a lazy line below ends the paragraph", " — see `the plan [ADR-077](077-nope.md)\n<span>\n` done"},
		{"a fence below ends the paragraph", " — see `the plan [ADR-077](077-nope.md)\n```\ncode\n```\n` done"},
		{"a backtick inside a link's title opens no span: the link after it renders", " — [t](a \"x`\") ` [ADR-077](077-nope.md)"},
		{"a link inside the text of another renders literal; a link after it renders", " — [a [b](c)](004-d.md) [x](004-d.md)"},
		{"a link around an image: the outer link renders", " — [a ![x](y)](004-d.md)"},
		{"an image whose `!` follows an escaped backslash: the link around it renders", " — [a \\\\![x](y)](004-d.md)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := docsPages{}.Extract(writeDocsTree(t, amendsTail(tc.tail)))
			if err == nil || !strings.Contains(err.Error(), "docs/adr/002-b.md:4: Amends names a record after its targets") {
				t.Fatalf("a record link CommonMark renders went unchecked: %v", err)
			}
		})
	}
	for _, tc := range []struct{ name, tail string }{
		{"a tag CommonMark refuses holds a code span", " — <id from `[x](004-d.md)`>"},
		{"a tag whose quoted attribute holds `>`, then a code span", " — <a title=\"x>y\">t</a> `[x](004-d.md)`"},
		{"a tag whose quoted attribute holds `>` and a backtick, then a code span", " — <a title=\"x>y`z\">`[x](004-d.md)`"},
		{"a self-closing tag whose quoted attribute holds a backtick, then a code span", " — <a title=\"x`y\"/>`[x](004-d.md)`"},
		{"a comment holding a backtick, then a code span", " — <!-- x`y --> `[x](004-d.md)`"},
		{"a comment whose text holds two hyphens is no comment, per CommonMark: its backticks open a span", " — <!-- a -- `[x](004-d.md)` b -->"},
		{"a declaration holding a backtick, then a code span", " — <!DOCTYPE x`y> `[x](004-d.md)`"},
		{"a processing instruction holding a backtick, then a code span", " — <?php x`y?> `[x](004-d.md)`"},
		{"a CDATA section holding a backtick, then a code span", " — <![CDATA[x`y]]> `[x](004-d.md)`"},
		{"a URI autolink holding a backtick, then a code span", " — <http://example.com/`x> `[x](004-d.md)`"},
		{"an email autolink holding a backtick, then a code span", " — <a`b@example.com> `[x](004-d.md)`"},
		{"text in parentheses that is no link holds a code span", " — [1] (see `[x](004-d.md)`)"},
		{"a destination whose balanced parentheses hold a backtick, then a code span", " — [n](x_(y).md`z) `[x](004-d.md)`"},
		{"a destination whose title holds an escaped quote and a backtick, then a code span", " — [t](a \"x\\\"y`\") `[x](004-d.md)`"},
		{"a `../` leaving docs/adr", " — [x](../004-d.md)"},
		{"a `../` leaving docs/adr through adr", " — [x](docs/adr/../004-d.md)"},
		{"a `../` leaving docs/adr after a dot segment", " — [x](docs/adr/./../004-d.md)"},
		{"a URL whose dot segments leave the adr directory", " — [x](https://github.com/iterion-cloud/iterion/blob/main/docs/adr/../004-d.md)"},
		{"a backslash before a space escapes nothing: the destination ends there, and the span swallows the link", " — [t](a\\ `) [ADR-077](077-nope.md) `z"},
		{"a destination spelled as a scheme of its own goes nowhere near the repository", " — [x](a:b/adr/004-d.md)"},
		{"a comment whose text holds two hyphens is no comment, per the specification — cmark's and GitHub's rule; micromark reads it laxly", " — <!-- a -- x` --> [ADR-077](077-nope.md) `y"},
		{"a tag alone on an indented line is text of the paragraph: the span runs through it", " — see `the plan [ADR-077](077-nope.md)\n  <span>\n  ` done"},
		{"a tag followed by text is text of the paragraph", " — see `the plan [ADR-077](077-nope.md)\n  <b>and</b>\n  ` done"},
		{"an indented tag whose quoted attribute holds `>` is text of the paragraph", " — see `the plan [ADR-077](077-nope.md)\n  <span title=\"x>y\">\n  ` done"},
		{"a setext underline on a lazy line is text of the paragraph", " — see `the plan [ADR-077](077-nope.md)\n===\n` done"},
		{"`-x` is no list item", " — see `the plan [ADR-077](077-nope.md)\n-x\n` done"},
		{"`1.x` is no list item", " — see `the plan [ADR-077](077-nope.md)\n1.x\n` done"},
		{"`<5 items` is no tag", " — see `the plan [ADR-077](077-nope.md)\n<5 items\n` done"},
		{"a comment spanning the paragraph's lines quotes the link", " — see <!-- a\n[ADR-077](077-nope.md)\n--> done"},
		{"a record link written in a link's title is no link", " — [t](a \"see [ADR-077](077-nope.md)\")"},
		{"a link's title may span lines", " — [t](a \"see\n[ADR-077](077-nope.md)\")"},
		{"a backslash in a title escapes its quote and a backslash alone", " — [t](a 'x\\ y [ADR-077](077-nope.md)')"},
		{"a backslash before a line ending in a title is literal", " — [t](a \"x\\\n[ADR-077](077-nope.md)\")"},
		{"a parenthesised title ends at its first parenthesis", " — [t](a (x\\ y [ADR-077](077-nope.md)))"},
		{"a truncated link renders literal", " — [ADR-077](077-nope.md"},
		{"a link whose title never closes renders literal", " — [x](004-d.md \"t\""},
		{"an angle destination never closed renders literal", " — [x](<004-d.md"},
		{"a link inside the text of another: the outer one renders literal", " — [a [b](c)](004-d.md)"},
		{"a destination holding a bracket and balanced parentheses is the href", " — [a](b[c](004-d.md))"},
		{"an escaped `!` opens a link, not an image: the inner link wins and the outer renders literal", " — [a \\![x](y)](004-d.md)"},
		{"a lone tag at the margin opens an HTML block: the link on the indented line below renders as none", " — see `x\n<span>\n  done` [ADR-077](077-nope.md)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := docsPages{}.Extract(writeDocsTree(t, amendsTail(tc.tail)))
			if err != nil {
				t.Fatalf("text that renders as code, or a link outside docs/adr, was refused as a record link: %v", err)
			}
		})
	}
}

// A relation's note runs onto the next line: the paragraph is masked whole,
// as CommonMark reads it. A link a span opened on the relation line and
// closed below quotes is text; one the span leaves renders, and is a record
// link on a line continuing the relation; a stray backtick closes nothing.
func TestARelationNoteIsMaskedAcrossItsLines(t *testing.T) {
	amends := "# ADR-002\n\n- **Status**: Accepted\n- **Amends**: [ADR-003](003-c.md) — "
	for _, tc := range []struct{ name, note, want string }{
		{"a span closed below leaves a link that renders", "see `the\n  plan here` and [ADR-077](077-nope.md) and `more`", "docs/adr/002-b.md:5: a record link on a line continuing a relation"},
		{"a stray backtick on the relation line, a link below", "it's `done\n  and [ADR-077](077-nope.md)", "docs/adr/002-b.md:5: a record link on a line continuing a relation"},
		{"a processing instruction spanning the lines holds its backtick: the link below renders", "see <?pi\n` ?> [ADR-077](077-nope.md) and ` more", "docs/adr/002-b.md:5: a record link on a line continuing a relation"},
		{"a CDATA section spanning the lines holds its backtick: the link below renders", "see <![CDATA[x\n` ]]> [ADR-077](077-nope.md) and ` more", "docs/adr/002-b.md:5: a record link on a line continuing a relation"},
		{"a numbered item not starting at 1, indented under the bullet, is text of the paragraph", "\n  2. [ADR-077](077-nope.md)", "docs/adr/002-b.md:5: a record link on a line continuing a relation"},
		{"a numbered item closing its number with a parenthesis, not starting at 1", "\n  3) [ADR-077](077-nope.md)", "docs/adr/002-b.md:5: a record link on a line continuing a relation"},
		{"a numbered item indented with a tab, not starting at 1", "\n\t2. [ADR-077](077-nope.md)", "docs/adr/002-b.md:5: a record link on a line continuing a relation"},
		{"an empty numbered item, even starting at 1, is text of the paragraph", "\n  1.\n  [ADR-077](077-nope.md)", "docs/adr/002-b.md:6: a record link on a line continuing a relation"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pages := amendsTail("")
			pages["docs/adr/002-b.md"] = amends + tc.note + "\n" + adrSection
			_, err := docsPages{}.Extract(writeDocsTree(t, pages))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("a record link rendering below the relation line went unchecked: %v", err)
			}
		})
	}
	// A stray backtick on the relation line reaches no line of a block opened
	// below: the next bullet, a heading, a blank line's paragraph, and every
	// block start of CommonMark — a thematic break, a blockquote, a list item
	// of another list or nested under the bullet, a setext underline, an HTML
	// block, a fence — each is a paragraph of its own.
	for _, below := range []string{
		"- **Date**: 2026-01-01, `x`\n", "# Notes `x`\n", "\nNotes `x`\n",
		"***\n`x`\n", "> quoted\n`x`\n", "1. done\n`x`\n", "+ done\n`x`\n", "  - done\n`x`\n", "    - done\n`x`\n",
		"    > quoted\n`x`\n", "  ---\n`x`\n", "<div>\n`x`\n", "<!-- c -->\n`x`\n", "</div>\n`x`\n", "<span>\n`x`\n", "```\n`x`\n```\n",
		"  * * *\n`x`\n", "    \n`x`\n", " > quoted\n`x`\n",
		"  #\tmore\n  `x`\n", "  ### ###\n  `x`\n", "  1. more\n  `x`\n", "  -\n  `x`\n", "  ===\n  `x`\n", "  ==\n  `x`\n", "  =\n  `x`\n", "  - -\n  `x`\n",
	} {
		pages := amendsTail(" — it's `done and [ADR-077](077-nope.md)")
		pages["docs/adr/002-b.md"] = strings.TrimSuffix(pages["docs/adr/002-b.md"], adrSection) + below + adrSection
		_, err := docsPages{}.Extract(writeDocsTree(t, pages))
		if err == nil || !strings.Contains(err.Error(), "docs/adr/002-b.md:4: Amends names a record after its targets") {
			t.Errorf("a stray backtick closed on a paragraph of its own (%q): %v", below, err)
		}
	}
	// A line that is text of the paragraph — indented under the bullet, a tag
	// alone on it or followed by text, a setext underline on a lazy line, a
	// marker deeper than three columns past the bullet's content, what is no
	// list item, no thematic break and no tag — lets the span through.
	for _, below := range []string{
		"  <span>\n  `x`\n", "  <b>and</b>\n  `x`\n", "  <span title=\"x>y\">\n  `x`\n", "===\n`x`\n", "-x\n`x`\n", "1.x\n`x`\n", "<5 items\n`x`\n",
		"      - `x`\n", "--\n`x`\n", "*-_\n`x`\n", "\t<span>\n`x`\n", "  <span class=\"a\nb\"> tail\n  `x`\n",
		"  ##x more\n  `x`\n", "  ####### more\n  `x`\n", "  #x more\n  `x`\n",
		"  2. more\n  `x`\n", "  3) more\n  `x`\n", "\t2. more\n  `x`\n", "  2.\n  `x`\n", "  1.\n  `x`\n", "  *\n  `x`\n", "  +\n  `x`\n", "=\n`x`\n",
	} {
		pages := amendsTail(" — it's `done and [ADR-077](077-nope.md)")
		pages["docs/adr/002-b.md"] = strings.TrimSuffix(pages["docs/adr/002-b.md"], adrSection) + below + adrSection
		_, err := docsPages{}.Extract(writeDocsTree(t, pages))
		if err != nil {
			t.Errorf("a span running through the paragraph's own text was cut (%q): %v", below, err)
		}
	}
	for _, note := range []string{
		"see `the\n  plan [x](004-d.md) here` and more",
		"see [x\n  ](y) and more",
	} {
		pages := amendsTail("")
		pages["docs/adr/002-b.md"] = amends + note + "\n" + adrSection
		_, err := docsPages{}.Extract(writeDocsTree(t, pages))
		if err != nil {
			t.Errorf("a link a span quotes across lines was refused: %v", err)
		}
	}
	// A block opened on the line below the relation is not its paragraph: a
	// record link in it is not read as one continuing the relation.
	for _, opens := range []string{"  1. [ADR-077](077-nope.md)", "2. [ADR-077](077-nope.md)", "  - [ADR-077](077-nope.md)", "-\n[ADR-077](077-nope.md)", "  #\t[ADR-077](077-nope.md)"} {
		pages := amendsTail("")
		pages["docs/adr/002-b.md"] = amends + "\n" + opens + "\n" + adrSection
		_, err := docsPages{}.Extract(writeDocsTree(t, pages))
		if err != nil {
			t.Errorf("a record link in a block below the relation was read as continuing it (%q): %v", opens, err)
		}
	}
}

// A field written outside the grammar is refused wherever a reader sees it:
// under HTML emphasis, and in the status's note — the note is read after the
// status word, whole. An emphasised key followed by a code span is prose.
func TestAFieldUnderHTMLEmphasisOrInTheStatusNoteIsRefused(t *testing.T) {
	for _, tc := range []struct{ name, header, file, want string }{
		{"a status key in HTML emphasis", "<strong>Status</strong>: Accepted\n", "docs/adr/002-b.md:3", "a status written outside the grammar"},
		{"a status key in HTML emphasis on a bullet", "- <b>Status</b>: Accepted\n", "docs/adr/002-b.md:3", "a status written outside the grammar"},
		{"a relation key in HTML emphasis", "- **Status**: Accepted\n- <b>Superseded by</b>: [x](003-c.md)\n", "docs/adr/002-b.md:4", "a relation written outside the grammar"},
		{"a relation key in HTML emphasis, followed by a link", "- **Status**: Accepted\n- <em>Amends</em> [x](003-c.md)\n", "docs/adr/002-b.md:4", "a relation written outside the grammar"},
		{"a relation written in the status's note, its key with words inside", "- **Status**: Accepted — superseded in part by: [ADR-077](077-nope.md)\n", "docs/adr/002-b.md:3", "a relation written outside the grammar"},
		{"the status word followed by a relation key and a colon", "- **Status**: Superseded by: [x](003-c.md)\n- **Superseded by**: [ADR-003](003-c.md)\n", "docs/adr/002-b.md:3", "a relation written outside the grammar"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pages := map[string]string{
				"docs/adr/002-b.md": "# ADR-002\n\n" + tc.header + adrSection,
				"docs/adr/003-c.md": "# ADR-003\n\n- **Status**: Accepted\n- **Supersedes**: [ADR-002](002-b.md)\n- **Amended by**: [ADR-002](002-b.md)\n" + adrSection,
			}
			_, err := docsPages{}.Extract(writeDocsTree(t, pages))
			if err == nil || !strings.Contains(err.Error(), tc.file+": "+tc.want) {
				t.Fatalf("the field is not refused at %s with %q: %v", tc.file, tc.want, err)
			}
		})
	}
	_, err := docsPages{}.Extract(writeDocsTree(t, map[string]string{
		"docs/adr/002-b.md": "# ADR-002\n\n- **Status**: Accepted\n**Amends** `pkg/runtime`.\n" + adrSection,
	}))
	if err != nil {
		t.Fatalf("an emphasised key followed by a code span was refused as a field: %v", err)
	}
}

// Raw HTML and autolinks are read as CommonMark reads them (adrAngleRe): the
// examples are the specification's own, and the ones a backtick makes matter.
// Each raw HTML is read whole, alone and before trailing text; text that is
// none opens nothing.
func TestRawHTMLIsReadAsCommonMarkReadsIt(t *testing.T) {
	raw := []string{
		`<a>`, `<bab>`, `<c2c>`,
		`<a/>`, `<b2/>`,
		`<a  />`, `<b2 data="foo" >`,
		`<a foo="bar" bam = 'baz <em>"</em>' _boolean zoop:33=zoop:33 />`,
		`<a title="x>y">`, "<a title=\"x`y\">", `<a title='x>y'>`, `<a href="hi'>">`,
		`</a>`, `</foo >`,
		`<!-->`, `<!--->`, `<!---->`, `<!-- foo--->`, `<!--- a -->`, `<!-- this is a comment - with one hyphen -->`, "<!-- x`y -->",
		`<?php echo $a; ?>`,
		`<!ELEMENT br EMPTY>`, `<!DOCTYPE html>`,
		`<![CDATA[>&<]]>`,
		`<http://foo.bar.baz>`, `<mailto:foo@bar.example.com>`, `<foo@bar.example.com>`, `<a+b+c:d>`, `<made-of-hyphens>`,
	}
	for _, text := range raw {
		if got := angleSpan(text, 0); got != len(text) {
			t.Errorf("angleSpan(%q) = %d, want %d", text, got, len(text))
		}
		if got := angleSpan(text+" rest", 0); got != len(text) {
			t.Errorf("angleSpan(%q…) = %d, want %d", text, got, len(text))
		}
		if got := angleSpan("x "+text, 2); got != len(text) {
			t.Errorf("angleSpan(…%q) = %d, want %d", text, got, len(text))
		}
	}
	for _, text := range []string{
		`<33>`, `<__>`, `< a>`, `<`,
		`<a h*#ref="hi">`, `<a href=hi'>`, `<a href='bar'title=title>`, `</a href="foo">`,
		"<n `x>", "<id from `[x](004-d.md)`>", "</a `x>", "<a/ `x>", "<a title=x`y>",
		`<!-- not a comment -- two hyphens -->`, `<!-- -- -->`, `<!--`,
		`<http://foo.bar/baz bim>`,
		"", "text", "`code`",
	} {
		if got := angleSpan(text, 0); got != 0 {
			t.Errorf("angleSpan(%q) = %d, want 0: the text is literal", text, got)
		}
	}
	// A tag ends at its first `>`: an unquoted value holds none.
	for _, text := range []string{"<a title=x>>", "<a title=x>y>", "<a title=x/>y", `<b2 data="foo" >x`} {
		if want := strings.IndexByte(text, '>') + 1; angleSpan(text, 0) != want {
			t.Errorf("angleSpan(%q) = %d, want %d", text, angleSpan(text, 0), want)
		}
	}
}

// An inline link is read as CommonMark reads it (linkDestinationSpan): `( )`
// is a link, `(a b)` is not, `<a b>` is a destination, and a backslash
// outside angle brackets escapes ASCII punctuation alone — so a backslash
// before a space ends a bare destination — while in a title it escapes the
// title's own closer and a backslash alone, and before anything else is
// literal: `"x\ y"` is a title, and a title may span lines. A link is its
// text's whole tail — its width runs from the `(` to the end; where no link
// opens after the `]`, the width is 0.
func TestAnInlineLinkIsReadAsCommonMarkReadsIt(t *testing.T) {
	for _, tc := range []struct {
		text string
		link bool
	}{
		{`[x](a)`, true}, {`[x]()`, true}, {`[x]( )`, true}, {`[x](  )`, true},
		{`[x]( a )`, true}, {`[x](  a "t"  )`, true}, {"[x](\ta\t\"t\"\t)", true}, {"[x](a\n\"t\")", true},
		{`[x](<a b>)`, true}, {`[x]( <a b> )`, true}, {`[x](<a)b>)`, true}, {"[x](<a `c` d>)", true},
		{"[x](<a\\>b`>)", true}, {`[x](<a\<b>)`, true}, {`[x](<a\\ b>)`, true},
		{`[x](a "t")`, true}, {`[x](a 't')`, true}, {`[x](a (t))`, true}, {`[x]( "t")`, true},
		{"[x](a \"x\\\"y`\")", true}, {"[t](a\\)b`)", true},
		{`[x](a\(b)`, true}, {`[x](a\)b)`, true}, {`[x](a(b))`, true},
		{`[t](a "x\ y")`, true}, {`[t](a 'x\ y')`, true}, {`[t](a (x\ y))`, true}, {"[t](a \"x\\\n\")", true},
		{"[x](a \"t\"\n)", true}, {"[x](a\n\"t\"\n)", true}, {"[x](<a b>\n)", true},
		{`[x](a b)`, false}, {`[x](a "t" u)`, false}, {`[x](`, false}, {`[x](a`, false}, {`[x](<a b)`, false},
		{"[x](<a\nb>)", false}, {`[x](<a<b>)`, false}, {"[x](a\\ b)", false}, {"[x](\"x\\ y\")", false},
	} {
		i := strings.IndexByte(tc.text, '(')
		want := 0
		if tc.link {
			want = len(tc.text) - i
		}
		if i < 0 || tc.text[i] != '(' || (i > 0 && tc.text[i-1] != ']') {
			t.Fatalf("no link opening after a `]` in %q", tc.text)
		}
		if got := linkDestinationSpan(tc.text, i); got != want {
			t.Errorf("linkDestinationSpan(%q) = %d, want %d", tc.text, got, want)
		}
	}
}

// maskCase is one paragraph for maskParagraph: the code spans CommonMark
// reads in it are marked ⟦…⟧, and nothing else may change — a line ending
// inside a span included, so the lines stay the lines.
func maskCase(t *testing.T, marked string) {
	t.Helper()
	var line, want strings.Builder
	inside := false
	for _, r := range marked {
		switch r {
		case '⟦':
			inside = true
		case '⟧':
			inside = false
		case '\n':
			line.WriteRune(r)
			want.WriteRune(r)
		default:
			line.WriteRune(r)
			if inside {
				want.WriteString(strings.Repeat("x", utf8.RuneLen(r)))
			} else {
				want.WriteRune(r)
			}
		}
	}
	if got := maskParagraph(line.String()); got != want.String() {
		t.Errorf("maskParagraph(%q)\n got %q\nwant %q", line.String(), got, want.String())
	}
}

// A code span is filled as CommonMark reads it: a backtick run closed by the
// next run of the same width, a run with no closer literal, an escaped
// backtick no opener, a backslash inside literal — and raw HTML, an autolink
// or a link destination that opens first binds a backtick inside it.
func TestACodeSpanIsFilledAsCommonMarkReadsIt(t *testing.T) {
	for _, marked := range []string{
		"a ⟦`b`⟧ c", "a ⟦``b``⟧ c", "a ⟦```b ```⟧ c", "a ⟦` `` `⟧ c",
		"a ⟦`b`` c`⟧ d", "a ⟦` ``b`` `⟧ c",
		"a `b", "a ``b`", "a `b``",
		"a \\`b\\` c", "a ⟦`b\\`⟧ c` d", "a ⟦`\\`⟧ char, then ⟦`[x](004-d.md)`⟧ quoted",
		"a \\ b ⟦`x`⟧ c",                // a backslash before a space escapes nothing
		"a⟦]⟧(⟦`x`⟧)", "a⟦]⟧ (x) ⟦`y`⟧", // a `]` no `[` opened is literal
		"no span at all: a [x](004-d.md) and <b>a</b>",
		"<a title=\"x>y\"> ⟦`[x](004-d.md)`⟧", "<a title=\"x>y`z\">⟦`[x-077](077-nope.md)`⟧", "<a title=\"x`y\"/>⟦`[x](004-d.md)`⟧",
		"<!-- x`y --> ⟦`[x](004-d.md)`⟧", "<!DOCTYPE x`y> ⟦`[x](004-d.md)`⟧", "<!xCDATAxx`yxx> ⟦`[x](004-d.md)`⟧", "<?php x`y?> ⟦`[x](004-d.md)`⟧",
		"<http://example.com/`x> ⟦`[x](004-d.md)`⟧", "<a`b@example.com> ⟦`[x](004-d.md)`⟧",
		"<n ⟦`x>`⟧ [x](004-d.md) ⟦`y`⟧", "<id from ⟦`[x](004-d.md)`⟧>",
		"<a title=x⟦`y>`⟧[x](004-d.md)`", "</a ⟦`x>`⟧[x](004-d.md)`", "<a/ ⟦`x>`⟧[x](004-d.md)`",
		"<!-- a -- ⟦`[x](004-d.md)`⟧ b -->",
		"[n](x_(y).md`z) ⟦`[x](004-d.md)`⟧", "[t](a \"x\\\"y`\") ⟦`[x](004-d.md)`⟧", "[t](a\\)b`) ⟦`c`⟧",
		"[t](<a b `c` d>) [x](004-d.md)", "[t](<a)b>) ⟦`y`⟧",
		"[1⟦]⟧ (see ⟦`[x](004-d.md)`⟧)", "[x⟦]⟧(a b) ⟦`[x](004-d.md)`⟧", // a `]` that opens no link is literal
		"[t](<a\\>b`>) ⟦`b`⟧) [x](004-d.md)",
		"**Amends** ⟦`pkg/runtime`⟧.",
		"é ⟦`ü`⟧ è",
	} {
		maskCase(t, marked)
	}
}

// A paragraph is masked whole: a code span may run from one of its lines to
// the next, and what follows the opener is code only when a later line of
// the same paragraph closes it — a stray backtick hides nothing.
func TestACodeSpanIsReadAcrossTheLinesOfAParagraph(t *testing.T) {
	for _, marked := range []string{
		"see ⟦`the\nplan here`⟧ and [x](004-d.md) and ⟦`more`⟧",
		"see ⟦`the plan\nhere`⟧ and [x](004-d.md)",
		"it's ⟦`done and [x](004-d.md)\nand more `⟧ x",
		"it's `done and [x](004-d.md)\nand more",
		"a <!-- c`omment\nspanning lines --> ⟦`[x](004-d.md)`⟧",
		"<a\nhref=\"x`y\"> ⟦`[x](004-d.md)`⟧",
		"[x](a\n\"t\") ⟦`y`⟧",
		"[x⟦]⟧\n(004-d.md) ⟦`y`⟧",
		"<?pi\n` ?> [x](004-d.md) and ` more",  // a processing instruction spanning the lines holds its backtick
		"[t](a \"x`y\nz`\") ⟦`[x](004-d.md)`⟧", // so does a title spanning the lines
	} {
		maskCase(t, marked)
	}
	// So does a CDATA section; its brackets are made literal, as raw HTML's are.
	if got, want := maskParagraph("<![CDATA[x\n` ]]> [x](004-d.md) and ` more"), "<!xCDATAxx\n` xx> [x](004-d.md) and ` more"; got != want {
		t.Errorf("maskParagraph of a CDATA section spanning the lines\n got %q\nwant %q", got, want)
	}
}

// A block opened below a top-level header bullet is the header's prose, as a
// line continuing the bullet is: a relation's verb quoted in it — `amends:`
// in a nested item, as a record of the tree has it — is no field, while a
// field opening it, under a blockquote's or a numbered marker, is misspelled
// all the same. The block is not the bullet's paragraph: a record link in it
// is not read as one continuing a relation.
func TestABlockBelowAHeaderBulletIsTheHeadersProse(t *testing.T) {
	const other = "# ADR-003\n\n- **Status**: Accepted\n- **Amended by**: [ADR-002](002-b.md)\n"
	for _, header := range []string{
		"- **Status**: Accepted\n- **Amends**: [ADR-003](003-c.md) — relates to:\n  - `pkg/forge/reviews.go` — the doctrine line this ADR amends: reviews stay\n    comment-only.\n",
		"- **Status**: Accepted\n- **Amends**: [ADR-003](003-c.md)\n  - see [ADR-077](077-nope.md)\n",
		"- **Status**: Accepted\n- **Amends**: [ADR-003](003-c.md)\n> see [ADR-077](077-nope.md)\n",
		"- **Status**: Accepted\n- **Amends**: [ADR-003](003-c.md)\n1. see [ADR-077](077-nope.md)\n",
		"- **Status**: Accepted\n- **Amends**: [ADR-003](003-c.md)\n<div>[ADR-077](077-nope.md)</div>\n",
		"- **Status**: Accepted\n- **Amends**: [ADR-003](003-c.md)\n> see `x\n> **Status:** y`\n",                   // a blockquote's lines are one paragraph: the span quotes the field
		"- **Status**: Accepted\n- **Amends**: [ADR-003](003-c.md)\n> quoted `x\n> 2. **Status:** Superseded `x`\n", // a blockquote's content reads as the page's: what interrupts a paragraph there interrupts
		"- **Status**: Accepted\n- **Amends**: [ADR-003](003-c.md)\n> quoted `x\n> <span> **Status:** y`\n",
		"- **Status**: Accepted\n- **Amends**: [ADR-003](003-c.md)\n> quoted `x\n>  **Status:** y`\n",
		"- **Status**: Accepted\n- **Amends**: [ADR-003](003-c.md)\n> quoted `x\n>     - **Status:** y`\n", // four columns past the quote's content: no block opens
	} {
		pages := map[string]string{"docs/adr/002-b.md": "# ADR-002\n\n" + header + adrSection, "docs/adr/003-c.md": other + adrSection}
		_, err := docsPages{}.Extract(writeDocsTree(t, pages))
		if err != nil {
			t.Errorf("a block below a header bullet was refused (%q): %v", header, err)
		}
	}
	for _, tc := range []struct{ header, want string }{
		{"- **Status**: Accepted\n> **Status:** Superseded\n", "docs/adr/002-b.md:4: a status written outside the grammar"},
		{"- **Status**: Accepted\n  1. Status: Superseded\n", "docs/adr/002-b.md:4: a status written outside the grammar"},
		{"- **Status**: Accepted\n+ **Superseded by**: [x](003-c.md)\n", "docs/adr/002-b.md:4: a relation written outside the grammar"},
		{"- **Status**: Accepted\n> **Amends**: [x](003-c.md)\n", "docs/adr/002-b.md:4: a relation written outside the grammar"},
		{"- **Status**: Accepted\n  + **Supersedes**: [x](003-c.md)\n", "docs/adr/002-b.md:4: a relation written outside the grammar"},
		// An item nested under a nested item ends its paragraph: the field is
		// no longer quoted in the span the item opened.
		{"- **Status**: Accepted\n- Relates to:\n  - see `x\n      - **Status:** y`\n", "docs/adr/002-b.md:6: a status written outside the grammar"},
		{"- **Status**: Accepted\n- Relates to:\n  - see `x\n    - **Status:** y`\n", "docs/adr/002-b.md:6: a status written outside the grammar"},
		// A block opening in the content of a blockquote's line ends the quote's
		// paragraph: the field is no longer quoted in the span.
		{"- **Status**: Accepted\n- **Amends**: [ADR-003](003-c.md)\n> quoted `x\n> 1. **Status:** Superseded `x`\n", "docs/adr/002-b.md:6: a status written outside the grammar"},
		{"- **Status**: Accepted\n- **Amends**: [ADR-003](003-c.md)\n> quoted `x\n> - **Status:** Superseded `x`\n", "docs/adr/002-b.md:6: a status written outside the grammar"},
		{"- **Status**: Accepted\n- **Amends**: [ADR-003](003-c.md)\n> quoted `x\n> > **Status:** y\n", "docs/adr/002-b.md:6: a status written outside the grammar"},
		{"- **Status**: Accepted\n- **Amends**: [ADR-003](003-c.md)\n> quoted `x\n> ---\n> **Status:** y `x`\n", "docs/adr/002-b.md:7: a status written outside the grammar"},
		{"- **Status**: Accepted\n- **Amends**: [ADR-003](003-c.md)\n> quoted `x\n>    - **Status:** y`\n", "docs/adr/002-b.md:6: a status written outside the grammar"}, // three columns past the quote's content: a list opens
		{"- **Status**: Accepted\n- **Amends**: [ADR-003](003-c.md)\n> quoted `x\n>\n> **Status:** y`\n", "docs/adr/002-b.md:7: a status written outside the grammar"},   // the marker alone is the quote's blank line
		{"- **Status**: Accepted\n- **Amends**: [ADR-003](003-c.md)\n> quoted `x\n>\n**Status:** y`\n", "docs/adr/002-b.md:7: a status written outside the grammar"},
		{"- **Status**: Accepted\n- **Amends**: [ADR-003](003-c.md)\n> quoted `x\n>  \n> **Status:** y`\n", "docs/adr/002-b.md:7: a status written outside the grammar"},
		// A lone tag at the margin opens an HTML block: the field on the indented line below it is raw, and visible.
		{"- **Status**: Accepted\n- **Amends**: [ADR-003](003-c.md) — it's `x\n<span>\n  **Status:** y`\n", "docs/adr/002-b.md:6: a status written outside the grammar"},
	} {
		pages := map[string]string{"docs/adr/002-b.md": "# ADR-002\n\n" + tc.header + adrSection, "docs/adr/003-c.md": other + adrSection}
		_, err := docsPages{}.Extract(writeDocsTree(t, pages))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("a field opening a block below a header bullet is not refused with %q: %v", tc.want, err)
		}
	}
}

// A link's destination names a record as the browser resolves it from a
// record in docs/adr/ (recordDestination): dot segments resolved, not
// skipped, before the path is compared.
func TestALinkDestinationIsResolvedAsTheBrowserResolvesIt(t *testing.T) {
	for _, dest := range []string{
		"004-d.md", "./004-d.md", "././004-d.md", "004-d.MD", "004-d.md#x", "004-d.md?plain=1",
		"docs/adr/004-d.md", "docs/adr/./004-d.md", "docs/x/../adr/004-d.md", "../adr/004-d.md",
		"adr/../004-d.md", "adr/./../004-d.md", "x/../adr/./../004-d.md", "../../docs/adr/004-d.md", "./../adr/004-d.md", "adr/004-d.md",
		"/docs/adr/004-d.md", "/docs/adr/x/../004-d.md",
		"https://github.com/iterion-cloud/iterion/blob/main/docs/adr/004-d.md",
		"https://github.com/iterion-cloud/iterion/blob/main/./docs/adr/004-d.md",
		"https://github.com/iterion-cloud/iterion/blob/main/docs/adr/adr/../004-d.md",
		"https://github.com/acme/../iterion-cloud/iterion/blob/main/docs/adr/004-d.md",
		"https://github.com/../iterion-cloud/iterion/blob/main/docs/adr/004-d.md",
		"//github.com/../iterion-cloud/iterion/blob/main/docs/adr/004-d.md",
		"HTTPS://github.com/iterion-cloud/iterion/blob/main/docs/adr/004-d.md",
		"https://raw.githubusercontent.com/iterion-cloud/iterion/main/docs/adr/004-d.md",
		"www.github.com/iterion-cloud/iterion/blob/main/docs/adr/004-d.md",
		"//github.com/iterion-cloud/iterion/blob/main/docs/adr/004-d.md",
		"HTTP://GITHUB.COM/ITERION-CLOUD/ITERION/blob/main/docs/adr/004-D.MD",
		"ftp://github.com/iterion-cloud/iterion/blob/main/docs/adr/004-d.md",
	} {
		if !recordDestination(dest) {
			t.Errorf("recordDestination(%q) = false, want true", dest)
		}
	}
	for _, dest := range []string{
		"", "guide.md", "004-d.md.bak", "004-d", "../004-d.md", "docs/adr/../004-d.md", "docs/adr/./../004-d.md", "adr/004-x",
		"https://github.com/acme/handbook/blob/main/docs/adr/004-d.md",
		"ftp://github.com/acme/handbook/blob/main/docs/adr/004-d.md",
		"www.github.com/acme/handbook/blob/main/docs/adr/004-d.md",
		"//github.com/acme/handbook/blob/main/docs/adr/004-d.md",
		"https://iterion-cloud.github.io/iterion/adr/004-d.md",
		"https://github.com/iterion-cloud/other/blob/main/docs/adr/004-d.md",
		"https://github.com/iterion-cloud/iterion/blob/main/docs/adr/../004-d.md",
		"https://github.com/iterion-cloud/iterion/blob/main/README.md",
		"a:b/adr/004-d.md", "docs:x/adr/004-d.md", // a scheme of their own: no path of this repository
	} {
		if recordDestination(dest) {
			t.Errorf("recordDestination(%q) = true, want false", dest)
		}
	}
}

// The destinations a text links through are found where they open: a markdown
// link's — bare, in angle brackets, with a title, a query or an anchor — an
// HTML href's, quoted or not, and a URL of this repository written bare,
// its closing parenthesis excluded.
func TestEveryRecordLinkSpellingIsFound(t *testing.T) {
	for _, line := range []string{
		"[ADR-009](009-gone.md)", "[ADR-009]( 009-gone.md )", "[ADR-009](<009-gone.md>)", `[ADR-009](009-gone.md "title")`,
		"[ADR-009](009-gone.md#x)", "[ADR-009](009-gone.md?plain=1)", "[ADR-009](009-gone.MD)",
		"[see https://github.com/iterion-cloud/iterion/blob/main/docs/adr/009-gone.md]",
		`<a href="009-gone.md">ADR-009</a>`, `<a href=../adr/009-gone.md>ADR-009</a>`, "<a href='./adr/009-gone.md'>x</a>",
		"https://github.com/iterion-cloud/iterion/blob/main/docs/adr/009-gone.md.",
		"(see https://github.com/iterion-cloud/iterion/blob/main/docs/adr/009-gone.md)",
		"www.github.com/iterion-cloud/iterion/blob/main/docs/adr/009-gone.md",
		"//github.com/iterion-cloud/iterion/blob/main/docs/adr/009-gone.md",
	} {
		if !recordLinkIn(line) {
			t.Errorf("recordLinkIn(%q) = false, want true", line)
		}
	}
	for _, line := range []string{
		"", "[ADR-009](../009-gone.md)", "[the guide](../guide.md)",
		"https://github.com/acme/handbook/blob/main/docs/adr/0042-use-madr.md",
		"xxxxxxxxxxxxxxxxxxxxxxx", "[x](xxxxx xxxxxxx)", "<a href=\"xxxxxxx\">x</a>",
		"//github.com/acme/handbook/blob/main/docs/adr/009-gone.md", "[x](a:b/adr/009-gone.md)",
		"[x](009-[y].md)", // read up to its first bracket: none of the tree is named so
	} {
		if recordLinkIn(line) {
			t.Errorf("recordLinkIn(%q) = true, want false", line)
		}
	}
}

// A `]` no `[` of the paragraph opened is literal, as in CommonMark — so is
// a `]` that opens no link, and a bracket inside raw HTML or inside a link's
// destination or title: what follows renders as no link, and the grammar
// reads it.
func TestABracketNoOpenerOpenedIsLiteral(t *testing.T) {
	for _, tc := range []struct{ text, want string }{
		{"a [b] c](004-d.md)", "a [bx cx(004-d.md)"}, // the `]` of `[b]` consumes its `[`, link or no link
		{"\\[x](004-d.md)", "\\[xx(004-d.md)"},
		{"<a title=\"[x](004-d.md)\"> y", "<a title=\"xxx(004-d.md)\"> y"},
		{"<https://x/[y](004-d.md)> z", "<https://x/xyx(004-d.md)> z"},
		{"[a](b[c](004-d.md)", "[ax(b[c](004-d.md)"},                     // the outer link never closes: its `]` is literal, the inner one renders
		{"[t](a \"see [x](004-d.md)\")", "[t](a \"see xxx(004-d.md)\")"}, // a title is an attribute: no link opens in it
		{"[t](a 'x\\ y [ADR-077](077-nope.md)')", "[t](a 'x\\ y xADR-077x(077-nope.md)')"},
		{"[x](004-d.md", "[xx(004-d.md"},
		{"[x](004-d.md \"t\"", "[xx(004-d.md \"t\""},
		{"[a](b[c](004-d.md))", "[a](bxcx(004-d.md))"}, // a parsed link's destination: its brackets are the href's
		{"[x [y](z) w](v)", "[x [y](z) wx(v)"},
		{"![x [y](z)](004-d.md)", "![x [y](z)](004-d.md)"},                                       // an image holds links: its own `](` stays a link's
		{"[a \\\\![x](y)](v)", "[a \\\\![x](y)](v)"},                                             // an escaped backslash before `!`: still an image
		{"[a \\![x](y)](v)", "[a \\![x](y)x(v)"},                                                 // an escaped `!`: a link opener, and the inner link wins
		{"[x](004-d.md)", "[x](004-d.md)"}, {"[a [b](y) c](004-d.md)", "[a [b](y) cx(004-d.md)"}, // a link holds no link: the inner one wins, the outer `]` is literal
	} {
		if got := maskParagraph(tc.text); got != tc.want {
			t.Errorf("maskParagraph(%q)\n got %q\nwant %q", tc.text, got, tc.want)
		}
	}
	for _, tail := range []string{
		" — a [b] c](004-d.md)", " — \\[x](004-d.md)", ` — <span data-x="[x](004-d.md)">y</span>`, " — [t](a \"see [x](004-d.md)\")",
		" — [x](004-d.md", " — [x](004-d.md \"t\"", " — [a [b](c)](004-d.md)", " — [a](b[c](004-d.md))",
	} {
		_, err := docsPages{}.Extract(writeDocsTree(t, amendsTail(tail)))
		if err != nil {
			t.Errorf("a record file named after a literal `]` was refused as a record link: %v", err)
		}
	}
}
