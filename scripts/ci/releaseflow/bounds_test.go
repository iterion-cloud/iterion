package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/gittest"
)

// TestTheSectionIsWhatThePluginWrites holds writeChangelog to the plugin's
// writeChangelog (index.js:234-266): header, the section trimmed, the base
// trimmed with the header's first occurrence removed, trimmed again, one
// newline — with JavaScript's trim, not Go's.
func TestTheSectionIsWhatThePluginWrites(t *testing.T) {
	const h = "# Changelog\n\nIntro."
	for _, tc := range []struct{ name, base, section, want string }{
		{"the usual", h + "\n\n## [1.0.0](x) (d)\n\n* a\n", "## [1.1.0](x) (d)\n\n* b\n", h + "\n\n## [1.1.0](x) (d)\n\n* b\n\n## [1.0.0](x) (d)\n\n* a\n"},
		{"a header that is not the file's stays below", "# Changelog\n\nOld intro.\n\n## [1.0.0](x) (d)\n", "## [1.1.0](x) (d)\n", h + "\n\n## [1.1.0](x) (d)\n\n# Changelog\n\nOld intro.\n\n## [1.0.0](x) (d)\n"},
		{"a file that is only the header", h + "\n", "## [1.1.0](x) (d)", h + "\n\n## [1.1.0](x) (d)\n"},
		{"U+FEFF is JavaScript whitespace", "\ufeff" + h + "\n\n## [1.0.0](x) (d)\n\ufeff", "## [1.1.0](x) (d)", h + "\n\n## [1.1.0](x) (d)\n\n## [1.0.0](x) (d)\n"},
		{"U+0085 is not", h + "\n\n## [1.0.0](x) (d)\u0085", "## [1.1.0](x) (d)", h + "\n\n## [1.1.0](x) (d)\n\n## [1.0.0](x) (d)\u0085\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := string(writeChangelog([]byte(tc.base), h, tc.section)); got != tc.want {
				t.Errorf("writeChangelog =\n%q\nwant\n%q", got, tc.want)
			}
		})
	}
}

// TestASectionStaysWithinItsBounds (round 5): control characters, a second
// release heading, and details or summary markup other than the bare fold
// are all refused before anything is written. Size is no bound
// (TestAnOversizedSectionIsCutForItsReleaseBody).
func TestASectionStaysWithinItsBounds(t *testing.T) {
	ok := sectionFor("1.1.0")
	if err := checkSection(strings.TrimSpace(ok), "1.1.0"); err != nil {
		t.Fatalf("the fixture section is refused: %v", err)
	}
	if err := checkSection(strings.TrimSpace(ok)+"\n* **ui:** quote the `<details>` and ``<summary>`` tags", "1.1.0"); err != nil {
		t.Errorf("a code span quoting fold tags is refused: %v", err)
	}
	for _, tc := range []struct{ name, section, want string }{
		{"a carriage return", strings.Replace(ok, "a contract block", "a contract\r block", 1), "control character U+000D"},
		{"a NUL", strings.Replace(ok, "a contract block", "a\x00 block", 1), "control character U+0000"},
		{"an escape", strings.Replace(ok, "a contract block", "a \x1b[31m block", 1), "control character U+001B"},
		{"a second heading", ok + "\n## [0.0.1](x) (d)\n", "is a release heading"},
		{"an indented heading", ok + "\n   ## [0.0.1]\n", "is a release heading"},
		{"a details with an attribute", strings.Replace(ok, "<details><summary>why</summary>", "<details open ontoggle=\"x()\"><summary>why</summary>", 1), "closes a why fold that is not open"},
		{"a details with an attribute, closed", strings.Replace(strings.Replace(ok, "<details><summary>why</summary>", "<details open><summary>why</summary>", 1), "    </details>\n", "", 1), "details or summary markup"},
		{"a summary elsewhere", ok + "\n* <summary>x</summary>\n", "details or summary markup"},
		{"another heading first", "## [1.2.0](x) (d)\n\n* a", "is not the heading of 1.1.0"},
		{"an include directive", strings.Replace(ok, "a contract block", "a contract block <!--@include: ../../.env-->", 1), "HTML comment"},
		{"a comment", ok + "\n<!-- hidden -->\n", "HTML comment"},
		{"a fold closed twice", ok + "\n    </details>\n", "closes a why fold that is not open"},
		{"a nested fold", strings.Replace(ok, "    <details><summary>why</summary>\n", "    <details><summary>why</summary>\n\n    <details><summary>why</summary>\n", 1), "inside another"},
		{"a fold never closed", strings.Replace(ok, "    </details>\n", "", 1), "ends inside a why fold"},
		{"a snippet import", ok + "\n<<< /etc/hostname\n", "VitePress's snippet import"},
		{"an indented snippet import", ok + "\n    <<< ../../.env\n", "VitePress's snippet import"},
		{"a fence", ok + "\n```sh\nid\n```\n", "opens a code fence"},
		{"a tilde fence", ok + "\n    ~~~\n", "opens a code fence"},
		{"a container", ok + "\n::: warning\nx\n:::\n", "opens a container"},
		{"a blockquote", ok + "\n> [!CAUTION]\n", "opens a blockquote"},
		{"a blockquote in a nested list item", ok + "\n  * 1. > quoted\n", "opens a blockquote"},
		{"an image", ok + "\n* **x:** ![a](https://example.invalid/a.png)\n", "embeds an image"},
		{"a table of contents", ok + "\n[[toc]]\n", "asks for a table of contents"},
		{"a setext heading", ok + "\nRelease 9.9.9\n=============\n", "underlines the line above"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkSection(strings.TrimSpace(tc.section), "1.1.0")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("checkSection = %v, want %q", err, tc.want)
			}
		})
	}
}

