package docsguard

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/gittest"
	"github.com/iterion-cloud/iterion/internal/mdcode"
)

// authoredMarkdown lists every markdown page the repository tracks outside
// vendor/ — third_party/'s forks with the rest: their READMEs and fork notes
// are this repository's as much as the build is —: what git holds in the
// index, so a page a change adds is judged from its first `git add`, in
// git's own order, paths with slashes.
func authoredMarkdown(t *testing.T) []string {
	t.Helper()
	out, err := gittest.Cmd(filepath.Join("..", ".."), "ls-files", "-z", "--cached", "--", "*.md").Output()
	if err != nil {
		t.Fatalf("git ls-files: %v", err)
	}
	var pages []string
	for _, name := range strings.Split(string(out), "\x00") {
		if name != "" && !strings.HasPrefix(name, "vendor/") {
			pages = append(pages, name)
		}
	}
	return pages
}

// TestEveryTrackedMarkdownTableHoldsItsShape reads every markdown page the
// repository authors the way GitHub renders it, under no page's own Rows,
// and fails on a table GitHub does not read as the page wrote it: a header
// whose delimiter row does not follow, a delimiter row a cell short of its
// header, a row cut by a line break, an unescaped pipe inside a code span,
// rows written under a paragraph with no header, a table written under a tag
// with no blank line between. The catalogue keeps its
// own guard (pkg/dsl/ir: its data rows must head with a code); this one asks
// of every table only what GitHub asks of it.
//
// Measured when it was written (#4694, on #4690's reading): 19 defects on
// 12 pages of 972, 1226 tables — and docs-links and docs-build were green
// on every one of them. Each was repaired in the change that added this
// test, and the two tables that rendered nowhere render. Read again on the
// change's rebase, it named seven rows of a thirteenth page, landed on main
// under it: a cell short of their table, their last column empty on GitHub
// — repaired with the rest. Nothing else is exempted: a page that must show
// a broken table shows it in a fence, where no table is read, and a table an
// upstream sync breaks is named like any other — it is repaired in the fork
// or reported upstream. A row an HTML block holds is named since #4774 — a
// table written under `<details>` with no blank line is the block's text on
// GitHub —: no page did it when the rule came, of 973 read. Not named: a
// line of the first five types' blocks: no table renders in any of them,
// and none is written to hold one — a comment renders nothing at all.
func TestEveryTrackedMarkdownTableHoldsItsShape(t *testing.T) {
	pages := authoredMarkdown(t)
	// The floors are under what was measured, never at it, so a tree may be
	// retired: a walk that read a handful read nothing.
	if len(pages) < 800 {
		t.Fatalf("only %d markdown pages tracked outside vendor/ — the reading no longer covers the repository", len(pages))
	}
	tables := 0
	for _, page := range pages {
		data, err := os.ReadFile(filepath.Join("..", "..", filepath.FromSlash(page)))
		if err != nil {
			t.Errorf("%s: %v", page, err)
			continue
		}
		_, found := mdcode.ReadBlocks(string(data))
		tables += len(found)
		for _, problem := range TableShapeProblems(string(data), Rows{}) {
			t.Errorf("%s: %s", page, problem)
		}
	}
	if tables < 1000 {
		t.Fatalf("only %d tables read in %d pages — the reading no longer sees the repository's tables", tables, len(pages))
	}
	t.Logf("%d pages, %d tables read", len(pages), tables)
}
