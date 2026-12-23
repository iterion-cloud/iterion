package sessionpack

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestPackUnpackRoundTrip(t *testing.T) {
	h := Header{Backend: "claude_code", SessionID: "sess-1"}
	blob, err := Pack(h, []File{{Name: "projects/x/sess-1.jsonl", Body: []byte("hello")}})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := Unpack(blob, h, dir); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "projects", "x", "sess-1.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "hello" {
		t.Fatalf("got %q", got)
	}
}

func TestPackRejectsDotDot(t *testing.T) {
	h := Header{Backend: "claude_code", SessionID: "s"}
	if _, err := Pack(h, []File{{Name: "../etc/passwd", Body: []byte("x")}}); err == nil {
		t.Fatal("expected error")
	}
}

func TestCollectSkipsAuthFiles(t *testing.T) {
	root := t.TempDir()
	_ = os.WriteFile(filepath.Join(root, "auth.json"), []byte("SECRET"), 0o600)
	_ = os.WriteFile(filepath.Join(root, ".credentials.json"), []byte("SECRET"), 0o600)
	_ = os.WriteFile(filepath.Join(root, "sess-1.jsonl"), []byte("ok"), 0o600)
	files, err := CollectBySessionID(root, "sess-1", "claude_code")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || files[0].Name != "sess-1.jsonl" {
		t.Fatalf("files=%+v", files)
	}
	for _, f := range files {
		if string(f.Body) == "SECRET" {
			t.Fatal("packed an auth file")
		}
	}
}

func TestCollectSkipsHardlink(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "sess-1.jsonl")
	if err := os.WriteFile(target, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "other.jsonl")
	if err := os.Link(target, link); err != nil {
		t.Skip("hardlinks not supported")
	}
	files, err := CollectBySessionID(root, "sess-1", "claude_code")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 0 {
		t.Fatalf("hardlinked session file was packed: %+v", files)
	}
}

// A link count the platform cannot read packs nothing: the error reaches
// CollectBySessionID's caller, and HasFile reports no session file.
func TestCollectRefusesAnUnreadableLinkCount(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "sess-1.jsonl"), []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	unreadable := errors.New("link count unreadable")
	saved := fileLinks
	fileLinks = func(*os.File, os.FileInfo) (uint64, error) { return 0, unreadable }
	t.Cleanup(func() { fileLinks = saved })

	files, err := CollectBySessionID(root, "sess-1", "claude_code")
	if !errors.Is(err, unreadable) {
		t.Fatalf("CollectBySessionID error = %v, want the unreadable link count", err)
	}
	if len(files) != 0 {
		t.Fatalf("packed %+v with an unreadable link count", files)
	}
	if HasFile(root, "sess-1", "claude_code") {
		t.Fatal("HasFile reports a session file whose link count is unreadable")
	}
}

// walkedSessionFile writes root/sess-1.jsonl and returns its path and the
// os.FileInfo a walk of root gives it.
func walkedSessionFile(t *testing.T) (string, os.FileInfo) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "sess-1.jsonl")
	if err := os.WriteFile(p, []byte("session"), 0o600); err != nil {
		t.Fatal(err)
	}
	walked, err := os.Lstat(p)
	if err != nil {
		t.Fatal(err)
	}
	return p, walked
}

// A symlink put under the walked name after the walk is refused by the open
// itself, even when it leads back to the walked file: the open does not
// follow a symlink or reparse point at the name.
func TestOpenSessionFileRefusesASymlinkSwappedInAfterTheWalk(t *testing.T) {
	p, walked := walkedSessionFile(t)
	aside := p + ".aside"
	if err := os.Rename(p, aside); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(aside, p); err != nil {
		t.Skipf("symlinks not supported: %v", err)
	}
	f, ok, err := openSessionFile(p, walked)
	if err == nil {
		_ = f.Close()
		t.Fatalf("opened the symlink swapped in under %s (ok=%v)", p, ok)
	}
}

// A regular file renamed over the walked name after the walk is another file
// than the one the walk found, and is refused: on Unix a parent directory
// swapped for a symlink reaches a file outside root this way.
func TestOpenSessionFileRefusesAnotherFileUnderTheWalkedName(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a walked os.FileInfo reads its Windows file ID from the path when compared, so it names what the path holds at the open; the no-follow open guards the name there")
	}
	p, walked := walkedSessionFile(t)
	other := filepath.Join(t.TempDir(), "credential")
	if err := os.WriteFile(other, []byte("SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(other, p); err != nil {
		t.Fatal(err)
	}
	f, ok, err := openSessionFile(p, walked)
	if err == nil {
		_ = f.Close()
		t.Fatalf("opened another file than the walked one under %s (ok=%v)", p, ok)
	}
}

