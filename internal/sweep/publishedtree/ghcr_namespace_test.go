package publishedtree

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/sweepwalk"
)

// iterion's container images publish under the owner of the repository that
// builds them, ghcr.io/iterion-cloud. The namespace of the organisation the
// repository has left belongs to somebody else: a default, an example or a
// runbook naming it pulls whatever that namespace serves. This guard fails when
// a tracked file names it outside the reasoned exclusion list
// scripts/org-move/repoint-ghcr.exclude — the list scripts/org-move/repoint-ghcr.sh
// reads too, so the rewrite and the guard agree on what stays. A Markdown
// line that names the old namespace on purpose carries the keep marker as an
// HTML comment; the marker means nothing in any other file.
//
// The old owner is spelled in two halves throughout this file, so the guard
// never has to exempt itself.

const (
	ghcrExcludeList = "scripts/org-move/repoint-ghcr.exclude"
	ghcrScript      = "scripts/org-move/repoint-ghcr.sh"
	ghcrKeepMarker  = "<!-- repoint-ghcr:keep -->"
)

var ghcrOldOwner = "social" + "gouv"

// ghcrOldNamespaceRe is deliberately wider than the rewrite's pattern: ghcr,
// io (with an optional registry port) and the old owner separated by one to
// four non-word characters, in any case, so the regular-expression spellings
// (ghcr\.io, ghcr\\.io) count. What follows the owner decides: a letter, a
// digit or an underscore makes it another owner; the end of the name or a
// dash is the old owner or a name derived from it — the renamed former
// organisation included, whose images are not a default to point at.
//
// It reads runes: a non-breaking space is one non-word character, and the
// case-insensitive groups fold the long s (U+017F) and the Kelvin sign onto s
// and k. The case folding is scoped to the three names: under (?i), \W would
// count those two runes as word characters. The script's final check decodes
// UTF-8 and reads the same way. One difference remains, on any byte sequence
// that is not UTF-8 (a truncated sequence, a surrogate, an overlong form, a
// value above U+10FFFF) used as a separator: the two may count it as a
// different number of non-word characters, and the script is always the
// stricter, so it can report a line this guard passes, never the reverse.
var ghcrOldNamespaceRe = regexp.MustCompile(`(?i:ghcr)\W{1,4}(?i:io)(?::[0-9]+)?\W{1,4}(?i:` + ghcrOldOwner + `)`)

// ghcrGeneratedChangelogRe matches exactly the generated changelogs:
// CHANGELOG.md, which release-it maintains, and the files `task
// changelog:gen` (scripts/changelog-gen.mjs) writes — CHANGELOG.md, the
// archives docs/changelog/archive/vN.md and their frontmatter-only page stubs
// docs/changelog/vN.md. The rest of docs/changelog/ is hand-written.
var ghcrGeneratedChangelogRe = regexp.MustCompile(`^(?:CHANGELOG\.md|docs/changelog/(?:archive/)?v[0-9]+\.md)$`)

// ghcrGeneratedChangelog reports a generated changelog. Nobody hand-edits
// one, and it quotes past release notes verbatim, so it is out of the guard
// by a fixed rule, never by an entry of the list that the next re-split would
// leave dead.
func ghcrGeneratedChangelog(rel string) bool {
	return ghcrGeneratedChangelogRe.MatchString(rel)
}

type ghcrExclusion struct {
	path, reason string
}

// readGHCRExclusions reads and parses the committed list.
func readGHCRExclusions(t *testing.T, root string) []ghcrExclusion {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(ghcrExcludeList)))
	if err != nil {
		t.Fatalf("read the exclusion list: %v", err)
	}
	list, err := parseGHCRExclusions(body)
	if err != nil {
		t.Fatal(err)
	}
	return list
}

// asciiTrim drops the ASCII blanks the script's `[[:space:]]` knows under
// LC_ALL=C, and no other: the two read the list the same way.
func asciiTrim(s string) string {
	return strings.Trim(s, " \t\n\v\f\r")
}

