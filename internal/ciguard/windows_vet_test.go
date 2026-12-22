package ciguard

import (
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

// TestWindowsTestBinariesCompileForWindows type-checks for Windows, from
// Linux, the test binaries of every package the lane runs (with each run's
// build tags), of every package windowsLaneNotPorted keeps out of the lane
// whose test binary compiles there (notPortedStops), and of pkg/server once
// more under `-tags iterion_exact`: `go vet -mod=vendor` with GOOS=windows
// and CGO_ENABLED=0. A test file that compiles on Unix alone — an int
// descriptor where Windows wants a syscall.Handle, a syscall.Mkfifo without a
// `!windows` constraint — fails here, in the required unit tests, instead of
// reaching the advisory lane as `[build failed]` or, in a package the lane
// does not run yet, nothing at all (#4586). The packages whose test binary
// does not compile for Windows (notPortedBuild) are left out until their
// port.
func TestWindowsTestBinariesCompileForWindows(t *testing.T) {
	byTags := map[string][]string{}
	for _, r := range windowsLaneRuns(t, readWindowsWorkflow(t)) {
		key := strings.Join(r.laneTags(), ",")
		for _, p := range r.patterns {
			byTags[key] = append(byTags[key], "./"+p)
		}
	}
	for _, dir := range slices.Sorted(maps.Keys(windowsLaneNotPorted)) {
		if windowsLaneNotPorted[dir].kind == notPortedStops {
			byTags[""] = append(byTags[""], "./"+dir)
		}
	}
	byTags["iterion_exact"] = append(byTags["iterion_exact"], "./pkg/server")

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
			t.Errorf("%s go %s: %v — a test file of these packages does not compile for Windows; port it (a `//go:build unix` file and its `_windows_test.go` twin) or constrain it (`//go:build !windows`):\n%s", strings.Join(windowsVetEnv, " "), strings.Join(args, " "), err, out)
		}
	}
}
