package main

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// refJobRun is the step the ref jobs of release.yml and desktop-release.yml
// run, frozen in every tag they ship with: a re-run of release.yml, or a
// dispatch of desktop-release.yml, on an older tag runs that tag's workflow,
// which checks out main and calls main's helper with this command line. Main
// accepts it for as long as such a tag may be published; changing it here
// is changing a contract older tags cannot follow (#4402, round 2).
const refJobRun = `go run -mod=vendor ./scripts/ci/releaseflow verify-tag -ref "$REF" -sha "$GITHUB_SHA" -hold-script scripts/ci/release-major-hold.sh >> "$GITHUB_OUTPUT"`

// TestTheRefJobsCommandLineIsAContract: both ref jobs run refJobRun word for
// word, the package and the hold script it names exist, and main's run()
// takes its arguments to the API client.
//
// Mutations seen red: the verify-tag flag hold-script renamed; the hold
// script's path moved; desktop-release.yml's step reworded; the token read
// from another variable than GH_TOKEN.
func TestTheRefJobsCommandLineIsAContract(t *testing.T) {
	for _, wf := range []string{"release.yml", "desktop-release.yml"} {
		src, err := os.ReadFile(filepath.Join(repoRoot, workflowsDir, wf))
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			Jobs map[string]struct {
				Steps []struct {
					Run string            `yaml:"run"`
					Env map[string]string `yaml:"env"`
				} `yaml:"steps"`
			} `yaml:"jobs"`
		}
		if err := yaml.Unmarshal(src, &doc); err != nil {
			t.Fatalf("%s: %v", wf, err)
		}
		var env map[string]string
		found := 0
		for _, step := range doc.Jobs["ref"].Steps {
			if step.Run == refJobRun {
				env = step.Env
				found++
			}
		}
		if found != 1 {
			t.Errorf("%s's ref job runs the frozen command line %q in %d steps, want exactly one", wf, refJobRun, found)
			continue
		}
		if want := map[string]string{"GH_TOKEN": "${{ github.token }}", "REF": "${{ github.ref }}"}; !maps.Equal(env, want) {
			t.Errorf("%s's ref step sets %v, but the frozen line reads exactly %v", wf, env, want)
		}
	}
	command, _, _ := strings.Cut(refJobRun, " >> ")
	words := strings.Fields(command)
	if len(words) < 5 || words[0] != "go" || words[1] != "run" || words[3] != "./scripts/ci/releaseflow" {
		t.Fatalf("the frozen command line is not `go run <flags> ./scripts/ci/releaseflow <args>`: %q", words)
	}
	args := words[4:]
	sha := strings.Repeat("a", 40)
	for i, a := range args {
		switch a {
		case `"$REF"`:
			args[i] = "refs/tags/v1.0.0"
		case `"$GITHUB_SHA"`:
			args[i] = sha
		}
		if i > 0 && args[i-1] == "-hold-script" {
			if _, err := os.Stat(filepath.Join(repoRoot, a)); err != nil {
				t.Errorf("the hold script the frozen line names: %v", err)
			}
		}
	}
	if _, err := os.Stat(filepath.Join(repoRoot, "scripts", "ci", "releaseflow", "main.go")); err != nil {
		t.Errorf("the package the frozen line runs: %v", err)
	}
	// The step's env and the runner's own variables are all the helper gets:
	// nothing of this process's environment leaks in.
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		t.Setenv(k, "")
		if err := os.Unsetenv(k); err != nil {
			t.Fatal(err)
		}
	}
	for k, v := range map[string]string{"GH_TOKEN": "a-token", "GITHUB_API_URL": "https://api.github.com", "GITHUB_GRAPHQL_URL": "https://api.github.com/graphql", "GITHUB_SERVER_URL": "https://github.com", "GITHUB_REPOSITORY": "iterion-cloud/iterion"} {
		t.Setenv(k, v)
	}
	if _, _, err := newGitHub(); err != nil {
		t.Errorf("main's helper does not build its client from the frozen job's environment: %v", err)
	}
	reached := errors.New("reached the API client")
	restore := newGitHub
	t.Cleanup(func() { newGitHub = restore })
	newGitHub = func() (*client, repo, error) { return nil, repo{}, reached }
	var stderr bytes.Buffer
	if err := run(context.Background(), args, &bytes.Buffer{}, &stderr); !errors.Is(err, reached) {
		t.Fatalf("main's run() refuses the frozen arguments %q: %v\n%s", args, err, stderr.String())
	}
}