// TestTheHeaderIsMainsChangelogWriters reads HEADER the way the plugin
// gets it, and refuses a declaration whose text is not its bytes.
func TestTheHeaderIsMainsChangelogWriters(t *testing.T) {
	if h, err := changelogHeaderOf([]byte("export const HEADER = `# Changelog\r\n\r\nIntro.`\n")); err != nil || h != "# Changelog\n\nIntro." {
		t.Errorf("header = %q, %v", h, err)
	}
	for _, src := range []string{"export const HEADER = `a ${b}`", "export const HEADER = `a \\` b`", "const X = 1", "export const HEADER = `a`\nexport const HEADER = `b`"} {
		if h, err := changelogHeaderOf([]byte(src)); err == nil {
			t.Errorf("%q read as %q", src, h)
		}
	}
	if _, err := changelogHeaderOf([]byte(realHeader(t))); err == nil {
		t.Errorf("the bare header text read as a declaration")
	}
}

// TestTheChartSyncIsTheScripts: awk prints every record with its newline,
// so a last line without one gets it (probe chart).
func TestTheChartSyncIsTheScripts(t *testing.T) {
	if got := string(setChartVersion([]byte("apiVersion: v2\nversion: 1.0.0\nappVersion: \"1.0.0\""), "1.1.0")); got != "apiVersion: v2\nversion: 1.1.0\nappVersion: \"1.1.0\"\n" {
		t.Errorf("setChartVersion = %q", got)
	}
	if got := string(setChartVersion([]byte("name: x\nkeep: y"), "1.1.0")); got != "name: x\nkeep: y\n" {
		t.Errorf("setChartVersion = %q", got)
	}
}

