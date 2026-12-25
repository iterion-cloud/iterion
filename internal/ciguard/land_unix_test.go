//go:build unix

package ciguard

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// TestLandTakesItsLock: the merge runs under a lock per user and repository;
// one it cannot take — held past the wait, or under a directory it cannot
// write — is no merge.
//
// Mutation seen red: the lock's failure ignored (held and unwritable).
func TestLandTakesItsLock(t *testing.T) {
	t.Run("held by another run", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		runtime := t.TempDir()
		f, err := os.Create(filepath.Join(runtime, "iterion-land-example-repo.lock"))
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
			t.Fatal(err)
		}
		out, code := w.land([]string{"XDG_RUNTIME_DIR=" + runtime}, "7")
		w.notMerged(out, code, "lock-unavailable", main)
	})
	t.Run("under a directory it cannot write", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		out, code := w.land([]string{"XDG_RUNTIME_DIR=" + filepath.Join(t.TempDir(), "missing")}, "7")
		w.notMerged(out, code, "lock-unavailable", main)
	})
}
