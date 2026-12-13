package orgmove

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/gittest"
	"github.com/iterion-cloud/iterion/internal/testfs"
)

// scriptEnvVar names another copy of the script to test, so that a mutant of
// the script can be run against these cases without touching the tree.
const scriptEnvVar = "ORGMOVE_RENAME_SCRIPT"

// The old organisation is spelled in two halves: a line of this file that
// named the old path would be rewritten by the script it tests.
const (
	org     = "Social" + "Gouv"
	newPath = "github.com/iterion-cloud/iterion"
)

// old spells a repository path from its host, the separator after the host,
// the organisation and the repository name.
func old(host, sep, organisation, repo string) string {
	return host + sep + organisation + "/" + repo
}

var oldPath = old("github.com", "/", org, "iterion")

// toolPath is the PATH the script runs with: gofmt is part of the Go
// toolchain, which `go test` does not always put on PATH.
func toolPath(t *testing.T) string {
	t.Helper()
	missing := func(tool string) {
		t.Helper()
		if os.Getenv("CI") != "" {
			t.Fatalf("%s is required in CI: skipping here would hide a regression of rename-module.sh", tool)
		}
		t.Skipf("%s not found", tool)
	}
	for _, tool := range []string{"bash", "git", "perl"} {
		if _, err := exec.LookPath(tool); err != nil {
			missing(tool)
		}
	}
	path := os.Getenv("PATH")
	if _, err := exec.LookPath("gofmt"); err == nil {
		return path
	}
	goBin, err := exec.LookPath("go")
	if err != nil {
		missing("gofmt")
	}
	out, err := exec.Command(goBin, "env", "GOROOT").Output() // #nosec G204 -- the go binary found on PATH
	if err != nil {
		missing("gofmt")
	}
	bin := filepath.Join(strings.TrimSpace(string(out)), "bin")
	if _, err := os.Stat(filepath.Join(bin, "gofmt")); err != nil {
		missing("gofmt")
	}
	return bin + string(os.PathListSeparator) + path
}

// script returns the absolute path of the script under test. It reads the
// file in the test process so that `go test` keys its cached result on the
// script's content.
func script(t *testing.T) string {
	t.Helper()
	path := os.Getenv(scriptEnvVar)
	if path == "" {
		path = filepath.Join("..", "..", "scripts", "org-move", "rename-module.sh")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(abs) // #nosec G304 -- the script under test
	if err != nil {
		t.Fatal(err)
	}
	if len(body) == 0 {
		t.Fatalf("%s is empty", abs)
	}
	return abs
}

// newRepo builds a scratch repository holding files, all of them committed.
func newRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	gittest.InitRepo(t, dir)
	for name, body := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gittest.Run(t, dir, "add", "-A")
	gittest.Run(t, dir, "commit", "-q", "-m", "fixture")
	return dir
}

type result struct {
	stdout, stderr string
	code           int
}

// run runs the script in dir. The base environment models an operator: a
// UTF-8 locale and no global git configuration; env is appended last, so it
// overrides.
func run(t *testing.T, dir string, env ...string) result {
	t.Helper()
	return runScript(t, script(t), dir, env...)
}

// runScript is run for the copy of the script at path.
func runScript(t *testing.T, path, dir string, env ...string) result {
	t.Helper()
	return runScriptArgs(t, path, dir, nil, env...)
}

// runScriptArgs runs the script at path in dir with args, as runScript does.
func runScriptArgs(t *testing.T, path, dir string, args []string, env ...string) result {
	t.Helper()
	cmd := exec.Command("bash", append([]string{path}, args...)...) // #nosec G204 -- the script under test
	cmd.Dir = dir
	cmd.Env = append(gittest.Env(), "PATH="+toolPath(t), "LC_ALL=C.UTF-8", "LANG=C.UTF-8")
	cmd.Env = append(cmd.Env, env...)
	var out, errb strings.Builder
	cmd.Stdout = &out
	cmd.Stderr = &errb
	res := result{}
	if err := cmd.Run(); err != nil {
		exit, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatalf("run %s: %v\nstderr: %s", cmd.Path, err, errb.String())
		}
		res.code = exit.ExitCode()
	}
	res.stdout, res.stderr = out.String(), errb.String()
	return res
}

func read(t *testing.T, dir, name string) string {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(name))) // #nosec G304 -- a fixture of this test
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

