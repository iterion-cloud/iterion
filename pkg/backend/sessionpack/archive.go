// Package sessionpack packs and unpacks CLI session files for ADR-089 persist.
package sessionpack

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const (
	headerName    = ".iterion-session.json"
	maxFiles      = 64
	maxFileBytes  = 16 << 20
	maxTotalBytes = 32 << 20
	headerBackend = "backend"
	headerSession = "session_id"
)

// Header is stored as the first tar member.
type Header struct {
	Backend   string `json:"backend"`
	SessionID string `json:"session_id"`
}

// File is one session artifact (relative path + bytes).
type File struct {
	Name string
	Body []byte
}

// Pack builds a tar archive from header + files. Rejects unsafe names.
func Pack(h Header, files []File) ([]byte, error) {
	if h.Backend == "" || h.SessionID == "" {
		return nil, fmt.Errorf("sessionpack: header requires backend and session_id")
	}
	if len(files) > maxFiles {
		return nil, fmt.Errorf("sessionpack: too many files (%d > %d)", len(files), maxFiles)
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	hb, err := json.Marshal(h)
	if err != nil {
		return nil, err
	}
	if err := writeTar(tw, headerName, hb); err != nil {
		return nil, err
	}
	total := int64(len(hb))
	for _, f := range files {
		if err := checkRelPath(f.Name); err != nil {
			return nil, err
		}
		if int64(len(f.Body)) > maxFileBytes {
			return nil, fmt.Errorf("sessionpack: file %s exceeds cap", f.Name)
		}
		total += int64(len(f.Body))
		if total > maxTotalBytes {
			return nil, fmt.Errorf("sessionpack: archive exceeds cap")
		}
		if err := writeTar(tw, f.Name, f.Body); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// Unpack extracts a pack into destDir after validating header and paths.
func Unpack(blob []byte, want Header, destDir string) error {
	tr := tar.NewReader(bytes.NewReader(blob))
	var got Header
	haveHeader := false
	n := 0
	var total int64
	tmp, err := os.MkdirTemp(filepath.Dir(destDir), ".sess-unpack-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("sessionpack: tar: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg {
			return fmt.Errorf("sessionpack: refused entry type %v for %s", hdr.Typeflag, hdr.Name)
		}
		if err := checkRelPath(hdr.Name); err != nil {
			return err
		}
		n++
		if n > maxFiles+1 {
			return fmt.Errorf("sessionpack: too many members")
		}
		if hdr.Size > maxFileBytes {
			return fmt.Errorf("sessionpack: member %s too large", hdr.Name)
		}
		body, err := io.ReadAll(io.LimitReader(tr, hdr.Size+1))
		if err != nil {
			return err
		}
		if int64(len(body)) != hdr.Size {
			return fmt.Errorf("sessionpack: size mismatch for %s", hdr.Name)
		}
		total += int64(len(body))
		if total > maxTotalBytes {
			return fmt.Errorf("sessionpack: archive exceeds cap")
		}
		if hdr.Name == headerName {
			if err := json.Unmarshal(body, &got); err != nil {
				return fmt.Errorf("sessionpack: header: %w", err)
			}
			haveHeader = true
			continue
		}
		out := filepath.Join(tmp, filepath.FromSlash(hdr.Name))
		if err := os.MkdirAll(filepath.Dir(out), 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(out, body, 0o600); err != nil {
			return err
		}
	}
	if !haveHeader {
		return fmt.Errorf("sessionpack: missing header")
	}
	if got.Backend != want.Backend || got.SessionID != want.SessionID {
		return fmt.Errorf("sessionpack: header mismatch (got %s/%s want %s/%s)", got.Backend, got.SessionID, want.Backend, want.SessionID)
	}
	if err := os.MkdirAll(destDir, 0o700); err != nil {
		return err
	}
	// Merge per-file into destDir. Never RemoveAll a top-level entry —
	// destDir is the shared CLI root (~/.claude, ~/.codex), so replacing
	// `projects/` would wipe every other session on the host.
	return copyTree(tmp, destDir)
}

func writeTar(tw *tar.Writer, name string, body []byte) error {
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0600, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
		return err
	}
	_, err := tw.Write(body)
	return err
}

func checkRelPath(name string) error {
	if name == "" || strings.HasPrefix(name, "/") || strings.Contains(name, "\\") {
		return fmt.Errorf("sessionpack: unsafe path %q", name)
	}
	if name == headerName {
		return nil
	}
	clean := pathClean(name)
	if clean != name || strings.HasPrefix(clean, "../") || clean == ".." {
		return fmt.Errorf("sessionpack: unsafe path %q", name)
	}
	return nil
}

func pathClean(name string) string {
	parts := strings.Split(name, "/")
	var out []string
	for _, p := range parts {
		switch p {
		case "", ".":
		case "..":
			if len(out) == 0 {
				return ".."
			}
			out = out[:len(out)-1]
		default:
			out = append(out, p)
		}
	}
	return strings.Join(out, "/")
}

func copyTree(src, dst string) error {
	return filepath.Walk(src, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return err
		}
		return os.WriteFile(target, b, 0o600)
	})
}

func skipAuthName(base string) bool {
	switch base {
	case ".credentials.json", "auth.json", ".claude.json":
		return true
	default:
		return false
	}
}

func matchSessionFile(backend, root, sessionID, p string, info os.FileInfo) (rel string, ok bool) {
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return "", false
	}
	base := info.Name()
	if skipAuthName(base) {
		return "", false
	}
	if !sessionFileNameMatches(backend, sessionID, base) {
		return "", false
	}
	rel, err := filepath.Rel(root, p)
	if err != nil {
		return "", false
	}
	return filepath.ToSlash(rel), true
}

