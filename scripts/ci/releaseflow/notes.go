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