// expect fails the test unless the script exited with code.
func (r result) expect(t *testing.T, code int) {
	t.Helper()
	if r.code != code {
		t.Fatalf("exit %d, want %d\nstdout: %s\nstderr: %s", r.code, code, r.stdout, r.stderr)
	}
}

// expectFiles fails the test unless every file holds exactly its expected body.
func expectFiles(t *testing.T, dir string, want map[string]string) {
	t.Helper()
	for name, body := range want {
		if got := read(t, dir, name); got != body {
			t.Errorf("%s:\n got %q\nwant %q", name, got, body)
		}
	}
}

// renamed runs the script on a repository holding each before text in its
// own file, expects exit 0, and checks each file now holds its after text.
func renamed(t *testing.T, cases map[string][2]string, env ...string) {
	t.Helper()
	files, want := map[string]string{}, map[string]string{}
	for name, c := range cases {
		files[name], want[name] = c[0], c[1]
	}
	dir := newRepo(t, files)
	run(t, dir, env...).expect(t, 0)
	expectFiles(t, dir, want)
}

func TestRenamesThePlainPathAndLeavesTheExclusionsAlone(t *testing.T) {
	t.Parallel()
	untouched := map[string]string{
		"vendor/example.com/dep/dep.go":         "package dep // " + oldPath + "\n",
		"CHANGELOG.md":                          "- " + oldPath + "#1\n",
		"scripts/org-move/rename-module.sh":     "# " + oldPath + "\n",
		"docs/agents/workflow/module-rename.md": "From `" + oldPath + "`.\n",
	}
	files := map[string]string{
		"go.mod":    "module " + oldPath + "\n\ngo 1.26\n",
		"docs/a.md": "See https://" + oldPath + "/blob/main/x.md and https://" + oldPath + ".\n",
	}
	for name, body := range untouched {
		files[name] = body
	}
	dir := newRepo(t, files)
	res := run(t, dir)
	res.expect(t, 0)
	if !strings.Contains(res.stdout, "2 files rewritten") {
		t.Errorf("stdout %q does not report the 2 rewritten files", res.stdout)
	}
	expectFiles(t, dir, untouched)
	expectFiles(t, dir, map[string]string{
		"go.mod":    "module " + newPath + "\n\ngo 1.26\n",
		"docs/a.md": "See https://" + newPath + "/blob/main/x.md and https://" + newPath + ".\n",
	})

	again := run(t, dir)
	again.expect(t, 0)
	if !strings.Contains(again.stdout, "nothing to rename") {
		t.Errorf("a second run printed %q, want \"nothing to rename\"", again.stdout)
	}
	if status := gittest.Run(t, dir, "status", "--porcelain", "--", ".", ":!go.mod", ":!docs/a.md"); status != "" {
		t.Errorf("the run touched files outside its scope:\n%s", status)
	}
}

func TestAKeepMarkerKeepsItsLine(t *testing.T) {
	t.Parallel()
	kept := "Moved from " + oldPath + ". <!-- rename-module:keep -->\n"
	dir := newRepo(t, map[string]string{
		"both.md":      kept + "Now at " + oldPath + ".\n",
		"only-kept.md": kept,
	})
	run(t, dir).expect(t, 0)
	expectFiles(t, dir, map[string]string{
		"both.md":      kept + "Now at " + newPath + ".\n",
		"only-kept.md": kept,
	})
	again := run(t, dir)
	again.expect(t, 0)
	if !strings.Contains(again.stdout, "nothing to rename") {
		t.Errorf("a second run over kept lines printed %q, want \"nothing to rename\"", again.stdout)
	}
}

func TestRenamesTheRegularExpressionSpellings(t *testing.T) {
	t.Parallel()
	renamed(t, map[string][2]string{
		"one.go": {
			"package x\n\nvar re = `" + old(`github\.com`, "/", org, "iterion") + "`\n",
			"package x\n\nvar re = `" + `github\.com/iterion-cloud/iterion` + "`\n",
		},
		"two.go": {
			"package x\n\nvar re = \"" + old(`github\\.com`, "/", org, "iterion") + "\"\n",
			"package x\n\nvar re = \"" + `github\\.com/iterion-cloud/iterion` + "\"\n",
		},
	})
}

