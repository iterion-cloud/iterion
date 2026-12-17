// Package runtime — conflict handling for the deferred squash merge.
//
// When `git merge --squash` hits a content conflict, the conventional
// "merge fails → reset the worktree" rollback (see trySquashMerge)
// throws away the conflict markers the operator would need to resolve
// them by hand. The conflict-resolver feature flips that: on a conflict
// we leave the worktree in the conflicted state (UU files in the index,
// markers in the worktree files) and surface structured ConflictFile
// records so the studio can render a per-file, per-hunk resolver UI.
//
// This file defines the data shapes, the parser, and the three
// operations the resolver UI needs (stage a resolved file, finalize
// the squash commit, abort the merge).
package runtime

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/iterion-cloud/iterion/internal/envtrust"
)

// ConflictHunk is a single `<<<<<<< … ======= … >>>>>>>` region inside
// a conflicted file. Line numbers are 1-indexed and refer to positions
// in the current on-disk content of the file (markers included).
type ConflictHunk struct {
	// StartLine is the line carrying the `<<<<<<<` marker.
	StartLine int `json:"start_line"`
	// EndLine is the line carrying the matching `>>>>>>>` marker.
	EndLine int `json:"end_line"`
	// OursLabel is the text following `<<<<<<< ` on StartLine (usually
	// "HEAD" or a branch name). Useful for the UI's "Take ours" label.
	OursLabel string `json:"ours_label,omitempty"`
	// TheirsLabel is the text following `>>>>>>> ` on EndLine.
	TheirsLabel string `json:"theirs_label,omitempty"`
	// OursLines is the lines between `<<<<<<<` and the first divider
	// (`|||||||` in diff3 mode, `=======` otherwise). May be empty.
	OursLines []string `json:"ours_lines"`
	// BaseLines is the lines between `|||||||` and `=======` (diff3
	// merge.conflictStyle only). Nil/empty for the default 2-way style.
	BaseLines []string `json:"base_lines,omitempty"`
	// TheirsLines is the lines between `=======` and `>>>>>>>`.
	TheirsLines []string `json:"theirs_lines"`
	// ContextBefore is up to 3 lines immediately preceding StartLine
	// (file order), useful for the LLM resolver prompt.
	ContextBefore []string `json:"context_before,omitempty"`
	// ContextAfter is up to 3 lines immediately following EndLine.
	ContextAfter []string `json:"context_after,omitempty"`
}

// ConflictFile is one path in the worktree that git left in a
// conflicted state. Content is the full on-disk content including
// markers — the studio renders it directly in the editor.
type ConflictFile struct {
	// Path is repo-root-relative (forward slashes).
	Path string `json:"path"`
	// Content is the current worktree content of the file, markers
	// included. Empty when ReadErr is non-empty.
	Content string `json:"content"`
	// Hunks is the list of conflict regions parsed from Content. May
	// be empty when the index has unmerged stages but the worktree
	// file no longer contains markers (rare: operator started a
	// manual resolve and saved without `git add`).
	Hunks []ConflictHunk `json:"hunks"`
	// ReadErr surfaces a file-read error so the UI can show a row
	// per conflicted path even when one is unreadable.
	ReadErr string `json:"read_err,omitempty"`
}

// ConflictDetail is the parsed conflict state of a repo. Empty Files
// means there's nothing to resolve.
type ConflictDetail struct {
	// Files lists each conflicted path, in lexical order so the UI is
	// stable across refreshes.
	Files []ConflictFile `json:"files"`
}

// MergeConflictError wraps the original `git merge --squash` output
// and the list of conflicted paths. Returned by trySquashMerge when
// the failure is a content conflict (callers should NOT roll back the
// worktree). Other merge failures use the plain fmt.Errorf path.
type MergeConflictError struct {
	// Files is the repo-root-relative paths git reported as unmerged.
	Files []string
	// Output is the original combined output from `git merge --squash`,
	// preserved for logs even when the UI uses the parsed Files list.
	Output string
}

func (e *MergeConflictError) Error() string {
	if len(e.Files) == 1 {
		return fmt.Sprintf("merge conflict in %s", e.Files[0])
	}
	return fmt.Sprintf("merge conflict in %d files", len(e.Files))
}