// parseGHCRExclusions parses the list: a file path, a TAB, the reason. A
// directory entry would authorise files nobody has read yet, and a generated
// changelog is out by its fixed rule, so both are refused.
func parseGHCRExclusions(body []byte) ([]ghcrExclusion, error) {
	var list []ghcrExclusion
	scanner := bufio.NewScanner(bytes.NewReader(body))
	for n := 1; scanner.Scan(); n++ {
		line := scanner.Text()
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		path, reason, ok := strings.Cut(line, "\t")
		switch {
		case !ok || asciiTrim(path) == "" || asciiTrim(reason) == "":
			return nil, fmt.Errorf("%s:%d: %q is not `path<TAB>reason`: every exclusion carries its reason", ghcrExcludeList, n, line)
		case path != asciiTrim(path) || strings.HasPrefix(path, "-"):
			return nil, fmt.Errorf("%s:%d: %q is not a plain repository path (surrounding blanks, or a leading dash a tool would read as an option)", ghcrExcludeList, n, path)
		case ghcrGeneratedChangelog(path):
			return nil, fmt.Errorf("%s:%d: %q is a generated changelog, out of the guard by its fixed rule: drop the entry", ghcrExcludeList, n, path)
		case strings.HasSuffix(path, "/"):
			return nil, fmt.Errorf("%s:%d: %q is a directory: list the files that name the old namespace", ghcrExcludeList, n, path)
		}
		list = append(list, ghcrExclusion{path: path, reason: reason})
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan the exclusion list: %w", err)
	}
	if len(list) == 0 {
		return nil, fmt.Errorf("%s lists nothing — the parser or the file is broken", ghcrExcludeList)
	}
	return list, nil
}

func ghcrExcluded(list []ghcrExclusion, rel string) bool {
	for _, e := range list {
		if e.path == rel {
			return true
		}
	}
	return false
}

// namesOldGHCRNamespace reports whether one line names the old namespace or a
// name derived from it.
func namesOldGHCRNamespace(line string) bool {
	// Only the prefix is plain ASCII in every spelling. Leave separators,
	// Unicode case folding of the owner and boundaries to the regexp.
	if !strings.Contains(strings.ToLower(line), "ghcr") {
		return false
	}
	for _, loc := range ghcrOldNamespaceRe.FindAllStringIndex(line, -1) {
		if loc[1] == len(line) {
			return true
		}
		if !isASCIIWordByte(line[loc[1]]) {
			return true
		}
	}
	return false
}

// isASCIIWordByte reports whether c continues an ASCII name: a letter, a
// digit or an underscore. A match followed by one is another owner's name.
func isASCIIWordByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_'
}

// flagsOldGHCRNamespace is the guard's verdict on one line of the file rel:
// a Markdown line carrying the keep marker names the old namespace on
// purpose.
func flagsOldGHCRNamespace(rel, line string) bool {
	if strings.HasSuffix(rel, ".md") && strings.Contains(line, ghcrKeepMarker) {
		return false
	}
	return namesOldGHCRNamespace(line)
}

// scanOldGHCRNamespace returns "path:line" for every line of the files (paths
// relative to root) that names the old namespace outside the exclusion list.
// Every byte counts: a binary file is read like any other.
func scanOldGHCRNamespace(t *testing.T, root string, rels []string, list []ghcrExclusion) []string {
	t.Helper()
	var hits []string
	for _, rel := range rels {
		if ghcrGeneratedChangelog(rel) || ghcrExcluded(list, rel) {
			continue
		}
		full := filepath.Join(root, filepath.FromSlash(rel))
		// Regular files of the working tree only: a symlink or a submodule is
		// not text, and a tracked file absent from the tree names nothing.
		info, err := os.Lstat(full)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			t.Fatalf("lstat %s: %v", rel, err)
		}
		if !info.Mode().IsRegular() {
			continue
		}
		body, err := os.ReadFile(full) // #nosec G304 -- a tracked file of this tree
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		for n, line := range strings.Split(string(body), "\n") {
			if flagsOldGHCRNamespace(rel, line) {
				hits = append(hits, fmt.Sprintf("%s:%d", rel, n+1))
			}
		}
	}
	return hits
}

func trackedRels(t *testing.T, root string) []string {
	t.Helper()
	files := trackedFilesIn(t, root)
	rels := make([]string, 0, len(files))
	for _, full := range files {
		rel, err := filepath.Rel(root, full)
		if err != nil {
			t.Fatalf("%s does not lie under %s: %v", full, root, err)
		}
		rels = append(rels, filepath.ToSlash(rel))
	}
	return rels
}

func TestNoTrackedFileNamesTheFormerImageNamespace(t *testing.T) {
	root := sweepwalk.ModuleRoot(t)
	list := readGHCRExclusions(t, root)
	for _, hit := range scanOldGHCRNamespace(t, root, trackedRels(t, root), list) {
		t.Errorf("%s names ghcr.io/%s, a namespace that is not iterion's: repoint it with %s "+
			"(ghcr.io/iterion-cloud), mark a deliberate mention %s, or list a historical file in %s with its reason",
			hit, ghcrOldOwner, ghcrScript, ghcrKeepMarker, ghcrExcludeList)
	}
}