func TestACompanionRepositoryKeepsItsName(t *testing.T) {
	t.Parallel()
	companion := "See https://" + old("github.com", "/", org, "iterion-veille") + " and " + old("github.com", "/", org, "iterion_x") + ".\n"
	dir := newRepo(t, map[string]string{"a.md": companion})
	res := run(t, dir)
	res.expect(t, 0)
	expectFiles(t, dir, map[string]string{"a.md": companion})
	if !strings.Contains(res.stdout, "nothing to rename") {
		t.Errorf("stdout %q, want \"nothing to rename\"", res.stdout)
	}
}

func TestRenamesAnSSHRemote(t *testing.T) {
	t.Parallel()
	renamed(t, map[string][2]string{
		"remote.txt": {
			"git@" + old("github.com", ":", org, "iterion") + ".git\n",
			"git@github.com:iterion-cloud/iterion.git\n",
		},
	})
}

func TestRenamesEveryCase(t *testing.T) {
	t.Parallel()
	renamed(t, map[string][2]string{
		"mixed.md": {
			"https://" + old("GitHub.com", "/", strings.ToLower(org), "Iterion") + "/issues\n",
			"https://GitHub.com/iterion-cloud/iterion/issues\n",
		},
		"upper.md": {
			old("GITHUB.COM", "/", strings.ToUpper(org), "ITERION") + "\n",
			"GITHUB.COM/iterion-cloud/iterion\n",
		},
	})
}

func TestAFileNameIsNeverAPathspec(t *testing.T) {
	t.Parallel()
	renamed(t, map[string][2]string{
		":!x.md":  {oldPath + "\n", newPath + "\n"},
		"a[1].md": {oldPath + "\n", newPath + "\n"},
		"-e.go":   {"package x // " + oldPath + "\n", "package x // " + newPath + "\n"},
	})
}

func TestRenamesALineThatIsNotUTF8(t *testing.T) {
	t.Parallel()
	renamed(t, map[string][2]string{
		"latin1.txt": {"caf\xe9 " + oldPath + "\n", "caf\xe9 " + newPath + "\n"},
	}, "LC_ALL=C.UTF-8")
}

func TestAGlobalPathspecModeStillRenames(t *testing.T) {
	t.Parallel()
	// The exclusions are pathspecs: a literal or noglob mode would let them
	// through, a combination of two modes makes git fatal.
	excluded := map[string]string{
		"vendor/example.com/dep/dep.go": "package dep // " + oldPath + "\n",
		"CHANGELOG.md":                  "- " + oldPath + "\n",
	}
	for _, mode := range [][]string{
		{"GIT_GLOB_PATHSPECS=1"},
		{"GIT_NOGLOB_PATHSPECS=1"},
		{"GIT_ICASE_PATHSPECS=1"},
		{"GIT_LITERAL_PATHSPECS=1"},
		{"GIT_GLOB_PATHSPECS=1", "GIT_ICASE_PATHSPECS=1"},
	} {
		t.Run(strings.Join(mode, ","), func(t *testing.T) {
			t.Parallel()
			files := map[string]string{"a.md": oldPath + "\n"}
			for name, body := range excluded {
				files[name] = body
			}
			dir := newRepo(t, files)
			run(t, dir, mode...).expect(t, 0)
			expectFiles(t, dir, map[string]string{"a.md": newPath + "\n"})
			expectFiles(t, dir, excluded)
		})
	}
}

func TestAFailingGitGrepExits2(t *testing.T) {
	t.Parallel()
	dir := newRepo(t, map[string]string{"a.md": oldPath + "\n"})
	res := run(t, dir, "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=grep.threads", "GIT_CONFIG_VALUE_0=abc")
	res.expect(t, 2)
	if !strings.Contains(res.stderr, "git grep failed") {
		t.Errorf("stderr %q does not name the failing git grep", res.stderr)
	}
}

func TestAFailingGitLsFilesExits2(t *testing.T) {
	t.Parallel()
	real, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not found")
	}
	bin := t.TempDir()
	// The shim refuses ls-files, the final check's listing of the index.
	testfs.WriteExecutable(t, filepath.Join(bin, "git"), []byte(`#!/bin/sh
case " $* " in *" ls-files "*) echo "shim: ls-files refused" >&2; exit 128 ;; esac
exec '`+real+`' "$@"
`))
	dir := newRepo(t, map[string]string{"a.md": oldPath + "\n"})
	res := run(t, dir, "PATH="+bin+string(os.PathListSeparator)+toolPath(t))
	res.expect(t, 2)
	if !strings.Contains(res.stderr, "git ls-files failed (final check)") {
		t.Errorf("stderr %q does not name the failing git ls-files", res.stderr)
	}
}

