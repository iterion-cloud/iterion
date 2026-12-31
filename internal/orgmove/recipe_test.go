package orgmove

import (
	"bytes"
	"go/build/constraint"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/gittest"
	"github.com/iterion-cloud/iterion/internal/testfs"
)

// r1Blob is the git object id of scripts/org-move/rename-module.sh in R1
// (8d8aabda701d0229a1cde09dd2c1d9b095fb6774): the copy step 2 of the recipe
// runs, since it is the one in the tree at that point.
const r1Blob = "ce7b8a8960d218d5d16d050fb63e0c0a455bc761"

var pagePath = filepath.Join("..", "..", "docs", "agents", "workflow", "module-rename.md")

// r1Body returns R1's copy of the script. testdata spells the old
// organisation @ORG@, so that the current script leaves the file alone; the
// object id proves the bytes put back are R1's.
func r1Body(t *testing.T) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "r1-rename-module.sh.txt"))
	if err != nil {
		t.Fatal(err)
	}
	body := bytes.ReplaceAll(raw, []byte("@ORG@"), []byte(org))
	cmd := gittest.Cmd(t.TempDir(), "hash-object", "--stdin")
	cmd.Stdin = bytes.NewReader(body)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git hash-object: %v", err)
	}
	if id := strings.TrimSpace(string(out)); id != r1Blob {
		t.Fatalf("testdata/r1-rename-module.sh.txt is object %s, want R1's %s", id, r1Blob)
	}
	return body
}

// r1Script writes R1's copy of the script to a file of the test.
func r1Script(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "rename-module.sh")
	testfs.WriteExecutable(t, path, r1Body(t))
	return path
}

