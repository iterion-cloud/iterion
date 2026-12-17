package runtime

import (
	"encoding/json"
	"errors"
	mrand "math/rand/v2"
	"reflect"
	"strings"
	"testing"
	"time"
)

// randomConflictContent is content a merge can leave: filler lines and
// conflict regions with labels, diff3 bases, empty sides, adjacent regions,
// stray markers, \r\n and \r endings, empty lines, HTML and control
// characters, invalid UTF-8, and a final line with or without its newline.
func randomConflictContent(r *mrand.Rand) string {
	ends := []string{"\n", "\n", "\n", "\r\n", "\r\r\n"}
	var b strings.Builder
	line := func(s string) { b.WriteString(s + ends[r.IntN(len(ends))]) }
	text := func() string { return randomJSONText(r, r.IntN(6)) }
	for range r.IntN(7) {
		switch r.IntN(8) {
		case 0:
			line("<<<<<<<" + []string{"", " HEAD", " " + text()}[r.IntN(3)])
		case 1:
			line("=======")
		case 2:
			line(">>>>>>>" + []string{"", " feature", " " + text()}[r.IntN(3)])
		case 3:
			line("|||||||" + []string{"", " base"}[r.IntN(2)])
		default:
			for range r.IntN(4) {
				line(text())
			}
			line("<<<<<<<" + []string{"", " HEAD", " " + text()}[r.IntN(3)])
			for range r.IntN(4) {
				line(text())
			}
			if r.IntN(2) == 0 {
				line("||||||| base")
				for range r.IntN(3) {
					line(text())
				}
			}
			line("=======")
			for range r.IntN(4) {
				line(text())
			}
			line(">>>>>>>" + []string{"", " feature", " " + text()}[r.IntN(3)])
		}
	}
	if r.IntN(2) == 0 {
		b.WriteString(text())
	}
	return b.String()
}

// conflictBoundaryContents puts a line of the scanner's limit, one byte on
// either side, after and inside a region, with each ending.
func conflictBoundaryContents() []string {
	var out []string
	for _, n := range []int{conflictLineMax - 2, conflictLineMax - 1, conflictLineMax, conflictLineMax + 1} {
		long := strings.Repeat("x", n)
		for _, end := range []string{"", "\n", "\r\n", "\r"} {
			out = append(out,
				"<<<<<<< a\nours\n=======\ntheirs\n>>>>>>> b\nafter-1\n"+long+end+"after-2\n<<<<<<<\n=======\n>>>>>>>\n",
				"before\n<<<<<<<\n"+long+end+"=======\n>>>>>>>\n",
				long+end)
		}
	}
	return out
}

// conflictEdgeContents are the contents whose lines the scanner cuts in a
// way of its own: empty, a lone \r, no final newline, markers alone.
var conflictEdgeContents = []string{
	"", "\n", "\r", "\r\n", "\n\n", "a", "a\r", "<<<<<<<", "<<<<<<<\n=======\n>>>>>>>",
	"<<<<<<<\n=======\n>>>>>>>\n<<<<<<<\n=======\n>>>>>>>\n",
	"x\ny\nz\nw\n<<<<<<< HEAD\n=======\n>>>>>>> f\n1\n2\n3\n4\n",
	"<<<<<<<\n|||||||\n=======\n>>>>>>>\r\n",
}

// The zero-copy walk parses exactly as the bufio.Scanner parser it
// replaced: the same hunks, lines, labels and context — nil where it gave
// nil — on edge contents, on lines at the scanner's 4 MiB limit and on
// random conflicted contents.
func TestParseConflictHunks_IsTheScannerParser(t *testing.T) {
	check := func(content string) {
		t.Helper()
		got, want := parseConflictHunks(content), refParseConflictHunks(content)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("content %.200q:\n got  %+v\n want %+v", content, got, want)
		}
	}
	for _, c := range conflictEdgeContents {
		check(c)
	}
	for _, c := range conflictBoundaryContents() {
		check(c)
	}
	seed := uint64(time.Now().UnixNano())
	t.Logf("seed %d", seed)
	r := mrand.New(mrand.NewPCG(seed, 2))
	for range 3000 {
		check(randomConflictContent(r))
	}
}