// conflictMarkerPrefixes is the canonical set of git-emitted conflict
// marker prefixes the parser AND every caller scanning content for
// "is this still conflicted" must agree on. Exported via
// HasConflictMarkers so the agent-resolver pre-flight, the parser,
// and any future caller stay in lock-step if a fifth style is ever
// introduced.
var conflictMarkerPrefixes = [...]string{"<<<<<<<", "=======", ">>>>>>>", "|||||||"}

// HasConflictMarkers returns true when content still contains a
// `<<<<<<<` / `=======` / `>>>>>>>` / `|||||||` marker. Shares the
// prefix list with the parser so the two never drift.
func HasConflictMarkers(content string) bool {
	for _, line := range strings.Split(content, "\n") {
		for _, p := range conflictMarkerPrefixes {
			if strings.HasPrefix(line, p) {
				return true
			}
		}
	}
	return false
}

// UnmergedPaths returns the repo-root-relative paths git considers
// unmerged. Cheaper than ParseConflicts when callers only need
// membership testing — no per-file content reads, no marker parsing.
func UnmergedPaths(repoRoot string) ([]string, error) {
	if repoRoot == "" {
		return nil, fmt.Errorf("repo root required")
	}
	return unmergedPaths(repoRoot)
}

// unmergedPaths returns the repo-root-relative paths git considers
// unmerged (any stage 1/2/3 entry from `git ls-files -u`). Returns nil
// + nil when the merge cleanly completed (no conflicts). Returns nil +
// err on a git failure — callers should treat that as "couldn't tell"
// rather than "no conflicts".
func unmergedPaths(repoRoot string) ([]string, error) {
	entries, err := unmergedEntries(repoRoot)
	if err != nil || len(entries) == 0 {
		return nil, err
	}
	paths := make([]string, 0, len(entries))
	for _, e := range entries {
		paths = append(paths, e.path)
	}
	return paths, nil
}

// unmergedEntry is one unmerged path and whether any of its index stages
// records a symbolic link.
type unmergedEntry struct {
	path string
	link bool
}

// gitLinkMode is the index mode of a symbolic link. A link at ANY stage
// refuses the path, the merge base's included: under core.symlinks=false,
// `git add` of an unmerged path takes its mode from stage 2, else stage 1,
// so a base link with no stage 2 would stage the resolution as a link.
const gitLinkMode = "120000"

// unmergedEntries is unmergedPaths with each path's link flag, in git's
// order.
func unmergedEntries(repoRoot string) ([]unmergedEntry, error) {
	cmd, cancel := gitCmd("-C", repoRoot, "ls-files", "--unmerged", "-z")
	out, err := cmd.Output()
	cancel()
	if err != nil {
		return nil, fmt.Errorf("git ls-files --unmerged: %w", err)
	}
	if len(out) == 0 {
		return nil, nil
	}
	// `ls-files -u -z` emits one NUL-terminated record per stage entry
	// (so a 3-stage conflict produces 3 lines). Format:
	//     <mode> <sha1> <stage>\t<path>\0
	// We de-dup paths because the resolver acts at file granularity.
	index := map[string]int{}
	var entries []unmergedEntry
	for _, rec := range strings.Split(strings.TrimRight(string(out), "\x00"), "\x00") {
		mode, path, ok := indexRecord(rec)
		if !ok {
			continue
		}
		i, seen := index[path]
		if !seen {
			i = len(entries)
			index[path] = i
			entries = append(entries, unmergedEntry{path: path})
		}
		if mode == gitLinkMode {
			entries[i].link = true
		}
	}
	return entries, nil
}

// indexRecord splits one `ls-files -s`/`-u` record into its mode and path.
func indexRecord(rec string) (mode, path string, ok bool) {
	tab := strings.IndexByte(rec, '\t')
	if tab < 0 || tab+1 >= len(rec) {
		return "", "", false
	}
	mode, _, _ = strings.Cut(rec[:tab], " ")
	return mode, rec[tab+1:], true
}