// TestAReleaseCommitNamesAProvenRun (H4): reconcile adopts a pending
// release only when the Actions API proves the run its Release-Run names —
// main's version.yml, its publish job running when the commit was written,
// named by no other commit of a release line.
func TestAReleaseCommitNamesAProvenRun(t *testing.T) {
	for _, tc := range []struct {
		name  string
		bend  func(w *world, rc releaseCommit)
		want  string
		adopt bool
	}{
		{name: "the run is proven", adopt: true},
		{name: "the run does not exist", bend: func(w *world, _ releaseCommit) { delete(w.gh.actionsRuns, fakeRunID) }, want: "read run 4242"},
		{name: "another workflow's run", bend: func(w *world, _ releaseCommit) {
			r := w.gh.actionsRuns[fakeRunID]
			r.Path = ".github/workflows/tests.yml"
			w.gh.actionsRuns[fakeRunID] = r
		}, want: "not .github/workflows/version.yml on main"},
		{name: "a run of another branch", bend: func(w *world, _ releaseCommit) {
			r := w.gh.actionsRuns[fakeRunID]
			r.HeadBranch = "attacker"
			w.gh.actionsRuns[fakeRunID] = r
		}, want: "not .github/workflows/version.yml on main"},
		{name: "a publish job that ended before the commit", bend: func(w *world, _ releaseCommit) {
			ended := longAgo.Add(time.Hour)
			w.gh.actionsJobs[fakeRunID] = []actionsJob{{Name: publishJob, RunAttempt: 1, StartedAt: &longAgo, CompletedAt: &ended}}
		}, want: "has no publish job running"},
		{name: "no publish job", bend: func(w *world, _ releaseCommit) {
			w.gh.actionsJobs[fakeRunID] = []actionsJob{{Name: "gate", RunAttempt: 1, StartedAt: &longAgo}}
		}, want: "has no publish job running"},
		{name: "another commit names the run", bend: func(w *world, rc releaseCommit) {
			landOnMain(w.t, w, "chore: release v1.0.9\n\n"+runTrailer+fakeRunID, nil)
		}, want: "is named by"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			f, log := mustFlow(t, w)
			w.prepare("1.1.0", punctuated, nil)
			rc := pendingCommit(t, w, f)
			if tc.bend != nil {
				tc.bend(w, rc)
			}
			err := f.reconcile(context.Background(), io.Discard)
			if tc.adopt {
				if err != nil || refAt(w, doneRef("1.1.0")) == "" {
					t.Fatalf("reconcile = %v\n%s", err, log)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) || refAt(w, doneRef("1.1.0")) != "" || w.originRef("refs/tags/v1.1.0") != "" {
				t.Errorf("reconcile = %v, want %q and nothing written", err, tc.want)
			}
			if !strings.Contains(log.String(), "::error::refs/"+pendingRef("1.1.0")+" is stuck") {
				t.Errorf("the stuck marker was not reported:\n%s", log)
			}
		})
	}
	t.Run("publish refuses without a run id", func(t *testing.T) {
		w := newWorld(t)
		f, _ := mustFlow(t, w)
		f.runID = ""
		w.prepare("1.1.0", punctuated, nil)
		if err := publishMain(w, f, collectCut(t, w, f)); err == nil || !strings.Contains(err.Error(), "GITHUB_RUN_ID") || len(w.gh.commits) != 0 {
			t.Errorf("publish = %v", err)
		}
	})
}

// TestAStuckMarkerDoesNotStopTheOthers: reconcile reports a marker it
// cannot finish and still finishes the next one.
func TestAStuckMarkerDoesNotStopTheOthers(t *testing.T) {
	w := newWorld(t)
	f, log := mustFlow(t, w)
	w.prepare("1.1.0", punctuated, nil)
	rc := pendingCommit(t, w, f)
	// v1.0.1's marker stands on the release commit, whose child claims to
	// be that release but is no bot's: an error, never adopted.
	landOnMain(t, w, "chore: release v1.0.1\n\n"+flowTrailer+"\n"+baseTrailer+rc.SHA, nil)
	gittest.Run(t, w.origin, "update-ref", "refs/"+pendingRef("1.0.1"), rc.SHA)
	err := f.reconcile(context.Background(), io.Discard)
	if err == nil || !strings.Contains(err.Error(), "releaseflow-pending-v1.0.1") || strings.Contains(err.Error(), "releaseflow-pending-v1.1.0") {
		t.Errorf("reconcile = %v, want v1.0.1 stuck alone", err)
	}
	if refAt(w, doneRef("1.1.0")) == "" || !strings.Contains(log.String(), "::error::refs/"+pendingRef("1.0.1")+" is stuck") {
		t.Errorf("v1.1.0 was not finished after the stuck v1.0.1:\n%s", log)
	}
}

