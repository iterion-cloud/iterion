package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/iterion-cloud/iterion/internal/corpusreading"
	"github.com/iterion-cloud/iterion/internal/floorsalign"
)

// The release commit's tree is DERIVED by this program from the base, the
// version it decided, and the one input it takes from the prepare job: the
// text of the new CHANGELOG section. Whatever else the prepare job — which
// runs release-it, its plugins and hooks — produced is never read, and a
// commit whose tree is not this derivation is never adopted.

// setPackageVersion rewrites the top-level "version" value of package.json
// and nothing else: every other byte is the base's.
func setPackageVersion(src []byte, version string) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(src))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return nil, fmt.Errorf("package.json is not a JSON object")
	}
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return nil, err
		}
		if key == "version" {
			before := dec.InputOffset()
			var value json.RawMessage
			if err := dec.Decode(&value); err != nil {
				return nil, err
			}
			after := dec.InputOffset()
			// The value's bytes sit at the end of src[before:after], after
			// the colon and any space.
			at := before + int64(bytes.LastIndex(src[before:after], value))
			if !bytes.HasPrefix(value, []byte(`"`)) {
				return nil, fmt.Errorf("package.json's version is %s, not a string", value)
			}
			out := slices.Clone(src[:at])
			out = append(out, fmt.Sprintf("%q", version)...)
			return append(out, src[at+int64(len(value)):]...), nil
		}
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			return nil, err
		}
	}
	return nil, fmt.Errorf("package.json carries no top-level version")
}

// setChartVersion is scripts/sync-chart-version.sh: the `version:` and
// `appVersion:` lines, nothing else — and, as awk prints every record with
// its newline, a last line without one gets it.
func setChartVersion(src []byte, version string) []byte {
	lines := strings.SplitAfter(string(src), "\n")
	for i, l := range lines {
		if l == "" {
			continue
		}
		switch {
		case strings.HasPrefix(l, "version:"):
			lines[i] = "version: " + version + "\n"
		case strings.HasPrefix(l, "appVersion:"):
			lines[i] = "appVersion: \"" + version + "\"\n"
		case !strings.HasSuffix(l, "\n"):
			lines[i] = l + "\n"
		}
	}
	return []byte(strings.Join(lines, ""))
}

// isJSSpace is ECMAScript's WhiteSpace and LineTerminator, what
// String.prototype.trim strips — not Go's unicode.IsSpace, which keeps
// U+FEFF and strips U+0085.
func isJSSpace(r rune) bool {
	switch r {
	case '\t', '\n', '\v', '\f', '\r', ' ', '\u00a0', '\u1680', '\u2028', '\u2029', '\u202f', '\u205f', '\u3000', '\ufeff':
		return true
	}
	return r >= '\u2000' && r <= '\u200a'
}

// jsTrim is String.prototype.trim.
func jsTrim(s string) string { return strings.TrimFunc(s, isJSSpace) }

// headerDecl is HEADER's declaration in scripts/changelog-writer.mjs: a
// template literal with no substitution and no escape, so its text is the
// literal's bytes.
var headerDecl = regexp.MustCompile("(?s)export const HEADER = `([^`]*)`")

// changelogHeaderOf reads the CHANGELOG header @release-it/conventional-changelog
// is configured with, its line ends as the plugin normalises them.
func changelogHeaderOf(src []byte) (string, error) {
	m := headerDecl.FindAllSubmatch(src, -1)
	if len(m) != 1 {
		return "", fmt.Errorf("scripts/changelog-writer.mjs declares HEADER %d times as a plain template literal, want exactly once", len(m))
	}
	h := string(m[0][1])
	if strings.Contains(h, "${") || strings.Contains(h, "\\") {
		return "", fmt.Errorf("scripts/changelog-writer.mjs's HEADER carries a substitution or an escape: its text is not its bytes")
	}
	return strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(h), nil
}

// previousChangelog is what the plugin keeps of the base file: the file
// trimmed, the header's first occurrence removed (a literal replace, so a
// file whose header differs keeps its own under the new one).
func previousChangelog(base []byte, header string) string {
	return strings.Replace(jsTrim(string(base)), header, "", 1)
}

// writeChangelog is @release-it/conventional-changelog's writeChangelog
// (index.js, 12.0.0), byte for byte: header, the section trimmed, what is
// left of the base trimmed, a final newline.
func writeChangelog(base []byte, header, section string) []byte {
	out := header
	if s := jsTrim(section); s != "" {
		out += "\n\n" + s
	}
	if prev := previousChangelog(base, header); prev != "" {
		out += "\n\n" + jsTrim(prev)
	}
	return []byte(out + "\n")
}