func sessionFileNameMatches(backend, sessionID, base string) bool {
	if sessionID == "" {
		return false
	}
	switch backend {
	case "codex":
		// ~/.codex/sessions/YYYY/MM/DD/rollout-<ts>-<thread_id>.jsonl
		return strings.HasPrefix(base, "rollout-") && strings.HasSuffix(base, "-"+sessionID+".jsonl")
	default:
		stem := strings.TrimSuffix(base, filepath.Ext(base))
		return stem == sessionID || base == sessionID+".jsonl"
	}
}

// fileLinks reads the link count of an open file: linkCount, the platform's
// reading. Tests replace it to drive an unreadable count.
var fileLinks = linkCount

// openSessionFile opens a file the walk matched, without following a symlink
// or reparse point at its name, and holds the handle to the walked regular
// file with exactly one name. A file with more than one name is a hard link,
// possibly to a file outside root (a credential under a session file's
// name), and one with none was removed since the walk: neither is packed
// (ok false, no error). A link count that cannot be read, or a handle that is
// no longer the walked regular file, is an error, so no file is packed on a
// guess. The caller reads the body from the returned handle: nothing opens
// the name again between the check and the read.
func openSessionFile(p string, walked os.FileInfo) (f *os.File, ok bool, err error) {
	f, err = openNoFollow(p)
	if err != nil {
		return nil, false, fmt.Errorf("sessionpack: %w", err)
	}
	ok, err = singleNamedRegular(f, p, walked)
	if err != nil || !ok {
		_ = f.Close()
		return nil, false, err
	}
	return f, true, nil
}

// singleNamedRegular reports whether the open file f is the walked regular
// file and has exactly one name. On Unix the walk's FileInfo carries the
// device and inode it saw, so os.SameFile also refuses a file reached
// through a parent directory swapped since. On Windows it reads the walked
// file's ID from the path when compared, so there the regular-file check is
// what refuses a reparse point put under the name since the walk.
func singleNamedRegular(f *os.File, p string, walked os.FileInfo) (bool, error) {
	info, err := f.Stat()
	if err != nil {
		return false, fmt.Errorf("sessionpack: %w", err)
	}
	if !info.Mode().IsRegular() {
		return false, fmt.Errorf("sessionpack: %s is no longer a regular file (mode %v)", p, info.Mode())
	}
	if !os.SameFile(walked, info) {
		return false, fmt.Errorf("sessionpack: %s opens another file than the walk found", p)
	}
	links, err := fileLinks(f, info)
	if err != nil {
		return false, fmt.Errorf("sessionpack: link count of %s: %w", p, err)
	}
	return links == 1, nil
}

// CollectBySessionID gathers the session files under root for sessionID:
// regular files with one name, each read from the handle its checks ran on.
// An error opening, checking or reading a matched file is returned.
func CollectBySessionID(root, sessionID, backend string) ([]File, error) {
	var files []File
	err := filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, ok := matchSessionFile(backend, root, sessionID, p, info)
		if !ok {
			return nil
		}
		f, ok, err := openSessionFile(p, info)
		if err != nil || !ok {
			return err
		}
		body, err := io.ReadAll(f)
		closeErr := f.Close()
		if err != nil {
			return fmt.Errorf("sessionpack: %w", err)
		}
		if closeErr != nil {
			return fmt.Errorf("sessionpack: %w", closeErr)
		}
		files = append(files, File{Name: rel, Body: body})
		return nil
	})
	return files, err
}

// HasFile reports whether a session file CollectBySessionID would pack
// exists under root, without reading file bodies. A matched file whose
// checks fail is not one.
func HasFile(root, sessionID, backend string) bool {
	found := false
	_ = filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if _, ok := matchSessionFile(backend, root, sessionID, p, info); !ok {
			return nil
		}
		f, ok, err := openSessionFile(p, info)
		if err != nil || !ok {
			return nil
		}
		_ = f.Close()
		found = true
		return filepath.SkipAll
	})
	return found
}