// indexRecordsLink reports whether any index entry of path (any stage)
// records a symbolic link.
func indexRecordsLink(repoRoot, path string) (bool, error) {
	out, stderr, err := runGit(repoRoot, "ls-files", "-s", "-z", "--", ":(literal)"+path)
	if err != nil {
		return false, fmt.Errorf("git ls-files -s %s: %v\nstderr: %s", path, err, stderr)
	}
	for _, rec := range strings.Split(out, "\x00") {
		if mode, p, ok := indexRecord(rec); ok && p == path && mode == gitLinkMode {
			return true, nil
		}
	}
	return false, nil
}

// errConflictLink is the refusal of a conflicted path the index records as
// a symbolic link: its content is the link itself, which the resolver
// neither shows nor writes.
func errConflictLink(path string) error {
	return fmt.Errorf("%s is a symbolic link; resolve it with git", path)
}

// errConflictNotRegular is the refusal of a conflicted path whose worktree
// entry is not a regular file (a link, a directory, a device).
func errConflictNotRegular(path string) error {
	return fmt.Errorf("%s is not a regular file; resolve it with git", path)
}

// errConflictLinkedParent is the refusal of a conflicted path one of whose
// parent directories is a symbolic link, or is not the directory the walk
// saw: the path would be reached through another directory of the
// repository than the one it names.
func errConflictLinkedParent(path string) error {
	return fmt.Errorf("%s lies under a symbolic link or a directory that changed; resolve it with git", path)
}

// errConflictHardLinked is the refusal of a conflicted file that has other
// names (hard links): its bytes are those of another path too.
func errConflictHardLinked(path string) error {
	return fmt.Errorf("%s has other names (hard links); resolve it with git", path)
}

// conflictParent opens, under root, the directory holding the conflicted
// path and returns it with the path's last component. Each parent
// component is opened as the very entry Lstat saw there (os.SameFile): a
// symbolic link has an entry of its own, distinct from the directory it
// names, so a parent that is a link, or that became one meanwhile, is
// refused. os.Root alone keeps a path inside the repository but follows a
// link from one of its directories to another, .git included. The caller
// closes the returned root.
func conflictParent(root *os.Root, path string) (*os.Root, string, error) {
	parts := strings.Split(filepath.ToSlash(path), "/")
	cur, err := root.OpenRoot(".")
	if err != nil {
		return nil, "", err
	}
	for _, comp := range parts[:len(parts)-1] {
		fi, err := cur.Lstat(comp)
		if err != nil {
			_ = cur.Close()
			return nil, "", err
		}
		sub, err := cur.OpenRoot(comp)
		_ = cur.Close()
		if err != nil {
			return nil, "", err
		}
		opened, err := sub.Stat(".")
		if err != nil {
			_ = sub.Close()
			return nil, "", err
		}
		if !os.SameFile(fi, opened) {
			_ = sub.Close()
			return nil, "", errConflictLinkedParent(path)
		}
		cur = sub
	}
	return cur, parts[len(parts)-1], nil
}

// readConflictFile reads at most limit bytes of the worktree content of the
// conflicted path through root: a path the index records as a link is
// refused, the path is resolved inside the repository only and through no
// linked directory (conflictParent), its final component must be a regular
// file (Lstat) with no other name, and the file opened must be that same
// file. A file longer than limit is refused with over, never read whole.
func readConflictFile(root *os.Root, path string, link bool, limit int64, over func(path string) error) ([]byte, error) {
	if link {
		return nil, errConflictLink(path)
	}
	dir, name, err := conflictParent(root, path)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	before, err := dir.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !before.Mode().IsRegular() {
		return nil, errConflictNotRegular(path)
	}
	f, err := dir.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if err := sameRegularFile(f, before, path); err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, over(path)
	}
	return data, nil
}

// sameRegularFile refuses an opened file that is not the regular file
// Lstat saw at its path (the entry changed in between), and one that has
// other names (hard links).
func sameRegularFile(f *os.File, before os.FileInfo, path string) error {
	opened, err := f.Stat()
	if err != nil {
		return err
	}
	if !opened.Mode().IsRegular() || !os.SameFile(before, opened) {
		return errConflictNotRegular(path)
	}
	if hardLinked(opened) {
		return errConflictHardLinked(path)
	}
	return nil
}