func TestASymlinkIsNotRewritten(t *testing.T) {
	t.Parallel()
	dir := newRepo(t, map[string]string{"a.md": "unrelated\n"})
	link := filepath.Join(dir, "link")
	if err := os.Symlink(oldPath, link); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, dir, "add", "link")
	gittest.Run(t, dir, "commit", "-q", "-m", "symlink")
	res := run(t, dir)
	res.expect(t, 0)
	if target, err := os.Readlink(link); err != nil || target != oldPath {
		t.Errorf("link now reads %q (%v), want the symlink to %q left as it is", target, err, oldPath)
	}
}

func TestAFailingRewriteExits2(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root writes into a read-only directory")
	}
	dir := newRepo(t, map[string]string{"locked/a.md": oldPath + "\n"})
	locked := filepath.Join(dir, "locked")
	if err := os.Chmod(locked, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(locked, 0o755); err != nil {
			t.Error(err)
		}
	})
	res := run(t, dir)
	res.expect(t, 2)
	if !strings.Contains(res.stderr, "perl could not rewrite") {
		t.Errorf("stderr %q does not name the failed rewrite", res.stderr)
	}
}

func TestATrackedFileMissingFromTheTreeIsSkipped(t *testing.T) {
	t.Parallel()
	dir := newRepo(t, map[string]string{"a.md": "unrelated\n", "gone.md": "unrelated\n"})
	if err := os.Remove(filepath.Join(dir, "gone.md")); err != nil {
		t.Fatal(err)
	}
	run(t, dir).expect(t, 0)
}

func TestTheFinalCheckCatchesWhatTheRewriteCannot(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		name, body, listed string
	}{
		"binary": {
			name:   "asset.bin",
			body:   "\x00\x01\x02" + oldPath + "\x00",
			listed: "asset.bin (binary)",
		},
		"escaped slashes": {
			name:   "data.json",
			body:   `{"url": "https://github.com\/` + org + `\/iterion"}` + "\n",
			listed: "data.json",
		},
		"doubled separator": {
			name:   "a.md",
			body:   old("github.com", "//", org, "iterion") + "\n",
			listed: "a.md",
		},
	}
	for label, c := range cases {
		t.Run(label, func(t *testing.T) {
			t.Parallel()
			dir := newRepo(t, map[string]string{c.name: c.body})
			res := run(t, dir)
			res.expect(t, 1)
			if !strings.Contains(res.stderr, "  "+c.listed+"\n") {
				t.Errorf("stderr %q does not list %q", res.stderr, c.listed)
			}
			expectFiles(t, dir, map[string]string{c.name: c.body})
		})
	}
}

func TestRewrittenImportsAreResorted(t *testing.T) {
	t.Parallel()
	renamed(t, map[string][2]string{
		"main.go": {
			"package main\n\nimport (\n\t\"" + oldPath + "/pkg/a\"\n\t\"github.com/example/b\"\n)\n\nvar _, _ = a.X, b.Y\n",
			"package main\n\nimport (\n\t\"github.com/example/b\"\n\t\"" + newPath + "/pkg/a\"\n)\n\nvar _, _ = a.X, b.Y\n",
		},
	})
}

func TestAGoFileGofmtCannotParseExits3(t *testing.T) {
	t.Parallel()
	dir := newRepo(t, map[string]string{
		"broken.go": "package main\n\nimport \"" + oldPath + "/pkg/a\"\n\nfunc {\n",
	})
	res := run(t, dir)
	res.expect(t, 3)
	if !strings.Contains(res.stderr, "gofmt could not format") {
		t.Errorf("stderr %q does not name the gofmt failure", res.stderr)
	}
}

// withoutGofmt returns a PATH entry holding every tool the script runs, gofmt
// excepted: an operator whose Go toolchain is not on PATH.
func withoutGofmt(t *testing.T) string {
	t.Helper()
	toolPath(t)
	bin := t.TempDir()
	for _, tool := range []string{"awk", "git", "grep", "mktemp", "perl", "rm", "rmdir", "sed", "xargs"} {
		target, err := exec.LookPath(tool)
		if err != nil {
			t.Fatalf("%s is needed to model a PATH without gofmt: %v", tool, err)
		}
		if err := os.Symlink(target, filepath.Join(bin, tool)); err != nil {
			t.Fatal(err)
		}
	}
	return "PATH=" + bin
}