// TestALineMissingOneOfMainsPinsIsRefusedWithTheRemedy (H5): a line is
// derived by main's aligner over main's registry; a line that lacks a pin
// is refused before anything is written, naming the backport.
func TestALineMissingOneOfMainsPinsIsRefusedWithTheRemedy(t *testing.T) {
	w := newWorld(t)
	f, _ := mustFlow(t, w)
	other := t.TempDir() + "/line"
	gittest.Run(t, t.TempDir(), "clone", "-q", w.origin, other)
	gittest.Run(t, other, "rm", "-q", "pkg/parser/floors.go")
	gittest.Run(t, other, "commit", "-q", "-m", "fix: the line predates the contract pin")
	gittest.Run(t, other, "push", "-q", "origin", "HEAD:refs/heads/release/v1")
	head := gittest.Run(t, other, "rev-parse", "HEAD")
	w.prepare("1.1.0", punctuated, nil)
	dir := collectCut(t, w, f)
	err := w.publish(f, dir, "release/v1", "workflow_dispatch", "minor", "", head)
	if err == nil || !strings.Contains(err.Error(), "backport main's syntax-floor pins") || len(w.gh.commits) != 0 || refAt(w, pendingRef("1.1.0")) != "" {
		t.Errorf("publish = %v, commits %d", err, len(w.gh.commits))
	}
}

// TestANameBlockedAsADirectoryIsRefusedBeforeAnyWrite (probe df): a ref
// below a name the release writes would fail that write after the commit.
func TestANameBlockedAsADirectoryIsRefusedBeforeAnyWrite(t *testing.T) {
	for _, blocker := range []string{"refs/tags/v1.1.0/x", "refs/" + doneRef("1.1.0") + "/x", "refs/" + pendingRef("1.1.0") + "/x", "refs/heads/" + cutBranch("1.1.0") + "/x"} {
		t.Run(blocker, func(t *testing.T) {
			w := newWorld(t)
			f, _ := mustFlow(t, w)
			gittest.Run(t, w.origin, "update-ref", blocker, w.baseSHA)
			w.prepare("1.1.0", punctuated, nil)
			err := publishMain(w, f, collectCut(t, w, f))
			if err == nil || !strings.Contains(err.Error(), blocker+" exists below") || len(w.gh.commits) != 0 {
				t.Errorf("publish = %v, commits %d", err, len(w.gh.commits))
			}
		})
	}
}

// TestAModeChangeIsNoDerivation (low): the API writes 100644; a commit
// whose file changes mode is never adopted.
func TestAModeChangeIsNoDerivation(t *testing.T) {
	w := newWorld(t)
	f, _ := mustFlow(t, w)
	files := map[string]string{}
	derived, err := f.derive(w.baseSHA, "main", "1.1.0", punctuated)
	if err != nil {
		t.Fatal(err)
	}
	for p, b := range derived {
		files[p] = string(b)
	}
	w.gh.modes = map[string]string{"package.json": "100755"}
	forgeRelease(t, w, files)
	w.gh.modes = nil
	if err := f.reconcile(context.Background(), io.Discard); err == nil || !strings.Contains(err.Error(), "mode 100644 -> 100755") || refAt(w, doneRef("1.1.0")) != "" {
		t.Errorf("reconcile = %v", err)
	}
}

