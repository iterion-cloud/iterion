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
// listed); the unreadable-manifest filter dropped ("bots/broken/" listed).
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
	floors := func() map[string]string {
		return map[string]string{"parser.ContractSince": "next", "parser.ImportSince": "0.9.0"}
	}
	got, err := WritablePaths(root, floors)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"bots/probe/manifest.yaml", "pkg/parser/floors.go"}; !slices.Equal(got, want) {
		t.Errorf("WritablePaths = %v, want %v", got, want)
	}
}
