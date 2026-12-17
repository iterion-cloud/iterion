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
	"bytes"
	"context"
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
	"unsafe"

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
	return UnmergedPathsCtx(context.Background(), repoRoot)
}

// UnmergedPathsCtx is UnmergedPaths for a caller that can end: once ctx is
// done, git is stopped and the error is ctx's.
func UnmergedPathsCtx(ctx context.Context, repoRoot string) ([]string, error) {
	if repoRoot == "" {
		return nil, fmt.Errorf("repo root required")
	}
	return unmergedPaths(ctx, repoRoot)
}

// UnmergedPathsUpTo is UnmergedPathsCtx for a caller that needs to know
// whether any path is unmerged and to name at most limit of them: it holds
// no more than limit paths, more reports that git listed another one, and
// git is stopped as soon as it does. Once ctx is done, git is stopped and
// the error is ctx's.
func UnmergedPathsUpTo(ctx context.Context, repoRoot string, limit int) (paths []string, more bool, err error) {
	if repoRoot == "" {
		return nil, false, fmt.Errorf("repo root required")
	}
	if limit < 1 {
		return nil, false, fmt.Errorf("unmerged paths: limit %d, want at least 1", limit)
	}
	one := func(string) int64 { return 1 }
	entries, _, err := streamUnmergedEntries(ctx, repoRoot, one, int64(limit))
	if errors.Is(err, errUnmergedOverBudget) {
		more, err = true, nil
	}
	if err != nil {
		return nil, false, err
	}
	for _, e := range entries {
		paths = append(paths, e.path)
	}
	return paths, more, nil
}

// unmergedPaths returns the repo-root-relative paths git considers
// unmerged (any stage 1/2/3 entry from `git ls-files -u`). Returns nil
// + nil when the merge cleanly completed (no conflicts). Returns nil +
// err on a git failure — callers should treat that as "couldn't tell"
// rather than "no conflicts".
func unmergedPaths(ctx context.Context, repoRoot string) ([]string, error) {
	entries, _, err := streamUnmergedEntries(ctx, repoRoot, nil, 0)
	if err != nil || len(entries) == 0 {
		return nil, err
	}
	paths := make([]string, 0, len(entries))
	for _, e := range entries {
		paths = append(paths, e.path)
	}
	return paths, nil
}

// unmergedEntry is one unmerged path, whether any of its index stages
// records a symbolic link, and what a bounded listing reserves for it
// (conflictRefusals.reserve; 0 in an unbounded read).
type unmergedEntry struct {
	path    string
	link    bool
	reserve int64
}

// gitLinkMode is the index mode of a symbolic link. A link at ANY stage
// refuses the path, the merge base's included: under core.symlinks=false,
// `git add` of an unmerged path takes its mode from stage 2, else stage 1,
// so a base link with no stage 2 would stage the resolution as a link.
const gitLinkMode = "120000"

// errUnmergedOverBudget ends a bounded read of the unmerged paths: the next
// path's reservation would take the sum past the read's budget.
var errUnmergedOverBudget = errors.New("the unmerged paths exceed the listing's budget")

// streamUnmergedEntries reads `git ls-files --unmerged -z` as git writes
// it — one NUL-terminated `<mode> <object> <stage>\t<path>` record per stage
// entry — and returns each path once, in git's order, with its link flag.
// The records go through one fixed 64 KiB buffer (a longer record is
// gathered in a second one) and only a new path's bytes are copied. With reserve, each new path is reserved its share of budget as it
// arrives, and once the next one would pass budget the read stops, git is
// killed, and the paths read before it come back with errUnmergedOverBudget:
// no more paths are held than the listing could list. Once ctx is done, git is killed and the error is
// ctx's.
func streamUnmergedEntries(ctx context.Context, repoRoot string, reserve func(path string) int64, budget int64) ([]unmergedEntry, int64, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	cmd, cancel := gitCmd("-C", repoRoot, "ls-files", "--unmerged", "-z")
	defer cancel()
	defer context.AfterFunc(ctx, cancel)()
	stderr := &headWriter{max: 4 << 10}
	cmd.Stderr = stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, 0, fmt.Errorf("git ls-files --unmerged: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return nil, 0, fmt.Errorf("git ls-files --unmerged: %w", err)
	}
	stop := func(err error) ([]unmergedEntry, int64, error) {
		cancel()
		_ = cmd.Wait()
		return nil, 0, err
	}
	br := bufio.NewReaderSize(stdout, 64<<10)
	index := map[string]int{}
	var entries []unmergedEntry
	var reserved int64
	var long []byte
	for {
		rec, rerr := br.ReadSlice(0)
		if rerr == bufio.ErrBufferFull {
			long = append(long[:0], rec...)
			for rerr == bufio.ErrBufferFull {
				if reserve != nil && int64(len(long)) > budget {
					cancel()
					_ = cmd.Wait()
					return entries, reserved, errUnmergedOverBudget
				}
				rec, rerr = br.ReadSlice(0)
				long = append(long, rec...)
			}
			rec = long
		}
		if err := ctx.Err(); err != nil {
			return stop(err)
		}
		if rerr != nil && rerr != io.EOF {
			return stop(fmt.Errorf("git ls-files --unmerged: %w", rerr))
		}
		if n := len(rec); n > 0 && rec[n-1] == 0 {
			rec = rec[:n-1]
		}
		if mode, path, ok := indexRecordBytes(rec); ok {
			link := string(mode) == gitLinkMode
			if i, seen := index[string(path)]; seen {
				entries[i].link = entries[i].link || link
			} else {
				e := unmergedEntry{path: string(path), link: link}
				if reserve != nil {
					e.reserve = reserve(e.path)
					if reserved+e.reserve > budget {
						cancel()
						_ = cmd.Wait()
						return entries, reserved, errUnmergedOverBudget
					}
					reserved += e.reserve
				}
				index[e.path] = len(entries)
				entries = append(entries, e)
			}
		}
		if rerr == io.EOF {
			break
		}
	}
	if err := cmd.Wait(); err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return nil, 0, cerr
		}
		return nil, 0, fmt.Errorf("git ls-files --unmerged: %w: %s", err, strings.TrimSpace(string(stderr.b)))
	}
	return entries, reserved, nil
}