// The section's structural bounds: a release-it section is list items,
// headings and the why fold; none of its honest lines opens a fence, a
// container or a blockquote, embeds an image or asks for a table of
// contents (the 910 sections of the real history included).
var (
	fenceLine     = regexp.MustCompile("^\\s*(?:```|~~~)")
	containerLine = regexp.MustCompile(`^\s*:::`)
	quoteLine     = regexp.MustCompile(`^\s*(?:(?:[*+-]|\d+[.)])\s+)*>`)
	// codeSpan is an inline code span of one or two backticks (RE2 has no
	// backreference to balance any run).
	codeSpan = regexp.MustCompile("``(?:[^`]|`[^`])+``|`[^`]+`")
)

// structuralLine names what a section line opens that a section never
// does, or is "".
func structuralLine(l string) string {
	switch {
	case fenceLine.MatchString(l):
		return "opens a code fence"
	case containerLine.MatchString(l):
		return "opens a container"
	case quoteLine.MatchString(l):
		return "opens a blockquote"
	case strings.Contains(l, "!["):
		return "embeds an image"
	case strings.Contains(l, "[[toc]]"):
		return "asks for a table of contents"
	}
	return ""
}

// setextUnderline is a line of `=` that makes the line above it a
// first-level heading — a release heading look-alike.
var setextUnderline = regexp.MustCompile(`^ {0,3}=+[ \t]*$`)

// detailsLines are the only lines of a section that may carry a details or
// summary tag: the fold changelog-writer.mjs wraps a commit's "why" in.
var detailsLines = map[string]bool{"<details><summary>why</summary>": true, "</details>": true}

// checkSection holds a section to what changelog-writer.mjs renders: one
// version heading, its first line, naming version; no control character but
// newline and tab; no second release heading; the details fold as the only
// details or summary markup. Its size is no bound: merged commits cannot be
// shortened, so a section too long for a Release body is cut there
// (releaseBody), and CHANGELOG.md keeps it whole.
func checkSection(section, version string) error {
	if !utf8.ValidString(section) {
		return fmt.Errorf("the section is not valid UTF-8")
	}
	for _, r := range section {
		if (r < 0x20 && r != '\n' && r != '\t') || r == 0x7f {
			return fmt.Errorf("the section carries the control character %U: only newline and tab are text", r)
		}
	}
	if strings.Contains(section, "<!--") {
		return fmt.Errorf("the section carries an HTML comment: VitePress reads <!--@include: …--> as a directive that inlines a file, so a comment is never text here")
	}
	lines := strings.Split(section, "\n")
	if m := versionHeading.FindStringSubmatch(lines[0]); m == nil || m[1] != version {
		return fmt.Errorf("the section's first line %q is not the heading of %s", lines[0], version)
	}
	open := false
	for i, l := range lines[1:] {
		switch strings.TrimSpace(l) {
		case "<details><summary>why</summary>":
			if open {
				return fmt.Errorf("the section's line %d opens a why fold inside another", i+2)
			}
			open = true
		case "</details>":
			if !open {
				return fmt.Errorf("the section's line %d closes a why fold that is not open", i+2)
			}
			open = false
		}
		if strings.HasPrefix(strings.TrimSpace(l), "<<<") {
			return fmt.Errorf("the section's line %d %q opens with <<<, VitePress's snippet import, which inlines a file of the docs build's machine", i+2, l)
		}
		if setextUnderline.MatchString(l) {
			return fmt.Errorf("the section's line %d %q underlines the line above it into a heading", i+2, l)
		}
		if why := structuralLine(l); why != "" {
			return fmt.Errorf("the section's line %d %q %s", i+2, l, why)
		}
	}
	if open {
		return fmt.Errorf("the section ends inside a why fold")
	}
	for i, l := range lines[1:] {
		t := strings.TrimLeft(l, " \t")
		if strings.HasPrefix(t, "## [") || strings.HasPrefix(t, "# [") || versionHeading.MatchString(t) {
			return fmt.Errorf("the section's line %d %q is a release heading: a section carries one", i+2, l)
		}
		// A code span is text: `<details>` quoted in a subject is no fold.
		lower := asciiLower(codeSpan.ReplaceAllString(t, ""))
		if strings.Contains(lower, "<details") || strings.Contains(lower, "</details") || strings.Contains(lower, "<summary") || strings.Contains(lower, "</summary") {
			if !detailsLines[strings.TrimRight(t, " \t")] {
				return fmt.Errorf("the section's line %d %q carries details or summary markup other than the why fold", i+2, l)
			}
		}
	}
	return nil
}

// asciiLower folds A-Z only, as HTML folds a tag name and as the writer's
// non-unicode /i expressions match: strings.ToLower would also fold U+0130
// to i and U+212A to k, reading a tag no renderer opens, and refuse a
// section the writer left as written.
func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}

