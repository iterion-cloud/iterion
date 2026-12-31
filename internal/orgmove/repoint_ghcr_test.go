package orgmove

import (
	"go/format"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// repointScriptEnvVar names another copy of scripts/org-move/repoint-ghcr.sh
// to test, so that a mutant can be run against these cases without touching
// the tree.
const repointScriptEnvVar = "ORGMOVE_REPOINT_SCRIPT"

// The old owner is spelled in two halves, so no line of this file names the
// old namespace.
var (
	oldOwner = strings.ToLower(org)
	oldNS    = "ghcr.io/" + oldOwner
	newNS    = "ghcr.io/iterion-cloud"
)

const repointKeep = "<!-- repoint-ghcr:keep -->"

func repointScript(t *testing.T) string {
	t.Helper()
	path := os.Getenv(repointScriptEnvVar)
	if path == "" {
		path = filepath.Join("..", "..", "scripts", "org-move", "repoint-ghcr.sh")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		t.Fatal(err)
	}
	if body, err := os.ReadFile(abs); err != nil || len(body) == 0 { // #nosec G304 -- the script under test
		t.Fatalf("read %s: %v (%d bytes)", abs, err, len(body))
	}
	return abs
}

const repointList = "scripts/org-move/repoint-ghcr.exclude"

func listWith(entries ...string) string {
	return "# header\n\n" + strings.Join(entries, "\n") + "\n"
}

func TestRepointRewritesTheTreeAndLeavesWhatStays(t *testing.T) {
	t.Parallel()
	stays := map[string]string{
		"pkg/obs/ledger.json":           `{"skip": "` + oldNS + `/iterion:edge"}` + "\n",
		"CHANGELOG.md":                  "- quotes " + oldNS + "/iterion\n",
		"docs/changelog/archive/v99.md": "- quotes " + oldNS + "/iterion\n",
		"docs/changelog/v99.md":         "- quotes " + oldNS + "/iterion\n",
	}
	files := map[string]string{
		repointList:                        listWith("pkg/obs/ledger.json\ta past observation"),
		"docs/a.md":                        "Run " + oldNS + "/iterion:latest.\nOld binaries name `" + oldNS + "/x` " + repointKeep + "\n",
		"deploy/x.yaml":                    "image: ghcr.io:443/" + oldOwner + "/iterion # repoint-ghcr:keep\n",
		"deploy/y.yaml":                    "image: " + oldNS + "/iterion # " + repointKeep + "\n",
		"ci/check.sh":                      `grep -E 'ghcr\.io/` + strings.ToUpper(oldOwner) + `/iterion@'` + "\n",
		"pkg/d/default.go":                 "package d\n\nconst repo = \"" + oldNS + "/iterion-sandbox-slim\"\n",
		"docs/neighbour.md":                "Not ours: " + oldNS + "x/iterion.\n",
		"docs/changelog/guides/install.md": "Install " + oldNS + "/iterion.\n",
		"pkg/m/m.go":                       alignedMap(t, oldNS),
	}
	for name, body := range stays {
		files[name] = body
	}
	dir := newRepo(t, files)
	res := runScript(t, repointScript(t), dir)
	res.expect(t, 0)
	if !strings.Contains(res.stdout, "7 files rewritten") {
		t.Errorf("stdout %q, want 7 files rewritten", res.stdout)
	}
	want := map[string]string{
		"docs/a.md":                        "Run " + newNS + "/iterion:latest.\nOld binaries name `" + oldNS + "/x` " + repointKeep + "\n",
		"deploy/x.yaml":                    "image: ghcr.io:443/iterion-cloud/iterion # repoint-ghcr:keep\n",
		"deploy/y.yaml":                    "image: " + newNS + "/iterion # " + repointKeep + "\n",
		"ci/check.sh":                      `grep -E 'ghcr\.io/iterion-cloud/iterion@'` + "\n",
		"pkg/d/default.go":                 "package d\n\nconst repo = \"" + newNS + "/iterion-sandbox-slim\"\n",
		"docs/neighbour.md":                "Not ours: " + oldNS + "x/iterion.\n",
		"docs/changelog/guides/install.md": "Install " + newNS + "/iterion.\n",
		// gofmt realigns the map once its first key grows.
		"pkg/m/m.go": alignedMap(t, newNS),
	}
	for name, body := range stays {
		want[name] = body
	}
	expectFiles(t, dir, want)

	again := runScript(t, repointScript(t), dir)
	again.expect(t, 0)
	if !strings.Contains(again.stdout, "nothing to repoint") {
		t.Errorf("second run stdout %q, want nothing to repoint", again.stdout)
	}
	expectFiles(t, dir, want)
}

// A name derived from the old owner is reported, never rewritten: the former
// organisation's renamed namespace is not a default to point at either.
func TestRepointReportsWhatItCannotRepoint(t *testing.T) {
	t.Parallel()
	for name, body := range map[string]string{
		"pkg/d/default.go":            "package d\n\nconst repo = \"" + oldNS + "-historique/iterion-sandbox-slim\"\n",
		"vendor/example.com/x.md":     "FROM " + oldNS + "/iterion\n",
		"docs/b.md":                   "Kept nowhere: " + oldNS + "/x # repoint-ghcr:keep\n",
		"vendor/example.com/longs.md": "FROM " + oldNS + "\u017f/x\n",
		"assets/blob.txt":             "FROM " + oldNS + "/iterion\n" + strings.Repeat("a", 9000) + "\x00\n",
		"docs/long-s.txt":             "ghcr.io/\u017f" + oldOwner[1:] + "/iterion\n",
		"docs/nbsp.txt":               "ghcr.io\u00a0\u00a0\u00a0" + oldOwner + "/iterion\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			files := map[string]string{repointList: listWith("docs/none.md\tunused here"), "docs/none.md": "x\n", name: body}
			if strings.HasSuffix(name, "b.md") {
				// A Markdown keep marker counts only as the HTML comment: this line is rewritten.
				dir := newRepo(t, files)
				runScript(t, repointScript(t), dir).expect(t, 0)
				expectFiles(t, dir, map[string]string{name: "Kept nowhere: " + newNS + "/x # repoint-ghcr:keep\n"})
				return
			}
			dir := newRepo(t, files)
			res := runScript(t, repointScript(t), dir)
			res.expect(t, 1)
			if !strings.Contains(res.stderr, name) {
				t.Errorf("stderr %q does not name %s", res.stderr, name)
			}
			// A NUL past git's first 8000 bytes still makes the file binary.
			if name == "assets/blob.txt" && !strings.Contains(res.stderr, name+" (binary)") {
				t.Errorf("stderr %q does not report %s as binary", res.stderr, name)
			}
			expectFiles(t, dir, map[string]string{name: body})
		})
	}
}

