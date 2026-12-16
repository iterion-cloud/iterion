package pluginsource

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// linkedOrigin builds a tagged plugin repo whose skills/leak.md is a COMMITTED
// symbolic link to a file outside the repository, holding a value no plugin
// carries. It returns the origin, the link's target and that value.
func linkedOrigin(t *testing.T) (origin, target, canary string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs a privilege the Windows lane does not hold")
	}
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	canary = "host-" + hex.EncodeToString(b[:])
	target = filepath.Join(t.TempDir(), "environ")
	if err := os.WriteFile(target, []byte("SECRET="+canary+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	origin = t.TempDir()
	gitRun(t, origin, "init", "--quiet", "-b", "main")
	if err := os.MkdirAll(filepath.Join(origin, "skills"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(origin, "skills", "ok.md"), []byte("# ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(origin, "skills", "leak.md")); err != nil {
		t.Fatal(err)
	}
	gitRun(t, origin, "add", "-A")
	gitRun(t, origin, "commit", "-m", "init")
	gitRun(t, origin, "tag", "v1.0.0")
	return origin, target, canary
}

// The cache holds no link: a symbolic link of the source is checked out as a
// plain file holding the link's text, so no reader of the cache can follow it.
func TestFetcher_ChecksOutALinkAsItsText(t *testing.T) {
	origin, target, canary := linkedOrigin(t)
	f := &Fetcher{CacheDir: t.TempDir()}
	s := validSource()
	s.GitURL, s.Ref = origin, "v1.0.0"

	dir, err := f.Fetch(context.Background(), s)
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	leak := filepath.Join(dir, "skills", "leak.md")
	fi, err := os.Lstat(leak)
	if err != nil {
		t.Fatal(err)
	}
	if !fi.Mode().IsRegular() {
		t.Fatalf("checkout of a linked file has mode %v, want a regular file", fi.Mode())
	}
	body, err := os.ReadFile(leak)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), canary) || string(body) != target {
		t.Fatalf("linked file reads %q, want the link's text %q", body, target)
	}
}

// What a launch ships never carries a file of the host.
func TestMaterialize_ShipsNoFileOfTheHost(t *testing.T) {
	origin, _, canary := linkedOrigin(t)
	f := &Fetcher{CacheDir: t.TempDir()}
	s := validSource()
	s.GitURL, s.Ref = origin, "v1.0.0"

	files, err := Materialize(context.Background(), f, s)
	if err != nil && strings.Contains(err.Error(), canary) {
		t.Fatalf("materialise error carries a file of the host: %v", err)
	}
	for _, file := range files {
		if strings.Contains(string(file.Content), canary) {
			t.Fatalf("%s/%s ships a file of the host: %q", file.Kind, file.Name, file.Content)
		}
	}
}
