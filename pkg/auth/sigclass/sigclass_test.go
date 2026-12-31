package sigclass

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// TestClasses pins ADR-191 §5's table (L1191-1205) and its refusals.
func TestClasses(t *testing.T) {
	for _, tc := range []struct {
		alg, crv string
		bits     int
		want     []Class
		ok       bool
	}{
		{"RS256", "", 3072, []Class{Interim}, true},
		{"PS512", "", 4096, []Class{Interim}, true},
		{"RS256", "", 2048, []Class{Legacy}, true},
		{"PS384", "", 3071, []Class{Legacy}, true},
		{"RS256", "", 0, nil, false},
		{"RS256", "P-256", 2048, nil, false},
		{"ES256", "P-256", 0, []Class{Classical256}, true},
		{"ESP256", "P-256", 0, []Class{Classical256}, true},
		{"ES256", "P-384", 0, nil, false},
		{"ES384", "P-384", 0, []Class{Interim}, true},
		{"ES384", "P-256", 0, nil, false},
		{"ES512", "P-521", 0, []Class{Interim}, true},
		{"ES512", "P-384", 0, nil, false},
		{"ES256K", "secp256k1", 0, []Class{Classical256}, true},
		{"EdDSA", "Ed25519", 0, []Class{Classical256, EdDSA}, true},
		{"EdDSA", "Ed448", 0, []Class{EdDSA}, true},
		{"EdDSA", "P-256", 0, nil, false},
		{"Ed25519", "Ed25519", 0, []Class{Classical256, EdDSA}, true},
		{"Ed25519", "Ed448", 0, nil, false},
		{"Ed448", "Ed448", 0, []Class{EdDSA}, true},
		{"ML-DSA-44", "", 0, []Class{PQ}, true},
		{"ML-DSA-87", "", 0, []Class{PQ}, true},
		{"ML-DSA-65", "P-256", 0, nil, false},
		{"ES384", "P-384", 3072, nil, false},
		{"HS256", "", 0, nil, false},
		{"none", "", 0, nil, false},
		{"", "", 0, nil, false},
	} {
		got, ok := Classes(tc.alg, tc.crv, tc.bits)
		if ok != tc.ok || !slices.Equal(got, tc.want) {
			t.Errorf("Classes(%q, %q, %d) = %v, %v; want %v, %v", tc.alg, tc.crv, tc.bits, got, ok, tc.want, tc.ok)
		}
	}
}

// TestSigClassIsALeaf: the table imports the standard library only.
func TestSigClassIsALeaf(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	scanned := 0
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		f, err := parser.ParseFile(token.NewFileSet(), name, src, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		scanned++
		for _, imp := range f.Imports {
			path, _ := strconv.Unquote(imp.Path.Value)
			if first, _, _ := strings.Cut(path, "/"); strings.Contains(first, ".") {
				t.Errorf("%s imports %s", name, path)
			}
		}
	}
	if scanned == 0 {
		t.Fatal("scanned no production file")
	}
}
