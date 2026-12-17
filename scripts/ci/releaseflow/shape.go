package main

import (
	"bytes"
	"errors"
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
//   - a Go file pinFile admits (non-test, under pkg/, outside testdata/ and
//     vendor/): syntax-floor pins a cut claims —
//     "next", or the next minor above the release the parent's CHANGELOG.md
//     carries below the version, other than the
//     version itself — at the positions floorsalign rewrites (the value of
//     a package-level const or var named *Since, or an int-keyed entry of
//     its map), rewritten to the version, every other byte the parent's;
//   - CHANGELOG.md and the corpus golden: data, which nothing executes.
//
// And all of them: a cut realigns every pin and every shipped manifest it
// claims at once (floorsalign.Run), so a release that leaves one behind —
// a manifest its own build then refuses — is refused too.
//
// Every rule reads the parent and the version; none runs the aligner, the
// corpus reader or the changelog header, so a later change to them refuses
// nothing. The writers it recomputes with (setPackageVersion,
// setChartVersion, bundle.PatchManifest) and the readers it judges with
// (bundle.NewestChangelogReleaseBelow, bundle.NextMinor,
// bundle.DecodeManifest, bundle.ParseEngineConstraint) are main's of the
// moment: a change on main
// to the bytes one renders, or to what one accepts, would refuse an older
// release (ADR-187's residual).
func checkReleaseShape(parent releaseParent, version string, carried map[string][]byte) error {
	// The release the cut follows, read where floorsalign.Plan reads it: the
	// newest release the parent's CHANGELOG.md carries below the version
	// (package.json may name an older one, after a retraction set it back).
	changelog, err := parent.file("CHANGELOG.md")
	if err != nil {
		return err
	}
	prev := bundle.NewestChangelogReleaseBelow(string(changelog), version)
	for _, rel := range slices.Sorted(maps.Keys(carried)) {
		if rel == "CHANGELOG.md" || rel == corpusGolden {
			continue
		}
		base, err := parent.file(rel)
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
		case pinFile(rel):
			if err := pinLiteralsOnly(rel, base, got, version, prev); err != nil {
				return err
			}
		default:
			return fmt.Errorf("the commit changes %s: a release writes only package.json, %s, CHANGELOG.md, %s, manifests' engine floor and the release literals of syntax-floor pins", rel, chartFile, corpusGolden)
		}
	}
	candidates, err := parent.candidates()
	if err != nil {
		return err
	}
	for _, rel := range candidates {
		if _, ok := carried[rel]; ok {
			continue
		}
		base, err := parent.file(rel)
		if err != nil {
			return err
		}
		switch {
		case shippedManifest.MatchString(rel):
			if symbolicManifest(rel, base) == nil {
				return fmt.Errorf("the commit leaves %s at a `next` engine floor: a cut realigns every shipped manifest it claims, and the release's own build would refuse this one", rel)
			}
		case pinFile(rel):
			claimable, err := claimablePins(rel, base, version, prev)
			if err != nil {
				return err
			}
			if len(claimable) > 0 {
				return fmt.Errorf("the commit leaves %d syntax-floor pin(s) of %s that a cut of v%s claims unrealigned: a cut realigns every pin it claims", len(claimable), rel, version)
			}
		}
	}
	return nil
}

// releaseParent is what the shape reads of a release commit's parent: a
// file's bytes, and the paths a cut may realign — the shipped manifests and
// the Go files pinFile admits that carry the word "Since" (a superset: the
// shape decides on each).
type releaseParent struct {
	file       func(rel string) ([]byte, error)
	candidates func() ([]string, error)
}