// TestAGitlinkHiddenBySubmoduleConfigIsNoRelease (low): main's checkout,
// where verify-tag and reconcile read a release, may carry a .gitmodules
// that ignores a path (`ignore = all`), which git diff obeys by default. A
// release commit adding a gitlink there, beside the exact recorded change,
// is still read and refused: the change reader asks for every submodule.
//
// Mutation seen red: --ignore-submodules=none dropped from rawChanges (the
// release adopted, its done marker written).
func TestAGitlinkHiddenBySubmoduleConfigIsNoRelease(t *testing.T) {
	w := newWorld(t)
	w.baseSHA = landOnMain(t, w, "chore: declare the tools submodule", map[string]string{
		".gitmodules": "[submodule \"tools\"]\n\tpath = tools\n\turl = https://example.invalid/tools.git\n\tignore = all\n",
	})
	gittest.Run(t, w.work, "pull", "-q", "--ff-only")
	f, _ := mustFlow(t, w)
	derived, err := f.derive(w.baseSHA, "main", "1.1.0", punctuated)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{"tools": "a gitlink's target"}
	for p, b := range derived {
		files[p] = string(b)
	}
	w.gh.modes = map[string]string{"tools": "160000"}
	forgeRelease(t, w, files)
	w.gh.modes = nil
	if err := f.reconcile(context.Background(), io.Discard); err == nil || !strings.Contains(err.Error(), "changes tools as A") || refAt(w, doneRef("1.1.0")) != "" {
		t.Errorf("reconcile = %v", err)
	}
}

// TestVerifyTagProvesAPendingReleasesProvenance (low): on the pending
// path, the publication gate asks GitHub for the signature too.
func TestVerifyTagProvesAPendingReleasesProvenance(t *testing.T) {
	w := newWorld(t)
	f, _ := mustFlow(t, w)
	w.prepare("1.1.0", punctuated, nil)
	rc := pendingCommit(t, w, f)
	if err := f.tagRelease(context.Background(), rc); err != nil {
		t.Fatal(err)
	}
	if err := f.verifyTag(context.Background(), "refs/tags/v1.1.0", rc.SHA, &bytes.Buffer{}); err != nil {
		t.Fatalf("verify-tag of the signed pending release: %v", err)
	}
	w.gh.unsigned[rc.SHA] = true
	if err := f.verifyTag(context.Background(), "refs/tags/v1.1.0", rc.SHA, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "signature valid=false") {
		t.Errorf("verify-tag of an unsigned pending release = %v", err)
	}
}

// oversizedSection is a section of version past maxReleaseBodyBytes: groups
// of entries, every other one with a why fold, astral characters included,
// about units bytes long.
func oversizedSection(version string, units int) string {
	var b strings.Builder
	b.WriteString("## [" + version + "](https://example.invalid/compare/v1.0.0...v" + version + ") (2026-12-12)\n\n### Features\n\n* **parser:** a contract block " + strings.Repeat("x", units%997) + "\n")
	for g := 0; len(b.String()) < units; g++ {
		fmt.Fprintf(&b, "\n### Group %d\n\n", g)
		for i := range 40 {
			fmt.Fprintf(&b, "* **cli:** entry %d.%d \U0001F600 %s ([abc1234](https://example.invalid/c))\n", g, i, strings.Repeat("words ", 40))
			if i%2 == 0 {
				fmt.Fprintf(&b, "\n    <details><summary>why</summary>\n\n    the why of %d.%d %s\n\n    </details>\n", g, i, strings.Repeat("why ", 30))
			}
		}
	}
	return strings.TrimRight(b.String(), "\n") + "\n"
}