// writeConflictFile writes content to the conflicted path through root,
// under readConflictFile's rules: a link-typed path is refused, the path
// stays inside the repository and reaches it through no linked directory,
// an existing entry must be a regular file with no other name and is the
// file written, and an absent one is created, never opened through an
// entry that appeared meanwhile.
func writeConflictFile(root *os.Root, path, content string, link bool) error {
	if link {
		return errConflictLink(path)
	}
	dir, name, err := conflictParent(root, path)
	if err != nil {
		return err
	}
	defer dir.Close()
	before, err := dir.Lstat(name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		f, err := dir.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err != nil {
			return err
		}
		_, werr := f.WriteString(content)
		return errors.Join(werr, f.Close())
	case err != nil:
		return err
	case !before.Mode().IsRegular():
		return errConflictNotRegular(path)
	}
	f, err := dir.OpenFile(name, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	if err := sameRegularFile(f, before, path); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Truncate(0); err != nil {
		_ = f.Close()
		return err
	}
	_, werr := f.WriteString(content)
	return errors.Join(werr, f.Close())
}

// EnvConflictMaxFileMB bounds, in MiB, the content of one conflicted file
// ParseConflicts reads; EnvConflictMaxTotalMB bounds, in MiB, the JSON the
// listing's files encode to (conflictFileJSONLen), which repeats a file's
// lines in its hunks and their context and escapes them, so it can reach
// about 24 times the bytes read. A file over either bound is listed with
// its refusal in ReadErr and no content, never read whole; a listing whose
// refusals alone exceed the JSON bound fails, naming the variable.
const (
	EnvConflictMaxFileMB  = "ITERION_MERGE_CONFLICT_MAX_FILE_MB"
	EnvConflictMaxTotalMB = "ITERION_MERGE_CONFLICT_MAX_TOTAL_MB"
)

// The default bounds of a conflict listing: 8 MiB read of one file, 32 MiB
// of JSON for the listing's files.
const (
	defaultConflictMaxFileMB  = 8
	defaultConflictMaxTotalMB = 32
)

// jsonStringLen is the length of s as encoding/json encodes it with its
// default HTML escaping (the encoder the HTTP routes use), quotes included,
// computed without encoding it. It follows appendString of
// encoding/json/encode.go byte for byte; TestConflictFileJSONLen_IsTheEncodedLength
// holds it to the encoder's output.
func jsonStringLen(s string) int64 {
	n := int64(2)
	for i := 0; i < len(s); {
		b := s[i]
		if b < utf8.RuneSelf {
			switch {
			case b == '\\' || b == '"' || b == '\b' || b == '\f' || b == '\n' || b == '\r' || b == '\t':
				n += 2
			case b < 0x20 || b == '<' || b == '>' || b == '&':
				n += 6
			default:
				n++
			}
			i++
			continue
		}
		c, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case c == utf8.RuneError && size == 1:
			n += 6
		case c == '\u2028' || c == '\u2029':
			n += 6
		default:
			n += int64(size)
		}
		i += size
	}
	return n
}

// jsonStringsLen is the encoded length of a []string field's value: null
// for a nil slice, else the bracketed, comma-separated strings.
func jsonStringsLen(ss []string) int64 {
	if ss == nil {
		return 4
	}
	n := int64(2)
	for i, s := range ss {
		if i > 0 {
			n++
		}
		n += jsonStringLen(s)
	}
	return n
}

// jsonIntLen is the encoded length of an int.
func jsonIntLen(v int) int64 {
	return int64(len(strconv.Itoa(v)))
}

