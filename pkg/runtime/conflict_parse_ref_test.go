package runtime

import (
	"bufio"
	"strings"
)

// The hunk parser as it was written on bufio.Scanner, before the
// zero-copy walk replaced it: the reference TestParseConflictHunks_IsTheScannerParser
// holds parseConflictHunks to, byte for byte.

// refParseConflictHunks scans content for `<<<<<<<` / `|||||||` / `=======`
// / `>>>>>>>` markers and returns one ConflictHunk per matched region.
// Robust to:
//   - 2-way (`<<<<<<<`, `=======`, `>>>>>>>`) and diff3
//     (`<<<<<<<`, `|||||||`, `=======`, `>>>>>>>`) conflict styles.
//   - Markers with optional trailing label (`<<<<<<< HEAD`, etc).
//   - Stray markers (e.g. one `<<<<<<<` without a matching closer) are
//     skipped — the caller surfaces the partial state via Files but
//     the hunk list stops at the last complete region.
func refParseConflictHunks(content string) []ConflictHunk {
	var hunks []ConflictHunk
	lines := refSplitLinesPreserve(content)
	state := 0 // 0=outside, 1=in-ours, 2=in-base (diff3), 3=in-theirs
	var cur ConflictHunk
	for i, ln := range lines {
		switch {
		case state == 0 && strings.HasPrefix(ln, "<<<<<<<"):
			cur = ConflictHunk{
				StartLine: i + 1,
				OursLabel: strings.TrimSpace(strings.TrimPrefix(ln, "<<<<<<<")),
			}
			state = 1
		case state == 1 && strings.HasPrefix(ln, "|||||||"):
			state = 2
		case (state == 1 || state == 2) && strings.HasPrefix(ln, "======="):
			state = 3
		case state == 3 && strings.HasPrefix(ln, ">>>>>>>"):
			cur.EndLine = i + 1
			cur.TheirsLabel = strings.TrimSpace(strings.TrimPrefix(ln, ">>>>>>>"))
			cur.ContextBefore = refTakeContext(lines, cur.StartLine-1, -3)
			cur.ContextAfter = refTakeContext(lines, cur.EndLine-1, +3)
			hunks = append(hunks, cur)
			cur = ConflictHunk{}
			state = 0
		case state == 1:
			cur.OursLines = append(cur.OursLines, ln)
		case state == 2:
			cur.BaseLines = append(cur.BaseLines, ln)
		case state == 3:
			cur.TheirsLines = append(cur.TheirsLines, ln)
		}
	}
	return hunks
}

// refTakeContext returns up to abs(n) lines around lines[idx] (excluding
// idx itself). Negative n grabs preceding lines (in original order),
// positive n grabs following lines.
func refTakeContext(lines []string, idx, n int) []string {
	if n == 0 {
		return nil
	}
	if n < 0 {
		start := idx + n
		if start < 0 {
			start = 0
		}
		if start >= idx {
			return nil
		}
		out := make([]string, idx-start)
		copy(out, lines[start:idx])
		return out
	}
	end := idx + 1 + n
	if end > len(lines) {
		end = len(lines)
	}
	if idx+1 >= end {
		return nil
	}
	out := make([]string, end-(idx+1))
	copy(out, lines[idx+1:end])
	return out
}

// refSplitLinesPreserve splits content into lines without using
// strings.Split (which loses the empty-trailing-newline distinction).
// We use bufio.Scanner with the default SplitLines, which strips the
// terminator — that's fine because the parser only inspects content
// per-line and doesn't reassemble the file.
func refSplitLinesPreserve(content string) []string {
	var lines []string
	sc := bufio.NewScanner(strings.NewReader(content))
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		lines = append(lines, sc.Text())
	}
	return lines
}
