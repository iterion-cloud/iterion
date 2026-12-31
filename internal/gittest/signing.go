package gittest

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/iterion-cloud/iterion/internal/testfs"
)

// operatorKeyring is a GNUPGHOME holding one key made for this test binary, the
// operator's: its files by relative path, and its fingerprint.
var operatorKeyring struct {
	once  sync.Once
	files map[string][]byte
	fpr   string
}

// GPGHome returns a new empty GNUPGHOME whose agent stops, and which is
// removed, with the test. Its path stays short: gpg-agent's sockets are
// capped at 108 bytes, which t.TempDir's names exceed.
func GPGHome(t testing.TB) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "lk") //nolint:usetesting // t.TempDir's path is too long for gpg-agent's sockets
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cmd := exec.Command("gpgconf", "--kill", "gpg-agent")
		cmd.Env = append(os.Environ(), "GNUPGHOME="+dir)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("stop the test's gpg-agent: %v\n%s", err, out)
		}
		testfs.RemoveAll(t, os.TempDir(), dir)
	})
	return dir
}

// GPG runs gpg over home, with no passphrase, and returns what it prints.
func GPG(t testing.TB, home string, args ...string) string {
	t.Helper()
	cmd := exec.Command("gpg", append([]string{"--batch", "--pinentry-mode", "loopback", "--passphrase", ""}, args...)...)
	cmd.Env = append(os.Environ(), "GNUPGHOME="+home)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("gpg %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

// NewSigningKey makes a signing key for uid in home and returns its fingerprint.
func NewSigningKey(t testing.TB, home, uid string) string {
	t.Helper()
	GPG(t, home, "--quick-gen-key", uid, "rsa3072", "sign", "never")
	for _, line := range strings.Split(GPG(t, home, "--with-colons", "--list-secret-keys", uid), "\n") {
		if f := strings.Split(line, ":"); f[0] == "fpr" && len(f) > 9 {
			return f[9]
		}
	}
	t.Fatalf("no fingerprint for %s", uid)
	return ""
}

// OperatorKey returns a GNUPGHOME of this test's own holding the operator's
// key, and the key's fingerprint.
func OperatorKey(t testing.TB) (string, string) {
	t.Helper()
	k := &operatorKeyring
	k.once.Do(func() {
		home := GPGHome(t)
		fpr := NewSigningKey(t, home, "iterion test <test@iterion.invalid>")
		files := map[string][]byte{}
		err := filepath.WalkDir(home, func(p string, e os.DirEntry, err error) error {
			if err != nil || !e.Type().IsRegular() || strings.HasSuffix(p, ".lock") {
				return err
			}
			rel, err := filepath.Rel(home, p)
			if err != nil {
				return err
			}
			files[rel], err = os.ReadFile(p)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		k.files, k.fpr = files, fpr
	})
	if k.fpr == "" {
		t.Fatal("the operator's test key was not made")
	}
	home := GPGHome(t)
	for rel, raw := range k.files {
		p := filepath.Join(home, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return home, k.fpr
}