// TestAnOversizedSectionIsCutForItsReleaseBody: a section past the Release
// body's bound is no refusal. Its Release body is its longest prefix of
// whole entries within the bound — every fold closed, no trailing group
// heading, a section checkSection accepts — then the pointer to
// CHANGELOG.md; a section within the bound is the body whole.
//
// Mutations seen red: the section returned whole; the cut at any line.
func TestAnOversizedSectionIsCutForItsReleaseBody(t *testing.T) {
	small := sectionFor("1.1.0")
	if got := releaseBody(small, "v1.1.0", fakeRepo); got != small {
		t.Errorf("a section within the bound is not the body whole:\n%s", got)
	}
	for _, units := range []int{103851, 104000, 104300, 104700, 105100, 150000, 300000} {
		section := oversizedSection("1.1.0", units)
		body := releaseBody(section, "v1.1.0", fakeRepo)
		pointer := "\n*The rest of v1.1.0's notes is in [CHANGELOG.md](https://github.com/" + fakeRepo + "/raw/v1.1.0/CHANGELOG.md).*\n"
		kept, ok := strings.CutSuffix(body, pointer)
		kept = strings.TrimSuffix(kept, "\n")
		switch {
		case len(body) > maxReleaseBodyBytes:
			t.Errorf("%d units: the body is %d bytes, over %d", units, len(body), maxReleaseBodyBytes)
		case !ok:
			t.Errorf("%d units: the body does not end with the pointer:\n%.300s", units, body[max(0, len(body)-300):])
		case !strings.HasPrefix(section, kept) || !strings.HasPrefix(section[len(kept):], "\n* ") && !strings.HasPrefix(section[len(kept):], "\n\n### "):
			t.Errorf("%d units: the body is not the section cut before an entry: it resumes %.80q", units, section[len(kept):])
		case strings.HasPrefix(kept[strings.LastIndex(kept[:len(kept)-1], "\n")+1:], "#"):
			t.Errorf("%d units: the body ends on a group heading", units)
		case len(kept) < maxReleaseBodyBytes*9/10:
			t.Errorf("%d units: the body keeps %d units, far under the bound", units, len(kept))
		}
		if err := checkSection(strings.TrimSpace(body), "1.1.0"); err != nil {
			t.Errorf("%d units: the body is not a well-formed section: %v", units, err)
		}
		if again := releaseBody(section, "v1.1.0", fakeRepo); again != body {
			t.Errorf("%d units: the cut is not deterministic", units)
		}
	}
	pointer := "\n*The rest of v1.1.0's notes is in [CHANGELOG.md](https://github.com/" + fakeRepo + "/raw/v1.1.0/CHANGELOG.md).*\n"
	// A heading line past the bound on its own: the bare release heading.
	giant := "## [1.1.0](https://example.invalid/" + strings.Repeat("x", 200000) + ") (2026-12-12)\n\n* **parser:** a contract block\n"
	if err := checkSection(strings.TrimSpace(giant), "1.1.0"); err != nil {
		t.Fatalf("the giant heading's section is refused: %v", err)
	}
	if body := releaseBody(giant, "v1.1.0", fakeRepo); body != "## 1.1.0\n"+pointer || checkSection(strings.TrimSpace(body), "1.1.0") != nil {
		t.Errorf("the body of a giant heading is %d bytes: %.120q", len(body), body)
	}
	// 90000 UTF-16 units of three-byte characters are 270000 bytes: the
	// bound is in bytes, which no reading of GitHub's count exceeds.
	var euros strings.Builder
	euros.WriteString("## [1.1.0](https://example.invalid) (2026-12-12)\n\n### Features\n\n")
	for euros.Len() < 270000 {
		euros.WriteString("* **cli:** " + strings.Repeat("€", 100) + "\n")
	}
	if body := releaseBody(euros.String(), "v1.1.0", fakeRepo); len(body) > maxReleaseBodyBytes || !strings.HasSuffix(body, pointer) {
		t.Errorf("a section of three-byte characters gives a body of %d bytes", len(body))
	}
}

// TestAnOversizedReleaseIsPublished: a release whose section is 300000
// units is cut, tagged and published: CHANGELOG.md at the tag carries the
// whole section, and the Release body is the section cut within the bound,
// ending with the pointer.
//
// Mutation seen red: the size refusal back in checkSection.
func TestAnOversizedReleaseIsPublished(t *testing.T) {
	w := newWorld(t)
	f, log := mustFlow(t, w)
	section := oversizedSection("1.1.0", 300000)
	w.prepare("1.1.0", section, nil)
	if err := publishMain(w, f, collectCut(t, w, f)); err != nil {
		t.Fatalf("publish: %v\n%s", err, log)
	}
	if refAt(w, doneRef("1.1.0")) == "" {
		t.Fatalf("v1.1.0 is not done\n%s", log)
	}
	changelog := gittest.Run(t, w.origin, "show", "refs/tags/v1.1.0:CHANGELOG.md")
	if !strings.Contains(changelog, strings.TrimSpace(section)) {
		t.Errorf("CHANGELOG.md at the tag does not carry the whole section")
	}
	body := w.gh.releases["v1.1.0"].Body
	if len(body) > maxReleaseBodyBytes || !strings.HasSuffix(body, "/raw/v1.1.0/CHANGELOG.md).*\n") || !strings.HasPrefix(section, strings.TrimSuffix(body[:strings.LastIndex(body, "\n*The rest")], "\n")) {
		t.Errorf("the Release body is %d units and ends %q", len(body), body[max(0, len(body)-120):])
	}
}