// conflictEntryCost is the cost of the entry ParseConflicts builds: the
// length encoding/json gives it, plus what the allocator rounds its content
// up to and its line references and hunks at their allocated sizes, with the
// counts buildConflictHunks takes.
func TestConflictEntryCost_IsTheBuiltEntrysCost(t *testing.T) {
	check := func(path, content string) {
		t.Helper()
		cost, hunks, lines := conflictEntryCost(path, content)
		built := ConflictFile{Path: path, Content: content, Hunks: parseConflictHunks(content)}
		enc, err := json.Marshal(built)
		if err != nil {
			t.Fatal(err)
		}
		refs := 0
		for _, h := range built.Hunks {
			refs += len(h.ContextBefore) + len(h.OursLines) + len(h.BaseLines) + len(h.TheirsLines) + len(h.ContextAfter)
		}
		size := int64(len(content))
		want := int64(len(enc)) + allocSize(size) - size +
			allocSize(int64(refs)*stringHeaderSize) + allocSize(int64(len(built.Hunks))*conflictHunkSize)
		if cost != want || hunks != len(built.Hunks) || lines != refs {
			t.Fatalf("path %q content %.200q: cost %d, %d hunks, %d lines; the built entry: %d, %d, %d", path, content, cost, hunks, lines, want, len(built.Hunks), refs)
		}
	}
	for _, c := range conflictEdgeContents {
		check("p", c)
	}
	for _, c := range conflictBoundaryContents() {
		check("p", c)
	}
	seed := uint64(time.Now().UnixNano())
	t.Logf("seed %d", seed)
	r := mrand.New(mrand.NewPCG(seed, 3))
	for range 3000 {
		check(randomJSONText(r, 1+r.IntN(6)), randomConflictContent(r))
	}
}

// The cost pass allocates nothing per line nor per hunk: measuring a file
// of a hundred thousand lines in thousands of regions takes no more
// allocations than measuring an empty one.
func TestConflictEntryCost_AllocatesNothingPerLine(t *testing.T) {
	var b strings.Builder
	for range 5000 {
		b.WriteString("ctx\n<<<<<<< HEAD\na\nb\n||||||| base\nc\n=======\nd\ne\n>>>>>>> f\n\n\n")
	}
	content := b.String()
	empty := testing.AllocsPerRun(5, func() { conflictEntryCost("p", "") })
	big := testing.AllocsPerRun(5, func() { conflictEntryCost("p", content) })
	if big > empty {
		t.Fatalf("measuring %d bytes of conflicts allocated %.0f times, an empty content %.0f", len(content), big, empty)
	}
}

// The encoded length of a refusal is computed from its path and reason, and
// no refusal of a path is longer than the longest the listing reserves for
// it, whatever the operating system says.
func TestConflictRefusalJSONLen_IsTheEncodedLength(t *testing.T) {
	refusals := newConflictRefusals(8<<20, 32<<20)
	reasons := []string{reasonLink, reasonNotRegular, reasonLinkedParent, reasonHardLinked, reasonChanged, refusals.overFile, refusals.overTotal, refusals.longest}
	seed := uint64(time.Now().UnixNano())
	t.Logf("seed %d", seed)
	r := mrand.New(mrand.NewPCG(seed, 4))
	for range 2000 {
		path := randomJSONText(r, 1+r.IntN(8))
		refused := []error{asConflictRefusal(path, errors.New(randomJSONText(r, r.IntN(40))))}
		for _, reason := range reasons {
			refused = append(refused, &conflictRefusal{path, reason})
		}
		limit := conflictRefusalJSONLen(path, refusals.longest)
		for _, err := range refused {
			reason := strings.TrimPrefix(err.Error(), path+" ")
			enc, jerr := json.Marshal(ConflictFile{Path: path, ReadErr: err.Error()})
			if jerr != nil {
				t.Fatal(jerr)
			}
			if got := conflictRefusalJSONLen(path, reason); got != int64(len(enc)) {
				t.Fatalf("conflictRefusalJSONLen(%q, %q) = %d, encoding/json wrote %d bytes", path, reason, got, len(enc))
			}
			if int64(len(enc)) > limit {
				t.Fatalf("the refusal %q encodes to %d bytes, past the %d the listing reserves", err.Error(), len(enc), limit)
			}
		}
	}
}