// pinFile is a path a cut may realign a syntax-floor pin in: a non-test Go
// file under pkg/, outside any testdata/ or vendor/ directory — exactly
// where floorsalign.ResolvePins walks. A fixture there is never realigned,
// may not parse, and must not hold a release back.
func pinFile(rel string) bool {
	if !strings.HasPrefix(rel, "pkg/") || !strings.HasSuffix(rel, ".go") || strings.HasSuffix(rel, "_test.go") {
		return false
	}
	dirs := strings.Split(path.Dir(rel), "/")
	return !slices.Contains(dirs, "testdata") && !slices.Contains(dirs, "vendor")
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

// pinSuffix ends the name of every syntax-floor pin, and only theirs among
// package-level values holding a release literal: TestEveryFloorPinIsNamedSince
// holds the registry to it, TestEveryPackageSinceIsAFloorPin the source.
const pinSuffix = "Since"

// pinLiteralsOnly reports whether got is base with every syntax-floor pin
// a cut claims (claimablePins) rewritten to the quoted version and nothing
// else, byte for byte. The tokens find the rewritten literals; each must be
// at a claimed position, and every claimed position must be rewritten; the
// bytes, rebuilt from the base with those literals replaced, must then be
// got's exactly, so nothing the scanner does not show (whitespace, a
// carriage return, a byte-order mark) moves either; a directive is a comment
// token, which the token comparison already holds.
func pinLiteralsOnly(rel string, base, got []byte, version, prev string) error {
	before, err := goTokens(rel, base)
	if err != nil {
		return err
	}
	after, err := goTokens(rel, got)
	if err != nil {
		return err
	}
	claimable, err := claimablePins(rel, base, version, prev)
	if err != nil {
		return err
	}
	if len(before) != len(after) {
		return fmt.Errorf("the commit changes %s beyond release literals: a release rewrites syntax-floor pins and nothing else", rel)
	}
	want := strconv.Quote(version)
	var rebuilt []byte
	last, rewritten := 0, 0
	for i := range after {
		b, a := before[i], after[i]
		if b.tok == a.tok && b.lit == a.lit {
			continue
		}
		if b.tok != token.STRING || a.tok != token.STRING || a.lit != want || !claimable[b.offset] {
			return fmt.Errorf("the commit changes %s at offset %d (%q -> %q): a release rewrites only the pins a cut claims (\"next\" or the next minor above v%s, as a *%s value or an int-keyed entry of one) to %s", rel, b.offset, b.lit, a.lit, prev, pinSuffix, want)
		}
		rebuilt = append(rebuilt, base[last:b.offset]...)
		rebuilt = append(rebuilt, want...)
		last = b.offset + len(b.lit)
		rewritten++
	}
	if rewritten == 0 {
		return fmt.Errorf("the commit changes %s without rewriting a release literal", rel)
	}
	if rewritten != len(claimable) {
		return fmt.Errorf("the commit rewrites %d of the %d syntax-floor pins of %s that a cut of v%s claims: a cut realigns every pin it claims", rewritten, len(claimable), rel, version)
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

// claimablePins are the offsets of the literals a cut of version claims in
// a file: the pin literals (pinLiterals) holding "next" or the next minor
// above prev — the release the parent's CHANGELOG.md carries below the
// version — and not the version itself
// (floorsalign.Plan: a pin that already names the cut holds).
func claimablePins(rel string, src []byte, version, prev string) (map[int]bool, error) {
	claimed := map[string]bool{"next": true}
	if next, ok := bundle.NextMinor(prev); ok {
		claimed[next] = true
	}
	delete(claimed, version)
	out := map[int]bool{}
	err := pinLiterals(rel, src, func(_ string, offset int, value string) {
		if claimed[value] {
			out[offset] = true
		}
	})
	return out, err
}

// pinLiterals visits each string literal at a position floorsalign rewrites
// (its releaseLiteral): the value of a package-level const or var named
// *Since, or an int-keyed entry of its map literal — with the declaring
// identifier, the literal's offset and its unquoted value.
func pinLiterals(rel string, src []byte, visit func(ident string, offset int, value string)) error {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, rel, src, parser.SkipObjectResolution)
	if err != nil {
		return fmt.Errorf("%s does not parse as Go: %w", rel, err)
	}
	for _, d := range file.Decls {
		gen, ok := d.(*ast.GenDecl)
		if !ok || (gen.Tok != token.CONST && gen.Tok != token.VAR) {
			continue
		}
		for _, spec := range gen.Specs {
			value := spec.(*ast.ValueSpec)
			for i, v := range value.Values {
				if i >= len(value.Names) || !strings.HasSuffix(value.Names[i].Name, pinSuffix) {
					continue
				}
				ident := value.Names[i].Name
				literal := func(e ast.Expr) {
					lit, ok := e.(*ast.BasicLit)
					if !ok || lit.Kind != token.STRING {
						return
					}
					if unquoted, err := strconv.Unquote(lit.Value); err == nil {
						visit(ident, fset.Position(lit.Pos()).Offset, unquoted)
					}
				}
				literal(v)
				if composite, ok := v.(*ast.CompositeLit); ok {
					for _, element := range composite.Elts {
						entry, ok := element.(*ast.KeyValueExpr)
						if !ok {
							continue
						}
						if key, ok := entry.Key.(*ast.BasicLit); ok && key.Kind == token.INT {
							literal(entry.Value)
						}
					}
				}
			}
		}
	}
	return nil
}

// errShapeUnread marks a shape check that could not read the parent it
// judges against: a check that did not run, no verdict on the commit.
var errShapeUnread = errors.New("the parent the shape is judged against could not be read")

// releaseShape is checkReleaseShape over the commit's parent in this
// repository. A failed read of the parent wraps errShapeUnread; any other
// error is the shape's refusal.
func (f *flow) releaseShape(parent, version string, carried map[string][]byte) error {
	return checkReleaseShape(releaseParent{
		file: func(rel string) ([]byte, error) {
			src, err := f.git.show(parent, rel)
			if err != nil {
				return nil, fmt.Errorf("%w: %w", errShapeUnread, err)
			}
			return src, nil
		},
		candidates: func() ([]string, error) {
			paths, err := f.git.releaseCandidates(parent)
			if err != nil {
				return nil, fmt.Errorf("%w: %w", errShapeUnread, err)
			}
			return paths, nil
		},
	}, version, carried)
}
