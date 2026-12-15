package ciguard

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// ADR-189 D1: the CI is the gate. A session no longer owes the full local
// gate before a merge, so every task of `task check` that runs a command of
// its own runs in a STEP of a required check — a job of tests.yml that main's
// ruleset requires (`required: yes` in .github/ci-gate-map.yaml), or a leg such
// an aggregator reads — on a pull request that asked for CI. A task is tied to
// its step in one of two ways, never by a bare membership claim of the map:
//   - the step's `run:` is the task's command byte for byte: the row lists it
//     in `inlined`, and TestTheCIGateMapIsTotalAndHonest holds that identity
//     both ways;
//   - checkTasksWitnessedBySteps names the job and a text one of its steps
//     runs, so deleting the step reddens this test.
// Two more lists name what prepares rather than judges, and the gaps.

// checkTasksWitnessedBySteps ties each `check` task that no step runs verbatim
// to the job that runs it, a text a `run:` of that job carries, and why that
// step runs the task.
var checkTasksWitnessedBySteps = map[string]struct{ job, run, why string }{
	"test":                {"test-unit", `go test -mod=vendor -count=1 -timeout 1500s -skip "$quarantine" $pkgs`, "the same `go test`, sharded, with the flake quarantine and CI=true (the row's residual)"},
	"vet":                 {"test-unit", "go vet -mod=vendor ./...", "the same analysis, on the last shard"},
	"map:check":           {"test-unit", "TestGeneratedMapsAreFresh", "its tests run in the freshness step and in the shards"},
	"dsl:check":           {"test-unit", "TestGeneratedDSLDocsAreFresh", "its tests run in the freshness step and in the shards"},
	"skills:check":        {"test-unit", `go test -mod=vendor -count=1 -timeout 1500s -skip "$quarantine" $pkgs`, "its tests (internal/skillshare) run in the shards"},
	"test:goldens":        {"test-unit", `go test -mod=vendor -count=1 -timeout 1500s -skip "$quarantine" $pkgs`, "its tests (pkg/botreplay) run in the shards"},
	"fmt":                 {"test-unit", "gofmt -l", "CI reports what `go fmt` would rewrite, without rewriting the tree it judges"},
	"lint":                {"golangci", "golangci-lint run --timeout 15m", "the same golangci-lint analysis and config; its `vet` dependency runs in test-unit"},
	"studio:deps":         {"studio", "pnpm install --frozen-lockfile --prefer-offline", "frozen in CI (the row's residual)"},
	"studio:lint":         {"studio", "pnpm exec eslint .", "the same eslint"},
	"studio:typecheck":    {"studio", "pnpm exec tsc -b", "the same tsc build mode"},
	"studio:test":         {"studio", "pnpm exec vitest run", "the same vitest run"},
	"openapi:check:dry":   {"studio", "go run -mod=vendor ./cmd/iterion openapi -o openapi.json", "CI regenerates in place and diffs the worktree"},
	"chart:check-version": {"studio", `CHART_APP=$(awk '/^appVersion:/ {gsub(/"/,""); print $2; exit}' charts/iterion/Chart.yaml)`, "the job's chart version drift step mirrors it"},
	"chart:check":         {"helm-lint", "helm lint charts/iterion -f charts/iterion/values-prod.yaml --strict", "one step per command of the task (the row's residual)"},
}

// checkTasksPreparing names the `check` tasks that prepare the tree for a
// check rather than judge it, with why CI does without them.
var checkTasksPreparing = map[string]string{
	"templates:dispatch-bots": "generates the dispatcher catalogue before `task test`; CI's tests run on the committed tree, where the catalogue ships empty (templates:dispatch-bots:check, inlined in test-unit)",
}

// checkTasksNoRequiredCheckRuns names the `check` tasks that no required
// check runs yet, with why and what covers them meanwhile. Each entry is a
// gap in ADR-189 D1.
var checkTasksNoRequiredCheckRuns = map[string]string{
	"brand:check": "no CI job runs it: it needs the magick, pngquant and oxipng devbox.lock pins, and its CI step is #4332's second slice — until then a change to assets/brand/, scripts/brand/, a generated copy or devbox.lock runs `task brand:check` before its push",
}

// lightPullRequest is the event a session's pull request asks for CI with.
const lightPullRequest = "a ci:run pull request, synchronize"

