package ciguard

import (
	"errors"
	"maps"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

// windowsVetEnv is what TestWindowsTestBinariesCompileForWindows sets over
// the inherited environment: the lane's platform (windows/amd64, cgo off).
// Everything else is inherited, GOFLAGS among it, so a `go test` run with
// GOFLAGS=-overlay=... reaches the child `go vet` too.
var windowsVetEnv = []string{"GOOS=windows", "GOARCH=amd64", "CGO_ENABLED=0"}

const windowsTestCompileJobEnv = "ITERION_WINDOWS_TEST_COMPILE_JOB"

// TestWindowsTestBinariesCompileForWindows type-checks for Windows, from
// Linux, the test binaries of every package the lane runs (with each run's
// build tags) and of every package windowsLaneNotPorted keeps out of the
// lane whose test binary compiles there (notPortedSuite), each package once
// more with `iterion_exact`, the tag of the Exact test files, added to its
// tags (withExactPass): `go vet -mod=vendor` with GOOS=windows and
// CGO_ENABLED=0. A test file that compiles on Unix alone — an int
// descriptor where Windows wants a syscall.Handle, a syscall.Mkfifo without a
// `!windows` constraint — fails in the required windows-test-compile job, instead of
// reaching the advisory lane as `[build failed]` or, in a package the lane
// does not run yet, nothing at all (#4586). The packages whose test binary
// does not compile for Windows (notPortedBuild) are left out until their
// port.
func TestWindowsTestBinariesCompileForWindows(t *testing.T) {
	if os.Getenv(windowsTestCompileJobEnv) != "1" {
		t.Skip("Windows test binary compile runs in the dedicated windows-test-compile CI job")
	}
	// These two packages have no Windows-only files to put them on
	// the lane's list, but both used Unix-only syscalls in tests (#4638).
	byTags := map[string][]string{"": {"./internal/ciguard", "./pkg/runtime"}}
	for _, r := range windowsLaneRuns(t, readWindowsWorkflow(t)) {
		key := strings.Join(r.laneTags(), ",")
		for _, p := range r.patterns {
			byTags[key] = append(byTags[key], "./"+p)
		}
	}
	for _, dir := range slices.Sorted(maps.Keys(windowsLaneNotPorted)) {
		if windowsLaneNotPorted[dir].kind == notPortedSuite {
			byTags[""] = append(byTags[""], "./"+dir)
		}
	}
	withExactPass(byTags)

	for _, tags := range slices.Sorted(maps.Keys(byTags)) {
		args := []string{"vet", "-mod=vendor"}
		if tags != "" {
			args = append(args, "-tags", tags)
		}
		args = append(args, byTags[tags]...)
		cmd := exec.Command("go", args...)
		cmd.Dir = repoRoot
		cmd.Env = append(os.Environ(), windowsVetEnv...)
		if out, err := cmd.CombinedOutput(); err != nil {
			if killedBySignal(err) {
				t.Errorf("%s go %s: %v — killed before it concluded, which says nothing of the Windows compile: rerun it:\n%s", strings.Join(windowsVetEnv, " "), strings.Join(args, " "), err, out)
				continue
			}
			t.Errorf("%s go %s: %v — a test file of these packages does not compile for Windows; port it (a `//go:build unix` file and its `_windows_test.go` twin) or constrain it (`//go:build !windows`):\n%s", strings.Join(windowsVetEnv, " "), strings.Join(args, " "), err, out)
		}
	}
}

// withExactPass adds to byTags, for each tag set it holds, the same packages
// under that set plus iterion_exact: "" gives "iterion_exact", "desktop"
// gives "desktop,iterion_exact". A set that already holds iterion_exact
// adds nothing.
func withExactPass(byTags map[string][]string) {
	for _, key := range slices.Sorted(maps.Keys(byTags)) {
		if slices.Contains(strings.Split(key, ","), "iterion_exact") {
			continue
		}
		exact := strings.TrimPrefix(key+",iterion_exact", ",")
		byTags[exact] = append(byTags[exact], byTags[key]...)
	}
}

// TestWithExactPassCoversEveryTagSet: the Exact pass vets the packages of
// every tag set once more with iterion_exact added, so a desktop Exact test
// file (`//go:build desktop && iterion_exact`) is type-checked for Windows
// as an untagged package's is, and a set that holds the tag already is not
// vetted twice.
func TestWithExactPassCoversEveryTagSet(t *testing.T) {
	byTags := map[string][]string{
		"":              {"./pkg/a"},
		"desktop":       {"./cmd/b/..."},
		"iterion_exact": {"./pkg/c"},
	}
	withExactPass(byTags)
	want := map[string][]string{
		"":                      {"./pkg/a"},
		"desktop":               {"./cmd/b/..."},
		"iterion_exact":         {"./pkg/c", "./pkg/a"},
		"desktop,iterion_exact": {"./cmd/b/..."},
	}
	if !maps.EqualFunc(byTags, want, slices.Equal) {
		t.Errorf("withExactPass gives %v, want %v", byTags, want)
	}
}

// killedBySignal reports whether err is the exit of a process a signal
// ended (an OOM killer's SIGTERM, a timeout's SIGKILL): ExitCode is -1 for a
// process that exited that way.
func killedBySignal(err error) bool {
	var ee *exec.ExitError
	return errors.As(err, &ee) && ee.ExitCode() == -1
}

// TestKilledBySignalTellsAKillFromAnExit: a child ended by a signal is a
// killed run, one that exits non-zero is not, so the compile check reports
// an environment kill as a kill and a compile error as a compile error.
func TestKilledBySignalTellsAKillFromAnExit(t *testing.T) {
	exited := exec.Command("sh", "-c", "exit 1").Run()
	if exited == nil || killedBySignal(exited) {
		t.Errorf("killedBySignal(%v) = true for a child that exited 1", exited)
	}
	child := exec.Command("sh", "-c", "read -r line")
	stdin, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	if err := child.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	killed := child.Wait()
	_ = stdin.Close()
	if !killedBySignal(killed) {
		t.Errorf("killedBySignal(%v) = false for a child a SIGKILL ended", killed)
	}
}
