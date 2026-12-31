package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/iterion-cloud/iterion/internal/gittest"
)

// workflowHelperCalls returns, by step id, the helper's argument list as the
// workflow's own run text writes it: version.yml runs the built binary,
// release.yml `go run` of the package.
func workflowHelperCalls(t *testing.T, file string) map[string]string {
	t.Helper()
	src, err := os.ReadFile(filepath.Join(repoRoot, workflowsDir, file))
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
	call := regexp.MustCompile(`(?m)(?:"\$\{RUNNER_TEMP\}/release-guards/releaseflow"|go run -mod=vendor \./scripts/ci/releaseflow) ([^\n]*)$`)
	calls := map[string]string{}
	for _, job := range wf.Jobs {
		for _, st := range job.Steps {
			if m := call.FindStringSubmatch(st.Run); m != nil {
				args := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(m[1]), `>> "$GITHUB_OUTPUT"`))
				// Jobs may share a step id (publish's and reconcile-tag's
				// `helper` both build the helper): one id, one call, so
				// the steps must agree.
				if prev, seen := calls[st.ID]; seen && prev != args {
					t.Fatalf("%s runs the helper as %q and %q under the step id %q: one id, one call", file, prev, args, st.ID)
				}
				calls[st.ID] = args
			}
		}
	}
	return calls
}

// shellWords splits one argument list the way the step's shell does for
// these shapes — words, double quotes, $VAR and ${VAR} from env — and fails
// on anything else.
func shellWords(t *testing.T, line string, env map[string]string) []string {
	t.Helper()
	expand := func(s string) string {
		return regexp.MustCompile(`\$\{?([A-Za-z_][A-Za-z0-9_]*)\}?`).ReplaceAllStringFunc(s, func(v string) string {
			name := strings.Trim(v, "${}")
			val, ok := env[name]
			if !ok {
				t.Fatalf("the workflow passes $%s, which this test does not provide", name)
			}
			return val
		})
	}
	var words []string
	for _, w := range regexp.MustCompile(`"[^"]*"|\S+`).FindAllString(line, -1) {
		words = append(words, expand(strings.Trim(w, `"`)))
	}
	return words
}

// TestTheWorkflowsCallTheHelperItKnows drives run() — flags, environment,
// subcommands — with the argument lists the workflows' own run steps write,
// through a whole release against the fake GitHub, landed by the sign job or,
// without its key, by the operator, before the gate of its binaries: a renamed
// flag, a dropped one or a subcommand the workflow names and the helper does
// not is red here (S3-M3).
//
// Mutation seen red: `-hold-script` renamed `-hold` in main.go.
func TestTheWorkflowsCallTheHelperItKnows(t *testing.T) {
	t.Run("signed by the sign job", func(t *testing.T) { releaseByTheWorkflows(t, true) })
	t.Run("signed by the operator", func(t *testing.T) { releaseByTheWorkflows(t, false) })
}