// A parent directory swapped for a symlink after the walk leads the open to
// a file outside root with one name of its own: the open follows a symlink
// above the name, and the identity check refuses the file it reaches.
func TestOpenSessionFileRefusesAFileReachedThroughASwappedParent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a walked os.FileInfo reads its Windows file ID from the path when compared, so it names what the path holds at the open")
	}
	root := t.TempDir()
	dir := filepath.Join(root, "projects")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "sess-1.jsonl")
	if err := os.WriteFile(p, []byte("session"), 0o600); err != nil {
		t.Fatal(err)
	}
	walked, err := os.Lstat(p)
	if err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "sess-1.jsonl"), []byte("SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(dir, dir+".aside"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, dir); err != nil {
		t.Fatal(err)
	}
	f, ok, err := openSessionFile(p, walked)
	if err == nil {
		_ = f.Close()
		t.Fatalf("opened %s through the swapped parent (ok=%v)", p, ok)
	}
}

func TestUnpackMergesWithoutClobberingSiblings(t *testing.T) {
	h := Header{Backend: "claude_code", SessionID: "sess-1"}
	blob, err := Pack(h, []File{{Name: "projects/x/sess-1.jsonl", Body: []byte("hello")}})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	other := filepath.Join(dir, "projects", "other", "sess-999.jsonl")
	if err := os.MkdirAll(filepath.Dir(other), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(other, []byte("keep-me"), 0o600); err != nil {
		t.Fatal(err)
	}
	sibling := filepath.Join(dir, "projects", "x", "sess-2.jsonl")
	if err := os.MkdirAll(filepath.Dir(sibling), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sibling, []byte("also-keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Unpack(blob, h, dir); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "projects", "x", "sess-1.jsonl")); err != nil || string(got) != "hello" {
		t.Fatalf("unpacked sess-1: %q %v", got, err)
	}
	if got, err := os.ReadFile(other); err != nil || string(got) != "keep-me" {
		t.Fatalf("sibling project clobbered: %q %v", got, err)
	}
	if got, err := os.ReadFile(sibling); err != nil || string(got) != "also-keep" {
		t.Fatalf("sibling session clobbered: %q %v", got, err)
	}
}

func TestHasFileDoesNotRequireRead(t *testing.T) {
	root := t.TempDir()
	p := filepath.Join(root, "sess-1.jsonl")
	if err := os.WriteFile(p, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !HasFile(root, "sess-1", "claude_code") {
		t.Fatal("expected hit")
	}
	if HasFile(root, "sess-missing", "claude_code") {
		t.Fatal("missing session reported present")
	}
}

func TestCollectCodexRolloutName(t *testing.T) {
	root := t.TempDir()
	p := filepath.Join(root, "sessions", "2026", "08", "21", "rollout-2026-08-21T10-00-00-threadABC.jsonl")
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	files, err := CollectBySessionID(root, "threadABC", "codex")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || files[0].Name != "sessions/2026/08/21/rollout-2026-08-21T10-00-00-threadABC.jsonl" {
		t.Fatalf("files=%+v", files)
	}
	if !HasFile(root, "threadABC", "codex") {
		t.Fatal("HasFile missed codex rollout")
	}
	if HasFile(root, "threadABC", "claude_code") {
		t.Fatal("claude matcher must not accept rollout-* names")
	}
}

func TestUnpackHeaderMismatch(t *testing.T) {
	h := Header{Backend: "claude_code", SessionID: "a"}
	blob, err := Pack(h, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := Unpack(blob, Header{Backend: "codex", SessionID: "a"}, t.TempDir()); err == nil {
		t.Fatal("expected header mismatch")
	}
}

const unpackedBody = `{"unpacked":true}` + "\n"

// unpackFixture packs projects/x/sess-1.jsonl and makes an empty root with
// its projects/x directory. It returns the pack, its header, the root and
// the path Unpack writes the session file at.
func unpackFixture(t *testing.T) (blob []byte, h Header, dest, at string) {
	t.Helper()
	h = Header{Backend: "claude_code", SessionID: "sess-1"}
	blob, err := Pack(h, []File{{Name: "projects/x/sess-1.jsonl", Body: []byte(unpackedBody)}})
	if err != nil {
		t.Fatal(err)
	}
	dest = t.TempDir()
	at = filepath.Join(dest, "projects", "x", "sess-1.jsonl")
	if err := os.MkdirAll(filepath.Dir(at), 0o700); err != nil {
		t.Fatal(err)
	}
	return blob, h, dest, at
}

// writeVictim writes ORIGINAL at p and returns p.
func writeVictim(t *testing.T, p string) string {
	t.Helper()
	if err := os.WriteFile(p, []byte("ORIGINAL"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// assertVictimKept fails the test when the file at p no longer holds ORIGINAL.
func assertVictimKept(t *testing.T, p string) {
	t.Helper()
	got, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "ORIGINAL" {
		t.Fatalf("Unpack wrote through a link into %s: it holds %q", p, got)
	}
}

// assertUnpackedFile fails the test unless at is a regular file holding the
// unpacked session.
func assertUnpackedFile(t *testing.T, at string) {
	t.Helper()
	info, err := os.Lstat(at)
	if err != nil {
		t.Fatal(err)
	}
	if !info.Mode().IsRegular() {
		t.Fatalf("%s is %v after Unpack, want a regular file", at, info.Mode())
	}
	got, err := os.ReadFile(at)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != unpackedBody {
		t.Fatalf("%s holds %q after Unpack, want %q", at, got, unpackedBody)
	}
}

// A symlink at the session file's name is replaced by the unpacked file,
// never written through: the file it names keeps its bytes, outside the root
// (a host file), above the session directory (the CLI's settings) or beside
// the session file (another session).
func TestUnpackReplacesASymlinkAtTheSessionFile(t *testing.T) {
	for _, tc := range []struct {
		name   string
		victim func(dest string) (path, linkText string)
	}{
		{"outside the root", func(string) (string, string) {
			p := filepath.Join(t.TempDir(), "host-file")
			return p, p
		}},
		{"above the session directory", func(dest string) (string, string) {
			return filepath.Join(dest, "settings.json"), filepath.Join("..", "..", "settings.json")
		}},
		{"beside the session file", func(dest string) (string, string) {
			return filepath.Join(dest, "projects", "x", "sess-2.jsonl"), "sess-2.jsonl"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			blob, h, dest, at := unpackFixture(t)
			victim, linkText := tc.victim(dest)
			writeVictim(t, victim)
			if err := os.Symlink(linkText, at); err != nil {
				t.Skipf("symlinks not supported: %v", err)
			}
			if err := Unpack(blob, h, dest); err != nil {
				t.Fatal(err)
			}
			assertVictimKept(t, victim)
			assertUnpackedFile(t, at)
		})
	}
}

// A session file name that is one name of a hard-linked file is replaced by
// the unpacked file: the other name keeps its bytes.
func TestUnpackReplacesAHardLinkedSessionFile(t *testing.T) {
	for _, tc := range []struct {
		name   string
		victim func(dest string) string
	}{
		{"outside the root", func(string) string { return filepath.Join(t.TempDir(), "host-file") }},
		{"inside the root", func(dest string) string { return filepath.Join(dest, ".credentials.json") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			blob, h, dest, at := unpackFixture(t)
			victim := writeVictim(t, tc.victim(dest))
			if err := os.Link(victim, at); err != nil {
				t.Skipf("hardlinks not supported: %v", err)
			}
			if err := Unpack(blob, h, dest); err != nil {
				t.Fatal(err)
			}
			assertVictimKept(t, victim)
			assertUnpackedFile(t, at)
		})
	}
}

// A directory on the session file's path that is a symlink fails the Unpack,
// and nothing lands where it leads. A link to a sibling directory stays
// inside the directory openOwnDir opens it from, so the os.Root bound
// follows it and the identity check alone refuses it; a link above that
// directory or outside the root is refused by both.
func TestUnpackRefusesASymlinkedDirectory(t *testing.T) {
	for _, tc := range []struct {
		name   string
		target func(dest string) (dir, linkText string)
	}{
		{"a sibling directory", func(dest string) (string, string) {
			return filepath.Join(dest, "projects", "elsewhere"), "elsewhere"
		}},
		{"above the session directory", func(dest string) (string, string) {
			return filepath.Join(dest, "elsewhere"), filepath.Join("..", "elsewhere")
		}},
		{"outside the root", func(string) (string, string) {
			d := t.TempDir()
			return d, d
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			blob, h, dest, at := unpackFixture(t)
			target, linkText := tc.target(dest)
			if err := os.MkdirAll(target, 0o700); err != nil {
				t.Fatal(err)
			}
			x := filepath.Dir(at)
			if err := os.Remove(x); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(linkText, x); err != nil {
				t.Skipf("symlinks not supported: %v", err)
			}
			if err := Unpack(blob, h, dest); err == nil {
				t.Fatalf("Unpack wrote through the symlinked directory %s", x)
			}
			entries, err := os.ReadDir(target)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 0 {
				t.Fatalf("Unpack left %v in %s, where the symlinked directory leads", entries, target)
			}
		})
	}
}

// A FIFO under a directory's name fails the Unpack instead of blocking it:
// the directory open waits for no writer.
func TestUnpackRefusesAFIFOWhereADirectoryGoes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows file systems hold no FIFO")
	}
	blob, h, dest, at := unpackFixture(t)
	x := filepath.Dir(at)
	if err := os.Remove(x); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("mkfifo", x).CombinedOutput(); err != nil {
		t.Skipf("mkfifo: %v: %s", err, out)
	}
	done := make(chan error, 1)
	go func() { done <- Unpack(blob, h, dest) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatalf("Unpack succeeded with a FIFO at %s", x)
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("Unpack still blocks after 30s on the FIFO at %s", x)
	}
}