// conflictHunkJSONLen is the encoded length of h, by ConflictHunk's json
// tags: a key costs its quoted name and a colon, a field after the first a
// comma, an omitempty string or slice field is absent when empty.
func conflictHunkJSONLen(h ConflictHunk) int64 {
	n := int64(2) // {}
	field := func(name string, v int64) {
		if n > 2 {
			n++
		}
		n += int64(len(name)) + 3 + v
	}
	field("start_line", jsonIntLen(h.StartLine))
	field("end_line", jsonIntLen(h.EndLine))
	if h.OursLabel != "" {
		field("ours_label", jsonStringLen(h.OursLabel))
	}
	if h.TheirsLabel != "" {
		field("theirs_label", jsonStringLen(h.TheirsLabel))
	}
	field("ours_lines", jsonStringsLen(h.OursLines))
	if len(h.BaseLines) > 0 {
		field("base_lines", jsonStringsLen(h.BaseLines))
	}
	field("theirs_lines", jsonStringsLen(h.TheirsLines))
	if len(h.ContextBefore) > 0 {
		field("context_before", jsonStringsLen(h.ContextBefore))
	}
	if len(h.ContextAfter) > 0 {
		field("context_after", jsonStringsLen(h.ContextAfter))
	}
	return n
}

// conflictFileJSONLen is the encoded length of f, by ConflictFile's json
// tags, without encoding it.
func conflictFileJSONLen(f ConflictFile) int64 {
	n := int64(2) // {}
	field := func(name string, v int64) {
		if n > 2 {
			n++
		}
		n += int64(len(name)) + 3 + v
	}
	field("path", jsonStringLen(f.Path))
	field("content", jsonStringLen(f.Content))
	hunks := int64(4) // null
	if f.Hunks != nil {
		hunks = 2
		for i, h := range f.Hunks {
			if i > 0 {
				hunks++
			}
			hunks += conflictHunkJSONLen(h)
		}
	}
	field("hunks", hunks)
	if f.ReadErr != "" {
		field("read_err", jsonStringLen(f.ReadErr))
	}
	return n
}

// conflictBoundMB reads the MiB bound env names, as the process inherited
// it (a project .env never speaks for it): unset is def, anything but a
// positive whole number of MiB is an error naming the variable.
func conflictBoundMB(env string, def int64) (int64, error) {
	raw := strings.TrimSpace(envtrust.Inherited(env))
	if raw == "" {
		return def << 20, nil
	}
	mb, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || mb <= 0 || mb > 1<<42 {
		return 0, fmt.Errorf("%s=%q: want a positive whole number of MiB", env, raw)
	}
	return mb << 20, nil
}

// ParseConflicts inspects the worktree at repoRoot and returns the
// current conflict state. The Files list is empty when nothing is
// conflicted — callers should treat that as "no conflicts to resolve"
// rather than an error. Each file is read through readConflictFile: a
// path the index records as a symbolic link, whose worktree entry is not a
// regular file reached inside repoRoot through no linked directory, which
// has other names, or whose content exceeds the bound of one file
// (EnvConflictMaxFileMB) is listed with its refusal in ReadErr and no
// content. Every entry is charged its encoded JSON length against the
// listing's bound (EnvConflictMaxTotalMB): a file whose entry would exceed
// what the entries before it leave is listed with that refusal instead, and
// a refusal that no longer fits fails the listing.
func ParseConflicts(repoRoot string) (ConflictDetail, error) {
	if repoRoot == "" {
		return ConflictDetail{}, fmt.Errorf("repo root required")
	}
	maxFile, err := conflictBoundMB(EnvConflictMaxFileMB, defaultConflictMaxFileMB)
	if err != nil {
		return ConflictDetail{}, err
	}
	maxTotal, err := conflictBoundMB(EnvConflictMaxTotalMB, defaultConflictMaxTotalMB)
	if err != nil {
		return ConflictDetail{}, err
	}
	entries, err := unmergedEntries(repoRoot)
	if err != nil {
		return ConflictDetail{}, err
	}
	files := make([]ConflictFile, 0, len(entries))
	if len(entries) == 0 {
		return ConflictDetail{Files: files}, nil
	}
	root, err := os.OpenRoot(repoRoot)
	if err != nil {
		return ConflictDetail{}, fmt.Errorf("open repo root: %w", err)
	}
	defer root.Close()
	overFile := func(path string) error {
		return fmt.Errorf("%s is larger than the %d MiB of one file the resolver reads (%s); resolve it with git", path, maxFile>>20, EnvConflictMaxFileMB)
	}
	overTotal := func(path string) error {
		return fmt.Errorf("%s was not shown: with the files listed before it, its listing exceeds the %d MiB of JSON one conflict listing serves (%s); resolve it with git", path, maxTotal>>20, EnvConflictMaxTotalMB)
	}
	left := maxTotal
	for i, e := range entries {
		cf := ConflictFile{Path: e.path}
		// An entry's JSON holds its content at least once, so no more
		// than what is left of the listing's bound is read.
		limit, over := maxFile, overFile
		if left < maxFile {
			limit, over = left, overTotal
		}
		raw, readErr := readConflictFile(root, e.path, e.link, limit, over)
		if readErr != nil {
			cf.ReadErr = readErr.Error()
		} else {
			cf.Content = string(raw)
			cf.Hunks = parseConflictHunks(cf.Content)
			if conflictFileJSONLen(cf)+1 > left {
				cf = ConflictFile{Path: e.path, ReadErr: overTotal(e.path).Error()}
			}
		}
		size := conflictFileJSONLen(cf) + 1 // and the comma before the next entry
		if size > left {
			return ConflictDetail{}, fmt.Errorf("the conflict listing exceeds the %d MiB of JSON it serves (%s) with %d of its %d conflicted paths listed; resolve them with git", maxTotal>>20, EnvConflictMaxTotalMB, i, len(entries))
		}
		left -= size
		files = append(files, cf)
	}
	return ConflictDetail{Files: files}, nil
}

