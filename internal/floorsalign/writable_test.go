package floorsalign

// floortest:exempt next — the fixture pins the syntax floors to the
// symbolic "next" the release cut rewrites: these tests prove the cut
// rewrites exactly those pins to the version released, so they spell the
// symbol, never a below-floor probe.

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// TestWritablePathsNameWhatTheCutCanChange: a pin the cut can claim (the
// symbolic `next`, or a number above the tree's version) and a manifest
// whose floor is `next` — not a released pin, not a numeric manifest floor,
// not a manifest without a floor, not one that does not parse, not another
// file of the package. And every file Run rewrites is one it names.
//
// Mutations seen red: the manifests' `next` filter dropped ("bots/numeric"
// listed); the unreadable-manifest filter dropped ("bots/broken/" listed);
// a pin valued from the registry instead of the tree (the moved build lists
// pkg/parser/released.go and drops pkg/parser/floors.go).
func TestWritablePathsNameWhatTheCutCanChange(t *testing.T) {
	root := t.TempDir()
	files := map[string]string{
		"pkg/parser/floors.go":          "package parser\n\nconst ContractSince = \"next\"\n",
		"pkg/parser/released.go":        "package parser\n\nconst ImportSince = \"0.9.0\"\n",
		"bots/probe/manifest.yaml":      "name: probe\nversion: 1.0.0\nrequires:\n  iterion: \">= next\"\n",
		"bots/numeric/manifest.yaml":    "name: numeric\nversion: 1.0.0\nrequires:\n  iterion: \">= 0.9.0\"\n",
		"bots/nofloor/manifest.yaml":    "name: nofloor\nversion: 1.0.0\n",
		"bots/broken/manifest.yaml":     "name: [unclosed\n",
		"package.json":                  `{"version":"1.1.0"}`,
		"CHANGELOG.md":                  "# Changelog\n\n## [1.1.0](x) (d)\n\n* **parser:** a contract block\n\n## [0.9.0](x) (d)\n\n* **parser:** import\n",
		"pkg/parser/unrelated_other.go": "package parser\n",
	}
	for name, content := range files {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// The registry names the pins; their values are the tree's. The tree's
	// own registry, and a build's whose values disagree with this tree both
	// ways — the cut's pin already realigned (main's build once the release
	// commit has landed: releaseflow's verify-tag), a released pin read
	// ahead — list the same.
	for name, registry := range map[string]map[string]string{
		"the tree's own registry":       {"parser.ContractSince": "next", "parser.ImportSince": "0.9.0"},
		"another build's, values moved": {"parser.ContractSince": "1.1.0", "parser.ImportSince": "1.2.0"},
	} {
		got, err := WritablePaths(root, func() map[string]string { return registry })
		if err != nil {
			t.Fatal(err)
		}
		if want := []string{"bots/probe/manifest.yaml", "pkg/parser/floors.go"}; !slices.Equal(got, want) {
			t.Errorf("%s: WritablePaths = %v, want %v", name, got, want)
		}
	}
}