// unsortedImports names the old path first; once renamed, gofmt sorts it last.
var unsortedImports = "package main\n\nimport (\n\t\"" + oldPath + "/pkg/a\"\n\t\"github.com/example/b\"\n)\n\nvar _, _ = a.X, b.Y\n"

func TestAnImportBlockARunLeftUnsortedExits3(t *testing.T) {
	t.Parallel()
	sorted := "package main\n\nimport (\n\t\"github.com/example/b\"\n\t\"" + newPath + "/pkg/a\"\n)\n\nvar _, _ = a.X, b.Y\n"
	dir := newRepo(t, map[string]string{"main.go": unsortedImports})

	stopped := run(t, dir, withoutGofmt(t))
	stopped.expect(t, 2)
	if got := read(t, dir, "main.go"); got != strings.ReplaceAll(unsortedImports, oldPath, newPath) {
		t.Fatalf("the run without gofmt left main.go as %q, want the path renamed and the imports unsorted", got)
	}

	// The rewrite is in the tree: only the gofmt check can see the unsorted
	// block, and it cannot run without gofmt either.
	blind := run(t, dir, withoutGofmt(t))
	blind.expect(t, 2)
	if !strings.Contains(blind.stderr, "gofmt did not run") {
		t.Errorf("stderr %q does not say gofmt did not run", blind.stderr)
	}
	again := run(t, dir)
	again.expect(t, 3)
	if !strings.Contains(again.stderr, "not gofmt-clean") || !strings.Contains(again.stderr, "  main.go\n") {
		t.Errorf("stderr %q does not list main.go as not gofmt-clean", again.stderr)
	}

	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(sorted), 0o644); err != nil {
		t.Fatal(err)
	}
	fixed := run(t, dir)
	fixed.expect(t, 0)
	if !strings.Contains(fixed.stdout, "nothing to rename") {
		t.Errorf("stdout %q, want \"nothing to rename\"", fixed.stdout)
	}
}

func TestAGoFileNamingTheNewPathThatGofmtCannotParseExits3(t *testing.T) {
	t.Parallel()
	dir := newRepo(t, map[string]string{
		"broken.go": "package main\n\nimport \"" + oldPath + "/pkg/a\"\n\nfunc {\n",
	})
	run(t, dir).expect(t, 3)
	// The second run finds nothing to rename: gofmt -l still cannot parse the file.
	again := run(t, dir)
	again.expect(t, 3)
	if !strings.Contains(again.stderr, "not gofmt-clean") {
		t.Errorf("stderr %q does not name the gofmt check", again.stderr)
	}
}

func TestANULPastTheFirst8000BytesMakesAFileBinary(t *testing.T) {
	t.Parallel()
	// git grep -I looks for a NUL in the first 8000 bytes only.
	body := oldPath + "\n" + strings.Repeat("x", 9000) + "\n\x00\n"
	dir := newRepo(t, map[string]string{"late.bin": body})
	res := run(t, dir)
	res.expect(t, 1)
	if !strings.Contains(res.stderr, "  late.bin (binary)\n") {
		t.Errorf("stderr %q does not list late.bin as binary", res.stderr)
	}
	expectFiles(t, dir, map[string]string{"late.bin": body})
}

func TestOutsideAGitWorkTreeExits2(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	res := run(t, dir, "GIT_CEILING_DIRECTORIES="+filepath.Dir(dir))
	res.expect(t, 2)
	if !strings.Contains(res.stderr, "not inside a git work tree") {
		t.Errorf("stderr %q does not say the directory is outside a git work tree", res.stderr)
	}
}

func TestAFailingMktempExits2(t *testing.T) {
	t.Parallel()
	dir := newRepo(t, map[string]string{"a.md": oldPath + "\n"})
	res := run(t, dir, "TMPDIR="+filepath.Join(t.TempDir(), "missing"))
	res.expect(t, 2)
	if !strings.Contains(res.stderr, "mktemp could not create") {
		t.Errorf("stderr %q does not name the failing mktemp", res.stderr)
	}
	expectFiles(t, dir, map[string]string{"a.md": oldPath + "\n"})
}