// parseConflictHunks scans content for `<<<<<<<` / `|||||||` / `=======`
// / `>>>>>>>` markers and returns one ConflictHunk per matched region.
// Robust to:
//   - 2-way (`<<<<<<<`, `=======`, `>>>>>>>`) and diff3
//     (`<<<<<<<`, `|||||||`, `=======`, `>>>>>>>`) conflict styles.
//   - Markers with optional trailing label (`<<<<<<< HEAD`, etc).
//   - Stray markers (e.g. one `<<<<<<<` without a matching closer) are
//     skipped — the caller surfaces the partial state via Files but
//     the hunk list stops at the last complete region.
func parseConflictHunks(content string) []ConflictHunk {
	var hunks []ConflictHunk
	lines := splitLinesPreserve(content)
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
			cur.ContextBefore = takeContext(lines, cur.StartLine-1, -3)
			cur.ContextAfter = takeContext(lines, cur.EndLine-1, +3)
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

// takeContext returns up to abs(n) lines around lines[idx] (excluding
// idx itself). Negative n grabs preceding lines (in original order),
// positive n grabs following lines.
func takeContext(lines []string, idx, n int) []string {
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

// splitLinesPreserve splits content into lines without using
// strings.Split (which loses the empty-trailing-newline distinction).
// We use bufio.Scanner with the default SplitLines, which strips the
// terminator — that's fine because the parser only inspects content
// per-line and doesn't reassemble the file.
func splitLinesPreserve(content string) []string {
	var lines []string
	sc := bufio.NewScanner(strings.NewReader(content))
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		lines = append(lines, sc.Text())
	}
	return lines
}

// StageResolvedFile writes content to <repoRoot>/<path> (overwriting
// the conflicted version) and runs `git add` to mark it resolved in
// the merge index. Rejects `..` traversal defensively — this is the
// lowest layer that touches the filesystem, so the guard belongs
// here even if every current caller already validates upstream. The write
// goes through writeConflictFile: a path the index records as a symbolic
// link is refused, and so is a worktree entry that is not a regular file
// inside repoRoot.
func StageResolvedFile(repoRoot, path, content string) error {
	if repoRoot == "" {
		return fmt.Errorf("repo root required")
	}
	if path == "" {
		return fmt.Errorf("path required")
	}
	if strings.Contains(path, "..") {
		return fmt.Errorf("path traversal in %q", path)
	}
	link, err := indexRecordsLink(repoRoot, path)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(repoRoot)
	if err != nil {
		return fmt.Errorf("open repo root: %w", err)
	}
	werr := writeConflictFile(root, path, content, link)
	_ = root.Close()
	if werr != nil {
		return fmt.Errorf("write %s: %w", path, werr)
	}
	cmd, cancel := gitCmd("-C", repoRoot, "add", "--", path)
	out, err := cmd.CombinedOutput()
	cancel()
	if err != nil {
		return fmt.Errorf("git add %s: %v\noutput: %s", path, err, string(out))
	}
	return nil
}

// LandingVerdict is what a landing must still answer to: the HEAD the bot's
// verdict judged, the landing state it recorded (the verdict's own JSON),
// and the commit the gate's word landed on — the run's own `done` carries the
// plan flipped, so the staged resolution is compared with THAT commit's
// bytes, never with the pre-flip head. Nil means the run's bot recorded no
// landing verdict — a workflow whose bot keeps no contract — and there is
// nothing to re-judge: the landing commits as before.
type LandingVerdict struct {
	JudgedHead    string
	JudgedTree    string
	LandingCommit string
}

// checkStagedAgainstVerdict re-judges the staged resolution before it is
// committed: every contract file the verdict names must be staged with
// exactly the bytes that verdict judged. A conflict on a contract file is
// otherwise resolved by whoever fills the resolver, and the landing would
// carry a contract nobody's verdict answers for — the owner changes the
// contract between runs, by hand, never inside a run's landing.
func checkStagedAgainstVerdict(repoRoot string, verdict *LandingVerdict) error {
	var parsed struct {
		Table map[string]map[string]any `json:"table"`
	}
	if err := json.Unmarshal([]byte(verdict.JudgedTree), &parsed); err != nil || len(parsed.Table) == 0 {
		return fmt.Errorf("the stored verdict carries no contract files to re-judge the resolution against — land by hand")
	}
	base := verdict.LandingCommit
	if strings.TrimSpace(base) == "" {
		base = verdict.JudgedHead
	}
	// The verdict must describe what the landing carries: the head it judged
	// has to resolve, and to be carried by the landing commit. A stale pair —
	// an earlier attempt's landing with a later attempt's verdict, its bank
	// push failed — would otherwise be judged against bytes nobody's verdict
	// named, in both directions.
	live, liveCancel := gitCmd("-C", repoRoot, "cat-file", "-e", verdict.JudgedHead+"^{commit}")
	if err := live.Run(); err != nil {
		liveCancel()
		return fmt.Errorf("the stored verdict names %s, which does not resolve in this repository — "+
			"the verdict is stale for this landing: re-run the lot, or land by hand",
			verdict.JudgedHead[:min(12, len(verdict.JudgedHead))])
	}
	liveCancel()
	anc, ancCancel := gitCmd("-C", repoRoot, "merge-base", "--is-ancestor", verdict.JudgedHead, base)
	if err := anc.Run(); err != nil {
		ancCancel()
		return fmt.Errorf("the stored verdict describes %s, which the landing commit %s does not carry — "+
			"the verdict is stale for this landing: re-run the lot, or land by hand",
			verdict.JudgedHead[:min(12, len(verdict.JudgedHead))], base[:min(12, len(base))])
	}
	ancCancel()
	paths := make([]string, 0, len(parsed.Table))
	for p := range parsed.Table {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		out, stderr, err := runGit(repoRoot, "ls-files", "-s", "-z", "--", p)
		if err != nil {
			return fmt.Errorf("cannot read the staged entry of %s: %v\nstderr: %s", p, err, stderr)
		}
		entries := []string{}
		for _, e := range strings.Split(out, "\x00") {
			if e != "" {
				entries = append(entries, e)
			}
		}
		if len(entries) != 1 {
			return fmt.Errorf("the resolution leaves %s with %d index entries, want one resolved entry — resolve it once, with the run's version", p, len(entries))
		}
		fields := strings.Fields(entries[0])
		if len(fields) < 2 {
			return fmt.Errorf("cannot read the staged entry of %s: %q", p, entries[0])
		}
		staged := fields[1]
		out, stderr, err = runGit(repoRoot, "ls-tree", "--no-abbrev", base, "--", p)
		if err != nil {
			return fmt.Errorf("cannot read %s at the landed commit %s: %v\nstderr: %s", p, base[:min(12, len(base))], err, stderr)
		}
		// One pathspec naming one file answers with one entry, so the
		// listing is read as a SET and an ambiguity is refused, never
		// resolved by position: picking a line by its rank makes the
		// comparison depend on git's output order, which nothing here
		// guarantees. Zero and several share one verdict — land by hand —
		// because in both cases this check has no single blob to compare.
		blobs := []string{}
		for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
			if f := strings.Fields(l); len(f) >= 3 {
				blobs = append(blobs, f[2])
			}
		}
		if len(blobs) != 1 {
			return fmt.Errorf("the landed commit %s carries %d blobs for %s, want exactly one to compare the resolution with — land by hand",
				base[:min(12, len(base))], len(blobs), p)
		}
		judged := blobs[0]
		if staged != judged {
			return fmt.Errorf("the resolution of %s is not the contract the verdict judged (judged blob %s, staged %s): "+
				"take the run's version, or land by hand", p, judged, staged)
		}
	}
	return nil
}

