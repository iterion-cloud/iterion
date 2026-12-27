# A rule that must read as a host renders — port the parser, make the host the oracle

The diagnostics catalogue (`docs/references/diagnostics.md`) is a table hands
and bots edit. The guard that keeps its rows rows
([#4690](https://github.com/iterion-cloud/iterion/issues/4690)) has to say of
a page what GitHub renders of it: which lines are a table's. Six adversarial
rounds attacked a reading of our own — a flag per shape — and every round's
highs named a shape the flags misread: a lazy line below a list item's
margin, a table re-indented to its item's margin after it, two
delimiter-looking lazy lines, a row indented as code. The sixth's highs
landed on the fifth's fixes, the second round in a row to do so. **A guard
that enumerates spellings of a parser's behaviour never converges.** The exit
was a change of approach, not a seventh patch.

## Port it, under the source's names

GitHub renders with cmark-gfm, whose parser decides in its first phase alone
which lines are a table's.
[`internal/mdcode/blocks.go`](../../../internal/mdcode/blocks.go) and
`blocks_scan.go` port that phase (`src/blocks.c`, `scanners.re`,
`extensions/table.c`, `extensions/ext_scanners.re`) under the parser's own
names — `checkOpenBlocks`, `openNewBlocks`, `addTextToContainer` — so that a
rule reads against its source and a suspect page is traced where the source
traces it.

**A scanner is its automaton, not a greedy walk of its rule.** The table
extension's cell is `(escaped_char | [^|\r\n])+`: read left to right, `x \\| y`
cuts at the pipe (`\\` taken as one escape); re2c's longest match over every
reading keeps the pipe in the cell — and so does GitHub. A hand port of that
one line diverged for a round. Port the class the automaton accepts, or take
the reading from the endpoint and mark it.

## The host is the oracle

GitHub's markdown endpoint (`POST /markdown`, mode `gfm`) renders what the
file view renders. The cost of the rounds bought these rules:

- **Build the corpus hostile, then measure it once.** Every line of the
  block-start grammar as a page of its own, bare and under a paragraph; every
  opener and closer of an HTML block in each position a table can stand to
  it; pages generated from a vocabulary of line kinds, the indentation a
  dimension of its own, under a fixed seed; every page a review round names;
  and an inventory per contested rule — every construct of the inline grammar
  that can stand a `-->`, on every line kind a hold's release can stand on;
  every line that closes a quoted value a tag left open, and every line that
  does not. Digest every table — the header's cells, each row's — and commit
  pages and digests (`internal/mdcode/testdata/blocks/`). 3701 pages.
- **The test of the guarantee** (`TestReadBlocksAgreesWithGitHub`): as many
  tables as the host rendered, each at its header's cells and each row's,
  cell by cell where the cell's source holds no inline markup. Run the same
  differential outside the test, once the port is last changed, on the
  repository's own markdown pages.
- **A disagreement is a stated limit, flagged on its pages** (`limit`), and
  the test holds each flagged page *to differ*: a limit that stops showing is
  one to drop. Twenty-two pages carry three limits: front matter (the file
  view holds a valid block where the endpoint reads markdown), a footnote
  definition no reference names, and the link, reference, footnote and
  linkify machinery — eighteen pages, a link's markup among them.
- **Where the host differs from its published source, the host wins**, and
  the deviation is measured and marked at its rule: block types that open in
  any case, footnote definitions read, a `script` block that a closer without
  its `>` does not end, the sanitizer's hold — a comment an HTML block leaves
  open holds the page until a line whose rendering carries `-->`; an opener
  inside a tag, a processing instruction, a declaration or a CDATA section
  opens none; a tag left open holds what follows it, a container's end
  closing it —, and so does any construct the block leaves without its `>`.
  Keep each count in the integer the source keeps — a fence's length in a
  byte (255), a row's cells in sixteen bits (65536) — each measured, each
  pinned by a bound's test.
- **Pace it**: one request at a time, 1.5 to 2 s apart (six workers with no
  delay hit the endpoint's secondary limit once). A page over 400 KB is
  refused: kept as unmeasured, never as agreeing. An empty answer is a page
  the host renders empty — a quoted attribute value left open does that.

## A walk the host makes once, the port makes per block

The sanitizer reads the rendered page once, from its first byte, and is
inside one thing at a time. The port reads each HTML block's lines alone —
they are what the parser hands — and composes the readings. Three rounds of
highs landed on that seam, each a wrong reading of pages anyone can write:

- a construct the walk reads "to the first `>`" that the block's lines leave
  without it — `</`, `<?`, `<!DOCTYPE`, `<![CDATA[` — ends the walk with
  nothing open, where the tokenizer is still inside it: the next `>` the page
  renders closes it, and the table that stands there is swallowed (9 pages);
- a tag a hold's release leaves open in a later block, or a comment an open
  tag's reach holds: the opener was the hold's text, never read as one, and
  holds nothing (round 9's high);
- a quoted value a tag leaves open was read to hold the rest of the page:
  the sanitizer resumes at the first raw quote of what the page renders — a
  raw tag's, an autolink's markup, cmark-gfm's own (an aligned cell's style,
  a fence's info, an ordered list's start) —, never at escaped content. A
  mutation survivor showed it; the endpoint settled its 198 pages.

The rule that holds: **read each block from where the page's reading stands**
— its first byte, or just past the `-->` or the `>` that ended the previous
hold inside it. An opener that stands before that was their text. Pages of
the class are in the corpus; each decision of the composition has a mutant
that goes red on them.

## When the highs land on the last round's fixes, requalify

The eighth round's five highs all landed on the seventh's fix: a release rule
that listed constructs by hand found one more spelling each round — a
backslash escape, a link's title, a definition's line, a footnote's. The
pieces that are the inline grammar's own (the escape, the scanner's classes)
were ported; the link, reference and footnote machinery — a second parser,
which no table of ours hangs on — became a stated limit, pinned by the pages
that show it. The ninth round's one high landed on the eighth's fix again:
the exit was a change of design, proved by the corpus pages
and the mutation red — not a tenth round.

## Mutants of a port

- The operator families (`==`, `<`, `&&`, `+ 1`, `return true`, the
  end-condition strings, the bounds' constants) **cannot write an operand
  dropped** — `A && B` becoming `A`. A review round found those operands
  unpinned ("a test that cannot bite"), so the generator lexes the file and
  drops each operand of every boolean chain, and skips what is not code.
- **`go test` runs `vet` first, and vet refuses a real mutant**: `c == '\t'
  && c == '\n'` does not build for it (`suspect and`). Of one pass's 66
  broken builds, 34 were such mutants. Build with `-vet=off` and judge them;
  only a rune literal, an undefined name and a constant's overflow falsify
  nothing.
- **A mutant that allocates without end drove the shared machine under
  `earlyoom`'s limit** and ended wordless. Build the test binary, then run it
  in a scope the kernel caps (`systemd-run --user --scope -p MemoryMax=1500M
  -p MemorySwapMax=0`): it dies in a second, named. In the tests, a per-page
  watchdog (`readOnce`: 30 s, 512 MiB) names the page.
- A mutant that does not compile falsifies nothing. **A survivor is settled
  by execution, never by the corpus alone**: the construct left without its
  `>` survived every test and was a wrong reading. Settle it one of three
  ways.
  - *The page that tells it apart, measured.* A seeded generator over a
    hostile vocabulary hashes every page's reading; the mutant applied alone,
    the pages whose hash changes are its witnesses. Those pages are garbage to
    read: reduce the witness to a page a hand could write, render that, and
    let the reduced page join the corpus — two hundred and sixty did. The
    original wrong — a fix; the mutant wrong — the page joins the corpus.
  - *A pin of the kinds.* A mutant that changes only a line's kind, or a
    story, is killed by a pin of that reading — once the kind is held to the
    rendering (a raw block or a paragraph, `<hr>` or text) and to the source's
    rule (`scanners.re`'s classes: `spacechar = [ \t\v\f\r\n]`, `tagname =
    [A-Za-z][A-Za-z0-9-]*`, `declaration = [A-Z]+ spacechar+ [^>\x00]*`).
  - *A proof.* An exhaustive differential of the code against a pristine
    reference (every string to length six over fourteen symbols, 8.1 million
    inputs); a no-op by construction (a loop's exit value landing in the same
    branch); a call-site exhaustion (an item is only ever added under a list);
    a boundary unreachable under an invariant (a block's lines end with their
    newline).

## The register of the last pass

The pass ran over the port and the stories as committed: 1271 mutants, 1087 killed, 34 broken in the build (none Go), 150 standing after every test. Settling them found three more wrong readings, each fixed with its class measured (147 pages): the parser's whitespace is `cmark_isspace`, narrower than the scanners' `spacechar` — a list marker a form feed or a vertical tab follows opens no item —; a fence's info trims as that whitespace and decodes its character references first (`&#9;` names no language); and a tag's `=` is the tag's name's, an attribute's or an unquoted value's, as the tokenizer's states put it. Judged again on that tree, 19 more mutants were real: each differential's witness set in a page a hand could write, rendered on the endpoint (the port agreed on all 42) and joined to the corpus: a `/` or an `=` in a value's place, a closing tag no name follows, an address the autolink's grammar refuses or its bound cuts, a code span closing a text, a declaration's name. Each other survivor stands by:

- **an exhaustive differential against a pristine reference**: 27 scanners over every input to their bound, 18 of the walk and its two readers over 25.6 million and 0.8 million inputs each, 27 of the stories, 33 of the whole reading over every page to five bytes;
- **a proof, named here** (45; the 27 scanners by these too): a line ends with its newline and holds no carriage return — a name never runs past the line, a fence's digits are never empty nor all hexadecimal, no predicate meets a `\r`; `paren` is compared only to itself; `X`, `{`, `!`, `>` and `/` open nothing a step could read and start no attribute's name, and the tag scanner refuses a name that heads with no letter; a two-byte tag is never whole; a row's end reads zero cells, a cell is empty only where a pipe stands and feeds nothing, and is entered only past a pipe; a backtick run takes every backtick after it, and no raw construct begins with `-->`; a line's end steps the index as an escape does; an address shorter than its grammar is refused by the mailbox read as by the bound, a colon first leaves no scheme, an `@` last a label the next test refuses; `ParseUint` refuses what the class excluded and an empty run, and no whitespace value holds an `f`; a text empty after its trim opens nothing, and `closes` is read only behind `opens`; the line of a `-->` is that of a `-`; a mark at the read's start holds no quote; where no front matter opens, `Skip` holds no line; the markup's first `>` closes the tag; the delimiter row holds as many cells as its header; and the hold's: one leaf per line, a block on the reach line reads from the reach point, a hold released on the page's last line resumes nowhere, the byte before a closing `>` opens nothing, a page ending inside a value has nothing left to hold.