// The guard BITES: each spelling it promises to catch goes red, and each
// thing it promises to leave alone stays green.
func TestFormerImageNamespaceGuardBites(t *testing.T) {
	old := "ghcr.io/" + ghcrOldOwner
	for _, tc := range []struct {
		rel, line string
		want      bool
	}{
		{"x.yaml", "image: " + old + "/iterion-sandbox-slim:edge", true},
		{"x.yaml", "repository: GHCR.IO/" + strings.ToUpper(ghcrOldOwner) + "/iterion", true},
		{"x.yml", `grep -E 'ghcr\.io/` + ghcrOldOwner + `/iterion@'`, true},
		{"x.yml", `ghcr\\\.io/` + ghcrOldOwner + `/iterion`, true},
		{"x.go", "image: ghcr\u212aio/" + ghcrOldOwner + "/iterion", true},
		{"x.go", `"ghcr\\.io/` + ghcrOldOwner + `/x"`, true},
		{"x.env", "ITERION_SANDBOX_IMAGE_ALLOW=" + old, true},
		{"x.go", "never " + old + "-evil/x", true},
		{"x.go", `const repo = "` + old + `-historique/iterion-sandbox-slim"`, true},
		{"x.yaml", "image: ghcr.io:443/" + ghcrOldOwner + "/iterion", true},
		{"x.yaml", "image: " + old + "/iterion # " + ghcrKeepMarker, true},
		{"x.yaml", "image: " + old + "/iterion # repoint-ghcr:keep", true},
		{"x.md", "see " + old + "/iterion (repoint-ghcr:keep)", true},
		{"x.go", "x " + old + "x-" + old + "/iterion", true},
		{"x.go", "x " + old + old + "/y", true},
		{"x.go", "image: ghcr.io/\u017f" + ghcrOldOwner[1:] + "/iterion", true},
		{"x.go", "image: ghcr.io\u00a0\u00a0\u00a0" + ghcrOldOwner + "/iterion", true},
		{"x.go", "image: " + old + "x/iterion", false},
		{"x.go", "image: " + old + "_x/iterion", false},
		{"x.go", "image: ghcr.io/iterion-cloud/iterion", false},
		{"x.md", "see " + old + "/iterion " + ghcrKeepMarker, false},
	} {
		if got := flagsOldGHCRNamespace(tc.rel, tc.line); got != tc.want {
			t.Errorf("flagsOldGHCRNamespace(%q, %q) = %v, want %v", tc.rel, tc.line, got, tc.want)
		}
	}

	root := t.TempDir()
	planted := map[string]string{
		"docs/install.md":              "docker run " + old + "/iterion:latest\n",
		"docs/adr/001-x.md":            "Measured on " + old + "/iterion@sha256:0\n",
		"docs/adr/002-y.md":            "Runs on " + old + "/iterion:edge\n",
		"pkg/x/default.go":             "const repo = \"" + old + "/iterion-sandbox-slim\"\n",
		"charts/x/values.yml":          "repository: ghcr.io/iterion-cloud/iterion\n",
		"CHANGELOG.md":                 "* quotes " + old + "/iterion\n",
		"docs/changelog/archive/v3.md": "* quotes " + old + "/iterion\n",
		"docs/changelog/v3.md":         "* quotes " + old + "/iterion\n",
		"docs/changelog/README.md":     "Install with " + old + "/iterion\n",
		"docs/changelog/guides/x.md":   "Install with " + old + "/iterion\n",
		"vendor/x/README.md":           "FROM " + old + "/iterion\n",
	}
	var rels []string
	for rel, body := range planted {
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		rels = append(rels, rel)
	}
	// A tracked file absent from the working tree names nothing.
	rels = append(rels, "docs/deleted.md")
	list := []ghcrExclusion{{path: "docs/adr/001-x.md", reason: "a dated record"}}
	got := map[string]bool{}
	for _, hit := range scanOldGHCRNamespace(t, root, rels, list) {
		got[hit] = true
	}
	want := map[string]bool{
		"docs/install.md:1": true, "docs/adr/002-y.md:1": true, "pkg/x/default.go:1": true, "vendor/x/README.md:1": true,
		"docs/changelog/README.md:1": true, "docs/changelog/guides/x.md:1": true,
	}
	if len(got) != len(want) {
		t.Fatalf("hits %v, want exactly %v", got, want)
	}
	for hit := range want {
		if !got[hit] {
			t.Errorf("planted %s not reported (hits %v)", hit, got)
		}
	}
}