// FinalizeConflictMerge commits the squash merge with the given
// message. Caller must ensure every conflicted file has been resolved
// + staged first — otherwise git's own check fails the commit and the
// error is returned verbatim. The staged resolution is re-judged
// against the run's stored verdict first: the landing may carry the
// contract files exactly as that verdict judged them. Returns the new
// HEAD SHA on success.
func FinalizeConflictMerge(repoRoot, message string, verdict *LandingVerdict) (string, error) {
	if repoRoot == "" {
		return "", fmt.Errorf("repo root required")
	}
	if strings.TrimSpace(message) == "" {
		return "", fmt.Errorf("commit message required")
	}
	// A run whose bot recorded no landing verdict has no contract to
	// re-judge: the landing commits as before.
	if verdict != nil && strings.TrimSpace(verdict.JudgedHead) != "" && strings.TrimSpace(verdict.JudgedTree) != "" {
		if err := checkStagedAgainstVerdict(repoRoot, verdict); err != nil {
			return "", err
		}
	}
	// Re-check the unmerged set. If anything is still conflicted git
	// refuses the commit, but we surface a friendlier error than
	// "error: Committing is not possible because you have unmerged
	// files" so the UI can highlight the remaining files.
	if remaining, err := unmergedPaths(repoRoot); err == nil && len(remaining) > 0 {
		return "", fmt.Errorf("still unmerged: %s", strings.Join(remaining, ", "))
	}
	out, err := gitCommitMessage(repoRoot, message)
	if err != nil {
		return "", fmt.Errorf("git commit: %v\noutput: %s", err, out)
	}
	newHead := readHEAD(repoRoot)
	if newHead == "" {
		return "", fmt.Errorf("commit succeeded but cannot read new HEAD")
	}
	return newHead, nil
}