// TestEveryTaskCheckCommandRunsUnderARequiredCheck holds `task check` to
// tests.yml and main's required checks: each task of its closure that runs a
// command of its own is inlined by, or witnessed in a step of, a required job
// (or a leg of one) that runs on a pull request that asked for CI — or is
// named by one of the two other lists above.
func TestEveryTaskCheckCommandRunsUnderARequiredCheck(t *testing.T) {
	t.Parallel()

	closure := taskClosure(t, "check")
	if !closure["test"] || !closure["deadcode"] {
		t.Fatalf("`check` reaches neither `test` nor `deadcode`: the closure walk reads the wrong file or `check` was gutted")
	}
	ownCommand := tasksRunningAnOwnCommand(t)

	var wf struct{ Jobs map[string]map[string]any }
	if err := yaml.Unmarshal(mustRead(t, workflowPaths[0]), &wf); err != nil {
		t.Fatalf("parse %s: %v", workflowPaths[0], err)
	}
	i := slices.IndexFunc(ciEvents, func(ev ciEvent) bool { return ev.name == lightPullRequest })
	if i < 0 {
		t.Fatalf("ciEvents holds no %q: the event this guard judges against is gone", lightPullRequest)
	}
	ev := ciEvents[i]
	runs, _ := jobRunner(t, wf.Jobs, ev.github, ev.needs)

	m := readGateMap(t)
	gating := map[string]bool{} // required jobs, and the legs their aggregators read, that run here
	for name, job := range m.Jobs {
		if _, isJob := wf.Jobs[name]; !isJob {
			t.Fatalf("gate-map row %q names no job of %s", name, workflowPaths[0])
		}
		if job.Required != "yes" {
			continue
		}
		for _, row := range append([]string{name}, job.Aggregates...) {
			if runs(row) {
				gating[row] = true
			}
		}
	}
	if !gating["test-unit"] {
		t.Fatalf("the required jobs a ci:run pull request runs read %v: test-unit (a leg of `test`) belongs there, or the map or the event changed shape and every verdict below would be blind", slices.Sorted(maps.Keys(gating)))
	}

	inlinedBy := map[string]string{} // task → the gating job that runs it verbatim
	for _, row := range slices.Sorted(maps.Keys(gating)) {
		for _, task := range m.Jobs[row].Inlined {
			if _, seen := inlinedBy[task]; !seen {
				inlinedBy[task] = row
			}
		}
	}

	for _, task := range slices.Sorted(maps.Keys(closure)) {
		if !ownCommand[task] {
			continue
		}
		row, inlined := inlinedBy[task]
		w, witnessed := checkTasksWitnessedBySteps[task]
		_, preparing := checkTasksPreparing[task]
		_, gap := checkTasksNoRequiredCheckRuns[task]
		ways := 0
		for _, in := range []bool{inlined, witnessed, preparing, gap} {
			if in {
				ways++
			}
		}
		switch {
		case ways > 1:
			t.Errorf("`check` task %q is accounted for %d ways (inlined by job %q, and in a list below): keep exactly one", task, ways, row)
		case witnessed && !gating[w.job]:
			t.Errorf("checkTasksWitnessedBySteps[%q] names job %q, which is no required job (or leg of one) that a ci:run pull request runs", task, w.job)
		case witnessed && !jobRunsText(t, wf.Jobs[w.job], w.run):
			t.Errorf("checkTasksWitnessedBySteps[%q]: no `run:` of job %q carries %q any more — the step that ran `task %s` in CI is gone or changed (ADR-189 D1: the CI is the gate)", task, w.job, w.run, task)
		case ways == 0:
			t.Errorf("`check` task %q runs a command that no step of a required job of %s runs on a pull request that asked for CI (ADR-189 D1: the CI is the gate): run it verbatim in such a job and list it in that row's `inlined` in %s, witness its step in checkTasksWitnessedBySteps, or name it in checkTasksNoRequiredCheckRuns with why",
				task, workflowPaths[0], gateMapPath)
		}
	}
	for _, list := range []map[string]string{checkTasksPreparing, checkTasksNoRequiredCheckRuns} {
		for task, reason := range list {
			if !closure[task] || !ownCommand[task] {
				t.Errorf("%q is listed, and it is not a `check` task that runs a command of its own: the entry is dead, drop it", task)
			}
			if reason == "" {
				t.Errorf("%q is listed without a reason", task)
			}
		}
	}
	for task, w := range checkTasksWitnessedBySteps {
		if !closure[task] || !ownCommand[task] {
			t.Errorf("checkTasksWitnessedBySteps[%q] is not a `check` task that runs a command of its own: the entry is dead, drop it", task)
		}
		if w.why == "" {
			t.Errorf("checkTasksWitnessedBySteps[%q] gives no reason", task)
		}
	}
}

// jobRunsText reports whether one of job's steps carries text in its `run:`.
func jobRunsText(t *testing.T, job map[string]any, text string) bool {
	t.Helper()
	steps, _ := job["steps"].([]any)
	if len(steps) == 0 {
		t.Fatalf("a job of %s has no steps to read: the parse went blind", workflowPaths[0])
	}
	for _, s := range steps {
		step, _ := s.(map[string]any)
		if run, ok := step["run"].(string); ok && strings.Contains(run, text) {
			return true
		}
	}
	return false
}

// tasksRunningAnOwnCommand is the set of Taskfile tasks with at least one
// `cmds` entry that is not a call to another task.
func tasksRunningAnOwnCommand(t *testing.T) map[string]bool {
	t.Helper()
	var tf struct {
		Tasks map[string]struct {
			Cmds []yaml.Node `yaml:"cmds"`
		} `yaml:"tasks"`
	}
	if err := yaml.Unmarshal(mustRead(t, taskfilePath), &tf); err != nil {
		t.Fatalf("parse %s: %v", taskfilePath, err)
	}
	own := map[string]bool{}
	for name, task := range tf.Tasks {
		for _, node := range task.Cmds {
			if _, call := taskCallName(t, name, node, false); !call {
				own[name] = true
			}
		}
	}
	if len(own) < 50 {
		t.Fatalf("%d tasks of %s run a command of their own: the reading has gone blind", len(own), taskfilePath)
	}
	return own
}