// An exclusion list the guard would read differently stops the script before
// it writes anything.
func TestRepointRefusesAnAmbiguousExclusionList(t *testing.T) {
	t.Parallel()
	body := "Run " + oldNS + "/iterion.\n"
	for name, tc := range map[string]struct{ list, says string }{
		"directory":       {listWith("docs/\tdated"), "is a directory"},
		"no reason":       {listWith("docs/a.md"), "is not path<TAB>reason"},
		"blank reason":    {listWith("docs/a.md\t   "), "is not path<TAB>reason"},
		"leading tab":     {listWith("\tdocs/a.md\ta reason"), "is not a plain repository path"},
		"leading dash":    {listWith("-docs/a.md\ta reason"), "is not a plain repository path"},
		"changelog entry": {listWith("CHANGELOG.md\tgenerated"), "is a generated changelog"},
		"archive entry":   {listWith("docs/changelog/archive/v1.md\tgenerated"), "is a generated changelog"},
		"stub entry":      {listWith("docs/changelog/v1.md\tgenerated"), "is a generated changelog"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := newRepo(t, map[string]string{repointList: tc.list, "docs/a.md": body})
			res := runScript(t, repointScript(t), dir)
			res.expect(t, 2)
			if !strings.Contains(res.stderr, tc.says) {
				t.Errorf("stderr %q, want the script's own refusal %q", res.stderr, tc.says)
			}
			expectFiles(t, dir, map[string]string{"docs/a.md": body})
		})
	}
	// A non-breaking space is no blank under LC_ALL=C, as it is none to the
	// guard's parser: the entry is read as written, and the run goes on.
	for name, list := range map[string]string{
		"nbsp around the path": listWith("\u00a0docs/b.md\u00a0\ta reason"),
		"nbsp-only reason":     listWith("docs/b.md\t\u00a0"),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := newRepo(t, map[string]string{repointList: list, "docs/a.md": body, "docs/b.md": "x\n"})
			runScript(t, repointScript(t), dir).expect(t, 0)
			expectFiles(t, dir, map[string]string{"docs/a.md": "Run " + newNS + "/iterion.\n"})
		})
	}
	t.Run("missing list", func(t *testing.T) {
		t.Parallel()
		dir := newRepo(t, map[string]string{"docs/a.md": body})
		runScript(t, repointScript(t), dir).expect(t, 2)
		expectFiles(t, dir, map[string]string{"docs/a.md": body})
	})
}

// A tracked file the final check cannot look at is a failure, never a clean
// verdict: only a file absent from the working tree names nothing.
func TestRepointFailsOnAFileItCannotLookAt(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root reads a mode-000 directory: the case cannot be built")
	}
	dir := newRepo(t, map[string]string{
		repointList:          listWith("docs/none.md\tunused here"),
		"docs/none.md":       "x\n",
		"docs/locked/a.md":   "Run " + oldNS + "/iterion.\n",
		"docs/gone/later.md": "Run " + oldNS + "/iterion.\n",
	})
	if err := os.Remove(filepath.Join(dir, "docs", "gone", "later.md")); err != nil {
		t.Fatal(err)
	}
	locked := filepath.Join(dir, "docs", "locked")
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(locked, 0o755); err != nil {
			t.Errorf("restore %s: %v", locked, err)
		}
	})
	res := runScript(t, repointScript(t), dir)
	res.expect(t, 2)
	if !strings.Contains(res.stderr, "cannot lstat docs/locked/a.md") {
		t.Errorf("stderr %q: want the final check's own refusal of the file it could not look at", res.stderr)
	}
	if strings.Contains(res.stderr, "docs/gone/later.md") {
		t.Errorf("stderr %q names a file absent from the working tree, which names nothing", res.stderr)
	}
}

// alignedMap is a gofmt-clean Go file whose map literal aligns its values on
// the longest key, a reference in ns.
func alignedMap(t *testing.T, ns string) string {
	t.Helper()
	src := "package m\n\nvar images = map[string]int{\n\t\"" + ns + "/x\": 1,\n\t\"y\": 2,\n}\n"
	out, err := format.Source([]byte(src))
	if err != nil {
		t.Fatalf("format: %v", err)
	}
	return string(out)
}