// The list parser refuses what the script would read differently, and what
// the fixed rule already covers.
func TestFormerImageNamespaceExclusionListRefusesAmbiguousEntries(t *testing.T) {
	for _, body := range []string{
		"# c\n\ndocs/a.md\ta reason\n",
		// A non-breaking space is no blank to the script: a path it
		// surrounds is a path (that git does not track), and a reason made
		// of it is a reason.
		"\u00a0docs/a.md\u00a0\ta reason\n",
		"docs/a.md\t\u00a0\n",
	} {
		if _, err := parseGHCRExclusions([]byte(body)); err != nil {
			t.Errorf("parseGHCRExclusions(%q): %v", body, err)
		}
	}
	for _, body := range []string{
		"docs/a.md\n",
		"docs/a.md\t   \n",
		"\tdocs/a.md\ta reason\n",
		" docs/a.md\ta reason\n",
		"-docs/a.md\ta reason\n",
		"docs/adr/\tdated records\n",
		"CHANGELOG.md\tgenerated\n",
		"docs/changelog/archive/v1.md\tgenerated\n",
		"docs/changelog/v1.md\tgenerated\n",
		"# nothing listed\n",
	} {
		if _, err := parseGHCRExclusions([]byte(body)); err == nil {
			t.Errorf("parseGHCRExclusions(%q) accepted it", body)
		}
	}
}

// Every exclusion is a tracked file that names the old namespace today: an
// entry that names nothing silently re-permits a file somebody fixed on
// purpose, or authorises one nobody has written yet.
func TestFormerImageNamespaceExclusionsCarryNoDeadEntry(t *testing.T) {
	root := sweepwalk.ModuleRoot(t)
	for _, dead := range deadGHCRExclusions(t, root, trackedRels(t, root), readGHCRExclusions(t, root)) {
		t.Errorf("%s: drop the entry", dead)
	}
}

// deadGHCRExclusions names each entry that git does not track or that no
// longer names the old namespace.
func deadGHCRExclusions(t *testing.T, root string, rels []string, list []ghcrExclusion) []string {
	t.Helper()
	tracked := map[string]bool{}
	for _, rel := range rels {
		tracked[rel] = true
	}
	var dead []string
	for _, e := range list {
		if !tracked[e.path] {
			dead = append(dead, fmt.Sprintf("%s lists %q (%s) and git does not track it", ghcrExcludeList, e.path, e.reason))
			continue
		}
		body, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(e.path)))
		if err != nil {
			t.Fatalf("read %s: %v", e.path, err)
		}
		names := false
		for _, line := range strings.Split(string(body), "\n") {
			if namesOldGHCRNamespace(line) {
				names = true
				break
			}
		}
		if !names {
			dead = append(dead, fmt.Sprintf("%s lists %q (%s) and it no longer names the old namespace", ghcrExcludeList, e.path, e.reason))
		}
	}
	return dead
}

// The dead-entry check BITES: an entry that names nothing, or that git does
// not track, is reported; a live one is not.
func TestFormerImageNamespaceDeadEntryCheckBites(t *testing.T) {
	root := t.TempDir()
	for rel, body := range map[string]string{
		"live.json":  `{"x": "ghcr.io/` + ghcrOldOwner + `/iterion"}`,
		"fixed.json": `{"x": "ghcr.io/iterion-cloud/iterion"}`,
		// On disk and naming the namespace: only git's index makes it dead.
		"untracked.json": `{"x": "ghcr.io/` + ghcrOldOwner + `/iterion"}`,
	} {
		if err := os.WriteFile(filepath.Join(root, rel), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	list := []ghcrExclusion{
		{path: "live.json", reason: "r"},
		{path: "fixed.json", reason: "r"},
		{path: "untracked.json", reason: "r"},
	}
	dead := deadGHCRExclusions(t, root, []string{"live.json", "fixed.json"}, list)
	if len(dead) != 2 || !strings.Contains(dead[0], "fixed.json") || !strings.Contains(dead[1], "untracked.json") {
		t.Fatalf("dead entries %q, want fixed.json then untracked.json", dead)
	}
}

// The rewrite script reads the same list, so the two cannot drift apart.
func TestRepointScriptReadsTheSharedExclusionList(t *testing.T) {
	root := sweepwalk.ModuleRoot(t)
	body, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(ghcrScript)))
	if err != nil {
		t.Fatalf("read %s: %v", ghcrScript, err)
	}
	if !regexp.MustCompile(`(?m)^exclude_list='` + regexp.QuoteMeta(ghcrExcludeList) + `'$`).Match(body) {
		t.Errorf("%s no longer reads its exclusions from %s: the guard and the rewrite would disagree on what stays", ghcrScript, ghcrExcludeList)
	}
}
