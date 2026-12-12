package main

// floortest:exempt next — the fixture pins the syntax floors to the
// symbolic "next" the release cut rewrites: these tests prove the cut
// rewrites exactly those pins to the version released, so they spell the
// symbol, never a below-floor probe.

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	gitlib "github.com/iterion-cloud/iterion/pkg/git"

	"github.com/iterion-cloud/iterion/internal/gittest"
)

// releaseItJS is the installed release-it's entry point. tests.yml's
// test-unit and race-shard jobs install the node dependencies before the Go
// tests; a run under CI without them is a failure, not a skip.
func releaseItJS(t *testing.T) string {
	t.Helper()
	js, err := filepath.Abs(filepath.Join(repoRoot, "node_modules", "release-it", "bin", "release-it.js"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(js); err != nil {
		if os.Getenv("CI") != "" {
			t.Fatalf("release-it is not installed (%v): the harness proves the release cut and must run in CI", err)
		}
		t.Skipf("release-it is not installed (%v): run `corepack pnpm install`", err)
	}
	pkg, err := os.ReadFile(filepath.Join(filepath.Dir(filepath.Dir(js)), "package.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(pkg), `"version": "21.0.2"`) {
		t.Fatalf("node_modules carries another release-it than the 21.0.2 this harness pins:\n%s", pkg)
	}
	return js
}

// prepareStepRun is the run: of version.yml's prepare step id, the
// command the harness runs.
func prepareStepRun(t *testing.T, id string) string {
	t.Helper()
	src, err := os.ReadFile(filepath.Join(repoRoot, workflowsDir, "version.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var wf struct {
		Jobs map[string]struct {
			Steps []struct {
				ID  string `yaml:"id"`
				Run string `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(src, &wf); err != nil {
		t.Fatal(err)
	}
	for _, st := range wf.Jobs["prepare"].Steps {
		if st.ID == id {
			return st.Run
		}
	}
	t.Fatalf("version.yml's prepare job has no %s step", id)
	return ""
}

// changelogHeader is the preamble scripts/changelog-writer.mjs exports.
func changelogHeader(t *testing.T) string {
	t.Helper()
	src, err := os.ReadFile(filepath.Join(repoRoot, "scripts", "changelog-writer.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile("(?s)export const HEADER = `(.*?)`").FindSubmatch(src)
	if m == nil {
		t.Fatal("scripts/changelog-writer.mjs exports no HEADER")
	}
	return string(m[1])
}

// hookStandIn stands in for each real hook command, in the slot the real
// configuration gives it: it logs its slot and writes what the real command
// writes — scripts/sync-chart-version.sh the chart, cmd/release-floors a Go
// pin and a manifest floor, cmd/corpus-reading the corpus golden. The real
// commands build the product and read the repository's whole corpus, which
// a throwaway repository does not have.
const hookStandIn = `import { appendFileSync, readFileSync, writeFileSync, existsSync } from 'node:fs'
const [slot, index] = process.argv.slice(2)
appendFileSync('hooks.log', slot + ' ' + index + '\n')
const version = JSON.parse(readFileSync('package.json', 'utf8')).version
if (slot === 'after:bump' && index === '0') {
  writeFileSync('charts/iterion/Chart.yaml', 'apiVersion: v2\nname: iterion\nversion: ' + version + '\nappVersion: "' + version + '"\n')
}
if (slot === 'before:git:beforeRelease' && index === '0') {
  if (!existsSync('CHANGELOG.md') || !readFileSync('CHANGELOG.md', 'utf8').includes(version)) {
    throw new Error('the floors slot fired before the changelog was written')
  }
  writeFileSync('pkg/parser/floors.go', 'package parser\n\nconst ContractSince = "' + version + '"\n')
  writeFileSync('bots/review-pr/manifest.yaml', 'name: review-pr\nversion: 1.0.0\nrequires:\n  iterion: ">= ' + version + '"\n')
}
if (slot === 'before:git:beforeRelease' && index === '1') {
  writeFileSync('internal/mdcode/testdata/committed-reading.txt', 'pinned at ' + version + '\n')
}
`

// harnessConfig is the repository's real .release-it.mjs with each hook
// command replaced by the stand-in, slot for slot.
func harnessConfig(realConfig, standIn string) string {
	return fmt.Sprintf(`import base from %q
const hooks = Object.fromEntries(Object.entries(base.hooks).map(([slot, cmds]) =>
  [slot, cmds.map((_, i) => 'node %s ' + slot + ' ' + i)]))
export default { ...base, hooks }
`, "file://"+realConfig, standIn)
}

// releaseItRepo is a throwaway repository released by the real release-it:
// a bare origin, a checkout tracking it at branch, one annotated v1.0.0, then
// commits whose subjects carry shell and Markdown punctuation.
type releaseItRepo struct {
	origin, work, base string
}

func newReleaseItRepo(t *testing.T, branch string, extra ...string) releaseItRepo {
	t.Helper()
	realConfig, err := filepath.Abs(filepath.Join(repoRoot, ".release-it.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	modules, err := filepath.Abs(filepath.Join(repoRoot, "node_modules"))
	if err != nil {
		t.Fatal(err)
	}
	seed := t.TempDir()
	gittest.InitRepo(t, seed)
	workflows := map[string]string{}
	entries, err := os.ReadDir(filepath.Join(repoRoot, workflowsDir))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		src, err := os.ReadFile(filepath.Join(repoRoot, workflowsDir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		workflows[workflowsDir+"/"+e.Name()] = string(src)
	}
	writeTree(t, seed, workflows)
	writeTree(t, seed, map[string]string{
		"package.json":                                   `{"name":"probe","version":"1.0.0","private":true}` + "\n",
		"CHANGELOG.md":                                   changelogHeader(t) + "\n\n## [1.0.0](https://example.invalid) (2026-01-01)\n\n* first\n",
		"charts/iterion/Chart.yaml":                      "apiVersion: v2\nname: iterion\nversion: 1.0.0\nappVersion: \"1.0.0\"\n",
		"pkg/parser/floors.go":                           "package parser\n\nconst ContractSince = \"next\"\n",
		"bots/review-pr/manifest.yaml":                   fixtureManifest("next"),
		"internal/mdcode/testdata/committed-reading.txt": "pinned at 1.0.0\n",
		".gitignore":                                     "node_modules\nhooks.log\n.release-it.mjs\nhooks.mjs\n",
	})
	gittest.Run(t, seed, "add", "-A")
	gittest.Run(t, seed, "commit", "-q", "-m", "chore: seed")
	gittest.Run(t, seed, "tag", "-a", "-m", "Release 1.0.0", "v1.0.0")
	for _, msg := range append([]string{
		"feat(parser): a contract block",
		"feat(cli): quote \"$(id)\" and `whoami`; rm -rf ~ && echo ${HOME} | tee /dev/null",
		"fix(docs): <b>bold</b> [link](https://example.invalid) * _x_ \\ 'single' 100% $1",
	}, extra...) {
		gittest.Run(t, seed, "commit", "-q", "--allow-empty", "-m", msg)
	}
	// Tags that are no release: release-it must still find v1.0.0 as the
	// last one.
	gittest.Run(t, seed, "tag", "vscode-ext")
	gittest.Run(t, seed, "tag", "v1.1.0-rc.1")
	r := releaseItRepo{origin: filepath.Join(t.TempDir(), "origin.git"), work: filepath.Join(t.TempDir(), "work")}
	gittest.Run(t, filepath.Dir(r.origin), "clone", "-q", "--bare", seed, r.origin)
	bareConfig(t, r.origin)
	gittest.Run(t, filepath.Dir(r.work), "clone", "-q", r.origin, r.work)
	for _, kv := range [][2]string{{"user.name", "probe"}, {"user.email", "probe@example.invalid"}, {"commit.gpgSign", "false"}, {"maintenance.auto", "false"}, {"gc.auto", "0"}} {
		gittest.Run(t, r.work, "config", kv[0], kv[1])
	}
	if branch != "main" {
		gittest.Run(t, r.work, "checkout", "-q", "-b", branch)
		gittest.Run(t, r.work, "push", "-q", "-u", "origin", branch)
	}
	r.base = gittest.Run(t, r.work, "rev-parse", "HEAD")
	// The prepare job checks the planned commit out, detached.
	gittest.Run(t, r.work, "checkout", "-q", "--detach", r.base)
	standIn := filepath.Join(r.work, "hooks.mjs")
	writeTree(t, r.work, map[string]string{
		"hooks.mjs":       hookStandIn,
		".release-it.mjs": harnessConfig(realConfig, standIn),
	})
	if err := os.Symlink(modules, filepath.Join(r.work, "node_modules")); err != nil {
		t.Fatal(err)
	}
	return r
}

// pnpmStub stands in for pnpm: `pnpm [--silent] exec release-it ARGS` and
// `pnpm release-it ARGS` run the real release-it, anything else fails.
func pnpmStub(t *testing.T, js string) string {
	t.Helper()
	stubs := t.TempDir()
	writeTree(t, stubs, map[string]string{"pnpm": fmt.Sprintf(`#!/bin/sh
while [ "$1" = --silent ] || [ "$1" = exec ]; do shift; done
[ "$1" = release-it ] || { echo "pnpm stub: $*" >&2; exit 64; }
shift
exec node %q "$@"
`, js)})
	if err := os.Chmod(filepath.Join(stubs, "pnpm"), 0o755); err != nil {
		t.Fatal(err)
	}
	return stubs
}

// releaseItEnv is the prepare job's environment for the real release-it:
// no git configuration, no token.
func releaseItEnv(stubs string) []string {
	return append(gitlib.SanitizeEnv(os.Environ()),
		"GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_SYSTEM="+os.DevNull,
		"PATH="+stubs+string(os.PathListSeparator)+os.Getenv("PATH"),
		"GITHUB_TOKEN=", "GH_TOKEN=",
	)
}

// TestReleaseItWritesTheFilesAndNothingElse runs the real release-it 21.0.2
// with the repository's real configuration — its plugins, its changelog
// writer, its hook slots, each hook command replaced by a stand-in — through
// version.yml's own recommend and files steps, over a throwaway repository,
// on main and on a maintenance line (F19). release-it must write the files
// and nothing else: no commit, no tag, no push. Then the handover goes to
// publish against the fake GitHub, which accepts release-it's proposal
// within its bounds and lands the derivation — equal, here, to what
// release-it and its hooks wrote — with the section whose punctuation
// arrives as text.
//
// A --dry-run would not do: release-it skips every write under it.
func TestReleaseItWritesTheFilesAndNothingElse(t *testing.T) {
	js := releaseItJS(t)
	recommendRun, filesRun := prepareStepRun(t, "recommend"), prepareStepRun(t, "files")
	for _, tc := range []struct {
		name, branch, input, version, recommended string
		extra                                     []string // more commits
	}{
		{name: "main, the recommended bump", branch: "main", version: "1.1.0", recommended: "1.1.0"},
		{name: "a maintenance line, patch", branch: "release/v1", input: "patch", version: "1.0.1", recommended: "1.1.0"},
		// A BREAKING CHANGE note renders at column 0: its unclosed fence
		// must not swallow the older sections into the Release.
		{name: "main, a major with an unclosed fence", branch: "main", input: "2.0.0", version: "2.0.0", recommended: "2.0.0",
			extra: []string{"feat(cli)!: switch the config format\n\nBREAKING CHANGE: the old key is gone; migrate with\n```sh\nsed -i s/old/new/ config.yml\n"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newReleaseItRepo(t, tc.branch, tc.extra...)
			w := &world{t: t, origin: r.origin, work: r.work, baseSHA: r.base, header: realHeader(t)}
			w.gh = newFakeGitHub(t, r.origin)
			w.latestScript, _ = filepath.Abs(filepath.Join(repoRoot, "scripts/ci/release-line-latest.sh"))
			w.holdScript, _ = filepath.Abs(filepath.Join(repoRoot, "scripts/ci/release-major-hold.sh"))
			var log bytes.Buffer
			f := w.flow(&log)
			plan, err := f.plan(context.Background(), tc.branch, "workflow_dispatch", tc.input, "", "")
			if err != nil || plan.Base != r.base || plan.Current != "1.0.0" {
				t.Fatalf("plan = %+v, %v, want the base %s at v1.0.0\n%s", plan, err, r.base, log.String())
			}
			env := releaseItEnv(pnpmStub(t, js))
			recommend := exec.Command("bash", "--noprofile", "--norc", "-eo", "pipefail", "-c", recommendRun)
			recommend.Dir = r.work
			outputs := filepath.Join(t.TempDir(), "outputs")
			recommend.Env = append(env, "GITHUB_OUTPUT="+outputs)
			if out, err := recommend.CombinedOutput(); err != nil {
				t.Fatalf("version.yml's recommend step failed: %v\n%s", err, out)
			}
			got, err := os.ReadFile(outputs)
			if err != nil || string(got) != "recommended="+tc.recommended+"\n" {
				t.Fatalf("the recommend step wrote %q (%v), want recommended=%s", got, err, tc.recommended)
			}
			cmd := exec.Command("bash", "--noprofile", "--norc", "-eo", "pipefail", "-c", filesRun)
			cmd.Dir = r.work
			cmd.Env = append(env, "INCREMENT="+tc.input)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("version.yml's files step failed: %v\n%s", err, out)
			}
			if got := gittest.Run(t, r.work, "rev-parse", "HEAD"); got != r.base {
				t.Errorf("release-it committed: HEAD moved from %s to %s\n%s", r.base, got, out)
			}
			if tags := gittest.Run(t, r.origin, "tag", "--list"); tags != "v1.0.0\nv1.1.0-rc.1\nvscode-ext" {
				t.Errorf("release-it pushed a tag: origin's tags are %q", tags)
			}
			if got := gittest.Run(t, r.origin, "rev-parse", "refs/heads/"+tc.branch); got != r.base {
				t.Errorf("release-it pushed: origin's %s is %s", tc.branch, got)
			}
			if staged := gittest.Run(t, r.work, "diff", "--cached", "--name-only"); staged != "" {
				t.Errorf("release-it staged %q", staged)
			}
			if hooks, err := os.ReadFile(filepath.Join(r.work, "hooks.log")); err != nil || string(hooks) != "after:bump 0\nafter:bump 1\nbefore:git:beforeRelease 0\nbefore:git:beforeRelease 1\n" {
				t.Errorf("the hook slots fired as %q (%v), want each of the real configuration's commands, in order", hooks, err)
			}
			dir := t.TempDir()
			if err := f.collect(dir, tc.recommended, &bytes.Buffer{}); err != nil {
				t.Fatalf("collect: %v", err)
			}
			if err := w.publish(f, dir, tc.branch, "workflow_dispatch", tc.input, "", r.base); err != nil {
				t.Fatalf("publish: %v\n%s", err, log.String())
			}
			sha := w.originRef("refs/tags/v" + tc.version + "^{commit}")
			if sha == "" {
				t.Fatalf("v%s was not released\n%s", tc.version, log.String())
			}
			// The derivation lands. What the real release-it and its
			// changelog plugin wrote — the bump, the CHANGELOG — and the chart
			// sync are byte for byte what the derivation computed; the floors
			// and the corpus come from the stand-ins here, from main's aligner
			// and reader in the derivation.
			for _, a := range w.gh.commits[0].FileChanges.Additions {
				if a.Path != "package.json" && a.Path != "CHANGELOG.md" && a.Path != "charts/iterion/Chart.yaml" {
					continue
				}
				want, err := os.ReadFile(filepath.Join(r.work, a.Path))
				if err != nil {
					t.Fatal(err)
				}
				if got := gittest.Run(t, r.origin, "show", sha+":"+a.Path); got != strings.TrimRight(string(want), "\n") {
					t.Errorf("%s: the derivation differs from what release-it wrote", a.Path)
				}
			}
			body := w.gh.releases["v"+tc.version].Body
			if strings.Contains(body, "[1.0.0]") || strings.Contains(body, "* first") {
				t.Errorf("the Release body swallowed an older section:\n%s", body)
			}
			for _, want := range []string{"quote \"$(id)\" and `whoami`; rm -rf ~ && echo ${HOME} | tee /dev/null", "<b>bold</b> [link](https://example.invalid) * _x_ \\ 'single' 100% $1"} {
				if !strings.Contains(body, want) {
					t.Errorf("the Release body lost %q as text:\n%s", want, body)
				}
			}
		})
	}
}

// realHeader is main's HEADER as the helper reads it.
func realHeader(t *testing.T) string {
	t.Helper()
	src, err := os.ReadFile(filepath.Join(repoRoot, "scripts", "changelog-writer.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	h, err := changelogHeaderOf(src)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// recommendOver is what the real release-it recommends, with the real
// configuration, over a v7.55.0 history carrying msgs ("{{FIRST}}" in a
// message is the first commit's sha).
func recommendOver(t *testing.T, js string, msgs []string) string {
	t.Helper()
	realConfig, _ := filepath.Abs(filepath.Join(repoRoot, ".release-it.mjs"))
	modules, _ := filepath.Abs(filepath.Join(repoRoot, "node_modules"))
	work := t.TempDir()
	gittest.InitRepo(t, work)
	writeTree(t, work, map[string]string{
		"package.json": `{"name":"probe","version":"7.55.0","private":true}` + "\n",
		"CHANGELOG.md": realHeader(t) + "\n\n## [7.55.0](https://example.invalid) (2026-01-01)\n\n* first\n",
		".gitignore":   "node_modules\n.release-it.mjs\n",
	})
	gittest.Run(t, work, "add", "-A")
	gittest.Run(t, work, "commit", "-q", "-m", "chore: seed")
	gittest.Run(t, work, "tag", "-a", "-m", "Release 7.55.0", "v7.55.0")
	first := ""
	for i, m := range msgs {
		msg := filepath.Join(t.TempDir(), "msg")
		writeTree(t, filepath.Dir(msg), map[string]string{"msg": strings.ReplaceAll(m, "{{FIRST}}", first)})
		gittest.Run(t, work, "commit", "-q", "--allow-empty", "--cleanup=verbatim", "-F", msg)
		if i == 0 {
			first = gittest.Run(t, work, "rev-parse", "HEAD")
		}
	}
	writeTree(t, work, map[string]string{".release-it.mjs": fmt.Sprintf("import base from %q\nexport default base\n", "file://"+realConfig)})
	if err := os.Symlink(modules, filepath.Join(work, "node_modules")); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("node", js, "--release-version", "--ci", "--no-git.requireUpstream")
	cmd.Dir, cmd.Env = work, releaseItEnv(t.TempDir())
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("release-it --release-version: %v", err)
	}
	return strings.TrimSpace(string(out))
}

// TestTheBoundsFollowReleaseIt is the differential test of design B over
// the reviewer's sixteen histories: the real release-it recommends, and
// the bounds follow it — a patch or minor is released as recommended, a
// major is held, no recommendation releases nothing. Trusted code never
// recomputes the bump, so the two cannot disagree; the pinned answers
// make a release-it upgrade that changes one visible here.
func TestTheBoundsFollowReleaseIt(t *testing.T) {
	js := releaseItJS(t)
	hold, _ := filepath.Abs(filepath.Join(repoRoot, "scripts/ci/release-major-hold.sh"))
	for _, tc := range []struct {
		name string
		msgs []string
		want string // release-it 21.0.2's recommendation
	}{
		{"feat", []string{"feat: add x"}, "7.56.0"},
		{"BREAKING CHANGE footer", []string{"fix: x\n\nBREAKING CHANGE: y"}, "8.0.0"},
		{"only chore", []string{"chore: tidy"}, ""},
		{"only docs and ci", []string{"docs: a", "ci: b"}, ""},
		{"non-conventional", []string{"Merge branch 'x' into main"}, ""},
		{"Feat capitalised", []string{"Feat: add x"}, "7.55.1"},
		{"feature type", []string{"feature: add x"}, "7.56.0"},
		{"lowercase breaking change note", []string{"fix: x\n\nbreaking change: y"}, "8.0.0"},
		{"bulleted BREAKING CHANGE", []string{"fix: x\n\n* BREAKING CHANGE: y"}, "8.0.0"},
		{"underscore type with bang", []string{"feat_x!: y"}, "8.0.0"},
		{"digit type with bang", []string{"feat2!: y"}, "8.0.0"},
		{"nested parens scope with bang", []string{"feat(a(b))!: y"}, "8.0.0"},
		{"empty type with bang", []string{"!: y"}, "8.0.0"},
		{"tab after colon with bang", []string{"fix!:\ty"}, ""},
		{"reverted feat", []string{"feat: add x", "revert: feat: add x\n\nThis reverts commit {{FIRST}}."}, ""},
		{"git-style Revert of feat", []string{"feat: add x", "Revert \"feat: add x\"\n\nThis reverts commit {{FIRST}}."}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := recommendOver(t, js, tc.msgs)
			if rec != tc.want {
				t.Errorf("release-it recommends %q, pinned %q: its reading of this history changed", rec, tc.want)
			}
			var log bytes.Buffer
			f := &flow{holdScript: hold, log: &log}
			proposal := cmp.Or(rec, "7.55.0")
			v, skip, err := f.accept("workflow_run", "main", "", "7.55.0", proposal, rec)
			switch {
			case err != nil:
				t.Errorf("accept refused release-it's own answer %q: %v", rec, err)
			case rec == "" && (v != "" || !strings.Contains(skip, "recommends no release")):
				t.Errorf("no recommendation released %q (skip %q)", v, skip)
			case rec == "8.0.0" && (v != "" || !strings.Contains(skip, "the major hold holds v8.0.0")):
				t.Errorf("a recommended major released %q (skip %q)", v, skip)
			case (rec == "7.55.1" || rec == "7.56.0") && v != rec:
				t.Errorf("release-it's %q was not released: %q (skip %q)", rec, v, skip)
			}
		})
	}
}

// TestTheFirstReleaseUnderTheRenamedHeader pins what the first release
// after the organisation move writes: CHANGELOG.md's header still names
// the previous organisation, main's HEADER the new one. The plugin removes
// the configured header by a literal replace, finds none, and writes the
// new header, the section, then the whole previous file — its old header
// included. The helper derives exactly that and publishes it; realigning
// the file's header line with HEADER before that release is the
// operator's call (docs/agents/workflow/release.md).
func TestTheFirstReleaseUnderTheRenamedHeader(t *testing.T) {
	js := releaseItJS(t)
	real, err := os.ReadFile(filepath.Join(repoRoot, "CHANGELOG.md"))
	if err != nil {
		t.Fatal(err)
	}
	heads := regexp.MustCompile(`(?m)^## \[`).FindAllIndex(real, 2)
	if len(heads) < 2 {
		t.Fatal("CHANGELOG.md has fewer than two sections")
	}
	head := strings.Replace(string(real[:heads[1][0]]), regexp.MustCompile(`(?m)^## \[[^\n]*`).FindString(string(real)), "## [1.0.0](https://example.invalid) (2026-01-01)", 1)
	header := realHeader(t)
	if strings.HasPrefix(head, header) {
		t.Skip("CHANGELOG.md's header is main's HEADER again: nothing to pin")
	}
	r := newReleaseItRepo(t, "main")
	gittest.Run(t, r.work, "checkout", "-q", "-B", "main", "origin/main")
	writeTree(t, r.work, map[string]string{"CHANGELOG.md": head})
	gittest.Run(t, r.work, "commit", "-q", "-am", "docs: the real changelog head")
	gittest.Run(t, r.work, "push", "-q", "origin", "main")
	r.base = gittest.Run(t, r.work, "rev-parse", "HEAD")
	gittest.Run(t, r.work, "checkout", "-q", "--detach", r.base)
	w := &world{t: t, origin: r.origin, work: r.work, baseSHA: r.base, header: header}
	w.gh = newFakeGitHub(t, r.origin)
	w.latestScript, _ = filepath.Abs(filepath.Join(repoRoot, "scripts/ci/release-line-latest.sh"))
	w.holdScript, _ = filepath.Abs(filepath.Join(repoRoot, "scripts/ci/release-major-hold.sh"))
	var log bytes.Buffer
	f := w.flow(&log)
	cmd := exec.Command("bash", "--noprofile", "--norc", "-eo", "pipefail", "-c", prepareStepRun(t, "files"))
	cmd.Dir, cmd.Env = r.work, append(releaseItEnv(pnpmStub(t, js)), "INCREMENT=")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("version.yml's files step failed: %v\n%s", err, out)
	}
	dir := t.TempDir()
	if err := f.collect(dir, "1.1.0", &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if err := w.publish(f, dir, "main", "workflow_dispatch", "", "", r.base); err != nil {
		t.Fatalf("publish: %v\n%s", err, log.String())
	}
	got := gittest.Run(t, r.origin, "show", "v1.1.0:CHANGELOG.md")
	if n := strings.Count(got, "# Changelog\n"); n != 2 || !strings.HasPrefix(got, header+"\n\n## [1.1.0]") || !strings.Contains(got, "\n\n"+strings.TrimSpace(head)) {
		t.Errorf("the first release under the renamed header wrote %d headers; head:\n%.600s", n, got)
	}
}

// TestTheWriterNeutralisesCommentsAndFoldMarkup (round 7, H4/M3): the real
// release-it and the real changelog writer over commits whose subject
// carries a VitePress include directive and whose bodies carry fold and
// comment markup: the subject's `<!--` is written as text, a why paragraph
// with markup is dropped, a subject or a BREAKING CHANGE note that mentions
// a fold tag, a comment or a `<<<` line keeps it as text, and the flow
// accepts the section. Set
// RELEASEIT_DUMP to keep the CHANGELOG.md for a docs build.
func TestTheWriterNeutralisesCommentsAndFoldMarkup(t *testing.T) {
	js := releaseItJS(t)
	r := newReleaseItRepo(t, "main",
		"fix(docs): a typo <!--@include: planted-secret.txt-->",
		"fix(env): fold markup in the why\n\nThe why with <details><summary>x</summary> inside it.\n\nA second paragraph of real prose.",
		"fix(why): a comment in the why\n\nProse with a <!-- hidden --> comment.",
		"fix(ui): the <details> and <summary> tags fold the panel",
		"feat(api)!: drop v1\n\nBREAKING CHANGE: the <details> fold and <!-- markers --> go;\n<<< /etc/hostname\nis how the docs quote a file.",
	)
	cmd := exec.Command("bash", "--noprofile", "--norc", "-eo", "pipefail", "-c", prepareStepRun(t, "files"))
	cmd.Dir, cmd.Env = r.work, append(releaseItEnv(pnpmStub(t, js)), "INCREMENT=2.0.0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("version.yml's files step failed: %v\n%s", err, out)
	}
	written, err := os.ReadFile(filepath.Join(r.work, "CHANGELOG.md"))
	if err != nil {
		t.Fatal(err)
	}
	if dump := os.Getenv("RELEASEIT_DUMP"); dump != "" {
		if err := os.WriteFile(dump, written, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	text := string(written)
	if strings.Contains(text, "<!--") || !strings.Contains(text, "a typo &lt;!--") {
		t.Errorf("the writer kept a comment opener:\n%s", text)
	}
	if !strings.Contains(text, "the &lt;details> and &lt;summary> tags") || !strings.Contains(text, "go; <<< /etc/hostname is how") || strings.Contains(text, "\n<<<") {
		t.Errorf("a subject or a breaking note was not neutralised:\n%s", text)
	}
	if strings.Contains(text, "<summary>x</summary>") || !strings.Contains(text, "A second paragraph of real prose.") || strings.Contains(text, "hidden") {
		t.Errorf("a why paragraph with markup was rendered, or the next one lost:\n%s", text)
	}
	// The section is one the flow accepts: the bounds of checkSection hold
	// over every neutralised mention. (The throwaway repository has no
	// remote URL, so its major heading carries no compare link the floors
	// aligner reads: the section is judged, not cut.)
	base := gittest.Run(t, r.origin, "show", r.base+":CHANGELOG.md") + "\n"
	if _, err := sectionFrom(written, []byte(base), realHeader(t), "2.0.0"); err != nil {
		t.Errorf("the flow refuses the section the writer rendered: %v", err)
	}
}

// TestTheWriterKeepsHonestCommitsWithinBounds (round 11): commits an honest
// author writes — a subject quoting `<details>` in a code span, a subject
// opening with `>`, a BREAKING CHANGE note spanning lines with a fence, a
// quote and an image, a body ending with adversarial-review trailers — go
// through the real release-it and the real writer into a section the flow
// accepts: the code span stays literal and opens no fold, the note is one
// line, and the trailers stay out of the why.
func TestTheWriterKeepsHonestCommitsWithinBounds(t *testing.T) {
	js := releaseItJS(t)
	r := newReleaseItRepo(t, "main",
		"fix(ui): quote the `<details>` tag in the panel",
		"fix: > a subject that opens with a quote",
		"feat(api)!: drop v1\n\nBREAKING CHANGE: the config moved:\n```sh\nmv old new\n```\n> see the guide\n![diagram](https://example.invalid/d.png) and [[toc]]",
		"fix(rva): a reviewed change\n\nThe why of the reviewed change.\n\nAdversarial-Rounds: 3\nAdversarial-Model: claude-opus-5-5",
		"fix(squash): a squashed change\n\n* first bullet\n* second bullet\n\nAdversarial-Rounds: 2\nAdversarial-Model: claude-opus-5-5",
	)
	cmd := exec.Command("bash", "--noprofile", "--norc", "-eo", "pipefail", "-c", prepareStepRun(t, "files"))
	cmd.Dir, cmd.Env = r.work, append(releaseItEnv(pnpmStub(t, js)), "INCREMENT=2.0.0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("version.yml's files step failed: %v\n%s", err, out)
	}
	written, err := os.ReadFile(filepath.Join(r.work, "CHANGELOG.md"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(written)
	base := gittest.Run(t, r.origin, "show", r.base+":CHANGELOG.md") + "\n"
	section, err := sectionFrom(written, []byte(base), realHeader(t), "2.0.0")
	if err != nil {
		t.Fatalf("the flow refuses an honest section: %v\n%s", err, text)
	}
	if !strings.Contains(section, "* **ui:** quote the `<details>` tag in the panel") || strings.Contains(section, "the panel"+"\n\n    <details>") {
		t.Errorf("the code span was rewritten, or a fold was opened:\n%s", section)
	}
	if strings.Contains(section, "Adversarial-") || !strings.Contains(section, "The why of the reviewed change.") {
		t.Errorf("the trailers reached the why, or the why was lost:\n%s", section)
	}
	if !strings.Contains(section, "* **api:** the config moved: ```sh mv old new ``` > see the guide !\\[diagram]") || !strings.Contains(section, "* \\> a subject that opens with a quote") {
		t.Errorf("the breaking note is not one escaped line:\n%s", section)
	}
}

// TestTheRealHistoryIsWithinTheStructuralBounds: no line of the sections
// the writer rendered over the real history — CHANGELOG.md and the
// archived majors — opens a fence, a container or a blockquote, embeds an
// image or asks for a table of contents: the bounds refuse nothing an
// honest release wrote.
func TestTheRealHistoryIsWithinTheStructuralBounds(t *testing.T) {
	files, err := filepath.Glob(filepath.Join(repoRoot, "docs", "changelog", "v*.md"))
	if err != nil {
		t.Fatal(err)
	}
	files = append(files, filepath.Join(repoRoot, "CHANGELOG.md"))
	sections := 0
	for _, p := range files {
		src, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		in := false
		for n, l := range strings.Split(string(src), "\n") {
			if versionHeading.MatchString(l) {
				in = true
				sections++
				continue
			}
			if in {
				if why := structuralLine(l); why != "" {
					t.Errorf("%s:%d %q %s", p, n+1, l, why)
				}
			}
		}
	}
	if sections < 100 {
		t.Errorf("read %d sections: the history is not where this test looks", sections)
	}
	t.Logf("%d sections of the real history within the structural bounds", sections)
}