func releaseByTheWorkflows(t *testing.T, signs bool) {
	w := newSigningWorld(t)
	w.prepare("1.1.0", punctuated, nil)
	version := workflowHelperCalls(t, "version.yml")
	release := workflowHelperCalls(t, "release.yml")
	desktop := workflowHelperCalls(t, "desktop-release.yml")
	// The helper runs from main's checkout, which carries the changelog
	// writer it reads the header from.
	hold, err := os.ReadFile(w.holdScript)
	if err != nil {
		t.Fatal(err)
	}
	writeTree(t, w.work, map[string]string{"scripts/changelog-writer.mjs": "export const HEADER = `" + fixtureHeader + "`\n", "scripts/ci/release-major-hold.sh": string(hold)})
	t.Setenv("GITHUB_RUN_ID", fakeRunID)
	t.Chdir(w.work)
	var log bytes.Buffer
	restore, restoreCommitter := newGitHub, newCommitter
	newGitHub = func() (*client, repo, error) { return w.gh.client(), repo{dir: ".", env: w.flow(&log).git.env}, nil }
	committers := 0
	newCommitter = func() (*client, error) { committers++; return w.gh.appClient(), nil }
	floorsRegistry, corpusCut = fixtureFloors, fixtureCorpusCut
	t.Cleanup(func() { newGitHub, newCommitter, floorsRegistry, corpusCut = restore, restoreCommitter, nil, nil })
	runnerTemp := t.TempDir()
	for _, script := range []string{w.latestScript, w.holdScript} {
		src, err := os.ReadFile(script)
		if err != nil {
			t.Fatal(err)
		}
		writeTree(t, runnerTemp, map[string]string{"release-guards/" + filepath.Base(script): string(src)})
	}
	env := map[string]string{"RUNNER_TEMP": runnerTemp, "BRANCH": "main", "EVENT": "workflow_dispatch", "INPUT": "", "PROVEN": "", "GITHUB_OUTPUT": "unused", "RECOMMENDED": "1.1.0", "BASE": w.baseSHA}
	if release["ref"] != desktop["ref"] {
		t.Errorf("release.yml and desktop-release.yml gate differently: %q / %q", release["ref"], desktop["ref"])
	}
	for _, id := range []string{"reconcile", "plan", "collect", "intent", "publish", "sign"} {
		if version[id] == "" {
			t.Fatalf("version.yml's %s step calls no helper", id)
		}
	}
	step := func(args string, wantOut string) {
		t.Helper()
		var out bytes.Buffer
		words := shellWords(t, args, env)
		if err := run(context.Background(), words, &out, &log); err != nil {
			t.Fatalf("releaseflow %v: %v\n%s", words, err, log.String())
		}
		if wantOut != "" && out.String() != wantOut {
			t.Errorf("releaseflow %v printed %q, want %q", words, out.String(), wantOut)
		}
	}
	step(version["reconcile"], "tags=\nwaiting=\n")
	step(version["plan"], "base="+w.baseSHA+"\n")
	step(version["collect"], "version=1.1.0\n")
	step(version["intent"], "cut=true\n")
	recorded, err := os.ReadFile(filepath.Join(runnerTemp, "release-intent", intentFile))
	if err != nil {
		t.Fatal(err)
	}
	w.gh.addArtifact(fakeRunID, intentArtifact, intentFile, recorded)
	if committers != 0 {
		t.Errorf("%d subcommand(s) before publish asked for the release app's token: reconcile holds it in the reconcile-tag job alone, which sets RELEASE_COMMIT_TOKEN", committers)
	}
	step(version["publish"], "")
	if committers != 1 {
		t.Errorf("publish asked for the release app's token %d time(s), want once", committers)
	}
	// reconcile-tag, as its job runs it: it takes the release app's token
	// for the tags it writes, and without one it fails rather than defer
	// again and end green.
	step(version["finish"], "tags=\nwaiting=1.1.0\n")
	if committers != 2 {
		t.Errorf("reconcile-tag asked for the release app's token %d time(s) in all, want once more than publish", committers)
	}
	if refAt(w.world, "tags/v1.1.0") != "" || refAt(w.world, "heads/release-cut-v1.1.0") == "" {
		t.Fatalf("version.yml tagged v1.1.0 (%q), or its cut is gone (%q)\n%s", refAt(w.world, "tags/v1.1.0"), refAt(w.world, "heads/release-cut-v1.1.0"), log.String())
	}
	newCommitter = restoreCommitter
	t.Setenv("RELEASE_COMMIT_TOKEN", "")
	if err := run(context.Background(), shellWords(t, version["finish"], env), io.Discard, &log); err == nil || !strings.Contains(err.Error(), "RELEASE_COMMIT_TOKEN") {
		t.Errorf("reconcile-tag with an empty RELEASE_COMMIT_TOKEN: %v, want the missing token named", err)
	}
	t.Setenv("RELEASE_COMMIT_TOKEN", fakeAppToken)
	t.Setenv("TMPDIR", w.tmp)
	t.Setenv(releaseKeyEnv, "")
	if signs {
		t.Setenv(releaseKeyEnv, w.secret)
	}
	step(version["sign"], "")
	w.forgotten(t)
	if landed := refAt(w.world, "heads/main") != w.baseSHA; landed != signs {
		t.Fatalf("the sign job landed the cut: %v, want %v\n%s", landed, signs, log.String())
	}
	if !signs {
		// The operator lands it, with the arguments release-land.sh gives.
		w.atMain(t)
		t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
		newGitHub = func() (*client, repo, error) {
			return w.gh.clientWith(fakeOperatorToken), repo{dir: ".", env: append(gittest.Env(), "GNUPGHOME="+w.gnupg)}, nil
		}
		if err := run(context.Background(), []string{"land", "-latest-script", w.latestScript, "-hold-script", w.holdScript}, io.Discard, &log); err != nil {
			t.Fatalf("releaseflow land: %v\n%s", err, log.String())
		}
	}
	sha := w.originRef("refs/tags/v1.1.0^{commit}")
	if refAt(w.world, doneRef("1.1.0")) == "" {
		t.Fatalf("no done marker after the landing\n%s", log.String())
	}
	env["REF"], env["GITHUB_SHA"] = "refs/tags/v1.1.0", sha
	step(release["ref"], "version=1.1.0\n")
}
