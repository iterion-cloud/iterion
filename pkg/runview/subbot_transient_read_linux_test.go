//go:build linux

package runview

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/bundle"
	"github.com/iterion-cloud/iterion/pkg/dsl/unit"
	"github.com/iterion-cloud/iterion/pkg/retrypolicy"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// exhaustDescriptors lowers the process's soft open-file limit and holds
// descriptors until an open meets EMFILE, as a process at its limit does.
// The returned release closes them and restores the limit; it also runs at
// cleanup, so a failing test never leaves the process starved.
func exhaustDescriptors(t *testing.T) (release func()) {
	t.Helper()
	var saved syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &saved); err != nil {
		t.Fatalf("read RLIMIT_NOFILE: %v", err)
	}
	lowered := saved
	lowered.Cur = 256
	if lowered.Cur > saved.Cur {
		lowered.Cur = saved.Cur
	}
	if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &lowered); err != nil {
		t.Fatalf("lower RLIMIT_NOFILE: %v", err)
	}
	var held []*os.File
	var once sync.Once
	release = func() {
		once.Do(func() {
			for _, f := range held {
				_ = f.Close()
			}
			if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &saved); err != nil {
				t.Errorf("restore RLIMIT_NOFILE: %v", err)
			}
		})
	}
	t.Cleanup(release)
	for {
		f, err := os.Open(os.DevNull)
		if err != nil {
			if !errors.Is(err, syscall.EMFILE) {
				release()
				t.Fatalf("holding descriptors met %v, want EMFILE", err)
			}
			return release
		}
		held = append(held, f)
		if len(held) > int(lowered.Cur) {
			release()
			t.Fatalf("held %d descriptors under a limit of %d without meeting EMFILE", len(held), lowered.Cur)
		}
	}
}

// requireRetryableRefusal asserts that a compile refusal of a child, read
// while descriptors ran out, is the untyped `message: cause` error every
// retry layer re-drives.
func requireRetryableRefusal(t *testing.T, cerr error) {
	t.Helper()
	if cerr == nil {
		t.Fatal("the compile under EMFILE succeeded: the read never met the exhausted limit")
	}
	ref := runtime.SubbotChildRefusal(`compile child "child.bot"`, cerr)
	var re *runtime.RuntimeError
	if errors.As(ref, &re) {
		t.Fatalf("a refusal over a momentary EMFILE is typed %s, which no retry layer re-drives: %v", re.Code, ref)
	}
	if code := runtime.ClassifyError(ref); retrypolicy.IsDeterministic(code) {
		t.Fatalf("a refusal over a momentary EMFILE classifies %s, deterministic: %v", code, ref)
	}
	if want := `compile child "child.bot": ` + cerr.Error(); ref.Error() != want {
		t.Fatalf("refusal reads %q, want %q", ref.Error(), want)
	}
}

// fragmentChild imports a fragment that declares the variable its tool reads.
const fragmentChild = `import "lib/helper.bot"

schema out:
  validated: bool
  echoed: string

tool work:
  command: ` + "`" + `printf '{"validated":true,"echoed":"%s"}' {{vars.ticket}}` + "`" + `
  output: out

workflow child:
  worktree: none
  sandbox: none
  entry: work
  work -> done
`

const fragmentHelper = `vars:
  ticket: string = "none"
`

// includeChild's system prompt includes notes.md, read beside it.
const includeChild = `schema empty:
  ok: bool

prompt sys:
  Base instructions.
  {{include "notes.md"}}

prompt usr:
  Do something.

agent start:
  model: "test-model"
  input: empty
  output: empty
  system: sys
  user: usr

workflow minimal:
  entry: start
  start -> done
`

// A child whose files the compile reads while the process is out of
// descriptors, the limit gone by the next attempt: the DSL loader flattens
// the read's EMFILE into a diagnostic (E046), the compiler an include's
// (C055), so the cause keeps the errno in its text alone. The refusal stays
// retryable, and the same files compile once descriptors are back.
func TestSubbotChildRefusal_AMomentaryEMFILEOnTheLoadersReadStaysUntyped(t *testing.T) {
	t.Run("main file", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "child.bot")
		if err := os.WriteFile(path, []byte(inProcessRefusalChild), 0o644); err != nil {
			t.Fatal(err)
		}
		// The loader's read of the main meets EMFILE; the compile's own
		// re-read of the main (loadUnitFor) finds descriptors back and
		// passes, so the loader's diagnostic is the refusal.
		release := exhaustDescriptors(t)
		u, loadErr := unit.LoadDir(path)
		release()
		if loadErr != nil {
			t.Fatalf("the loader refused the unit outright (%v): the main read's diagnostic is what the compile refuses on", loadErr)
		}
		if len(u.Files) != 0 {
			t.Fatal("the loader read the main under an exhausted limit")
		}
		_, _, cerr := compileLoadedUnit(u, path, path, true, nil, dir, store.RunTrustDefault)
		requireRetryableRefusal(t, cerr)
		if _, _, _, err := CompileSubbotWorkflow(path, nil, dir, store.RunTrustDefault); err != nil {
			t.Fatalf("the same child does not compile once descriptors are back: %v", err)
		}
	})

	t.Run("fragment", func(t *testing.T) {
		// A bundle whose main the launch hands over as source: the loader
		// reads only the fragment from disk.
		dir := filepath.Join(t.TempDir(), "kid")
		for _, sub := range []string{"skills", "lib"} {
			if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		mainPath := filepath.Join(dir, "main.bot")
		for p, body := range map[string]string{
			mainPath:                                fragmentChild,
			filepath.Join(dir, "lib", "helper.bot"): fragmentHelper,
		} {
			if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		b, err := bundle.OpenDir(dir)
		if err != nil {
			t.Fatalf("open bundle: %v", err)
		}
		release := exhaustDescriptors(t)
		_, _, _, cerr := compileUnit(mainPath, fragmentChild, true, b, dir, store.RunTrustDefault)
		release()
		requireRetryableRefusal(t, cerr)
		if _, _, _, err := compileUnit(mainPath, fragmentChild, true, b, dir, store.RunTrustDefault); err != nil {
			t.Fatalf("the same child does not compile once descriptors are back: %v", err)
		}
	})
	t.Run("prompt include", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "child.bot")
		for p, body := range map[string]string{path: includeChild, filepath.Join(dir, "notes.md"): "Included.\n"} {
			if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		u, err := unit.LoadDir(path)
		if err != nil {
			t.Fatalf("load: %v", err)
		}
		release := exhaustDescriptors(t)
		_, _, cerr := compileLoadedUnit(u, path, path, true, nil, dir, store.RunTrustDefault)
		release()
		requireRetryableRefusal(t, cerr)
		if _, _, _, err := CompileSubbotWorkflow(path, nil, dir, store.RunTrustDefault); err != nil {
			t.Fatalf("the same child does not compile once descriptors are back: %v", err)
		}
	})
}