// AbortConflictMerge discards a partial squash merge by resetting the
// index + working tree to HEAD. Safe to call when no merge is in
// progress (no-op). Caller is responsible for guarding against
// operator-visible data loss (the UI must confirm before invoking).
func AbortConflictMerge(repoRoot string) error {
	if repoRoot == "" {
		return fmt.Errorf("repo root required")
	}
	cmd, cancel := gitCmd("-C", repoRoot, "reset", "--merge")
	out, err := cmd.CombinedOutput()
	cancel()
	if err != nil {
		return fmt.Errorf("git reset --merge: %v\noutput: %s", err, string(out))
	}
	return nil
}

// GitSymbolicRef returns the short name of HEAD's symbolic ref (e.g.
// "main"). Returns "" + nil on detached HEAD; "" + err on a real git
// failure. Exported so the runview service can persist the merge
// target without re-implementing the symbolic-ref dance.
func GitSymbolicRef(repoRoot string) (string, error) {
	if repoRoot == "" {
		return "", fmt.Errorf("repo root required")
	}
	cmd, cancel := gitCmd("-C", repoRoot, "symbolic-ref", "--quiet", "--short", "HEAD")
	out, err := cmd.Output()
	cancel()
	if err != nil {
		// Exit code 1 with empty output means detached HEAD — not an
		// error worth surfacing. Anything else is a real git failure.
		if exitErr, ok := err.(*exec.ExitError); ok && exitErr.ExitCode() == 1 {
			return "", nil
		}
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}
