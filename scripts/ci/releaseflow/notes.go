package main

import (
	"fmt"
	"regexp"
	"strings"
)

// versionHeading is a CHANGELOG.md section heading as the conventionalcommits
// writer renders it: `## [7.55.0](compare-link) (date)`, or `## 7.55.0 (date)`
// for a release with no previous tag.
var versionHeading = regexp.MustCompile(`^#{1,3} \[?([0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)?)\]?(?:\(|\s|$)`)

// releaseNotes is the GitHub Release body of version: the section the
// release commit added to CHANGELOG.md, heading included, read as data —
// never through a shell, so a quote, a `$(…)` or a backtick in a commit
// message reaches the Release as text.
//
// The section is the difference between the two files, not a parse of the
// newer one: @release-it/conventional-changelog writes the header, the new
// section, then the older file without its header, so the section is what
// sits between the header and that unchanged remainder. A parse would end
// the section at the next heading-looking line, which an unclosed fence or
// a heading in a commit message moves anywhere.
func releaseNotes(newer, older []byte, version string) (string, error) {
	text := string(newer)
	start := -1
	offset := 0
	for _, line := range strings.SplitAfter(text, "\n") {
		if m := versionHeading.FindStringSubmatch(strings.TrimRight(line, "\n")); m != nil {
			if m[1] != version {
				return "", fmt.Errorf("CHANGELOG.md's newest section is %s, not %s: the file is not this release's", m[1], version)
			}
			start = offset
			break
		}
		offset += len(line)
	}
	if start < 0 {
		return "", fmt.Errorf("CHANGELOG.md has no section heading for %s", version)
	}
	header := strings.TrimRight(text[:start], "\n")
	remainder := strings.TrimSpace(strings.Replace(string(older), header, "", 1))
	end := len(text)
	if remainder != "" {
		suffix := "\n\n" + remainder + "\n"
		if !strings.HasSuffix(text, suffix) {
			return "", fmt.Errorf("CHANGELOG.md does not end with the previous file's sections: the release commit rewrote more than its own section")
		}
		end = len(text) - len(suffix)
	}
	if end < start {
		return "", fmt.Errorf("CHANGELOG.md's section for %s overlaps the previous file", version)
	}
	return strings.TrimRight(text[start:end], " \t\n") + "\n", nil
}

// maxReleaseBodyBytes bounds a Release body in UTF-8 bytes. GitHub's API
// refuses a body past 125000 characters (ADR-187), in a unit it does not
// document — code points, UTF-16 units or bytes; a string has at least as
// many bytes as UTF-16 units, and at least as many of those as code points,
// so a bound in bytes holds under every reading, with a margin for the
// pointer and any count GitHub makes differently.
const maxReleaseBodyBytes = 100000

// releaseBody is the Release body of section, the CHANGELOG.md section of
// tag: the section whole when it fits maxReleaseBodyBytes; otherwise its
// longest prefix that ends before a top-level list item or a heading —
// whole entries only, so every why fold it carries is closed (a fold is
// indented inside its entry), and no group heading left without its
// entries — then a last line pointing to CHANGELOG.md at the tag, which
// keeps the whole section. A heading line that alone outgrows the bound is
// replaced by the bare release heading. The pointer leads to the raw file:
// CHANGELOG.md is past the size GitHub renders, and the raw file serves any
// size. The cut is a function of the section alone, so every run writes
// the same body.
func releaseBody(section, tag, repo string) string {
	if len(section) <= maxReleaseBodyBytes {
		return section
	}
	pointer := fmt.Sprintf("\n*The rest of %s's notes is in [CHANGELOG.md](https://github.com/%s/raw/%s/CHANGELOG.md).*\n", tag, repo, tag)
	budget := maxReleaseBodyBytes - len(pointer)
	lines := strings.SplitAfter(section, "\n")
	if len(lines[0]) > budget {
		return "## " + strings.TrimPrefix(tag, "v") + "\n" + pointer
	}
	cut, offset := len(lines[0]), 0
	for i, l := range lines {
		if offset > budget {
			break
		}
		if i > 0 && (strings.HasPrefix(l, "* ") || strings.HasPrefix(l, "#")) {
			cut = offset
		}
		offset += len(l)
	}
	kept := strings.Split(strings.TrimRight(section[:cut], " \t\n"), "\n")
	// A trailing group heading would announce entries the body no longer
	// carries.
	for len(kept) > 1 && (strings.HasPrefix(kept[len(kept)-1], "#") || strings.TrimSpace(kept[len(kept)-1]) == "") {
		kept = kept[:len(kept)-1]
	}
	return strings.Join(kept, "\n") + "\n" + pointer
}