// sectionFrom takes the new section out of the CHANGELOG.md the prepare job
// wrote, and refuses that file unless it is exactly what the plugin writes
// over the base with the configured header — the header, ONE section headed
// by exactly version, what the plugin keeps of the base — and the section
// is within checkSection's bounds.
func sectionFrom(written, base []byte, header, version string) (string, error) {
	if !utf8.Valid(written) || !utf8.Valid(base) {
		return "", fmt.Errorf("CHANGELOG.md is not valid UTF-8: the plugin would not write these bytes back")
	}
	text := string(written)
	prefix := header + "\n\n"
	suffix := "\n"
	if prev := previousChangelog(base, header); prev != "" {
		suffix = "\n\n" + jsTrim(prev) + "\n"
	}
	if !strings.HasPrefix(text, prefix) || !strings.HasSuffix(text, suffix) || len(text) < len(prefix)+len(suffix) {
		return "", fmt.Errorf("CHANGELOG.md is not the configured header, a section, and the base's file below it")
	}
	section := text[len(prefix) : len(text)-len(suffix)]
	if section == "" || section != jsTrim(section) {
		return "", fmt.Errorf("CHANGELOG.md's section for %s is empty or not trimmed as the plugin writes it", version)
	}
	if err := checkSection(section, version); err != nil {
		return "", err
	}
	if !bytes.Equal(writeChangelog(base, header, section), written) {
		return "", fmt.Errorf("CHANGELOG.md is not the base's with one section prepended")
	}
	return section, nil
}

// derive is the release commit's change set over base: the version bump,
// the chart's version, the CHANGELOG section, the floors main's aligner
// realigns and the corpus golden main's reader re-pins — computed in a
// worktree of base, in this process. It refuses a deletion, a new file, or
// a change outside what those writers may write.
func (f *flow) derive(base, branch, version, section string) (map[string][]byte, error) {
	dir, err := os.MkdirTemp("", "releaseflow-derive-")
	if err != nil {
		return nil, err
	}
	wt := filepath.Join(dir, "tree")
	if _, err := f.git.run("worktree", "add", "--quiet", "--detach", wt, base); err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	defer func() {
		_, _ = f.git.run("worktree", "remove", "--force", wt)
		os.RemoveAll(dir)
	}()
	edit := func(rel string, change func([]byte) ([]byte, error)) error {
		p := filepath.Join(wt, rel)
		src, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		out, err := change(src)
		if err != nil {
			return fmt.Errorf("%s: %w", rel, err)
		}
		return os.WriteFile(p, out, 0o644)
	}
	// What the floors aligner may write is read off the base, before the
	// cut realigns it.
	// A release line is derived by main's aligner and corpus reader, over
	// main's registry: a line that lacks one of main's pins, or whose
	// golden is in an older format, cannot be derived, and is refused
	// before anything is written, naming the remedy.
	lineRemedy := func(err error) error {
		if branch == "main" {
			return err
		}
		return fmt.Errorf("%w — %s is derived by main's floors aligner and corpus reader: backport main's syntax-floor pins (pkg/bundle, pkg/parser) and corpus golden format (internal/corpusreading) to %s, or release the fix from main", err, branch, branch)
	}
	writable, err := floorsalign.WritablePaths(wt, f.floors)
	if err != nil {
		return nil, lineRemedy(err)
	}
	// A release writes regular files, mode 100644, and committedChange
	// refuses any other: a path the cut may rewrite that has another mode at
	// the base is refused here, before anything is written, rather than cut
	// into a release no verify-tag adopts.
	if err := f.regularAtBase(base, append(slices.Clone(fixedReleasePaths), writable...)); err != nil {
		return nil, err
	}
	if err := edit("package.json", func(b []byte) ([]byte, error) { return setPackageVersion(b, version) }); err != nil {
		return nil, err
	}
	if err := edit("charts/iterion/Chart.yaml", func(b []byte) ([]byte, error) { return setChartVersion(b, version), nil }); err != nil {
		return nil, err
	}
	if err := edit("CHANGELOG.md", func(b []byte) ([]byte, error) { return writeChangelog(b, f.header, section), nil }); err != nil {
		return nil, err
	}
	if err := floorsalign.Run(floorsalign.Options{Root: wt, Apply: true, Floors: f.floors, Stdout: f.log}); err != nil {
		return nil, lineRemedy(fmt.Errorf("main's floors aligner refuses the cut: %w", err))
	}
	cut := f.cutCorpus
	if cut == nil {
		cut = func(root string) error {
			return corpusreading.Run(corpusreading.Options{Root: root, Cut: true, Stdout: f.log})
		}
	}
	if err := cut(wt); err != nil {
		return nil, lineRemedy(fmt.Errorf("main's corpus reader refuses the cut: %w", err))
	}
	status, err := (repo{dir: wt, env: f.git.env}).run("status", "--porcelain=v1", "-z", "--untracked-files=all", "--no-renames")
	if err != nil {
		return nil, err
	}
	allowed := map[string]bool{}
	for _, p := range append(slices.Clone(fixedReleasePaths), writable...) {
		allowed[p] = true
	}
	files := map[string][]byte{}
	for _, entry := range strings.Split(status, "\x00") {
		if len(entry) < 4 {
			continue
		}
		code, rel := entry[:2], entry[3:]
		if code != " M" || !allowed[rel] {
			return nil, fmt.Errorf("the derived cut changes %s as %q: a release writes only its own files", rel, code)
		}
		content, err := os.ReadFile(filepath.Join(wt, rel))
		if err != nil {
			return nil, err
		}
		files[rel] = content
	}
	for _, need := range []string{"package.json", "CHANGELOG.md"} {
		if _, ok := files[need]; !ok {
			return nil, fmt.Errorf("the derived cut does not change %s", need)
		}
	}
	return files, nil
}