func readPage(t *testing.T) string {
	t.Helper()
	body, err := os.ReadFile(pagePath)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

// TestR1sCopyStopsOnlyForGofmtAndGit pins what the page says of the copy step
// 2 runs: its exit codes are not main's.
func TestR1sCopyStopsOnlyForGofmtAndGit(t *testing.T) {
	t.Parallel()
	r1 := r1Script(t)
	cases := map[string]struct {
		files map[string]string
		env   []string
		code  int
	}{
		"binary": {
			files: map[string]string{"asset.bin": "\x00\x01" + oldPath + "\n"},
		},
		"escaped slashes": {
			files: map[string]string{"data.json": `{"url": "https://github.com\/` + org + `\/iterion"}` + "\n"},
		},
		"repository in another case": {
			files: map[string]string{"a.md": old("github.com", "/", org, "Iterion") + "\n"},
		},
		"Go syntax error": {
			files: map[string]string{"broken.go": "package main\n\nimport \"" + oldPath + "/pkg/a\"\n\nfunc {\n"},
			code:  123,
		},
		"gofmt not on PATH": {
			files: map[string]string{"main.go": unsortedImports},
			env:   []string{withoutGofmt(t)},
			code:  127,
		},
		"git failure": {
			files: map[string]string{"a.md": oldPath + "\n"},
			env:   []string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=grep.threads", "GIT_CONFIG_VALUE_0=abc"},
			code:  2,
		},
	}
	for label, c := range cases {
		t.Run(label, func(t *testing.T) {
			t.Parallel()
			dir := newRepo(t, c.files)
			runScript(t, r1, dir, c.env...).expect(t, c.code)
		})
	}
}

// recipeStep2 returns step 2 of the page, the replay over R1, joined from its
// continuation lines.
func recipeStep2(t *testing.T) string {
	t.Helper()
	page := readPage(t)
	start := strings.Index(page, "git rebase -X theirs --empty=drop")
	if start < 0 {
		t.Fatalf("%s has no step 2 (git rebase -X theirs --empty=drop)", pagePath)
	}
	var cmd strings.Builder
	for line := range strings.SplitSeq(page[start:], "\n") {
		line = strings.TrimSpace(line)
		if rest, ok := strings.CutSuffix(line, `\`); ok {
			cmd.WriteString(rest)
			continue
		}
		cmd.WriteString(line)
		break
	}
	return cmd.String()
}

// TestTheReplayKeepsR1WhenTheFirstCommitIsDropped runs step 2 of the page on a
// branch whose first commit makes R1's change again: --empty=drop drops it,
// and its --exec line then runs on R1 itself.
func TestTheReplayKeepsR1WhenTheFirstCommitIsDropped(t *testing.T) {
	t.Parallel()
	step2 := recipeStep2(t)
	dir := t.TempDir()
	gittest.InitRepo(t, dir)
	write := func(name, body string) {
		t.Helper()
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// The fixture's commits are dated in the past, so an amend, which dates
	// the commit now, cannot reproduce R1's object id by chance.
	commit := func(msg string) string {
		t.Helper()
		gittest.Run(t, dir, "add", "-A")
		cmd := gittest.Cmd(dir, "commit", "-q", "-m", msg)
		cmd.Env = append(cmd.Env, "GIT_AUTHOR_DATE=2000-01-01T00:00:00Z", "GIT_COMMITTER_DATE=2000-01-01T00:00:00Z")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("commit %s: %v\n%s", msg, err, out)
		}
		return gittest.Run(t, dir, "rev-parse", "HEAD")
	}

	write("a.md", oldPath+"\n")
	base := commit("base")
	write("a.md", newPath+"\n")
	if err := os.MkdirAll(filepath.Join(dir, "scripts", "org-move"), 0o755); err != nil {
		t.Fatal(err)
	}
	testfs.WriteExecutable(t, filepath.Join(dir, "scripts", "org-move", "rename-module.sh"), r1Body(t))
	r1 := commit("R1")
	gittest.Run(t, dir, "checkout", "-q", "-b", "topic", base)
	write("a.md", newPath+"\n")
	commit("makes R1's change again")
	write("b.md", oldPath+"\n")
	commit("adds b.md")

	cmd := exec.Command("bash", "-c", step2) // #nosec G204 -- step 2 of the recipe page under test
	cmd.Dir = dir
	cmd.Env = append(gittest.Env(), "PATH="+toolPath(t), "R1="+r1, "GIT_EDITOR=true")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("step 2 (%s): %v\n%s", step2, err, out)
	}
	if parent := gittest.Run(t, dir, "rev-parse", "HEAD~1"); parent != r1 {
		t.Errorf("HEAD~1 is %s, want R1 %s: the replay rewrote R1", parent, r1)
	}
	if n := gittest.Run(t, dir, "rev-list", "--count", r1+"..HEAD"); n != "1" {
		t.Errorf("%s commits over R1, want 1 (b.md's)", n)
	}
	expectFiles(t, dir, map[string]string{"a.md": newPath + "\n", "b.md": newPath + "\n"})
}

// platformTags are the build constraint names Go sets from the target and the
// toolchain; every other name is a tag a go vet line must pass.
var platformTags = map[string]bool{
	"aix": true, "android": true, "darwin": true, "dragonfly": true, "freebsd": true, "hurd": true,
	"illumos": true, "ios": true, "js": true, "linux": true, "nacl": true, "netbsd": true,
	"openbsd": true, "plan9": true, "solaris": true, "wasip1": true, "windows": true, "zos": true,
	"unix": true,
	"386":  true, "amd64": true, "amd64p32": true, "arm": true, "armbe": true, "arm64": true,
	"arm64be": true, "loong64": true, "mips": true, "mipsle": true, "mips64": true, "mips64le": true,
	"mips64p32": true, "mips64p32le": true, "ppc": true, "ppc64": true, "ppc64le": true,
	"riscv": true, "riscv64": true, "s390": true, "s390x": true, "sparc": true, "sparc64": true,
	"wasm": true,
	"cgo":  true, "gc": true, "gccgo": true, "race": true, "msan": true, "asan": true, "ignore": true,
}

func collectTags(x constraint.Expr, into map[string]bool) {
	switch e := x.(type) {
	case *constraint.TagExpr:
		into[e.Tag] = true
	case *constraint.NotExpr:
		collectTags(e.X, into)
	case *constraint.AndExpr:
		collectTags(e.X, into)
		collectTags(e.Y, into)
	case *constraint.OrExpr:
		collectTags(e.X, into)
		collectTags(e.Y, into)
	}
}

// TestThePageNamesEveryBuildTagItsVetLeavesOut reads the build constraints of
// the tracked Go files: the page's check section must pass each tag to its go
// vet line or name it as one that line does not read.
func TestThePageNamesEveryBuildTagItsVetLeavesOut(t *testing.T) {
	t.Parallel()
	page := readPage(t)
	start := strings.Index(page, "### Checking the result")
	if start < 0 {
		t.Fatalf("%s has no \"Checking the result\" section", pagePath)
	}
	section := page[start:]
	if end := strings.Index(section[1:], "\n#"); end >= 0 {
		section = section[:end+1]
	}

	named := map[string]bool{}
	for _, m := range regexp.MustCompile(`-tags ([A-Za-z0-9_.,]+)`).FindAllStringSubmatch(section, -1) {
		for tag := range strings.SplitSeq(m[1], ",") {
			named[tag] = true
		}
	}
	for _, m := range regexp.MustCompile("`([A-Za-z0-9_.]+)`").FindAllStringSubmatch(section, -1) {
		named[m[1]] = true
	}

	root := filepath.Join("..", "..")
	tags := map[string]bool{}
	for name := range strings.SplitSeq(gittest.Run(t, root, "ls-files", "-z", "--", "*.go", ":!vendor/**"), "\x00") {
		if name == "" || strings.HasPrefix(name, "testdata/") || strings.Contains(name, "/testdata/") {
			continue
		}
		body, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(name))) // #nosec G304 -- a tracked Go file of the repository
		if err != nil {
			t.Fatal(err)
		}
		for line := range strings.SplitSeq(string(body), "\n") {
			if strings.HasPrefix(line, "package ") {
				break
			}
			if !constraint.IsGoBuild(line) {
				continue
			}
			expr, err := constraint.Parse(line)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			collectTags(expr, tags)
		}
	}
	if !tags["live"] || !tags["desktop"] {
		t.Fatalf("the scan of the tracked Go files found %d tags, without live or desktop: it read nothing", len(tags))
	}

	var missing []string
	for tag := range tags {
		if platformTags[tag] || strings.HasPrefix(tag, "go1.") || strings.HasPrefix(tag, "goexperiment.") || named[tag] {
			continue
		}
		missing = append(missing, tag)
	}
	if !named["windows"] {
		missing = append(missing, "GOOS windows")
	}
	slices.Sort(missing)
	if len(missing) > 0 {
		t.Errorf("the \"Checking the result\" section of %s neither passes nor names: %s", pagePath, strings.Join(missing, ", "))
	}
}
