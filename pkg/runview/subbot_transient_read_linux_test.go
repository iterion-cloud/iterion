//go:build linux

package runview

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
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

// manifestOnlyChild names a system prompt only its bundle's prompts/ puts in
// scope: compiled loose, it fails C003 (unknown prompt), a refusal no retry
// changes.
const manifestOnlyChild = `schema empty:
  ok: bool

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

// manifestOnlyBundle writes a bundle marked by its manifest alone — no
// skills/ or presets/ — with a sibling entry and a workflows/ export, and
// returns its directory.
func manifestOnlyBundle(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "kid")
	writeFile(t, dir, "manifest.yaml", "name: kid\nschema_version: 1\n")
	writeFile(t, dir, "prompts/sys.md", "You are the child.\n")
	for _, name := range []string{"main.bot", "extend.bot", "workflows/export.bot"} {
		writeFile(t, dir, name, manifestOnlyChild)
	}
	return dir
}

// procSelfMem opens as a regular file and fails its first read with EIO —
// the shape of a transient I/O error on a read, met where the manifest
// probe reads.
const procSelfMem = "/proc/self/mem"

// A manifest-only bundle child whose manifest read meets a transient OS
// error at the bundle probe: the openers hand that error up, so the refusal
// of the child keeps it in its chain and stays the untyped error every
// retry layer re-drives — never the loose compile's C003, typed
// IR_UNLOADABLE, of a bundle the probe failed to see. Once the manifest
// reads cleanly, the same child compiles. The studio's, the CLI's and the
// dispatcher's runners compile a child through CompileSubbotWorkflow; the
// cloud runner opens its bundle (OpenForWorkflowWithin) and compiles it
// (CompileOpenedWorkflowPath) as two steps.
func TestSubbotChildRefusal_ATransientErrnoAtTheBundleProbeStaysUntyped(t *testing.T) {
	if _, err := os.ReadFile(procSelfMem); !errors.Is(err, syscall.EIO) {
		t.Fatalf("precondition: reading %s = %v, want EIO", procSelfMem, err)
	}
	for _, runner := range []struct {
		name    string
		compile func(path, dir string) error
	}{
		{"studio, CLI and dispatcher", func(path, dir string) error {
			_, _, _, err := CompileSubbotWorkflow(path, nil, dir, store.RunTrustDefault)
			return err
		}},
		{"cloud runner", func(path, dir string) error {
			b, err := bundle.OpenForWorkflowWithin(path, dir)
			if err != nil {
				return err
			}
			_, _, err = CompileOpenedWorkflowPath(path, b, dir, store.RunTrustDefault)
			return err
		}},
	} {
		for _, entry := range []string{"main.bot", "extend.bot", "workflows/export.bot"} {
			t.Run(runner.name+"/"+entry, func(t *testing.T) {
				dir := manifestOnlyBundle(t)
				path := filepath.Join(dir, filepath.FromSlash(entry))
				manifest := filepath.Join(dir, "manifest.yaml")
				if err := os.Rename(manifest, manifest+".real"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(procSelfMem, manifest); err != nil {
					t.Fatal(err)
				}
				cerr := runner.compile(path, dir)
				if !errors.Is(cerr, syscall.EIO) {
					t.Fatalf("the child under a failing manifest read = %v, want the probe's EIO in its chain", cerr)
				}
				requireRetryableRefusal(t, cerr)
				if err := os.Remove(manifest); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(manifest+".real", manifest); err != nil {
					t.Fatal(err)
				}
				if err := runner.compile(path, dir); err != nil {
					t.Fatalf("the same child does not compile once its manifest reads: %v", err)
				}
			})
		}
	}
}

// Every opener a workflow path goes through hands up the EMFILE its bundle
// probe meets while the process is out of descriptors — never the (nil, nil)
// of a loose file — and opens the bundle once descriptors are back.
func TestBundleOpeners_AMomentaryEMFILEAtTheProbeIsTheirError(t *testing.T) {
	dir := manifestOnlyBundle(t)
	openers := []struct {
		name string
		open func() (*bundle.Bundle, error)
	}{
		{"OpenForWorkflow main.bot", func() (*bundle.Bundle, error) { return bundle.OpenForWorkflow(filepath.Join(dir, "main.bot")) }},
		{"OpenForWorkflow export", func() (*bundle.Bundle, error) {
			return bundle.OpenForWorkflow(filepath.Join(dir, "workflows", "export.bot"))
		}},
		{"OpenForWorkflowHandedOver export", func() (*bundle.Bundle, error) {
			return bundle.OpenForWorkflowHandedOver(filepath.Join(dir, "workflows", "export.bot"))
		}},
		{"ResolveBundleFromFilePath main.bot", func() (*bundle.Bundle, error) { return ResolveBundleFromFilePath(filepath.Join(dir, "main.bot")) }},
		{"ResolveBundleFromFilePath sibling entry", func() (*bundle.Bundle, error) {
			return ResolveBundleFromFilePath(filepath.Join(dir, "extend.bot"))
		}},
		{"OpenWorkflowPathBundle export", func() (*bundle.Bundle, error) {
			return OpenWorkflowPathBundle(filepath.Join(dir, "workflows", "export.bot"))
		}},
	}
	type outcome struct {
		b   *bundle.Bundle
		err error
	}
	got := make([]outcome, len(openers))
	release := exhaustDescriptors(t)
	for i, o := range openers {
		got[i].b, got[i].err = o.open()
	}
	release()
	for i, o := range openers {
		if got[i].b != nil || !errors.Is(got[i].err, syscall.EMFILE) {
			t.Errorf("%s under an exhausted limit = (%v, %v), want the probe's EMFILE", o.name, got[i].b, got[i].err)
		}
		b, err := o.open()
		if err != nil || b == nil || b.PromptsDir == "" {
			t.Errorf("%s once descriptors are back = (%+v, %v), want the bundle with its prompts", o.name, b, err)
		}
	}
}

// A child whose prompt includes a file its author named after a transient
// errno, and that does not exist: the compile fails C055 on ENOENT, the same
// on every attempt, and the refusal stays IR_UNLOADABLE — the errno words
// sit inside the name, not where the read error prints its errno.
func TestSubbotChildRefusal_AnIncludeNamedAfterAnErrnoStaysTyped(t *testing.T) {
	for _, errno := range []syscall.Errno{syscall.EIO, syscall.EMFILE, syscall.ESTALE} {
		for _, name := range []string{"notes: " + errno.Error() + ".md", "notes: " + errno.Error()} {
			t.Run(name, func(t *testing.T) {
				dir := t.TempDir()
				path := filepath.Join(dir, "child.bot")
				writeFile(t, dir, "child.bot", strings.Replace(includeChild, `{{include "notes.md"}}`, `{{include "`+name+`"}}`, 1))
				_, _, _, cerr := CompileSubbotWorkflow(path, nil, dir, store.RunTrustDefault)
				if cerr == nil || !strings.Contains(cerr.Error(), "C055") || !strings.Contains(cerr.Error(), name) {
					t.Fatalf("compile = %v, want a C055 naming the include %q", cerr, name)
				}
				ref := runtime.SubbotChildRefusal(`compile child "child.bot"`, cerr)
				var re *runtime.RuntimeError
				if !errors.As(ref, &re) || re.Code != store.FailureIRUnloadable {
					t.Fatalf("refusal = %v, want IR_UNLOADABLE: no retry creates the include", ref)
				}
			})
		}
	}
}
