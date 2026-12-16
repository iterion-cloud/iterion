package main

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/scanner"
	"go/token"
	"maps"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/iterion-cloud/iterion/pkg/bundle"
)

// releaseShape holds a release commit's change over its parent to what a
// release writes, and to how it writes it (ADR-187, amended by #4402).
// findRelease holds the change to the digest its run's intent recorded, and
// that intent's origin rests on time windows against a run whose untrusted
// prepare job holds an artifact token of the same run: the shape is what
// keeps a planted intent from carrying anything that runs. Whatever the
// intent says, a release changes data and version numbers:
//   - package.json and charts/iterion/Chart.yaml: their version, nothing
//     else (the base's bytes through setPackageVersion and setChartVersion);
//   - a manifest.yaml: its engine floor `requires.iterion: ">= <version>"`,
//     nothing else (bundle.PatchManifest over the base's bytes);
//   - a non-test .go file under pkg/: the release literals — "next" or a
//     release number — of package-level const and var values rewritten to
//     the version, every other token and comment the base's;
//   - CHANGELOG.md and the corpus golden: data, which nothing executes.
//
// Every rule reads the parent and the version alone, never a tool of main
// that may move after the cut: the release it judges is not refused by a
// later change to the aligner, the corpus reader or the changelog header.
func checkReleaseShape(parentFile func(string) ([]byte, error), version string, carried map[string][]byte) error {
	for _, rel := range slices.Sorted(maps.Keys(carried)) {
		if rel == "CHANGELOG.md" || rel == corpusGolden {
			continue
		}
		base, err := parentFile(rel)
		if err != nil {
			return err
		}
		got := carried[rel]
		switch {
		case rel == "package.json":
			want, err := setPackageVersion(base, version)
			if err != nil {
				return fmt.Errorf("%s: %w", rel, err)
			}
			if !bytes.Equal(got, want) {
				return fmt.Errorf("the commit changes %s beyond its version: a release writes v%s there and nothing else", rel, version)
			}
		case rel == chartFile:
			if !bytes.Equal(got, setChartVersion(base, version)) {
				return fmt.Errorf("the commit changes %s beyond its version and appVersion: a release writes %s there and nothing else", rel, version)
			}
		case path.Base(rel) == "manifest.yaml":
			want, _, err := bundle.PatchManifest(rel, base, bundle.ManifestPatch{Requires: &bundle.Requires{Iterion: ">= " + version}})
			if err != nil {
				return fmt.Errorf("the commit changes %s, which is no manifest a release realigns: %w", rel, err)
			}
			if !bytes.Equal(got, want) {
				return fmt.Errorf("the commit changes %s beyond its engine floor: a release writes requires.iterion \">= %s\" there and nothing else", rel, version)
			}
		case strings.HasPrefix(rel, "pkg/") && strings.HasSuffix(rel, ".go") && !strings.HasSuffix(rel, "_test.go"):
			if err := pinLiteralsOnly(rel, base, got, version); err != nil {
				return err
			}
		default:
			return fmt.Errorf("the commit changes %s: a release writes only package.json, %s, CHANGELOG.md, %s, manifests' engine floor and the release literals of syntax-floor pins", rel, chartFile, corpusGolden)
		}
	}
	return nil
}

// corpusGolden and chartFile are the two fixed release paths besides
// package.json and CHANGELOG.md (fixedReleasePaths).
const (
	corpusGolden = "internal/mdcode/testdata/committed-reading.txt"
	chartFile    = "charts/iterion/Chart.yaml"
)

// pinRelease is a literal a syntax-floor pin carries before its cut: the
// symbol or a release number (floorsalign's releaseLiteral).
var pinRelease = regexp.MustCompile(`^(next|v?\d+\.\d+\.\d+)$`)

// pinLiteralsOnly reports whether got is base with release literals of
// package-level const and var values rewritten to the version, every other
// token and comment unchanged, at least one literal rewritten.
func pinLiteralsOnly(rel string, base, got []byte, version string) error {
	before, err := goTokens(rel, base)
	if err != nil {
		return err
	}
	after, err := goTokens(rel, got)
	if err != nil {
		return err
	}
	values, err := packageValueSpans(rel, got)
	if err != nil {
		return err
	}
	if len(before) != len(after) {
		return fmt.Errorf("the commit changes %s beyond release literals: a release rewrites syntax-floor pins and nothing else", rel)
	}
	want := strconv.Quote(version)
	rewritten := 0
	for i := range after {
		b, a := before[i], after[i]
		if b.tok == a.tok && b.lit == a.lit {
			continue
		}
		was, err := strconv.Unquote(b.lit)
		if b.tok != token.STRING || a.tok != token.STRING || a.lit != want || err != nil || !pinRelease.MatchString(was) {
			return fmt.Errorf("the commit changes %s at offset %d (%q -> %q): a release rewrites a pin's release literal to %s and nothing else", rel, a.offset, b.lit, a.lit, want)
		}
		if !slices.ContainsFunc(values, func(s [2]int) bool { return s[0] <= a.offset && a.offset < s[1] }) {
			return fmt.Errorf("the commit rewrites a literal of %s at offset %d outside any package-level const or var value: a syntax-floor pin is one", rel, a.offset)
		}
		rewritten++
	}
	if rewritten == 0 {
		return fmt.Errorf("the commit changes %s without rewriting a release literal", rel)
	}
	return nil
}

type goToken struct {
	tok    token.Token
	lit    string
	offset int
}

// goTokens is a Go file's token stream, comments included.
func goTokens(rel string, src []byte) ([]goToken, error) {
	fset := token.NewFileSet()
	file := fset.AddFile(rel, -1, len(src))
	var errs scanner.ErrorList
	var s scanner.Scanner
	s.Init(file, src, func(pos token.Position, msg string) { errs.Add(pos, msg) }, scanner.ScanComments)
	var out []goToken
	for {
		pos, tok, lit := s.Scan()
		if tok == token.EOF {
			break
		}
		out = append(out, goToken{tok: tok, lit: lit, offset: file.Offset(pos)})
	}
	if errs.Len() > 0 {
		return nil, fmt.Errorf("%s does not scan as Go: %w", rel, errs.Err())
	}
	return out, nil
}

// packageValueSpans are the byte ranges of a file's package-level const and
// var values.
func packageValueSpans(rel string, src []byte) ([][2]int, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, rel, src, parser.SkipObjectResolution)
	if err != nil {
		return nil, fmt.Errorf("%s does not parse as Go: %w", rel, err)
	}
	var spans [][2]int
	for _, d := range file.Decls {
		gen, ok := d.(*ast.GenDecl)
		if !ok || (gen.Tok != token.CONST && gen.Tok != token.VAR) {
			continue
		}
		for _, spec := range gen.Specs {
			for _, v := range spec.(*ast.ValueSpec).Values {
				spans = append(spans, [2]int{fset.Position(v.Pos()).Offset, fset.Position(v.End()).Offset})
			}
		}
	}
	return spans, nil
}

// releaseShape is checkReleaseShape over the commit's parent in this
// repository.
func (f *flow) releaseShape(parent, version string, carried map[string][]byte) error {
	return checkReleaseShape(func(rel string) ([]byte, error) { return f.git.show(parent, rel) }, version, carried)
}