// regularAtBase refuses a path whose mode at base is not 100644, a regular
// non-executable file; a path the base lacks is left to the writer that
// reads it.
func (f *flow) regularAtBase(base string, paths []string) error {
	out, err := f.git.run(append([]string{"ls-tree", "-z", base, "--"}, paths...)...)
	if err != nil {
		return err
	}
	for _, entry := range strings.Split(out, "\x00") {
		meta, rel, ok := strings.Cut(entry, "\t")
		if !ok {
			continue
		}
		if mode, _, _ := strings.Cut(meta, " "); mode != "100644" {
			return fmt.Errorf("the base's %s is mode %s: a release writes regular files, mode 100644, and verify-tag would refuse the release this cut writes — restore the mode on the branch, then cut", rel, mode)
		}
	}
	return nil
}

// readArtifactFile reads one file the prepare job handed over: a regular
// file, no symlink, bounded in size.
func readArtifactFile(dir, name string, max int64) ([]byte, error) {
	p := filepath.Join(dir, name)
	info, err := os.Lstat(p)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("the handed-over %s is a %s, not a regular file", name, info.Mode().Type())
	}
	if info.Size() > max {
		return nil, fmt.Errorf("the handed-over %s is %d bytes, over %d", name, info.Size(), max)
	}
	fh, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer fh.Close()
	return io.ReadAll(io.LimitReader(fh, max+1))
}

// notInPlace is a change committedChange refuses, as opposed to a read it
// could not make.
type notInPlace string

func (e notInPlace) Error() string { return string(e) }

// committedChange is a commit's change over base, path to bytes, in the
// one shape a release writes: each path modified in place, a regular
// non-executable file on both sides (a mode is no part of a change's
// digest, so it is held here; a refusal is a notInPlace). verify-tag and
// reconcile hold it to the intent's recorded digest; sameChange to a fresh
// derivation.
func (f *flow) committedChange(base, sha string) (map[string][]byte, error) {
	changes, err := f.git.rawChanges(base, sha)
	if err != nil {
		return nil, err
	}
	files := map[string][]byte{}
	for _, c := range changes {
		if c.Status != 'M' {
			return nil, notInPlace(fmt.Sprintf("%s changes %s as %c: a release only modifies files in place", sha, c.Path, c.Status))
		}
		if c.OldMode != "100644" || c.NewMode != "100644" {
			return nil, notInPlace(fmt.Sprintf("%s changes %s's mode %s -> %s: a release writes regular files, mode 100644", sha, c.Path, c.OldMode, c.NewMode))
		}
		got, err := f.git.show(sha, c.Path)
		if err != nil {
			return nil, err
		}
		files[c.Path] = got
	}
	return files, nil
}

// sameChange reports where a commit's change over base differs from the
// derivation — a path either side has and the other does not, a change
// committedChange refuses, or different bytes — wrapping errDiffers. A read
// it could not make is returned as it is: a check that did not run, no
// verdict.
func (f *flow) sameChange(base, sha string, derived map[string][]byte) error {
	carried, err := f.committedChange(base, sha)
	var refused notInPlace
	if errors.As(err, &refused) {
		return fmt.Errorf("%w: %v", errDiffers, err)
	} else if err != nil {
		return err
	}
	for _, rel := range slices.Sorted(maps.Keys(carried)) {
		want, ok := derived[rel]
		if !ok {
			return fmt.Errorf("%w: %s changes %s, which the derivation does not", errDiffers, sha, rel)
		}
		if !bytes.Equal(carried[rel], want) {
			return fmt.Errorf("%w: %s's %s is not the derived one", errDiffers, sha, rel)
		}
	}
	for _, rel := range slices.Sorted(maps.Keys(derived)) {
		if _, ok := carried[rel]; !ok {
			return fmt.Errorf("%w: %s does not change %s, which the derivation does", errDiffers, sha, rel)
		}
	}
	return nil
}