// headWriter keeps the first max bytes written to it and drops the rest.
type headWriter struct {
	b   []byte
	max int
}

func (w *headWriter) Write(p []byte) (int, error) {
	if room := w.max - len(w.b); room > 0 {
		w.b = append(w.b, p[:min(room, len(p))]...)
	}
	return len(p), nil
}

// indexRecordBytes is indexRecord over a record's bytes, copying nothing.
func indexRecordBytes(rec []byte) (mode, path []byte, ok bool) {
	tab := bytes.IndexByte(rec, '\t')
	if tab < 0 || tab+1 >= len(rec) {
		return nil, nil, false
	}
	mode = rec[:tab]
	if sp := bytes.IndexByte(mode, ' '); sp >= 0 {
		mode = mode[:sp]
	}
	return mode, rec[tab+1:], true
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

// conflictRefusal is why the resolver neither shows nor writes a
// conflicted path: the repository-relative path and one reason of a fixed
// set, never a server path. Its text is the read_err the listing serves
// and the error a resolution returns.
type conflictRefusal struct {
	path   string
	reason string
}

func (e *conflictRefusal) Error() string { return e.path + " " + e.reason }

// The reasons of a refusal that depend on no bound. With the bounded ones
// (conflictRefusals) and the operating system's capped word
// (asConflictRefusal), they are every reason a refusal carries, so the
// listing knows the longest refusal of a path before reading it.
const (
	reasonLink         = "is a symbolic link; resolve it with git"
	reasonNotRegular   = "is not a regular file; resolve it with git"
	reasonLinkedParent = "lies under a symbolic link or a directory that changed; resolve it with git"
	reasonHardLinked   = "has other names (hard links); resolve it with git"
	reasonChanged      = "changed while it was read; resolve it with git"
	reasonOSPrefix     = "could not be accessed ("
	reasonOSSuffix     = "); resolve it with git"
)

// conflictErrDetailMax caps the operating system's word kept in a refusal.
const conflictErrDetailMax = 64

// errConflictLink is the refusal of a conflicted path the index records as
// a symbolic link: its content is the link itself, which the resolver
// neither shows nor writes.
func errConflictLink(path string) error { return &conflictRefusal{path, reasonLink} }

// errConflictNotRegular is the refusal of a conflicted path whose worktree
// entry is not a regular file (a link, a directory, a device).
func errConflictNotRegular(path string) error { return &conflictRefusal{path, reasonNotRegular} }

// errConflictLinkedParent is the refusal of a conflicted path one of whose
// parent directories is a symbolic link, or is not the directory the walk
// saw: the path would be reached through another directory of the
// repository than the one it names.
func errConflictLinkedParent(path string) error {
	return &conflictRefusal{path, reasonLinkedParent}
}

// errConflictHardLinked is the refusal of a conflicted file that has other
// names (hard links): its bytes are those of another path too.
func errConflictHardLinked(path string) error { return &conflictRefusal{path, reasonHardLinked} }

// asConflictRefusal is err as the refusal of path: a refusal as it is, any
// other error reduced to the operating system's own word on it — the
// PathError's cause, without the path it names, which is the server's
// absolute path of the clone — kept as printable ASCII JSON writes as is,
// at most conflictErrDetailMax bytes.
func asConflictRefusal(path string, err error) error {
	var r *conflictRefusal
	if errors.As(err, &r) {
		return r
	}
	var pe *fs.PathError
	if errors.As(err, &pe) {
		err = pe.Err
	}
	msg := err.Error()
	detail := make([]byte, 0, min(len(msg), conflictErrDetailMax))
	for i := 0; i < len(msg) && len(detail) < conflictErrDetailMax; i++ {
		c := msg[i]
		if c < 0x20 || c > 0x7e || c == '"' || c == '\\' || c == '<' || c == '>' || c == '&' {
			c = '?'
		}
		detail = append(detail, c)
	}
	return &conflictRefusal{path, reasonOSPrefix + string(detail) + reasonOSSuffix}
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

// readConflictFile reads the worktree content of the conflicted path
// through root into *buf and returns its length: a path the index records
// as a link is refused, the path is resolved inside the repository only and
// through no linked directory (conflictParent), its final component must be
// a regular file (Lstat) with no other name, and the file opened must be
// that same file. At most limit bytes are read: a longer file is refused
// with the over reason, never read whole, and one that grew past the size
// Lstat saw is refused as changed. *buf is reused from one call to the
// next; it grows to at least twice its capacity, up to bufMax bytes. Every
// error is a *conflictRefusal (asConflictRefusal).
func readConflictFile(root *os.Root, path string, link bool, limit int64, buf *[]byte, bufMax int64, over string) (n int, err error) {
	defer func() {
		if err != nil {
			err = asConflictRefusal(path, err)
		}
	}()
	if link {
		return 0, errConflictLink(path)
	}
	dir, name, err := conflictParent(root, path)
	if err != nil {
		return 0, err
	}
	defer dir.Close()
	before, err := dir.Lstat(name)
	if err != nil {
		return 0, err
	}
	if !before.Mode().IsRegular() {
		return 0, errConflictNotRegular(path)
	}
	f, err := dir.Open(name)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	if err := sameRegularFile(f, before, path); err != nil {
		return 0, err
	}
	want := min(before.Size(), limit) + 1
	if int64(cap(*buf)) < want {
		*buf = make([]byte, max(want, min(2*int64(cap(*buf)), bufMax)))
	}
	b := (*buf)[:want]
	for n < len(b) {
		m, rerr := f.Read(b[n:])
		n += m
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return 0, rerr
		}
	}
	if int64(n) > limit {
		return 0, &conflictRefusal{path, over}
	}
	if int64(n) > before.Size() {
		return 0, &conflictRefusal{path, reasonChanged}
	}
	return n, nil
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
// entry that appeared meanwhile. Every error is a *conflictRefusal
// (asConflictRefusal).
func writeConflictFile(root *os.Root, path, content string, link bool) (err error) {
	defer func() {
		if err != nil {
			err = asConflictRefusal(path, err)
		}
	}()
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
// ParseConflicts reads. EnvConflictMaxTotalMB bounds, in MiB, what one
// listing holds and serves: the JSON its entries encode to (which repeats a
// file's lines in its hunks and their context and escapes them, up to
// about 24 times the bytes read), the line references and hunks it builds,
// and its per-path records. A file over either bound is listed with its
// refusal in ReadErr and no content, never read whole nor parsed; every
// path is reserved its longest refusal as git lists it, and a listing whose
// reservations exceed the bound fails, naming the variable.
const (
	EnvConflictMaxFileMB  = "ITERION_MERGE_CONFLICT_MAX_FILE_MB"
	EnvConflictMaxTotalMB = "ITERION_MERGE_CONFLICT_MAX_TOTAL_MB"
)

// The default bounds of a conflict listing: 4 MiB read of one file, 16 MiB
// held and served by the listing — a listing's weight under them (about
// 45 MiB) fits one organization's share of the listings' ceiling on a 1Gi
// server (pkg/server/conflict_admission.go).
const (
	defaultConflictMaxFileMB  = 4
	defaultConflictMaxTotalMB = 16
)

// maxConflictBoundMB is the largest bound, in MiB, either variable takes
// (1 TiB): a weight built from the bounds (ConflictListingBounds, the
// multiples a caller admits) stays far inside an int64.
const maxConflictBoundMB = 1 << 20

// conflictBoundMB reads the MiB bound env names, as the process inherited
// it (a project .env never speaks for it): unset is def, anything but a
// whole number of MiB from 1 to maxConflictBoundMB is an error naming the
// variable.
func conflictBoundMB(env string, def int64) (int64, error) {
	return ConflictBoundMB(env, def)
}

// ConflictBoundMB is conflictBoundMB for a bound of the conflict resolver
// read outside this package: def MiB when unset, in bytes.
func ConflictBoundMB(env string, def int64) (int64, error) {
	raw := strings.TrimSpace(envtrust.Inherited(env))
	if raw == "" {
		return def << 20, nil
	}
	mb, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || mb <= 0 || mb > maxConflictBoundMB {
		return 0, fmt.Errorf("%s=%q: want a whole number of MiB from 1 to %d", env, raw, maxConflictBoundMB)
	}
	return mb << 20, nil
}

// conflictBounds reads the bound of one file and of one listing, in bytes.
func conflictBounds() (maxFile, maxTotal int64, err error) {
	if maxFile, err = conflictBoundMB(EnvConflictMaxFileMB, defaultConflictMaxFileMB); err != nil {
		return 0, 0, err
	}
	if maxTotal, err = conflictBoundMB(EnvConflictMaxTotalMB, defaultConflictMaxTotalMB); err != nil {
		return 0, 0, err
	}
	return maxFile, maxTotal, nil
}

// conflictListingFixed is what a listing allocates whatever its paths: the
// git call that lists them and its 64 KiB reader, the repository root.
const conflictListingFixed = 1 << 20

// conflictListingHold bounds what ParseConflicts holds under these bounds,
// and what it allocates besides the transient walk of each path it opens
// (its directories' handles and stats, garbage once the next path is
// opened): the listing's budget, its file buffer (grown to at least twice
// its size each time, up to the one-file bound: less than three times that
// bound summed) and conflictListingFixed.
func conflictListingHold(maxFile, maxTotal int64) int64 {
	return maxTotal + 3*(maxFile+1) + conflictListingFixed
}

// ConflictListingSize is what one conflict listing may take under the
// current bounds: Hold, what ParseConflicts allocates
// (conflictListingHold), and FilesJSON, the most its files encode to
// (AppendConflictFilesJSON) — the listing's budget, which counts each
// entry's JSON. A malformed bound is an error naming its variable.
type ConflictListingSize struct {
	Hold, FilesJSON int64
}

// ConflictListingBounds reads the conflict bounds into a ConflictListingSize.
func ConflictListingBounds() (ConflictListingSize, error) {
	maxFile, maxTotal, err := conflictBounds()
	if err != nil {
		return ConflictListingSize{}, err
	}
	return ConflictListingSize{Hold: conflictListingHold(maxFile, maxTotal), FilesJSON: maxTotal}, nil
}

// AllocSize bounds what the Go allocator takes for one object of n bytes
// (allocSize): the size a caller charges a buffer it allocates at.
func AllocSize(n int64) int64 { return allocSize(n) }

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

// jsonList is a []string field as encoding/json writes it: its element
// count and its encoded length — null for a nil slice.
type jsonList struct {
	n   int
	len int64
}

// listOf is ss as a jsonList.
func listOf(ss []string) jsonList {
	if ss == nil {
		return jsonList{0, 4}
	}
	n := int64(2)
	for i, s := range ss {
		if i > 0 {
			n++
		}
		n += jsonStringLen(s)
	}
	return jsonList{len(ss), n}
}

// jsonIntLen is the encoded length of an int: its decimal digits and sign,
// counted without formatting it.
func jsonIntLen(v int) int64 {
	n := int64(1)
	if v < 0 {
		n++
	}
	for v <= -10 || v >= 10 {
		v /= 10
		n++
	}
	return n
}

// jsonObject accumulates the encoded length of a JSON object field by
// field: a key costs its quoted name and a colon, a field after the first a
// comma.
type jsonObject struct{ n int64 }

func (o *jsonObject) field(name string, v int64) {
	if o.n > 0 {
		o.n++
	}
	o.n += int64(len(name)) + 3 + v
}

func (o *jsonObject) len() int64 { return o.n + 2 }

// hunkJSONLen is the encoded length of a ConflictHunk with these fields,
// by its json tags: an omitempty string or slice field is absent when
// empty.
func hunkJSONLen(startLine, endLine int, oursLabel, theirsLabel string, ours, base, theirs, before, after jsonList) int64 {
	var o jsonObject
	o.field("start_line", jsonIntLen(startLine))
	o.field("end_line", jsonIntLen(endLine))
	if oursLabel != "" {
		o.field("ours_label", jsonStringLen(oursLabel))
	}
	if theirsLabel != "" {
		o.field("theirs_label", jsonStringLen(theirsLabel))
	}
	o.field("ours_lines", ours.len)
	if base.n > 0 {
		o.field("base_lines", base.len)
	}
	o.field("theirs_lines", theirs.len)
	if before.n > 0 {
		o.field("context_before", before.len)
	}
	if after.n > 0 {
		o.field("context_after", after.len)
	}
	return o.len()
}

// conflictHunkJSONLen is the encoded length of h.
func conflictHunkJSONLen(h ConflictHunk) int64 {
	return hunkJSONLen(h.StartLine, h.EndLine, h.OursLabel, h.TheirsLabel,
		listOf(h.OursLines), listOf(h.BaseLines), listOf(h.TheirsLines), listOf(h.ContextBefore), listOf(h.ContextAfter))
}

// fileJSONLen is the encoded length of a ConflictFile from its fields'
// encoded lengths, by its json tags; readErr 0 is an absent read_err.
func fileJSONLen(path, content, hunks, readErr int64) int64 {
	var o jsonObject
	o.field("path", path)
	o.field("content", content)
	o.field("hunks", hunks)
	if readErr > 0 {
		o.field("read_err", readErr)
	}
	return o.len()
}

// conflictFileJSONLen is the encoded length of f, without encoding it.
func conflictFileJSONLen(f ConflictFile) int64 {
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
	var readErr int64
	if f.ReadErr != "" {
		readErr = jsonStringLen(f.ReadErr)
	}
	return fileJSONLen(jsonStringLen(f.Path), jsonStringLen(f.Content), hunks, readErr)
}

// JSONStringLen is the length of s as encoding/json encodes it (default
// HTML escaping), quotes included: what AppendJSONString writes.
func JSONStringLen(s string) int64 { return jsonStringLen(s) }

// jsonHex is the digit set appendJSONString writes \u escapes with.
const jsonHex = "0123456789abcdef"

// jsonSafe reports whether encoding/json with HTML escaping writes the
// ASCII byte b as itself.
func jsonSafe(b byte) bool {
	return b >= 0x20 && b != '"' && b != '\\' && b != '<' && b != '>' && b != '&'
}

// AppendJSONString appends s to dst as encoding/json encodes it with its
// default HTML escaping, quotes included — appendString of
// encoding/json/encode.go, byte for byte
// (TestAppendConflictFilesJSON_IsTheEncodersOutput holds the two
// together): it writes exactly JSONStringLen(s) bytes.
func AppendJSONString(dst []byte, s string) []byte {
	dst = append(dst, '"')
	start := 0
	for i := 0; i < len(s); {
		if b := s[i]; b < utf8.RuneSelf {
			if jsonSafe(b) {
				i++
				continue
			}
			dst = append(dst, s[start:i]...)
			switch b {
			case '\\', '"':
				dst = append(dst, '\\', b)
			case '\b':
				dst = append(dst, '\\', 'b')
			case '\f':
				dst = append(dst, '\\', 'f')
			case '\n':
				dst = append(dst, '\\', 'n')
			case '\r':
				dst = append(dst, '\\', 'r')
			case '\t':
				dst = append(dst, '\\', 't')
			default:
				dst = append(dst, '\\', 'u', '0', '0', jsonHex[b>>4], jsonHex[b&0xF])
			}
			i++
			start = i
			continue
		}
		c, size := utf8.DecodeRuneInString(s[i:])
		if c == utf8.RuneError && size == 1 {
			dst = append(dst, s[start:i]...)
			dst = append(dst, `\ufffd`...)
			i += size
			start = i
			continue
		}
		if c == '\u2028' || c == '\u2029' {
			dst = append(dst, s[start:i]...)
			dst = append(dst, '\\', 'u', '2', '0', '2', jsonHex[c&0xF])
			i += size
			start = i
			continue
		}
		i += size
	}
	dst = append(dst, s[start:]...)
	return append(dst, '"')
}

// appendJSONList appends ss as encoding/json writes a []string: null for a
// nil slice.
func appendJSONList(dst []byte, ss []string) []byte {
	if ss == nil {
		return append(dst, "null"...)
	}
	dst = append(dst, '[')
	for i, s := range ss {
		if i > 0 {
			dst = append(dst, ',')
		}
		dst = AppendJSONString(dst, s)
	}
	return append(dst, ']')
}

// appendConflictHunkJSON appends h as encoding/json writes it, by its json
// tags (conflictHunkJSONLen bytes).
func appendConflictHunkJSON(dst []byte, h ConflictHunk) []byte {
	dst = append(dst, `{"start_line":`...)
	dst = strconv.AppendInt(dst, int64(h.StartLine), 10)
	dst = append(dst, `,"end_line":`...)
	dst = strconv.AppendInt(dst, int64(h.EndLine), 10)
	if h.OursLabel != "" {
		dst = append(dst, `,"ours_label":`...)
		dst = AppendJSONString(dst, h.OursLabel)
	}
	if h.TheirsLabel != "" {
		dst = append(dst, `,"theirs_label":`...)
		dst = AppendJSONString(dst, h.TheirsLabel)
	}
	dst = append(dst, `,"ours_lines":`...)
	dst = appendJSONList(dst, h.OursLines)
	if len(h.BaseLines) > 0 {
		dst = append(dst, `,"base_lines":`...)
		dst = appendJSONList(dst, h.BaseLines)
	}
	dst = append(dst, `,"theirs_lines":`...)
	dst = appendJSONList(dst, h.TheirsLines)
	if len(h.ContextBefore) > 0 {
		dst = append(dst, `,"context_before":`...)
		dst = appendJSONList(dst, h.ContextBefore)
	}
	if len(h.ContextAfter) > 0 {
		dst = append(dst, `,"context_after":`...)
		dst = appendJSONList(dst, h.ContextAfter)
	}
	return append(dst, '}')
}

// appendConflictFileJSON appends f as encoding/json writes it, by its json
// tags (conflictFileJSONLen bytes).
func appendConflictFileJSON(dst []byte, f ConflictFile) []byte {
	dst = append(dst, `{"path":`...)
	dst = AppendJSONString(dst, f.Path)
	dst = append(dst, `,"content":`...)
	dst = AppendJSONString(dst, f.Content)
	dst = append(dst, `,"hunks":`...)
	if f.Hunks == nil {
		dst = append(dst, "null"...)
	} else {
		dst = append(dst, '[')
		for i, h := range f.Hunks {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst = appendConflictHunkJSON(dst, h)
		}
		dst = append(dst, ']')
	}
	if f.ReadErr != "" {
		dst = append(dst, `,"read_err":`...)
		dst = AppendJSONString(dst, f.ReadErr)
	}
	return append(dst, '}')
}

// ConflictFilesJSONLen is the length of files as encoding/json encodes the
// slice — null when nil — computed without encoding it: what
// AppendConflictFilesJSON writes.
func ConflictFilesJSONLen(files []ConflictFile) int64 {
	if files == nil {
		return 4
	}
	n := int64(2)
	for i, f := range files {
		if i > 0 {
			n++
		}
		n += conflictFileJSONLen(f)
	}
	return n
}

// AppendConflictFilesJSON appends files to dst as encoding/json encodes the
// slice, byte for byte, writing ConflictFilesJSONLen(files) bytes: a caller
// that sizes dst with it encodes a listing in one allocation, where the
// encoder's growing buffer and per-string copies take several times the
// listing.
func AppendConflictFilesJSON(dst []byte, files []ConflictFile) []byte {
	if files == nil {
		return append(dst, "null"...)
	}
	dst = append(dst, '[')
	for i, f := range files {
		if i > 0 {
			dst = append(dst, ',')
		}
		dst = appendConflictFileJSON(dst, f)
	}
	return append(dst, ']')
}

// conflictRefusalJSONLen is the encoded length of the entry refusing path
// for reason (read_err `<path> <reason>`), without building it. A string's
// encoded length is the sum of its parts' when they are cut at an ASCII
// byte, as here: an ASCII byte never belongs to a multi-byte rune.
func conflictRefusalJSONLen(path, reason string) int64 {
	p := jsonStringLen(path)
	return fileJSONLen(p, 2, 4, p+1+jsonStringLen(reason)-2)
}

// conflictEntryRecords is the memory the listing keeps for one path
// besides its entry's JSON and hunks: the path's bytes, its record while
// git lists it (the slice that holds the records grows to at most twice
// their count), its map slot and its entry.
func conflictEntryRecords(path string) int64 {
	return allocSize(int64(len(path))) + 2*int64(unsafe.Sizeof(unmergedEntry{})) + 64 + int64(unsafe.Sizeof(ConflictFile{}))
}

// allocSize bounds what the Go allocator takes for one object of n bytes:
// an object past 32 KiB takes whole 8 KiB pages, a smaller one its size
// class, which wastes less than a quarter of n plus 64 bytes
// (TestAllocSize_BoundsTheAllocator holds it to the allocator's own count
// for sizes up to 64 KiB).
func allocSize(n int64) int64 {
	if n <= 0 {
		return 0
	}
	if n > 32<<10 {
		return (n + 8191) &^ 8191
	}
	return n + n/4 + 64
}

// conflictRefusals holds a listing's refusal reasons that depend on its
// bounds, and the longest reason any of its refusals can carry.
type conflictRefusals struct {
	overFile, overTotal string
	longest             string
}

func newConflictRefusals(maxFile, maxTotal int64) conflictRefusals {
	r := conflictRefusals{
		overFile:  fmt.Sprintf("is larger than the %d MiB of one file the resolver reads (%s); resolve it with git", maxFile>>20, EnvConflictMaxFileMB),
		overTotal: fmt.Sprintf("was not shown: with the files listed before it, its listing exceeds the %d MiB one conflict listing holds and serves (%s); resolve it with git", maxTotal>>20, EnvConflictMaxTotalMB),
	}
	for _, reason := range []string{reasonLink, reasonNotRegular, reasonLinkedParent, reasonHardLinked, reasonChanged,
		reasonOSPrefix + strings.Repeat("?", conflictErrDetailMax) + reasonOSSuffix, r.overFile, r.overTotal} {
		if jsonStringLen(reason) > jsonStringLen(r.longest) {
			r.longest = reason
		}
	}
	return r
}

// reserve is what the listing sets aside for path as git lists it: its
// longest refusal's entry, the comma after it, and the path's records. A
// path the listing then shows is charged its real cost in place of it.
func (r conflictRefusals) reserve(path string) int64 {
	text := int64(len(path) + 1 + len(r.longest))
	return conflictRefusalJSONLen(path, r.longest) + 1 + conflictEntryRecords(path) + allocSize(text) - text
}

// ParseConflicts inspects the worktree at repoRoot and returns the
// current conflict state. The Files list is empty when nothing is
// conflicted — callers should treat that as "no conflicts to resolve"
// rather than an error. Each file is read through readConflictFile: a
// path the index records as a symbolic link, whose worktree entry is not a
// regular file reached inside repoRoot through no linked directory, which
// has other names, or whose content exceeds the bound of one file
// (EnvConflictMaxFileMB) is listed with its refusal in ReadErr and no
// content. The listing holds and serves at most EnvConflictMaxTotalMB: as
// git lists the paths, each is reserved its longest refusal (the listing
// fails, naming the variable, once the reservations exceed the bound); a
// read file is measured before it is parsed (conflictEntryCost) and shown
// only if its cost fits its reservation and what the files before it left,
// else listed with that refusal — never parsed.
func ParseConflicts(repoRoot string) (ConflictDetail, error) {
	return ParseConflictsCtx(context.Background(), repoRoot)
}

// ParseConflictsCtx is ParseConflicts for a caller that can end (a request
// whose client left): once ctx is done, git is stopped, no further file is
// read, and the error is ctx's.
func ParseConflictsCtx(ctx context.Context, repoRoot string) (ConflictDetail, error) {
	if repoRoot == "" {
		return ConflictDetail{}, fmt.Errorf("repo root required")
	}
	maxFile, maxTotal, err := conflictBounds()
	if err != nil {
		return ConflictDetail{}, err
	}
	refusals := newConflictRefusals(maxFile, maxTotal)
	entries, reserved, err := streamUnmergedEntries(ctx, repoRoot, refusals.reserve, maxTotal)
	if errors.Is(err, errUnmergedOverBudget) {
		return ConflictDetail{}, fmt.Errorf("the conflicted paths exceed the %d MiB one conflict listing holds and serves (%s), each reserved its longest refusal; resolve them with git", maxTotal>>20, EnvConflictMaxTotalMB)
	}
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
	left := maxTotal - reserved
	var buf []byte
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return ConflictDetail{}, err
		}
		avail := left + e.reserve
		limit, over := maxFile, refusals.overFile
		if avail < maxFile {
			limit, over = avail, refusals.overTotal
		}
		n, rerr := readConflictFile(root, e.path, e.link, limit, &buf, maxFile+1, over)
		if rerr != nil {
			files = append(files, ConflictFile{Path: e.path, ReadErr: rerr.Error()})
			continue
		}
		// The cost pass reads the buffer in place: the view is gone
		// before the buffer is written again, and nothing keeps it.
		var view string
		if n > 0 {
			view = unsafe.String(&buf[0], n)
		}
		cost, hunks, lines := conflictEntryCost(e.path, view)
		charge := cost + 1 + conflictEntryRecords(e.path)
		if charge > avail {
			files = append(files, ConflictFile{Path: e.path, ReadErr: (&conflictRefusal{e.path, refusals.overTotal}).Error()})
			continue
		}
		content := string(buf[:n])
		files = append(files, ConflictFile{Path: e.path, Content: content, Hunks: buildConflictHunks(content, hunks, lines)})
		left = avail - charge
	}
	return ConflictDetail{Files: files}, nil
}

// conflictLineMax is the length of the first line, its newline excluded,
// the hunk parser does not read: the parse ends before it, where the
// bufio.Scanner with a 4 MiB token the parser was first written with ended
// (TestParseConflictHunks_IsTheScannerParser holds the two together).
const conflictLineMax = 4 << 20

// nextConflictLine is the line of content at off as bufio.ScanLines cuts
// it — one trailing \r dropped — and the offset after its newline. ok is
// false at the end of content and at a line of conflictLineMax bytes or
// more.
func nextConflictLine(content string, off int) (line string, next int, ok bool) {
	if off >= len(content) {
		return "", off, false
	}
	rest := content[off:]
	raw, next := rest, len(content)
	if i := strings.IndexByte(rest, '\n'); i >= 0 {
		raw, next = rest[:i], off+i+1
	}
	if len(raw) >= conflictLineMax {
		return "", off, false
	}
	if n := len(raw); n > 0 && raw[n-1] == '\r' {
		raw = raw[:n-1]
	}
	return raw, next, true
}

// lineSpan is a run of n whole lines of content, from offset off to end.
type lineSpan struct{ off, end, n int }

// conflictHunkSpan is one hunk of a content as offsets into it: its marker
// lines' numbers and labels, and each of its line lists as a lineSpan.
type conflictHunkSpan struct {
	startLine, endLine                int
	oursLabel, theirsLabel            string
	before, ours, base, theirs, after lineSpan
}

// walkConflictHunks scans content for `<<<<<<<` / `|||||||` / `=======` /
// `>>>>>>>` markers and calls visit with each matched region, copying
// nothing. Robust to:
//   - 2-way (`<<<<<<<`, `=======`, `>>>>>>>`) and diff3
//     (`<<<<<<<`, `|||||||`, `=======`, `>>>>>>>`) conflict styles.
//   - Markers with optional trailing label (`<<<<<<< HEAD`, etc).
//   - Stray markers (e.g. one `<<<<<<<` without a matching closer) are
//     skipped — the region list stops at the last complete one.
//
// A region's context is up to 3 lines before its first marker and after
// its last. The scan ends at a line it cannot read (nextConflictLine).
func walkConflictHunks(content string, visit func(*conflictHunkSpan)) {
	var recent [3]int // the offsets of the last three lines
	var cur conflictHunkSpan
	state := 0 // 0=outside, 1=in-ours, 2=in-base (diff3), 3=in-theirs
	for i, off := 0, 0; ; i++ {
		ln, next, ok := nextConflictLine(content, off)
		if !ok {
			return
		}
		switch {
		case state == 0 && strings.HasPrefix(ln, "<<<<<<<"):
			k := min(i, 3)
			from := off
			if k > 0 {
				from = recent[(i-k)%3]
			}
			cur = conflictHunkSpan{
				startLine: i + 1,
				oursLabel: strings.TrimSpace(strings.TrimPrefix(ln, "<<<<<<<")),
				before:    lineSpan{from, off, k},
				ours:      lineSpan{next, next, 0},
			}
			state = 1
		case state == 1 && strings.HasPrefix(ln, "|||||||"):
			cur.base = lineSpan{next, next, 0}
			state = 2
		case (state == 1 || state == 2) && strings.HasPrefix(ln, "======="):
			cur.theirs = lineSpan{next, next, 0}
			state = 3
		case state == 3 && strings.HasPrefix(ln, ">>>>>>>"):
			cur.endLine = i + 1
			cur.theirsLabel = strings.TrimSpace(strings.TrimPrefix(ln, ">>>>>>>"))
			end, k := next, 0
			for ; k < 3; k++ {
				_, after, ok := nextConflictLine(content, end)
				if !ok {
					break
				}
				end = after
			}
			cur.after = lineSpan{next, end, k}
			visit(&cur)
			cur = conflictHunkSpan{}
			state = 0
		case state == 1:
			cur.ours.end, cur.ours.n = next, cur.ours.n+1
		case state == 2:
			cur.base.end, cur.base.n = next, cur.base.n+1
		case state == 3:
			cur.theirs.end, cur.theirs.n = next, cur.theirs.n+1
		}
		recent[i%3] = off
		off = next
	}
}

// spanLines calls yield with each line of s.
func spanLines(content string, s lineSpan, yield func(string)) {
	off := s.off
	for range s.n {
		ln, next, _ := nextConflictLine(content, off)
		yield(ln)
		off = next
	}
}

// spanJSON is s as the jsonList of the field that holds its lines: null
// when it holds none.
func spanJSON(content string, s lineSpan) jsonList {
	if s.n == 0 {
		return jsonList{0, 4}
	}
	l := int64(1 + s.n) // the brackets and the commas
	off := s.off
	for range s.n {
		ln, next, _ := nextConflictLine(content, off)
		l += jsonStringLen(ln)
		off = next
	}
	return jsonList{s.n, l}
}

// The memory a built hunk list holds besides content: a string header per
// line it references and a ConflictHunk per hunk.
const (
	stringHeaderSize = int64(unsafe.Sizeof(""))
	conflictHunkSize = int64(unsafe.Sizeof(ConflictHunk{}))
)

// conflictEntryCost is what the entry of path with this content costs the
// listing, computed without building it: the length of the JSON it encodes
// to (conflictFileJSONLen of the entry ParseConflicts would build) and the
// memory it holds besides — what the allocator rounds its content up to,
// its line references and its hunks, each at its allocated size
// (allocSize) — and the hunk and line counts buildConflictHunks takes.
func conflictEntryCost(path, content string) (cost int64, hunks, lines int) {
	list := int64(2)
	walkConflictHunks(content, func(h *conflictHunkSpan) {
		if hunks > 0 {
			list++
		}
		list += hunkJSONLen(h.startLine, h.endLine, h.oursLabel, h.theirsLabel,
			spanJSON(content, h.ours), spanJSON(content, h.base), spanJSON(content, h.theirs),
			spanJSON(content, h.before), spanJSON(content, h.after))
		hunks++
		lines += h.before.n + h.ours.n + h.base.n + h.theirs.n + h.after.n
	})
	if hunks == 0 {
		list = 4 // null
	}
	// The content's bytes are inside its JSON; what the allocator rounds
	// them up to, and the line references and hunks, are held besides.
	size := int64(len(content))
	cost = fileJSONLen(jsonStringLen(path), jsonStringLen(content), list, 0) +
		allocSize(size) - size +
		allocSize(int64(lines)*stringHeaderSize) + allocSize(int64(hunks)*conflictHunkSize)
	return cost, hunks, lines
}

// buildConflictHunks returns content's hunks (walkConflictHunks), holding
// exactly hunks ConflictHunks and lines line references — the counts
// conflictEntryCost gives: every line is a substring of content, none is
// copied. A list with no line is nil, and so is a content with no hunk.
func buildConflictHunks(content string, hunks, lines int) []ConflictHunk {
	if hunks == 0 {
		return nil
	}
	out := make([]ConflictHunk, 0, hunks)
	refs := make([]string, 0, lines)
	take := func(s lineSpan) []string {
		if s.n == 0 {
			return nil
		}
		from := len(refs)
		spanLines(content, s, func(ln string) { refs = append(refs, ln) })
		return refs[from:len(refs):len(refs)]
	}
	walkConflictHunks(content, func(h *conflictHunkSpan) {
		hunk := ConflictHunk{StartLine: h.startLine, EndLine: h.endLine, OursLabel: h.oursLabel, TheirsLabel: h.theirsLabel}
		hunk.ContextBefore = take(h.before)
		hunk.OursLines = take(h.ours)
		hunk.BaseLines = take(h.base)
		hunk.TheirsLines = take(h.theirs)
		hunk.ContextAfter = take(h.after)
		out = append(out, hunk)
	})
	return out
}

// parseConflictHunks returns one ConflictHunk per conflict region of
// content (walkConflictHunks), its lines substrings of content.
func parseConflictHunks(content string) []ConflictHunk {
	var hunks, lines int
	walkConflictHunks(content, func(h *conflictHunkSpan) {
		hunks++
		lines += h.before.n + h.ours.n + h.base.n + h.theirs.n + h.after.n
	})
	return buildConflictHunks(content, hunks, lines)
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
	cmd, cancel := gitCmd("-C", repoRoot, "add", "--", ":(literal)"+path)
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
		out, stderr, err := runGit(repoRoot, "ls-files", "-s", "-z", "--", ":(literal)"+p)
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
		out, stderr, err = runGit(repoRoot, "ls-tree", "--no-abbrev", base, "--", ":(literal)"+p)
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
	if remaining, err := unmergedPaths(context.Background(), repoRoot); err == nil && len(remaining) > 0 {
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
