package store

import (
	"os"
	"strings"
	"testing"
)

// New refuses an empty root before creating anything: joined, it created
// the working directory's runs/ and used it as the store (`migrate to-cloud
// --store-dir ""` read its source there).
//
// Mutant: the empty-root guard removed → the working directory holds runs/.
func TestNewRefusesAnEmptyRoot(t *testing.T) {
	cwd := t.TempDir()
	t.Chdir(cwd)
	st, err := New("")
	if err == nil || !strings.Contains(err.Error(), "no root directory") {
		t.Fatalf("New(\"\") = %v, %v, want a refusal", st, err)
	}
	entries, err := os.ReadDir(cwd)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		t.Errorf("the working directory holds %q after New(\"\")", e.Name())
	}
}
