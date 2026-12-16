package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
		i := strings.Index(string(src), "run: "+refJobRun+"\n")
		if i < 0 {
			t.Errorf("%s's ref job does not run the frozen command line %q", wf, refJobRun)
			continue
		}
		step := string(src[max(0, i-400):i])
		for _, env := range []string{"GH_TOKEN: ${{ github.token }}", "REF: ${{ github.ref }}"} {
			if !strings.Contains(step, env) {
				t.Errorf("%s's ref step does not set %q, which the frozen line reads", wf, env)
			}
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
	// The step's env and the runner's own variables are all the helper gets.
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