// landExecutableOnMain lands on origin's main a commit that sets path's
// executable bit, as another pull request could.
func landExecutableOnMain(t *testing.T, w *world, path string) string {
	t.Helper()
	other := filepath.Join(t.TempDir(), "other")
	gittest.Run(t, filepath.Dir(other), "clone", "-q", w.origin, other)
	gittest.Run(t, other, "update-index", "--chmod=+x", path)
	tree := gittest.Run(t, other, "write-tree")
	cmd := gittest.Cmd(other, "commit-tree", tree, "-p", "HEAD", "-m", "chore: "+path+" is executable")
	cmd.Env = append(cmd.Env, "GIT_COMMITTER_NAME=GitHub", "GIT_COMMITTER_EMAIL=noreply@github.com")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("commit-tree: %v", err)
	}
	sha := strings.TrimSpace(string(out))
	gittest.Run(t, other, "push", "-q", "origin", sha+":refs/heads/main")
	gittest.Run(t, w.work, "pull", "-q", "--ff-only")
	return sha
}

// TestACutRefusesAnExecutableFileItWouldRewrite (#4402, round 2): a file
// the cut would rewrite that is executable at the base is refused before
// anything is written — rewritten, it would be a release whose change
// committedChange refuses, cut and tagged but never published.
//
// Mutations seen red: regularAtBase's mode check dropped (both); the fixed
// release paths' check skipped (package.json).
func TestACutRefusesAnExecutableFileItWouldRewrite(t *testing.T) {
	for _, rel := range []string{"pkg/parser/floors.go", "package.json"} {
		t.Run(rel, func(t *testing.T) {
			w := newWorld(t)
			w.baseSHA = landExecutableOnMain(t, w, rel)
			f, log := mustFlow(t, w)
			w.prepare("1.1.0", punctuated, nil)
			err := publishMain(w, f, collectCut(t, w, f))
			if err == nil || !strings.Contains(err.Error(), rel+" is mode 100755") {
				t.Fatalf("publish = %v\n%s", err, log)
			}
			if refAt(w, pendingRef("1.1.0")) != "" || refAt(w, doneRef("1.1.0")) != "" || w.originRef("refs/tags/v1.1.0") != "" {
				t.Errorf("the refused cut wrote a marker or a tag")
			}
		})
	}
}

// TestAModeLostFromTheBaseIsNoRelease (#4402, round 2): the mode guard holds
// both sides — a file executable at the base and regular in the commit is a
// change no release writes, even under an intent recording its digest.
//
// Mutation seen red: the OldMode half of committedChange's mode check
// dropped (the release adopted).
func TestAModeLostFromTheBaseIsNoRelease(t *testing.T) {
	w := newWorld(t)
	f, log := mustFlow(t, w)
	derived, err := f.derive(w.baseSHA, "main", "1.1.0", punctuated)
	if err != nil {
		t.Fatal(err)
	}
	w.baseSHA = landExecutableOnMain(t, w, "package.json")
	files := map[string]string{}
	for p, b := range derived {
		files[p] = string(b)
	}
	in := intent{Run: fakeRunID, Event: "workflow_dispatch", Branch: "main", Base: w.baseSHA, Version: "1.1.0", Recommended: "1.1.0", Change: changeDigest(derived)}
	w.gh.addArtifact(fakeRunID, intentArtifact, intentFile, in.encode())
	forgeCommit(t, w, files)
	if err := f.reconcile(context.Background(), io.Discard); err == nil || !strings.Contains(err.Error(), "mode 100755 -> 100644") || refAt(w, doneRef("1.1.0")) != "" {
		t.Errorf("reconcile = %v\n%s", err, log)
	}
}
