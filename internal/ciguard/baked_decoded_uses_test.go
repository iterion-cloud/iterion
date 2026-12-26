package ciguard

import (
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// bakedUsesRef is an action reference the archive cache keys: owner/repo, an
// optional subpath, a 40-character commit sha.
var bakedUsesRef = regexp.MustCompile(`^([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+)(/[A-Za-z0-9_./-]+)?@([0-9a-f]{40})$`)

// bakedWorkflow is a workflow decoded into typed maps: a job id yaml.v3
// resolves to a bool (`true:`) is still read, as its text, where a
// map[string]any assertion would drop every job of the file. A job id that
// resolves to null (`~:`), a null `uses` and a null step are not read:
// GitHub refuses each (an empty job id, a step that neither runs nor uses).
type bakedWorkflow struct {
	Jobs map[string]struct {
		Uses  any `yaml:"uses"`
		Steps []struct {
			Uses any `yaml:"uses"`
		} `yaml:"steps"`
	} `yaml:"jobs"`
}

// TestEveryDecodedUsesIsBaked: every job call and step action of the
// workflow files, read from the decoded YAML whatever its spelling (a quoted
// key, the value on the next line, a flow mapping, an escape in a quoted
// scalar, a job id YAML reads as a bool), is a line of the manifest the
// generator writes, under the key the generator writes for it (owner/repo,
// sha, subpath). The generator reads
// plain `uses:` lines with awk, and TestTheRunnerImageBakesTheActionsTheWorkflowsAskFor
// judges the committed manifest by that generator's own output: a spelling it
// does not read kept a commit GitHub runs out of both, so another commit of
// an action — the image signer's cosign installer among them — passed with
// every guard green. A JOB calling another repository's reusable workflow
// (`.yml`/`.yaml`) is no action and is skipped, as the generator skips it; a
// STEP is always an action, so a step reference ending in `.yml` is refused:
// it names no directory holding an action.yml, and the generator keys no such
// path. Out of this guard: the actions a third-party composite action runs
// inside itself (the runner downloads them), and local actions, which
// TestNoReleaseShipsUnprobed refuses.
//
// Mutations seen red, each green under
// TestTheRunnerImageBakesTheActionsTheWorkflowsAskFor alone: in
// _sign-image.yml's sign job, the cosign installer at another commit under a
// quoted `"uses":` key, under `uses:` with the value on the next line, and in
// a flow-mapping step. An escaped `\x40` in a quoted value is refused by the
// generator itself. A job id `true` beside the quoted swap (every job of
// the file was dropped by a map[string]any assertion), and a step `uses`
// whose subpath ends in `.yml`, both green before.
func TestEveryDecodedUsesIsBaked(t *testing.T) {
	manifest, stderr, code := runScript(t, bakedManifestScript, workflowDir)
	if code != 0 {
		t.Fatalf("%s refused the workflows of this tree (exit %d): %s", bakedManifestScript, code, stderr)
	}
	keys := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(manifest), "\n") {
		keys[line] = true
	}
	if len(keys) < 10 {
		t.Fatalf("the generator wrote %d key(s): it read the wrong files, and this guard would hold nothing", len(keys))
	}
	paths, err := filepath.Glob(filepath.Join(workflowDir, "*.y*ml"))
	if err != nil || len(paths) < 10 {
		t.Fatalf("read %d workflows from %s (err %v): the guard would hold nothing", len(paths), workflowDir, err)
	}
	read := 0
	for _, path := range paths {
		name := filepath.Base(path)
		var wf bakedWorkflow
		if err := yamlSingle(mustRead(t, path), &wf); err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
		if len(wf.Jobs) == 0 {
			t.Fatalf("%s decodes to no job: this guard would read nothing of it", name)
		}
		for _, jobName := range slices.Sorted(maps.Keys(wf.Jobs)) {
			job := wf.Jobs[jobName]
			type use struct {
				where, ref string
				job        bool
			}
			var uses []use
			if job.Uses != nil {
				uses = append(uses, use{fmt.Sprintf("%s job %s", name, jobName), fmt.Sprint(job.Uses), true})
			}
			for i, st := range job.Steps {
				if st.Uses != nil {
					uses = append(uses, use{fmt.Sprintf("%s job %s step %d", name, jobName, i+1), fmt.Sprint(st.Uses), false})
				}
			}
			for _, u := range uses {
				read++
				if strings.HasPrefix(u.ref, "./") {
					continue
				}
				m := bakedUsesRef.FindStringSubmatch(u.ref)
				if m == nil {
					t.Errorf("%s uses %q, which the action cache cannot key: owner/repo[/path]@<40-character sha>", u.where, u.ref)
					continue
				}
				sub := "."
				if m[2] != "" {
					sub = strings.TrimPrefix(m[2], "/")
				}
				if u.job && (strings.HasSuffix(sub, ".yml") || strings.HasSuffix(sub, ".yaml")) {
					continue
				}
				if !u.job && (strings.HasSuffix(sub, ".yml") || strings.HasSuffix(sub, ".yaml")) {
					t.Errorf("%s uses %q, whose path ends in a workflow file: a step runs an action, the directory that holds its action.yml, and the generator keys no .yml path", u.where, u.ref)
					continue
				}
				if key := m[1] + " " + m[3] + " " + sub; !keys[key] {
					t.Errorf("%s uses %q, which %s does not harvest (no line %q): write it as a plain `uses: %s` line, the spelling the generator reads, so the manifest and its guard see the commit GitHub runs", u.where, u.ref, bakedManifestScript, key, u.ref)
				}
			}
		}
	}
	if read < 50 {
		t.Fatalf("read %d uses across %d workflows: the guard would hold nothing", read, len(paths))
	}
}
