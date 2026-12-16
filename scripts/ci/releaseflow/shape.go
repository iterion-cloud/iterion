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
//   - a bot's or an example's manifest.yaml whose parent floor is `next`
//     (the manifests a cut realigns): its engine floor
//     `requires.iterion: ">= <version>"`, nothing else (bundle.PatchManifest
//     over the base's bytes);
//   - a non-test .go file under pkg/: syntax-floor pins a cut claims —
//     "next", or the next minor above the parent's release — in the value
//     of a package-level const or var named *Since, rewritten to the
//     version, every other byte the parent's;
//   - CHANGELOG.md and the corpus golden: data, which nothing executes.
//
// Every rule reads the parent and the version; none runs the aligner, the
// corpus reader or the changelog header, so a later change to them refuses
// nothing. The writers it recomputes with (setPackageVersion,
// setChartVersion, bundle.PatchManifest) and the readers it judges with
// (packageVersion, bundle.NextMinor, bundle.DecodeManifest,
// bundle.ParseEngineConstraint) are main's of the moment: a change on main
// to the bytes one renders, or to what one accepts, would refuse an older
// release (ADR-187's residual).
func checkReleaseShape(parentFile func(string) ([]byte, error), version string, carried map[string][]byte) error {
	released := ""
	parentRelease := func() (string, error) {
		if released != "" {
			return released, nil
		}
		src, err := parentFile("package.json")
		if err != nil {
			return "", err
		}
		v, err := packageVersion(src)
		if err != nil {
			return "", fmt.Errorf("the parent's package.json: %w", err)
		}
		released = v
		return v, nil
	}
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
			if err := symbolicManifest(rel, base); err != nil {
				return err
			}
			want, _, err := bundle.PatchManifest(rel, base, bundle.ManifestPatch{Requires: &bundle.Requires{Iterion: ">= " + version}})
			if err != nil {
				return fmt.Errorf("the commit changes %s, which is no manifest a release realigns: %w", rel, err)
			}
			if !bytes.Equal(got, want) {
				return fmt.Errorf("the commit changes %s beyond its engine floor: a release writes requires.iterion \">= %s\" there and nothing else", rel, version)
			}
		case strings.HasPrefix(rel, "pkg/") && strings.HasSuffix(rel, ".go") && !strings.HasSuffix(rel, "_test.go"):
			prev, err := parentRelease()
			if err != nil {
				return err
			}
			if err := pinLiteralsOnly(rel, base, got, version, prev); err != nil {
				return err
			}
		default:
			return fmt.Errorf("the commit changes %s: a release writes only package.json, %s, CHANGELOG.md, %s, manifests' engine floor and the release literals of syntax-floor pins", rel, chartFile, corpusGolden)
		}
	}
	return nil
}

// shippedManifest is where a cut realigns a manifest's engine floor:
// floorsalign's sweep of the shipped bots and examples.
var shippedManifest = regexp.MustCompile(`^(bots|examples)/[^/]+/manifest\.yaml$`)

// symbolicManifest reports whether a release may realign rel: a shipped
// bot's or example's manifest whose floor, in the parent, is `next` — the
// only manifests floorsalign's cut rewrites.
func symbolicManifest(rel string, base []byte) error {
	if !shippedManifest.MatchString(rel) {
		return fmt.Errorf("the commit changes %s, which is no shipped bot's or example's manifest: a release realigns only bots/<name>/manifest.yaml and examples/<name>/manifest.yaml", rel)
	}
	m, err := bundle.DecodeManifest(base, rel)
	if err != nil {
		return fmt.Errorf("the parent's %s does not decode: %w", rel, err)
	}
	floor := ""
	if m.Requires != nil {
		floor = m.Requires.Iterion
	}
	if c, err := bundle.ParseEngineConstraint(floor); err != nil || !c.Next {
		return fmt.Errorf("the commit changes %s, whose parent floor %q is not next: a release realigns only a symbolic engine floor", rel, floor)
	}
	return nil
}

// corpusGolden and chartFile are the two fixed release paths besides
// package.json and CHANGELOG.md (fixedReleasePaths).
const (
	corpusGolden = "internal/mdcode/testdata/committed-reading.txt"
	chartFile    = "charts/iterion/Chart.yaml"
)

// pinSuffix ends the name of every syntax-floor pin (bundle.SyntaxFloors;
// TestEveryFloorPinIsNamedSince holds the convention on the registry).
const pinSuffix = "Since"

// pinLiteralsOnly reports whether got is base with syntax-floor pins
// realigned to the version and nothing else, byte for byte: a string
// literal whose value a cut claims — "next", or the next minor above prev,
// the parent's release (floorsalign.Plan's claim) — in the value of a
// package-level const or var named *Since, rewritten to the quoted version.
// The tokens find the rewritten literals; the bytes, rebuilt from the base
// with those literals replaced, must then be got's exactly, so nothing the
// scanner does not show (whitespace, a carriage return, a byte-order mark)
// moves either; a directive is a comment token, which the token comparison
// already holds.
func pinLiteralsOnly(rel string, base, got []byte, version, prev string) error {
	before, err := goTokens(rel, base)
	if err != nil {
		return err
	}
	after, err := goTokens(rel, got)
	if err != nil {
		return err
	}
	pins, err := pinValueSpans(rel, base)
	if err != nil {
		return err
	}
	if len(before) != len(after) {
		return fmt.Errorf("the commit changes %s beyond release literals: a release rewrites syntax-floor pins and nothing else", rel)
	}
	claimed := map[string]bool{"next": true}
	if next, ok := bundle.NextMinor(prev); ok {
		claimed[next] = true
	}
	want := strconv.Quote(version)
	var rebuilt []byte
	last, rewritten := 0, 0
	for i := range after {
		b, a := before[i], after[i]
		if b.tok == a.tok && b.lit == a.lit {
			continue
		}
		was, err := strconv.Unquote(b.lit)
		if b.tok != token.STRING || a.tok != token.STRING || a.lit != want || err != nil || !claimed[was] {
			return fmt.Errorf("the commit changes %s at offset %d (%q -> %q): a release rewrites a pin a cut claims (\"next\" or the next minor above v%s) to %s and nothing else", rel, b.offset, b.lit, a.lit, prev, want)
		}
		if !slices.ContainsFunc(pins, func(s [2]int) bool { return s[0] <= b.offset && b.offset < s[1] }) {
			return fmt.Errorf("the commit rewrites a literal of %s at offset %d outside the value of a package-level const or var named *%s: a syntax-floor pin is one", rel, b.offset, pinSuffix)
		}
		rebuilt = append(rebuilt, base[last:b.offset]...)
		rebuilt = append(rebuilt, want...)
		last = b.offset + len(b.lit)
		rewritten++
	}
	if rewritten == 0 {
		return fmt.Errorf("the commit changes %s without rewriting a release literal", rel)
	}
	if rebuilt = append(rebuilt, base[last:]...); !bytes.Equal(rebuilt, got) {
		return fmt.Errorf("the commit changes %s beyond its pins' literals, in bytes its tokens do not show (whitespace, a carriage return, a byte-order mark)", rel)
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

// pinValueSpans are the byte ranges of the values a file's package-level
// const and var declarations give identifiers named *Since.
func pinValueSpans(rel string, src []byte) ([][2]int, error) {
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
			value := spec.(*ast.ValueSpec)
			for i, v := range value.Values {
				if i < len(value.Names) && strings.HasSuffix(value.Names[i].Name, pinSuffix) {
					spans = append(spans, [2]int{fset.Position(v.Pos()).Offset, fset.Position(v.End()).Offset})
				}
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
